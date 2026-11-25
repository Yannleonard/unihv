// live_conn.go owns the libvirt TRANSPORT of the live backend: endpoint parsing
// (unix / tcp / tls + options), the TLS dialer, the virt-type detection, and the
// connection supervisor (keepalive probe + automatic reconnect with backoff).
package kvm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
)

// LiveConfig is the explicit form of a live libvirt connection. The same options
// can be given in the endpoint string as a query (see parseEndpointSpec); a field
// set here wins over the query, which wins over the environment.
type LiveConfig struct {
	// Endpoint is "" / an absolute path / unix://path (local socket),
	// tcp://host:16509 (plain TCP) or tls://host:16514 (TLS, x509). A trailing
	// "#<driver uri>" opens another libvirt driver (e.g. "#test:///default").
	Endpoint string
	// VirtType forces the <domain type>: "kvm" or "qemu" ("" = detect from the host
	// capabilities; env UNIHV_KVM_VIRT_TYPE).
	VirtType string
	// VNCListen is the address new VMs' graphical console listens on ("" = loopback
	// for a local endpoint, all interfaces for a remote one; env UNIHV_KVM_VNC_LISTEN).
	VNCListen string
	// TLS material for tls:// endpoints (PEM file paths). Env: UNIHV_LIBVIRT_TLS_CA,
	// UNIHV_LIBVIRT_TLS_CERT, UNIHV_LIBVIRT_TLS_KEY. PKIPath is a directory holding
	// cacert.pem / clientcert.pem / clientkey.pem (libvirt's own layout).
	TLSCACert, TLSClientCert, TLSClientKey, TLSPKIPath string
	// TLSServerName overrides the name checked in the server certificate.
	TLSServerName string
	// TLSInsecureSkipVerify disables server certificate verification (lab use only).
	TLSInsecureSkipVerify bool
	// Username / Password would authenticate with SASL. The pure-Go libvirt client
	// has no SASL mechanism, so a connection that needs them is refused with a clear
	// error instead of silently connecting unauthenticated.
	Username, Password string
}

// endpointSpec is a parsed endpoint.
type endpointSpec struct {
	transport string // unix | tcp | tls
	addr      string // socket path or host:port
	driverURI string // "" = qemu:///system
	userinfo  bool   // credentials were embedded in the endpoint
	opts      url.Values
}

// parseEndpointSpec parses "<transport>://<addr>[?opt=val&...][#<driver uri>]".
// Options: virt=kvm|qemu, vnclisten=<addr>, cacert=, cert=, key=, pkipath=,
// servername=, noverify=1.
func parseEndpointSpec(raw string) (endpointSpec, error) {
	raw = strings.TrimSpace(raw)
	es := endpointSpec{opts: url.Values{}}
	if i := strings.Index(raw, "#"); i >= 0 {
		es.driverURI = strings.TrimSpace(raw[i+1:])
		raw = raw[:i]
	}
	if i := strings.Index(raw, "?"); i >= 0 {
		q, err := url.ParseQuery(raw[i+1:])
		if err != nil {
			return es, fmt.Errorf("kvm: bad endpoint options %q: %w", raw[i+1:], err)
		}
		es.opts = q
		raw = raw[:i]
	}
	switch {
	case raw == "":
		es.transport, es.addr = "unix", "/var/run/libvirt/libvirt-sock"
	case strings.HasPrefix(raw, "unix://"):
		es.transport, es.addr = "unix", strings.TrimPrefix(raw, "unix://")
	case strings.HasPrefix(raw, "tls://"):
		es.transport, es.addr = "tls", strings.TrimPrefix(raw, "tls://")
	case strings.HasPrefix(raw, "tcp://"):
		es.transport, es.addr = "tcp", strings.TrimPrefix(raw, "tcp://")
	case strings.HasPrefix(raw, "/"):
		es.transport, es.addr = "unix", raw
	case strings.Contains(raw, ":"):
		es.transport, es.addr = "tcp", raw
	default:
		es.transport, es.addr = "unix", raw
	}
	if es.transport != "unix" {
		if i := strings.LastIndex(es.addr, "@"); i >= 0 {
			es.userinfo = true
			es.addr = es.addr[i+1:]
		}
		es.addr = strings.TrimSuffix(es.addr, "/")
		if _, _, err := net.SplitHostPort(es.addr); err != nil {
			port := "16509"
			if es.transport == "tls" {
				port = "16514"
			}
			es.addr = net.JoinHostPort(strings.Trim(es.addr, "[]"), port)
		}
	}
	return es, nil
}

// host returns the host part of a tcp/tls endpoint ("" for a unix socket).
func (es endpointSpec) host() string {
	if es.transport == "unix" {
		return ""
	}
	h, _, err := net.SplitHostPort(es.addr)
	if err != nil {
		return es.addr
	}
	return h
}

// isLoopbackHost reports whether h designates the local machine.
func isLoopbackHost(h string) bool {
	if h == "" || strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// firstNonEmpty returns the first non-blank string.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// resolve merges the endpoint query and the environment into cfg and validates
// the result. It returns the parsed endpoint.
func (cfg *LiveConfig) resolve() (endpointSpec, error) {
	es, err := parseEndpointSpec(cfg.Endpoint)
	if err != nil {
		return es, err
	}
	cfg.VirtType = strings.ToLower(firstNonEmpty(cfg.VirtType, es.opts.Get("virt"), os.Getenv("UNIHV_KVM_VIRT_TYPE")))
	switch cfg.VirtType {
	case "", "kvm", "qemu":
	default:
		return es, fmt.Errorf("kvm: unknown virt type %q (use kvm or qemu)", cfg.VirtType)
	}
	cfg.VNCListen = firstNonEmpty(cfg.VNCListen, es.opts.Get("vnclisten"), os.Getenv("UNIHV_KVM_VNC_LISTEN"))
	if cfg.VNCListen != "" && net.ParseIP(cfg.VNCListen) == nil {
		return es, fmt.Errorf("kvm: VNC listen address %q is not an IP address", cfg.VNCListen)
	}
	cfg.TLSCACert = firstNonEmpty(cfg.TLSCACert, es.opts.Get("cacert"), os.Getenv("UNIHV_LIBVIRT_TLS_CA"))
	cfg.TLSClientCert = firstNonEmpty(cfg.TLSClientCert, es.opts.Get("cert"), os.Getenv("UNIHV_LIBVIRT_TLS_CERT"))
	cfg.TLSClientKey = firstNonEmpty(cfg.TLSClientKey, es.opts.Get("key"), os.Getenv("UNIHV_LIBVIRT_TLS_KEY"))
	cfg.TLSPKIPath = firstNonEmpty(cfg.TLSPKIPath, es.opts.Get("pkipath"), os.Getenv("UNIHV_LIBVIRT_TLS_PKI"))
	cfg.TLSServerName = firstNonEmpty(cfg.TLSServerName, es.opts.Get("servername"))
	if v := es.opts.Get("noverify"); v == "1" || strings.EqualFold(v, "true") {
		cfg.TLSInsecureSkipVerify = true
	}
	if p := cfg.TLSPKIPath; p != "" {
		cfg.TLSCACert = firstNonEmpty(cfg.TLSCACert, filepath.Join(p, "cacert.pem"))
		cfg.TLSClientCert = firstNonEmpty(cfg.TLSClientCert, filepath.Join(p, "clientcert.pem"))
		cfg.TLSClientKey = firstNonEmpty(cfg.TLSClientKey, filepath.Join(p, "clientkey.pem"))
	}
	// Credentials: the client cannot run a SASL exchange, so a connection that was
	// given credentials must not be opened as if they had been used. Over plain TCP
	// they would additionally travel (or be expected) in clear text.
	if es.userinfo || cfg.Username != "" || cfg.Password != "" {
		if es.transport == "tcp" {
			return es, errors.New("kvm: refusing to use credentials over plain tcp:// (unencrypted); connect with tls:// and client certificates, or a unix socket")
		}
		return es, errors.New("kvm: libvirt SASL (username/password) authentication is not supported by the pure-Go client; authenticate with TLS client certificates (tls://host:16514) or a unix socket")
	}
	if (cfg.TLSClientCert == "") != (cfg.TLSClientKey == "") {
		return es, errors.New("kvm: TLS client certificate and key must be given together")
	}
	return es, nil
}

// tlsConfig builds the client TLS configuration of a tls:// endpoint.
func (cfg *LiveConfig) tlsConfig(host string) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: firstNonEmpty(cfg.TLSServerName, host)}
	if cfg.TLSInsecureSkipVerify {
		tc.InsecureSkipVerify = true //nolint:gosec // explicit operator opt-in (lab)
	}
	if cfg.TLSCACert != "" {
		pem, err := os.ReadFile(cfg.TLSCACert)
		if err != nil {
			return nil, fmt.Errorf("kvm: read TLS CA certificate: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("kvm: %s holds no PEM certificate", cfg.TLSCACert)
		}
		tc.RootCAs = pool
	} else if !cfg.TLSInsecureSkipVerify {
		return nil, errors.New("kvm: a tls:// endpoint needs the CA certificate that signed the libvirt server certificate (cacert= / UNIHV_LIBVIRT_TLS_CA / pkipath=)")
	}
	if cfg.TLSClientCert != "" {
		pair, err := tls.LoadX509KeyPair(cfg.TLSClientCert, cfg.TLSClientKey)
		if err != nil {
			return nil, fmt.Errorf("kvm: load TLS client certificate: %w", err)
		}
		tc.Certificates = []tls.Certificate{pair}
	}
	return tc, nil
}

// dial opens the transport of the backend's endpoint.
func (b *liveBackend) dial() (net.Conn, error) {
	es := b.es
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}
	switch es.transport {
	case "unix":
		return d.Dial("unix", es.addr)
	case "tls":
		tc, err := b.cfg.tlsConfig(es.host())
		if err != nil {
			return nil, err
		}
		return tls.DialWithDialer(d, "tcp", es.addr, tc)
	default:
		return d.Dial("tcp", es.addr)
	}
}

// connectOnce dials, runs the libvirt handshake and installs the new connection.
func (b *liveBackend) connectOnce() error {
	conn, err := b.dial()
	if err != nil {
		return fmt.Errorf("kvm: dial libvirt %s://%s: %w", b.es.transport, b.es.addr, err)
	}
	l := libvirt.New(conn)
	uri := libvirt.QEMUSystem
	if b.driverURI != "" {
		uri = libvirt.ConnectURI(b.driverURI)
	}
	// The handshake is bounded: a peer that accepts the socket but never answers
	// must not block the caller (or the reconnect loop) forever.
	_ = conn.SetDeadline(time.Now().Add(liveHandshakeTimeout))
	if err := l.ConnectToURI(uri); err != nil {
		_ = conn.Close()
		return fmt.Errorf("kvm: libvirt Connect handshake: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = l.Disconnect()
		return errNoConn
	}
	oldConn := b.conn
	b.l, b.conn = l, conn
	b.healthOK = true
	b.lastErr = nil
	b.gen++
	b.mu.Unlock()
	if oldConn != nil {
		_ = oldConn.Close()
	}
	return nil
}

// Reconnect tuning (variables so tests can shorten them).
var (
	liveReconnectBase = 500 * time.Millisecond
	liveReconnectMax  = 30 * time.Second
	liveKeepalive     = 20 * time.Second
	livePingTimeout   = 10 * time.Second
	// liveHandshakeTimeout bounds the libvirt handshake of a new connection.
	liveHandshakeTimeout = 15 * time.Second
)

// supervise keeps the connection alive for the lifetime of the backend: it probes
// it periodically (keepalive), notices a drop, and reconnects with exponential
// backoff until the backend is closed.
func (b *liveBackend) supervise() {
	backoff := liveReconnectBase
	ticker := time.NewTicker(liveKeepalive)
	defer ticker.Stop()
	for {
		b.mu.RLock()
		l, closed := b.l, b.closed
		b.mu.RUnlock()
		if closed {
			return
		}
		if l == nil || !l.IsConnected() {
			b.markDown(nil)
			if err := b.connectOnce(); err != nil {
				b.markDown(err)
				select {
				case <-b.closedCh:
					return
				case <-time.After(backoff):
				}
				if backoff *= 2; backoff > liveReconnectMax {
					backoff = liveReconnectMax
				}
				continue
			}
			backoff = liveReconnectBase
			continue
		}
		select {
		case <-b.closedCh:
			return
		case <-l.Disconnected():
		case <-ticker.C:
			b.probe(l)
		case <-b.kick:
			b.probe(l)
		}
	}
}

// markDown records that the connection is unusable (err may be nil).
func (b *liveBackend) markDown(err error) {
	b.mu.Lock()
	b.healthOK = false
	if err != nil {
		b.lastErr = err
	}
	b.mu.Unlock()
}

// probe sends a cheap RPC. A failure or a timeout closes the socket, which makes
// go-libvirt report the disconnection and the supervisor reconnect.
func (b *liveBackend) probe(l *libvirt.Libvirt) {
	done := make(chan error, 1)
	go func() {
		_, err := l.ConnectGetLibVersion()
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(livePingTimeout):
		err = errors.New("kvm: libvirt keepalive timed out")
	case <-b.closedCh:
		return
	}
	b.mu.Lock()
	if b.l != l {
		b.mu.Unlock()
		return
	}
	if err == nil {
		b.healthOK = true
		b.mu.Unlock()
		return
	}
	b.healthOK = false
	b.lastErr = err
	conn := b.conn
	b.mu.Unlock()
	if isTransportError(err) && conn != nil {
		_ = conn.Close()
	}
}

// connErr is the error returned while the connection is down.
func (b *liveBackend) connErr() error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.lastErr != nil {
		return fmt.Errorf("%w: %v", errNoConn, b.lastErr)
	}
	return errNoConn
}

// lv returns the current libvirt handle, or an error when the connection is down.
func (b *liveBackend) lv() (*libvirt.Libvirt, error) {
	b.mu.RLock()
	l := b.l
	b.mu.RUnlock()
	if l == nil || !l.IsConnected() {
		b.kickSupervisor()
		return nil, b.connErr()
	}
	return l, nil
}

func (b *liveBackend) kickSupervisor() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// generation identifies the current connection (it changes on every reconnect).
func (b *liveBackend) generation() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.gen
}

// waitConnected blocks until the backend has a live connection, ctx ends or the
// backend is closed.
func (b *liveBackend) waitConnected(ctx context.Context) bool {
	for {
		b.mu.RLock()
		l, closed := b.l, b.closed
		b.mu.RUnlock()
		if closed {
			return false
		}
		if l != nil && l.IsConnected() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-b.closedCh:
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// --- virt type detection ---

// hostCapsXML is the subset of <capabilities> read for the virt type.
type hostCapsXML struct {
	Host struct {
		CPU struct {
			Arch     string `xml:"arch"`
			Model    string `xml:"model"`
			Vendor   string `xml:"vendor"`
			Topology struct {
				Sockets int `xml:"sockets,attr"`
				Cores   int `xml:"cores,attr"`
				Threads int `xml:"threads,attr"`
			} `xml:"topology"`
			Features []struct {
				Name string `xml:"name,attr"`
			} `xml:"feature"`
			Pages []struct {
				Unit string `xml:"unit,attr"`
				Size int64  `xml:"size,attr"`
			} `xml:"pages"`
		} `xml:"cpu"`
		Topology struct {
			Cells []struct {
				ID     int `xml:"id,attr"`
				Memory struct {
					Unit  string `xml:"unit,attr"`
					Value int64  `xml:",chardata"`
				} `xml:"memory"`
				Pages []struct {
					Unit  string `xml:"unit,attr"`
					Size  int64  `xml:"size,attr"`
					Count int64  `xml:",chardata"`
				} `xml:"pages"`
				CPUs []struct {
					ID int `xml:"id,attr"`
				} `xml:"cpus>cpu"`
			} `xml:"cells>cell"`
		} `xml:"topology"`
	} `xml:"host"`
	Guests []struct {
		OSType string `xml:"os_type"`
		Arch   struct {
			Name     string `xml:"name,attr"`
			Machines []struct {
				Canonical string `xml:"canonical,attr"`
				Name      string `xml:",chardata"`
			} `xml:"machine"`
			Domains []struct {
				Type string `xml:"type,attr"`
			} `xml:"domain"`
		} `xml:"arch"`
	} `xml:"guest"`
}

// virtTypesFromCaps returns the <domain type> values the host offers for x86_64
// hvm guests (falling back to any hvm guest).
func virtTypesFromCaps(raw string) []string {
	var hc hostCapsXML
	if err := xml.Unmarshal([]byte(raw), &hc); err != nil {
		return nil
	}
	var any, x86 []string
	for _, g := range hc.Guests {
		if g.OSType != "hvm" {
			continue
		}
		for _, d := range g.Arch.Domains {
			any = append(any, d.Type)
			if g.Arch.Name == "x86_64" {
				x86 = append(x86, d.Type)
			}
		}
	}
	if len(x86) > 0 {
		return x86
	}
	return any
}

const tcgNote = "KVM hardware acceleration is not available on this host: VMs run in software emulation (qemu TCG), far slower than KVM, and host-passthrough CPU / device passthrough cannot start"

// detectVirtType picks the <domain type> for this connection and the note to
// surface when it is not hardware accelerated.
func detectVirtType(l *libvirt.Libvirt, driverURI, forced string) (virtType, note string) {
	if strings.HasPrefix(driverURI, "test:") {
		return "test", ""
	}
	offered := []string(nil)
	if raw, err := l.ConnectGetCapabilities(); err == nil {
		offered = virtTypesFromCaps(raw)
	}
	has := func(t string) bool {
		for _, o := range offered {
			if o == t {
				return true
			}
		}
		return false
	}
	switch forced {
	case "kvm":
		if len(offered) > 0 && !has("kvm") {
			return "kvm", "virt type kvm was forced but the host does not offer it: VM creation will be refused by libvirt"
		}
		return "kvm", ""
	case "qemu":
		return "qemu", tcgNote
	}
	if has("kvm") || len(offered) == 0 {
		return "kvm", ""
	}
	if has("qemu") {
		return "qemu", tcgNote
	}
	return offered[0], ""
}

// sideConn opens a SECOND libvirt connection to the same endpoint, for one bulk data
// stream (volume download / upload). go-libvirt delivers stream data on the
// connection's single reader loop: while a slow or stalled consumer is not reading,
// every other call on that connection waits behind it — an export whose consumer
// made another libvirt call before reading froze the whole provider (found on a real
// host, V2V migration). A stream on its own connection can only ever block itself.
// The caller must call the returned close function when the stream is over.
func (b *liveBackend) sideConn() (*libvirt.Libvirt, func(), error) {
	conn, err := b.dial()
	if err != nil {
		return nil, nil, fmt.Errorf("kvm: dial libvirt %s://%s for a data stream: %w", b.es.transport, b.es.addr, err)
	}
	l := libvirt.New(conn)
	uri := libvirt.QEMUSystem
	if b.driverURI != "" {
		uri = libvirt.ConnectURI(b.driverURI)
	}
	_ = conn.SetDeadline(time.Now().Add(liveHandshakeTimeout))
	if err := l.ConnectToURI(uri); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("kvm: libvirt Connect handshake for a data stream: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	var once sync.Once
	closeFn := func() {
		once.Do(func() {
			// Closing the socket first unblocks a stream that is stuck mid-transfer.
			_ = conn.Close()
			_ = l.Disconnect()
		})
	}
	return l, closeFn, nil
}
