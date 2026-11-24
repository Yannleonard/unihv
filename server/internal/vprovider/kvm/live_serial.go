// live_serial.go: the text (serial) console of a domain as a bidirectional byte
// stream (DomainOpenConsole over a libvirt stream).
//
// go-libvirt's generated DomainOpenConsole wrapper only wires the READ half of
// the stream. Its own generic stream call (requestStream) supports both halves,
// so the console is opened through that function directly: it is unexported, and
// is reached with a link-time reference pinned to the vendored go-libvirt version
// (go.mod). A go-libvirt upgrade that renames it fails the BUILD, never silently.
package kvm

import (
	"fmt"
	"io"
	"sync"
	"time"
	_ "unsafe" // go:linkname

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// lvResponse mirrors go-libvirt's unexported response struct (rpc.go).
type lvResponse struct {
	Payload []byte
	Status  uint32
}

//go:linkname lvRequestStream github.com/digitalocean/go-libvirt.(*Libvirt).requestStream
func lvRequestStream(l *libvirt.Libvirt, proc uint32, program uint32, payload []byte, out io.Reader, in io.Writer) (lvResponse, error)

//go:linkname lvEncode github.com/digitalocean/go-libvirt.encode
func lvEncode(data interface{}) ([]byte, error)

const (
	lvProgramRemote         = 0x20008086 // REMOTE_PROGRAM
	lvProcDomainOpenConsole = 201        // REMOTE_PROC_DOMAIN_OPEN_CONSOLE
)

// serialConsole is one console session. It owns a DEDICATED libvirt connection so
// that closing the session ends the stream without touching the shared one.
type serialConsole struct {
	be *liveBackend // private backend (own connection)

	outR *io.PipeReader // console output -> Read
	inW  *io.PipeWriter // Write -> console input

	sink *consoleSink
	done chan struct{}
	once sync.Once
}

func (s *serialConsole) Read(p []byte) (int, error) { return s.outR.Read(p) }

func (s *serialConsole) Write(p []byte) (int, error) {
	select {
	case <-s.done:
		return 0, io.ErrClosedPipe
	default:
	}
	return s.inW.Write(p)
}

// Close ends the session. The order matters: go-libvirt's stream call deadlocks
// if its reader side fails or the connection drops while the input half is still
// open, so the input is finished FIRST (EOF -> libvirt closes the stream), the
// output is drained to nowhere, and only then is the private connection closed.
func (s *serialConsole) Close() error {
	s.once.Do(func() {
		s.sink.closeOutput()
		_ = s.inW.Close()
		select {
		case <-s.done:
		case <-time.After(500 * time.Millisecond):
		}
		_ = s.be.close()
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})
	return nil
}

// consoleSink receives the console output from libvirt. It NEVER returns an
// error to the stream (that would deadlock go-libvirt): once the reader is gone
// the bytes are dropped.
type consoleSink struct {
	mu     sync.Mutex
	w      *io.PipeWriter
	closed bool
	first  chan error
	once   sync.Once
}

func (c *consoleSink) signal(err error) { c.once.Do(func() { c.first <- err }) }

func (c *consoleSink) Write(p []byte) (int, error) {
	c.signal(nil)
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if !closed {
		_, _ = c.w.Write(p)
	}
	return len(p), nil
}

// closeOutput makes pending and future reads return EOF and unblocks the sink.
func (c *consoleSink) closeOutput() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	_ = c.w.Close()
}

// serialConsole opens the domain's first serial console. The domain must be
// running. Any other client attached to that console is disconnected (FORCE), so a
// stale session can never lock the administrator out.
func (b *liveBackend) serialConsole(uuid string) (io.ReadWriteCloser, error) {
	l, dom, ok := b.domainHandle(uuid)
	if !ok {
		if l == nil {
			return nil, errNoConn
		}
		return nil, vp.ErrNotFound
	}
	if !isRunning(l, dom) {
		return nil, fmt.Errorf("%w: the VM is not running, it has no console to attach to", vp.ErrConflict)
	}
	model, raw, err := b.domainModel(l, dom, 0)
	if err != nil {
		return nil, err
	}
	_ = model
	if !hasSerialConsole(raw) {
		return nil, fmt.Errorf("%w: this VM has no serial console device", vp.ErrUnsupported)
	}
	// Private connection for the session.
	priv := &liveBackend{endpoint: b.endpoint, driverURI: b.driverURI, es: b.es, cfg: b.cfg,
		closedCh: make(chan struct{}), kick: make(chan struct{}, 1), capsCache: map[string]*domCaps{},
		domHandles: map[string]libvirt.Domain{}, poolHandles: map[string]libvirt.StoragePool{}, netHandles: map[string]libvirt.Network{}}
	if err := priv.connectOnce(); err != nil {
		return nil, err
	}
	pl := priv.l
	payload, err := lvEncode(&libvirt.DomainOpenConsoleArgs{Dom: dom, DevName: nil, Flags: uint32(libvirt.DomainConsoleForce)})
	if err != nil {
		_ = priv.close()
		return nil, err
	}
	outR, outW := io.Pipe()
	inR, inW := io.Pipe()
	opened := make(chan error, 1)
	sink := &consoleSink{w: outW, first: opened}
	s := &serialConsole{be: priv, outR: outR, inW: inW, sink: sink, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		_, err := lvRequestStream(pl, lvProcDomainOpenConsole, lvProgramRemote, payload, inR, sink)
		sink.signal(err)
		sink.closeOutput()
		_ = inR.Close()
	}()
	// The stream call only returns once BOTH halves are finished, so a VM that
	// stops would leave the reader blocked: watch the domain and end the session.
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-priv.closedCh:
				return
			case <-ticker.C:
				if st, _, err := pl.DomainGetState(dom, 0); err != nil || libvirtState(st) == domShutoff || libvirtState(st) == domCrashed {
					_ = s.Close()
					return
				}
			}
		}
	}()
	// An open failure (no console, permission) comes back immediately; a healthy
	// session stays silent until the guest prints something, so do not wait for data.
	select {
	case err := <-opened:
		if err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("open serial console: %w", mapLibvirtErr(err))
		}
	case <-s.done:
	case <-timeAfterConsoleOpen():
	}
	return s, nil
}
