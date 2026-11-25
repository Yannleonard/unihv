package guac

import (
	"errors"
	"net"
	"testing"
	"time"
)

// closedAddr returns a loopback host:port on which nothing listens.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestUnreachableGuacdIsReportedQuickly(t *testing.T) {
	cases := []struct {
		name string
		addr string
	}{
		{"nothing listening", closedAddr(t)},
		// The default UNIHV_GUACD_ADDR on a host with no guacd container: the name
		// does not resolve. ".invalid" is reserved (RFC 2606) and never resolves.
		{"unresolvable host", "guacd.invalid:4822"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			err := Probe(tc.addr, 2*time.Second)
			if !errors.Is(err, ErrUnreachable) {
				t.Fatalf("Probe error = %v, want ErrUnreachable", err)
			}
			_, err = DialTimeout(tc.addr, Params{Protocol: "vnc", Hostname: "10.0.0.1", Port: 5900}, 2*time.Second)
			if !errors.Is(err, ErrUnreachable) {
				t.Fatalf("DialTimeout error = %v, want ErrUnreachable", err)
			}
			if d := time.Since(start); d > 6*time.Second {
				t.Errorf("took %s, the connect timeouts were not honored", d)
			}
		})
	}
}

func TestProbeReachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	if err := Probe(l.Addr().String(), time.Second); err != nil {
		t.Fatalf("Probe of a listening port: %v", err)
	}
}

// TestHandshakeFailureIsNotUnreachable: a daemon that accepts the connection
// but is not guacd is a handshake error, distinct from ErrUnreachable (the API
// maps the two to different statuses).
func TestHandshakeFailureIsNotUnreachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close() // accept then hang up: no "args" reply
		}
	}()
	_, err = DialTimeout(l.Addr().String(), Params{Protocol: "vnc"}, time.Second)
	if err == nil {
		t.Fatal("expected a handshake error")
	}
	if errors.Is(err, ErrUnreachable) {
		t.Fatalf("handshake failure reported as unreachable: %v", err)
	}
}
