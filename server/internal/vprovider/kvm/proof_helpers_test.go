package kvm

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// Two harnesses back the proof tests of this package:
//
//   - libvirt's TEST driver (UNIHV_LIBVIRT_TEST_URI, e.g.
//     tcp://127.0.0.1:16509#test:///default): in-memory, private per connection.
//   - a REAL qemu driver (UNIHV_LIBVIRT_URI, e.g. tcp://127.0.0.1:16509). Where the
//     host has no KVM acceleration the provider detects it and defines qemu (TCG)
//     domains, which still start for real.
//
// SAFETY on the real driver: a proof only ever touches objects it created itself,
// all named "unihv-proof-<unix timestamp>-<tag>…". Every destructive helper below
// re-checks that prefix first, and the cleanup sweeps whatever is left with it.

const proofPrefixRoot = "unihv-proof-"

// tdLive connects to libvirt's test driver.
func tdLive(t *testing.T) (*Provider, *liveBackend) {
	t.Helper()
	uri := os.Getenv("UNIHV_LIBVIRT_TEST_URI")
	if uri == "" {
		t.Skip("set UNIHV_LIBVIRT_TEST_URI (e.g. tcp://127.0.0.1:16509#test:///default) to run the libvirt test-driver proofs")
	}
	p, err := NewLiveWithID("kvm-testdriver", uri)
	if err != nil {
		t.Fatalf("connect %s: %v", uri, err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p, p.backend.(*liveBackend)
}

// proof is a real-driver test session.
type proof struct {
	t      *testing.T
	p      *Provider
	live   *liveBackend
	prefix string
	ctx    context.Context
}

// realProof connects to the real qemu driver and registers the cleanup sweep.
func realProof(t *testing.T, tag string) *proof {
	t.Helper()
	uri := os.Getenv("UNIHV_LIBVIRT_URI")
	if uri == "" {
		t.Skip("set UNIHV_LIBVIRT_URI (a real qemu libvirt, e.g. tcp://127.0.0.1:16509) to run the real-driver proofs")
	}
	p, err := NewLiveWithID("kvm-proof", uri)
	if err != nil {
		t.Fatalf("connect %s: %v", uri, err)
	}
	pr := &proof{t: t, p: p, live: p.backend.(*liveBackend), ctx: context.Background(),
		prefix: fmt.Sprintf("%s%d-%s", proofPrefixRoot, time.Now().Unix(), tag)}
	t.Cleanup(func() {
		pr.sweep()
		_ = p.Close()
	})
	return pr
}

// own fails the test unless name carries this session's prefix.
func (pr *proof) own(name string) {
	pr.t.Helper()
	if !strings.HasPrefix(name, pr.prefix) {
		pr.t.Fatalf("SAFETY: refusing to touch %q: it does not carry the proof prefix %q", name, pr.prefix)
	}
}

// name builds an owned object name.
func (pr *proof) name(suffix string) string { return pr.prefix + "-" + suffix }

// deleteVM force-deletes a VM created by this session (with its disks).
func (pr *proof) deleteVM(id string) {
	pr.t.Helper()
	d, err := pr.p.GetVM(pr.ctx, id)
	if err != nil {
		return
	}
	pr.own(d.Name)
	if _, err := pr.p.DeleteVM(pr.ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		pr.t.Errorf("cleanup: DeleteVM %s: %v", d.Name, err)
	}
}

// sweep removes every object still carrying this session's prefix.
func (pr *proof) sweep() {
	l := pr.live.l
	if l == nil {
		return
	}
	if doms, _, err := l.ConnectListAllDomains(1, 0); err == nil {
		for _, d := range doms {
			if strings.HasPrefix(d.Name, pr.prefix) {
				pr.deleteVM(uuidString(d.UUID))
			}
		}
	}
	if nets, _, err := l.ConnectListAllNetworks(1, 0); err == nil {
		for _, n := range nets {
			if strings.HasPrefix(n.Name, pr.prefix) {
				_ = l.NetworkDestroy(n)
				_ = l.NetworkUndefine(n)
			}
		}
	}
	if pools, _, err := l.ConnectListAllStoragePools(1, 0); err == nil {
		for _, pool := range pools {
			if strings.HasPrefix(pool.Name, pr.prefix) {
				if vols, _, verr := l.StoragePoolListAllVolumes(pool, 1, 0); verr == nil {
					for _, v := range vols {
						_ = l.StorageVolDelete(v, 0)
					}
				}
				_ = l.StoragePoolDestroy(pool)
				_ = l.StoragePoolDelete(pool, 0)
				_ = l.StoragePoolUndefine(pool)
				continue
			}
			_ = l.StoragePoolRefresh(pool, 0)
			if vols, _, verr := l.StoragePoolListAllVolumes(pool, 1, 0); verr == nil {
				for _, v := range vols {
					if strings.HasPrefix(v.Name, pr.prefix) {
						_ = l.StorageVolDelete(v, 0)
					}
				}
			}
		}
	}
	if filters, _, err := l.ConnectListAllNwfilters(1, 0); err == nil {
		for _, f := range filters {
			if strings.HasPrefix(f.Name, pr.prefix) {
				_ = l.NwfilterUndefine(f)
			}
		}
	}
	if secrets, _, err := l.ConnectListAllSecrets(1, 0); err == nil {
		for _, s := range secrets {
			if x, xerr := l.SecretGetXMLDesc(s, 0); xerr == nil && strings.Contains(x, pr.prefix) {
				_ = l.SecretUndefine(s)
			}
		}
	}
}

// rawXML dumps a domain's XML straight from libvirt.
func rawXML(t *testing.T, live *liveBackend, id string, flags libvirt.DomainXMLFlags) string {
	t.Helper()
	l, dom, ok := live.domainHandle(id)
	if !ok {
		t.Fatalf("domain %s not found", id)
	}
	raw, err := l.DomainGetXMLDesc(dom, flags)
	if err != nil {
		t.Fatalf("DomainGetXMLDesc: %v", err)
	}
	return raw
}

func xmlHas(t *testing.T, what, haystack string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(haystack, n) {
			t.Errorf("%s: expected %q in:\n%s", what, n, haystack)
		}
	}
}

func getVM(t *testing.T, p *Provider, id string) *vp.VMDetail {
	t.Helper()
	d, err := p.GetVM(context.Background(), id)
	if err != nil {
		t.Fatalf("GetVM %s: %v", id, err)
	}
	return d
}

// --- a tiny guest that talks on the serial port ---

// serialBanner is what the boot sector prints on COM1 at power-on.
const serialBanner = "UNIHV-SERIAL-OK"

// guestWriteLBA is the sector the boot sector overwrites on command (8 MiB).
const (
	guestWriteLBA     = 16384
	guestWritePattern = 0xAB
)

// bootSector is a 512-byte x86 real-mode boot sector: it programs COM1
// (115200 8N1), prints serialBanner + CRLF, then echoes every byte it receives —
// except 'W', on which it WRITES one sector of 0xAB bytes to LBA 16384 of its
// boot disk (BIOS INT 13h AH=43h) and answers 'K' (or 'E' on a BIOS error).
// It makes a VM that boots, talks on its serial port and writes to its own disk
// on demand, without any operating system.
func bootSector() []byte {
	code := []byte{
		0x31, 0xC0, // 00 xor ax,ax
		0x8E, 0xD8, // 02 mov ds,ax
		0x8E, 0xC0, // 04 mov es,ax
		0xFC,             // 06 cld
		0xBA, 0xFB, 0x03, // 07 mov dx,0x3fb (LCR)
		0xB0, 0x80, // 0a mov al,0x80 (DLAB)
		0xEE,             // 0c out dx,al
		0xBA, 0xF8, 0x03, // 0d mov dx,0x3f8 (divisor low)
		0xB0, 0x01, // 10 mov al,1
		0xEE,             // 12 out dx,al
		0xBA, 0xF9, 0x03, // 13 mov dx,0x3f9 (divisor high)
		0x30, 0xC0, // 16 xor al,al
		0xEE,             // 18 out dx,al
		0xBA, 0xFB, 0x03, // 19 mov dx,0x3fb
		0xB0, 0x03, // 1c mov al,3 (8N1)
		0xEE,             // 1e out dx,al
		0xBE, 0x7B, 0x7C, // 1f mov si,msg (0x7c7b)
		// print:
		0xAC,       // 22 lodsb
		0x84, 0xC0, // 23 test al,al
		0x74, 0x05, // 25 jz echo
		0xE8, 0x32, 0x00, // 27 call putc
		0xEB, 0xF6, // 2a jmp print
		// echo:
		0xBA, 0xFD, 0x03, // 2c mov dx,0x3fd (LSR)
		0xEC,       // 2f in al,dx
		0xA8, 0x01, // 30 test al,1 (data ready)
		0x74, 0xF8, // 32 jz echo
		0xBA, 0xF8, 0x03, // 34 mov dx,0x3f8
		0xEC,       // 37 in al,dx
		0x3C, 0x57, // 38 cmp al,'W'
		0x75, 0x1B, // 3a jne do_echo
		0xBF, 0x00, 0x7E, // 3c mov di,0x7e00 (sector buffer)
		0xB9, 0x00, 0x02, // 3f mov cx,512
		0xB0, guestWritePattern, // 42 mov al,0xAB
		0xF3, 0xAA, // 44 rep stosb
		0xBE, 0x6B, 0x7C, // 46 mov si,dap (0x7c6b)
		0xB4, 0x43, // 49 mov ah,0x43 (extended write)
		0xB0, 0x00, // 4b mov al,0
		0xB2, 0x80, // 4d mov dl,0x80 (first hard disk)
		0xCD, 0x13, // 4f int 0x13
		0xB0, 0x4B, // 51 mov al,'K'
		0x73, 0x02, // 53 jnc do_echo
		0xB0, 0x45, // 55 mov al,'E'
		// do_echo:
		0xE8, 0x02, 0x00, // 57 call putc
		0xEB, 0xD0, // 5a jmp echo
		// putc:
		0x50,             // 5c push ax
		0xBA, 0xFD, 0x03, // 5d mov dx,0x3fd
		0xEC,       // 60 in al,dx
		0xA8, 0x20, // 61 test al,0x20 (THR empty)
		0x74, 0xF8, // 63 jz putc+1
		0x58,             // 65 pop ax
		0xBA, 0xF8, 0x03, // 66 mov dx,0x3f8
		0xEE, // 69 out dx,al
		0xC3, // 6a ret
		// dap: (0x6b) disk address packet: 1 sector, buffer 0000:7e00, LBA 16384
		0x10, 0x00, 0x01, 0x00, 0x00, 0x7E, 0x00, 0x00,
		guestWriteLBA & 0xFF, guestWriteLBA >> 8, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	if len(code) != 0x7B {
		panic(fmt.Sprintf("boot sector code is %#x bytes, the message address assumes 0x7b", len(code)))
	}
	sector := make([]byte, 512)
	copy(sector, code)
	copy(sector[0x7B:], serialBanner+"\r\n\x00")
	sector[510], sector[511] = 0x55, 0xAA
	return sector
}

// guestWriteSector asks the RUNNING boot-sector guest (over its serial console) to
// overwrite sector guestWriteLBA of its disk with guestWritePattern, and waits for
// its acknowledgement. This is a write made BY THE GUEST, through the virtual disk.
func (pr *proof) guestWriteSector(id string) {
	pr.t.Helper()
	con, err := pr.p.SerialConsole(pr.ctx, id)
	if err != nil {
		pr.t.Fatalf("SerialConsole: %v", err)
	}
	defer con.Close()
	chunks := make(chan []byte, 64)
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := con.Read(buf)
			if n > 0 {
				chunks <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				close(chunks)
				return
			}
		}
	}()
	var seen bytes.Buffer
	// wait reads until cond holds on everything received so far.
	wait := func(cond func(string) bool, timeout time.Duration) bool {
		deadline := time.After(timeout)
		for !cond(seen.String()) {
			select {
			case b, ok := <-chunks:
				if !ok {
					return cond(seen.String())
				}
				seen.Write(b)
			case <-deadline:
				return false
			}
		}
		return true
	}
	// 1. Synchronise: the boot banner (which contains 'K' and 'E') is behind us once
	// the guest echoes a probe.
	const probe = "sync-7c1"
	synced := false
	for i := 0; i < 45 && !synced; i++ {
		if _, err := con.Write([]byte(probe)); err != nil {
			pr.t.Fatalf("console write: %v", err)
		}
		synced = wait(func(s string) bool { return strings.Contains(s, probe) }, 2*time.Second)
	}
	if !synced {
		pr.t.Fatalf("the guest never answered on its serial port; output: %q", seen.String())
	}
	// Let the echoes of every probe drain, then send the command.
	wait(func(string) bool { return false }, time.Second)
	mark := seen.Len()
	if _, err := con.Write([]byte("W")); err != nil {
		pr.t.Fatalf("console write: %v", err)
	}
	answered := wait(func(s string) bool { return strings.ContainsAny(s[mark:], "KE") }, 30*time.Second)
	if !answered {
		pr.t.Fatalf("the guest did not acknowledge the disk write; output after the command: %q", seen.String()[mark:])
	}
	if strings.Contains(seen.String()[mark:], "E") {
		pr.t.Fatal("the guest's BIOS refused the disk write")
	}
}

// bootImageRaw writes a raw disk image of sizeMB whose first sector is the serial
// boot sector, plus a recognisable pattern at 1 MiB, and returns its path.
func bootImageRaw(t *testing.T, sizeMB int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boot.raw")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(bootSector()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0x5A}, 64<<10), 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(sizeMB) << 20); err != nil {
		t.Fatal(err)
	}
	return path
}

func qemuImgPath(t *testing.T) string {
	t.Helper()
	q, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img not present")
	}
	return q
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v: %s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// bootImageQcow2 is bootImageRaw converted to qcow2.
func bootImageQcow2(t *testing.T, sizeMB int) (qcow2Path, rawPath string) {
	t.Helper()
	q := qemuImgPath(t)
	rawPath = bootImageRaw(t, sizeMB)
	qcow2Path = filepath.Join(t.TempDir(), "boot.qcow2")
	run(t, q, "convert", "-f", "raw", "-O", "qcow2", rawPath, qcow2Path)
	return qcow2Path, rawPath
}

// importBootDisk imports the boot image as a qcow2 volume owned by the session.
func (pr *proof) importBootDisk(suffix string, sizeMB int) (*vp.Volume, string) {
	pr.t.Helper()
	qcow2Path, rawPath := bootImageQcow2(pr.t, sizeMB)
	data, err := os.ReadFile(qcow2Path)
	if err != nil {
		pr.t.Fatal(err)
	}
	vol, err := pr.p.ImportDisk(pr.ctx, vp.DiskImportSpec{Name: pr.name(suffix), Format: vp.DiskQcow2, SizeBytes: int64(len(data))}, bytes.NewReader(data))
	if err != nil {
		pr.t.Fatalf("ImportDisk: %v", err)
	}
	pr.own(vol.Name)
	return vol, rawPath
}

// bootVM creates (and optionally starts) a VM booting the serial boot sector.
// mutate may adjust the spec.
func (pr *proof) bootVM(suffix string, start bool, mutate func(*vp.VMSpec)) (id, rawImage string) {
	pr.t.Helper()
	vol, rawPath := pr.importBootDisk(suffix+"-boot", 64)
	spec := vp.VMSpec{Name: pr.name(suffix), VCPUs: 1, MemoryMB: 128, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{SourcePath: vol.Path, Format: vp.DiskQcow2}}}
	if mutate != nil {
		mutate(&spec)
	}
	task, err := pr.p.CreateVM(pr.ctx, spec)
	if err != nil {
		_ = pr.live.deleteVolumeByPath(vol.Path)
		pr.t.Fatalf("CreateVM %s: %v", spec.Name, err)
	}
	if start {
		if _, err := pr.p.PowerOp(pr.ctx, task.EntityID, vp.PowerStart); err != nil {
			pr.t.Fatalf("PowerStart %s: %v", spec.Name, err)
		}
	}
	return task.EntityID, rawPath
}

// emptyVM creates a VM with one blank disk of sizeGB (and optionally starts it).
func (pr *proof) emptyVM(suffix string, start bool, mutate func(*vp.VMSpec)) string {
	pr.t.Helper()
	spec := vp.VMSpec{Name: pr.name(suffix), VCPUs: 1, MemoryMB: 128, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 0.0625, Format: vp.DiskQcow2}}}
	if mutate != nil {
		mutate(&spec)
	}
	task, err := pr.p.CreateVM(pr.ctx, spec)
	if err != nil {
		pr.t.Fatalf("CreateVM %s: %v", spec.Name, err)
	}
	if start {
		if _, err := pr.p.PowerOp(pr.ctx, task.EntityID, vp.PowerStart); err != nil {
			pr.t.Fatalf("PowerStart %s: %v", spec.Name, err)
		}
	}
	return task.EntityID
}

// downloadVol pulls a volume's bytes into a local file and returns its path.
func (pr *proof) downloadVol(path string) string {
	pr.t.Helper()
	dst := filepath.Join(pr.t.TempDir(), "dl-"+filepath.Base(path))
	if err := pr.live.downloadVolumeRPC(pr.live.l, path, dst); err != nil {
		pr.t.Fatalf("download %s: %v", path, err)
	}
	return dst
}

// drain copies a stream into a local file.
func drain(t *testing.T, rc io.ReadCloser, name string) string {
	t.Helper()
	defer rc.Close()
	dst := filepath.Join(t.TempDir(), name)
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.Copy(f, rc); err != nil {
		t.Fatalf("reading export stream: %v", err)
	}
	return dst
}

// --- a TCP proxy that can be cut, to prove reconnection ---

type cutProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	conns  []net.Conn
	closed bool
	wrap   func(net.Conn) net.Conn
}

// newCutProxy forwards 127.0.0.1:<port> to target. port 0 picks a free one.
func newCutProxy(t *testing.T, target string, port int) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	cp := &cutProxy{ln: ln, target: target}
	go cp.serve()
	return cp
}

func (cp *cutProxy) addr() string { return cp.ln.Addr().String() }
func (cp *cutProxy) port() int    { return cp.ln.Addr().(*net.TCPAddr).Port }

func (cp *cutProxy) serve() {
	for {
		c, err := cp.ln.Accept()
		if err != nil {
			return
		}
		if cp.wrap != nil {
			c = cp.wrap(c)
		}
		up, err := net.DialTimeout("tcp", cp.target, 5*time.Second)
		if err != nil {
			_ = c.Close()
			continue
		}
		cp.mu.Lock()
		cp.conns = append(cp.conns, c, up)
		cp.mu.Unlock()
		go func() { _, _ = io.Copy(up, c); _ = up.Close(); _ = c.Close() }()
		go func() { _, _ = io.Copy(c, up); _ = up.Close(); _ = c.Close() }()
	}
}

// cut stops accepting and severs every connection.
func (cp *cutProxy) cut() {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.closed = true
	_ = cp.ln.Close()
	for _, c := range cp.conns {
		_ = c.Close()
	}
	cp.conns = nil
}

// libvirtTCPAddr extracts host:port from a tcp:// endpoint env value.
func libvirtTCPAddr(t *testing.T, uri string) string {
	t.Helper()
	es, err := parseEndpointSpec(uri)
	if err != nil || es.transport != "tcp" {
		t.Skipf("needs a tcp:// libvirt endpoint, got %q", uri)
	}
	return es.addr
}

// waitFor polls cond until it holds or the timeout elapses.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func xmlUnmarshal(s string, v any) error { return xml.Unmarshal([]byte(s), v) }
