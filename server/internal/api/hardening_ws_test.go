package api

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/gtek-it/castor/server/internal/cache"
	"github.com/gtek-it/castor/server/internal/guac"
)

// cookieHeader renders cookies as a request Cookie header value.
func cookieHeader(cs []*http.Cookie) string {
	parts := make([]string, 0, len(cs))
	for _, c := range cs {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// TestWebSocketHandshake drives GET /api/v1/ws over a REAL TCP listener with a
// real WebSocket client, exactly as a browser does (session cookie + Origin, no
// CSRF header, no subprotocol), for the host names a local deployment is opened
// with. It pins down which handshakes the server accepts and which it refuses.
func TestWebSocketHandshake(t *testing.T) {
	e := newTestEnv(t)
	cookies, _ := adminLogin(t, e)
	ts := httptest.NewServer(e.mux)
	defer ts.Close()
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())

	cases := []struct {
		name       string
		host       string // Host header (what the browser's address bar says)
		origin     string // "" = no Origin header
		cookie     bool
		wantStatus int // 101 = upgraded
		wantCode   string
	}{
		{name: "localhost page", host: "localhost:" + port, origin: "http://localhost:" + port, cookie: true, wantStatus: 101},
		{name: "127.0.0.1 page", host: "127.0.0.1:" + port, origin: "http://127.0.0.1:" + port, cookie: true, wantStatus: 101},
		{name: "host name page", host: "unihv.lan:" + port, origin: "http://unihv.lan:" + port, cookie: true, wantStatus: 101},
		{name: "origin case differs", host: "localhost:" + port, origin: "http://LOCALHOST:" + port, cookie: true, wantStatus: 101},
		{name: "no session cookie", host: "localhost:" + port, origin: "http://localhost:" + port, cookie: false,
			wantStatus: http.StatusUnauthorized, wantCode: "unauthenticated"},
		{name: "page on localhost, socket to 127.0.0.1 (cross-origin)", host: "127.0.0.1:" + port, origin: "http://localhost:" + port, cookie: true,
			wantStatus: http.StatusForbidden, wantCode: "csrf_failed"},
		{name: "foreign site", host: "localhost:" + port, origin: "https://evil.example", cookie: true,
			wantStatus: http.StatusForbidden, wantCode: "csrf_failed"},
		{name: "no origin (non-browser client)", host: "localhost:" + port, origin: "", cookie: true,
			wantStatus: http.StatusForbidden, wantCode: "csrf_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			hdr := http.Header{}
			if tc.origin != "" {
				hdr.Set("Origin", tc.origin)
			}
			if tc.cookie {
				hdr.Set("Cookie", cookieHeader(cookies))
			}
			conn, resp, err := websocket.Dial(ctx, "ws://"+ts.Listener.Addr().String()+"/api/v1/ws", &websocket.DialOptions{
				HTTPHeader: hdr,
				Host:       tc.host,
			})
			if resp == nil {
				t.Fatalf("no HTTP response: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("handshake status = %d, want %d (err=%v)", resp.StatusCode, tc.wantStatus, err)
			}
			if tc.wantStatus != http.StatusSwitchingProtocols {
				if err == nil {
					conn.CloseNow()
					t.Fatal("upgrade succeeded but should have been refused")
				}
				return
			}
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.CloseNow()

			// The socket is usable: subscribe to the fleet events channel (what the
			// UI opens on every page), get the ack, then receive a published event.
			if err := wsjson.Write(ctx, conn, wsEnvelope{V: wsVersion, Type: wsTypeSubscribe, Channel: wsChannelEvents, SubID: "s1", HostID: cache.HostID}); err != nil {
				t.Fatalf("write subscribe: %v", err)
			}
			var ack wsEnvelope
			if err := wsjson.Read(ctx, conn, &ack); err != nil {
				t.Fatalf("read ack: %v", err)
			}
			if ack.Type != wsTypeAck || ack.SubID != "s1" {
				t.Fatalf("expected ack for s1, got %+v", ack)
			}
			e.srv.manager.Broker().Publish(cache.StateEvent{HostID: cache.HostID, Action: "start", Kind: "container", ID: "c1"})
			var data wsEnvelope
			if err := wsjson.Read(ctx, conn, &data); err != nil {
				t.Fatalf("read event: %v", err)
			}
			if data.Type != wsTypeData || data.Payload["action"] != "start" || data.Payload["id"] != "c1" {
				t.Fatalf("unexpected event frame: %+v", data)
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
		})
	}
}

// TestWebSocketHandshakeWithConfiguredOrigins: when CASTOR_ALLOWED_ORIGINS is
// set, ONLY the listed origins may open the socket — a page served from the
// same instance under another name (e.g. localhost vs. the configured
// 127.0.0.1) is refused with 403. This is the one server-side configuration
// that makes the browser report "WebSocket connection ... failed" on an
// otherwise healthy instance.
func TestWebSocketHandshakeWithConfiguredOrigins(t *testing.T) {
	e := newTestEnv(t)
	cookies, _ := adminLogin(t, e)
	ts := httptest.NewServer(e.mux)
	defer ts.Close()
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	allowed := "http://127.0.0.1:" + port
	e.srv.authz.AllowedOrigins = []string{allowed}
	e.srv.cfg.AllowedOrigins = []string{allowed}

	for _, tc := range []struct {
		host, origin string
		want         int
	}{
		{"127.0.0.1:" + port, allowed, 101},
		{"localhost:" + port, "http://localhost:" + port, http.StatusForbidden},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		hdr := http.Header{"Origin": {tc.origin}, "Cookie": {cookieHeader(cookies)}}
		conn, resp, err := websocket.Dial(ctx, "ws://"+ts.Listener.Addr().String()+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: hdr, Host: tc.host})
		if conn != nil {
			conn.CloseNow()
		}
		cancel()
		if resp == nil || resp.StatusCode != tc.want {
			t.Errorf("origin %s: status %v, want %d (err=%v)", tc.origin, resp, tc.want, err)
		}
	}
}

// TestConsoleWithoutGuacd: with no reachable guacd the console endpoints answer
// a clear 503 console_unavailable at once (before any hypervisor call), and the
// status endpoint tells the UI why — instead of a 10 s dial and an opaque 500.
func TestConsoleWithoutGuacd(t *testing.T) {
	e := newTestEnv(t)
	cookies, _ := adminLogin(t, e)
	consoleWS := "/api/v1/vm/providers/test-kvm/vms/any-vm/console/ws"

	status := func() map[string]any {
		rec := e.do(t, http.MethodGet, "/api/v1/vm/console/status", nil, cookies, "")
		if rec.Code != 200 {
			t.Fatalf("console status = %d %s", rec.Code, rec.Body.String())
		}
		return decodeBody(t, rec)
	}
	expect503 := func(t *testing.T, msgHas string) {
		t.Helper()
		start := time.Now()
		rec := e.do(t, http.MethodGet, consoleWS, nil, cookies, "")
		if d := time.Since(start); d > guacdConnectTimeout+time.Second {
			t.Errorf("answer took %s", d)
		}
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("console ws = %d %s, want 503", rec.Code, rec.Body.String())
		}
		code, msg := errBody(t, decodeBody(t, rec))
		if code != codeConsoleUnavailable || !strings.Contains(msg, "VM console proxy (guacd)") || !strings.Contains(msg, msgHas) {
			t.Errorf("got %s %q, want %s mentioning %q", code, msg, codeConsoleUnavailable, msgHas)
		}
	}

	t.Run("not configured", func(t *testing.T) {
		e.srv.cfg.GuacdAddr = ""
		expect503(t, "not configured")
		if s := status(); s["available"] != false || s["configured"] != false || !strings.Contains(s["reason"].(string), "not configured") {
			t.Errorf("status = %+v", s)
		}
	})

	t.Run("configured but nothing listening", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		e.srv.cfg.GuacdAddr = addr
		e.srv.guacd = guacdProbe{}
		expect503(t, "not reachable at "+addr)
		// The verdict is cached: the next request does not dial again and is instant.
		start := time.Now()
		expect503(t, "not reachable")
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Errorf("cached verdict took %s", d)
		}
		if s := status(); s["available"] != false || s["configured"] != true {
			t.Errorf("status = %+v", s)
		}
	})

	t.Run("default docker name on a host without guacd", func(t *testing.T) {
		e.srv.cfg.GuacdAddr = "guacd.invalid:4822" // never resolves, like "guacd" outside compose
		e.srv.guacd = guacdProbe{}
		expect503(t, "not reachable at guacd.invalid:4822")
	})

	t.Run("reachable guacd is reported available", func(t *testing.T) {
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
		e.srv.cfg.GuacdAddr = l.Addr().String()
		e.srv.guacd = guacdProbe{}
		if s := status(); s["available"] != true || s["configured"] != true || s["reason"] != nil {
			t.Errorf("status = %+v", s)
		}
		if err := guac.Probe(l.Addr().String(), time.Second); err != nil {
			t.Errorf("probe: %v", err)
		}
	})
}

// TestHostsReportEngineState: GET /hosts (and /hosts/{id}) describe a missing
// container engine as a clean "not_connected" state — not degraded, not "down"
// — and reserve degraded/down for an engine that was reachable and was lost.
func TestHostsReportEngineState(t *testing.T) {
	e := newTestEnv(t)
	cookies, _ := adminLogin(t, e)
	cases := []struct {
		name      string
		state     cache.EngineState
		status    string
		degraded  bool
		connected bool
		msgHas    string
	}{
		{"engine answering", cache.EngineState{Connected: true}, "connected", false, true, ""},
		{"no engine on this host", cache.EngineState{Error: "open //./pipe/docker_engine: The system cannot find the file specified."},
			"not_connected", false, false, "No container engine (Docker) is connected"},
		{"engine lost", cache.EngineState{EverConnected: true, Error: "EOF"}, "down", true, false, "stopped answering"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.srv.manager.Store().SetEngineStateForTest(cache.HostID, tc.state)

			rec := e.do(t, http.MethodGet, "/api/v1/hosts", nil, cookies, "")
			if rec.Code != 200 {
				t.Fatalf("hosts = %d %s", rec.Code, rec.Body.String())
			}
			var local map[string]any
			for _, h := range decodeAny(t, rec).([]any) {
				if m := h.(map[string]any); m["id"] == cache.HostID {
					local = m
				}
			}
			if local == nil {
				t.Fatalf("local host missing: %s", rec.Body.String())
			}
			detail := decodeBody(t, e.do(t, http.MethodGet, "/api/v1/hosts/"+cache.HostID, nil, cookies, ""))
			for where, h := range map[string]map[string]any{"list": local, "detail": detail} {
				if h["status"] != tc.status || h["degraded"] != tc.degraded || h["engineConnected"] != tc.connected {
					t.Errorf("%s: status=%v degraded=%v engineConnected=%v, want %s/%v/%v", where, h["status"], h["degraded"], h["engineConnected"], tc.status, tc.degraded, tc.connected)
				}
				msg, _ := h["engineMessage"].(string)
				if (tc.msgHas == "") != (msg == "") || !strings.Contains(msg, tc.msgHas) {
					t.Errorf("%s: engineMessage = %q, want it to contain %q", where, msg, tc.msgHas)
				}
			}

			// The unified inventory must not flag a host without Docker as degraded.
			inv := decodeBody(t, e.do(t, http.MethodGet, "/api/v1/inventory", nil, cookies, ""))
			flagged := strings.Contains(fmt.Sprint(inv["degraded"]), "container-host:"+cache.HostID)
			if flagged != tc.degraded {
				t.Errorf("inventory degraded=%v lists the container host: %v, want %v", inv["degraded"], flagged, tc.degraded)
			}
		})
	}
}
