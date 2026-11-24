package kvm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// shortTimers makes the connection supervisor react fast for the test.
func shortTimers(t *testing.T) {
	t.Helper()
	ob, om, ok, op := liveReconnectBase, liveReconnectMax, liveKeepalive, livePingTimeout
	liveReconnectBase, liveReconnectMax = 100*time.Millisecond, 500*time.Millisecond
	liveKeepalive, livePingTimeout = 300*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { liveReconnectBase, liveReconnectMax, liveKeepalive, livePingTimeout = ob, om, ok, op })
}

func testDriverTarget(t *testing.T) (addr, driver string) {
	t.Helper()
	uri := os.Getenv("UNIHV_LIBVIRT_TEST_URI")
	if uri == "" {
		t.Skip("set UNIHV_LIBVIRT_TEST_URI to run the libvirt test-driver proofs")
	}
	es, err := parseEndpointSpec(uri)
	if err != nil || es.transport != "tcp" {
		t.Skipf("needs a tcp:// test-driver endpoint, got %q", uri)
	}
	return es.addr, es.driverURI
}

// TestTD_ReconnectAndInventoryErrors cuts the connection under a live provider:
// while it is down every inventory call returns an ERROR (never an empty list),
// the provider reports unhealthy, and once libvirt is reachable again it
// reconnects by itself — including its event stream.
func TestTD_ReconnectAndInventoryErrors(t *testing.T) {
	addr, driver := testDriverTarget(t)
	shortTimers(t)
	proxy := newCutProxy(t, addr, 0)
	port := proxy.port()
	p, err := NewLiveWithID("kvm-reconnect", fmt.Sprintf("tcp://127.0.0.1:%d#%s", port, driver))
	if err != nil {
		t.Fatalf("connect through the proxy: %v", err)
	}
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil || len(vms) == 0 {
		t.Fatalf("ListVMs before the cut: %d VMs, %v", len(vms), err)
	}
	known := vms[0].ID
	events, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var created atomic.Int32
	go func() {
		for ev := range events {
			if ev.Kind == vp.EventVMCreated {
				created.Add(1)
			}
		}
	}()
	time.Sleep(300 * time.Millisecond) // let the stream subscribe

	// --- cut ---
	proxy.cut()
	deadline := time.Now().Add(10 * time.Second)
	for {
		vms, err := p.ListVMs(ctx, vp.ListOptions{})
		if err != nil {
			break // the truth: the inventory is unavailable
		}
		if len(vms) == 0 {
			t.Fatal("with the connection down ListVMs returned an EMPTY list and no error")
		}
		if time.Now().After(deadline) {
			t.Fatal("ListVMs kept succeeding 10 s after the connection was cut")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if hs, _ := p.HealthCheck(ctx); hs.Healthy {
		t.Error("HealthCheck reports healthy while the connection is down")
	}
	if _, err := p.GetVM(ctx, known); err == nil || errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GetVM while down must be a connection error, not %v (a VM must not look deleted)", err)
	}
	if h, err := p.ListHosts(ctx); err == nil {
		t.Errorf("ListHosts while down returned %d hosts and no error", len(h))
	}
	if s, err := p.ListStorage(ctx); err == nil {
		t.Errorf("ListStorage while down returned %d pools and no error", len(s))
	}
	if n, err := p.ListNetworks(ctx); err == nil {
		t.Errorf("ListNetworks while down returned %d networks and no error", len(n))
	}
	if _, err := p.CreateVM(ctx, vp.VMSpec{Name: "unihv-down", VCPUs: 1, MemoryMB: 64}); err == nil {
		t.Error("CreateVM while down succeeded")
	}

	// --- libvirt is reachable again on the same address ---
	proxy2 := newCutProxy(t, addr, port)
	defer proxy2.cut()
	waitFor(t, "automatic reconnection", 15*time.Second, func() bool {
		hs, _ := p.HealthCheck(ctx)
		return hs.Healthy
	})
	vms, err = p.ListVMs(ctx, vp.ListOptions{})
	if err != nil || len(vms) == 0 {
		t.Fatalf("ListVMs after the reconnection: %d VMs, %v", len(vms), err)
	}
	// The event stream re-subscribed on the new connection.
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: fmt.Sprintf("unihv-reconnect-%d", time.Now().UnixNano()), VCPUs: 1, MemoryMB: 64})
	if err != nil {
		t.Fatalf("CreateVM after the reconnection: %v", err)
	}
	waitFor(t, "a vm.created event on the new connection", 10*time.Second, func() bool { return created.Load() > 0 })
	if _, err := p.DeleteVM(ctx, task.EntityID, vp.DeleteOptions{Force: true}); err != nil {
		t.Errorf("DeleteVM: %v", err)
	}

	// A closed provider stops for good (no reconnect loop left running).
	_ = p.Close()
	if hs, _ := p.HealthCheck(ctx); hs.Healthy {
		t.Error("a closed provider reports healthy")
	}
	if _, err := p.ListVMs(ctx, vp.ListOptions{}); err == nil {
		t.Error("a closed provider still lists VMs")
	}
}

// holeProxy forwards until holed, then silently swallows traffic (a dead peer the
// kernel has not noticed): what a keepalive exists for.
type holeProxy struct {
	ln    net.Listener
	holed atomic.Bool
}

func newHoleProxy(t *testing.T, target string) *holeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hp := &holeProxy{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			pump := func(dst, src net.Conn) {
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					if n > 0 && !hp.holed.Load() {
						if _, werr := dst.Write(buf[:n]); werr != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				_ = dst.Close()
				_ = src.Close()
			}
			go pump(up, c)
			go pump(c, up)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return hp
}

// TestTD_KeepaliveDetectsDeadPeer: a peer that stops answering WITHOUT closing the
// socket is detected by the keepalive probe; calls fail instead of hanging, and
// the provider recovers when the peer answers again.
func TestTD_KeepaliveDetectsDeadPeer(t *testing.T) {
	addr, driver := testDriverTarget(t)
	shortTimers(t)
	hp := newHoleProxy(t, addr)
	p, err := NewLiveWithID("kvm-keepalive", fmt.Sprintf("tcp://%s#%s", hp.ln.Addr(), driver))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	if _, err := p.ListVMs(ctx, vp.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	hp.holed.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := p.ListVMs(ctx, vp.ListOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			// The request may have been answered from data already in flight: retry.
			waitFor(t, "ListVMs to fail on the dead peer", 10*time.Second, func() bool {
				_, err := p.ListVMs(ctx, vp.ListOptions{})
				return err != nil
			})
		}
	case <-time.After(15 * time.Second):
		t.Fatal("ListVMs hung on a peer that stopped answering: no keepalive")
	}
	start := time.Now()
	if hs, _ := p.HealthCheck(ctx); hs.Healthy {
		t.Error("HealthCheck reports healthy on a dead peer")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("HealthCheck took %v on a dead peer", time.Since(start))
	}
	hp.holed.Store(false)
	waitFor(t, "recovery once the peer answers again", 20*time.Second, func() bool {
		hs, _ := p.HealthCheck(ctx)
		return hs.Healthy
	})
	if vms, err := p.ListVMs(ctx, vp.ListOptions{}); err != nil || len(vms) == 0 {
		t.Fatalf("ListVMs after recovery: %d, %v", len(vms), err)
	}
}

// --- TLS ---

type testPKI struct {
	dir                                string
	caFile, certFile, keyFile, otherCA string
	serverCert                         tls.Certificate
	clientPool                         *x509.CertPool
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// newTestPKI creates a CA, a server certificate for 127.0.0.1 and a client
// certificate, in libvirt's file layout (cacert.pem / clientcert.pem / clientkey.pem).
func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	dir := t.TempDir()
	mkCA := func(cn string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		cert, _ := x509.ParseCertificate(der)
		return cert, key, der
	}
	ca, caKey, caDER := mkCA("unihv proof CA")
	_, _, otherDER := mkCA("some other CA")
	leaf := func(cn string, usage x509.ExtKeyUsage, ips ...net.IP) ([]byte, *ecdsa.PrivateKey) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: ips}
		der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return der, key
	}
	srvDER, srvKey := leaf("libvirt server", x509.ExtKeyUsageServerAuth, net.ParseIP("127.0.0.1"))
	cliDER, cliKey := leaf("unihv client", x509.ExtKeyUsageClientAuth)
	pki := &testPKI{dir: dir, caFile: filepath.Join(dir, "cacert.pem"), certFile: filepath.Join(dir, "clientcert.pem"),
		keyFile: filepath.Join(dir, "clientkey.pem"), otherCA: filepath.Join(dir, "other-ca.pem")}
	writePEM(t, pki.caFile, "CERTIFICATE", caDER)
	writePEM(t, pki.otherCA, "CERTIFICATE", otherDER)
	writePEM(t, pki.certFile, "CERTIFICATE", cliDER)
	keyDER, err := x509.MarshalECPrivateKey(cliKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, pki.keyFile, "EC PRIVATE KEY", keyDER)
	pki.serverCert = tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}
	pki.clientPool = x509.NewCertPool()
	pki.clientPool.AddCert(ca)
	return pki
}

// tlsFront terminates TLS (requiring a client certificate signed by the CA) and
// forwards the plaintext libvirt RPC to target — the shape of libvirtd's own TLS
// listener (port 16514), without reconfiguring the host's libvirtd.
func tlsFront(t *testing.T, pki *testPKI, target string) string {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pki.clientPool, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if err := c.(*tls.Conn).Handshake(); err != nil {
					return
				}
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return ln.Addr().String()
}

// TestTD_TLSTransport: the tls:// transport carries the libvirt RPC over a
// mutually-authenticated TLS channel, verifies the server against the configured
// CA, and credentials are never sent over plain TCP.
func TestTD_TLSTransport(t *testing.T) {
	addr, driver := testDriverTarget(t)
	pki := newTestPKI(t)
	front := tlsFront(t, pki, addr)
	ctx := context.Background()

	ok := func(what string, p *Provider, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		defer p.Close()
		if p.backend.(*liveBackend).es.transport != "tls" {
			t.Fatalf("%s: transport is %q", what, p.backend.(*liveBackend).es.transport)
		}
		vms, err := p.ListVMs(ctx, vp.ListOptions{})
		if err != nil || len(vms) == 0 {
			t.Fatalf("%s: ListVMs over TLS: %d VMs, %v", what, len(vms), err)
		}
		if hs, _ := p.HealthCheck(ctx); !hs.Healthy || !strings.HasPrefix(hs.Version, "libvirt-") {
			t.Fatalf("%s: HealthCheck over TLS: %+v", what, hs)
		}
	}
	// endpoint options
	p, err := NewLiveWithID("tls1", fmt.Sprintf("tls://%s?cacert=%s&cert=%s&key=%s#%s", front, pki.caFile, pki.certFile, pki.keyFile, driver))
	ok("endpoint options", p, err)
	// libvirt PKI directory layout
	p, err = NewLiveWithID("tls2", fmt.Sprintf("tls://%s?pkipath=%s#%s", front, pki.dir, driver))
	ok("pkipath", p, err)
	// explicit config
	p, err = NewLiveWithConfig("tls3", LiveConfig{Endpoint: "tls://" + front + "#" + driver, TLSCACert: pki.caFile, TLSClientCert: pki.certFile, TLSClientKey: pki.keyFile})
	ok("LiveConfig", p, err)
	// environment
	t.Setenv("UNIHV_LIBVIRT_TLS_CA", pki.caFile)
	t.Setenv("UNIHV_LIBVIRT_TLS_CERT", pki.certFile)
	t.Setenv("UNIHV_LIBVIRT_TLS_KEY", pki.keyFile)
	p, err = NewLiveWithID("tls4", "tls://"+front+"#"+driver)
	ok("environment", p, err)
	t.Setenv("UNIHV_LIBVIRT_TLS_CA", "")
	t.Setenv("UNIHV_LIBVIRT_TLS_CERT", "")
	t.Setenv("UNIHV_LIBVIRT_TLS_KEY", "")

	refused := func(what, endpoint, wantInErr string) {
		t.Helper()
		p, err := NewLiveWithID("tls-bad", endpoint)
		if err == nil {
			_ = p.Close()
			t.Fatalf("%s: the connection was accepted", what)
		}
		if wantInErr != "" && !strings.Contains(err.Error(), wantInErr) {
			t.Errorf("%s: unexpected error %v", what, err)
		}
	}
	refused("server signed by an unknown CA", fmt.Sprintf("tls://%s?cacert=%s&cert=%s&key=%s#%s", front, pki.otherCA, pki.certFile, pki.keyFile, driver), "certificate")
	refused("no client certificate", fmt.Sprintf("tls://%s?cacert=%s#%s", front, pki.caFile, driver), "")
	refused("no CA at all", fmt.Sprintf("tls://%s#%s", front, driver), "CA certificate")
	refused("certificate without key", fmt.Sprintf("tls://%s?cacert=%s&cert=%s#%s", front, pki.caFile, pki.certFile, driver), "together")
	refused("wrong server name", fmt.Sprintf("tls://%s?cacert=%s&cert=%s&key=%s&servername=other.example#%s", front, pki.caFile, pki.certFile, pki.keyFile, driver), "certificate")
	// noverify is an explicit opt-out of server verification (client cert still sent).
	p, err = NewLiveWithID("tls5", fmt.Sprintf("tls://%s?noverify=1&cert=%s&key=%s#%s", front, pki.certFile, pki.keyFile, driver))
	ok("noverify", p, err)

	// Credentials: never over plain TCP; SASL itself is not available to this client.
	refused("credentials over plain tcp", fmt.Sprintf("tcp://admin:secret@%s#%s", addr, driver), "plain tcp")
	if _, err := NewLiveWithConfig("x", LiveConfig{Endpoint: "tcp://" + addr + "#" + driver, Username: "admin", Password: "secret"}); err == nil || !strings.Contains(err.Error(), "plain tcp") {
		t.Errorf("LiveConfig credentials over tcp must be refused, got %v", err)
	}
	refused("SASL over tls", fmt.Sprintf("tls://admin:secret@%s?cacert=%s#%s", front, pki.caFile, driver), "SASL")
	// Plain tcp without credentials keeps working (the existing local setup).
	plain, err := NewLiveWithID("plain", "tcp://"+addr+"#"+driver)
	if err != nil {
		t.Fatalf("plain tcp: %v", err)
	}
	_ = plain.Close()
}
