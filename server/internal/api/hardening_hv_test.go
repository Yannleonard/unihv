package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/hvconnect"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// fastSupervisor shrinks the supervisor timings so the loop can be observed in
// a unit test, and installs the scripted builder.
func fastSupervisor(e *testEnv, b *scriptedBuilder) {
	h := e.srv.hv
	h.build = b.build
	h.interval = 20 * time.Millisecond
	h.connectTimeout = 300 * time.Millisecond
	h.healthTimeout = 200 * time.Millisecond
	h.maxBackoff = 40 * time.Millisecond
}

func TestReconnectHypervisorConnEndpoint(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	b := newScriptedBuilder()
	e.srv.hv.build = b.build
	e.srv.hv.connectTimeout = 300 * time.Millisecond

	post := func(id string) (int, map[string]any) {
		rec := e.do(t, http.MethodPost, "/api/v1/vm/connections/"+id+"/reconnect", nil, cookies, csrf)
		return rec.Code, decodeBody(t, rec)
	}

	t.Run("unknown id is 404", func(t *testing.T) {
		code, body := post("does-not-exist")
		if c, _ := errBody(t, body); code != http.StatusNotFound || c != "not_found" {
			t.Fatalf("got %d %v", code, body)
		}
	})

	t.Run("disabled connection is 409", func(t *testing.T) {
		c := seedConn(t, e, "off", false)
		code, body := post(c.ID)
		if code != http.StatusConflict {
			t.Fatalf("got %d %v", code, body)
		}
		if b.count(c.ID) != 0 {
			t.Fatalf("a disabled connection must not be dialed")
		}
	})

	t.Run("error connection reconnects and registers", func(t *testing.T) {
		c := seedConn(t, e, "kvm-lab", true)
		_ = e.st.UpdateHypervisorConnStatus(context.Background(), c.ID, hvStatusError, "old failure")
		p := &fakeHV{id: c.ID}
		b.script(c.ID, buildOK(p))

		code, body := post(c.ID)
		if code != http.StatusOK {
			t.Fatalf("got %d %v", code, body)
		}
		if body["id"] != c.ID || body["name"] != "kvm-lab" || body["status"] != hvStatusConnected || body["registered"] != true {
			t.Errorf("view after reconnect: %+v", body)
		}
		if _, has := body["lastError"]; has {
			t.Errorf("lastError must be cleared: %+v", body)
		}
		if ls, _ := body["lastSeenAt"].(float64); ls == 0 {
			t.Errorf("lastSeenAt must be set on success: %+v", body)
		}
		if got, ok := e.srv.vreg.Get(c.ID); !ok || got != vprovider.HypervisorProvider(p) {
			t.Errorf("provider not registered")
		}
		for _, k := range []string{"secret", "secretEnc", "password"} {
			if _, leaked := body[k]; leaked {
				t.Errorf("view exposes %q", k)
			}
		}
	})

	t.Run("existing provider is deregistered and closed first", func(t *testing.T) {
		c := seedConn(t, e, "swap", true)
		old := &fakeHV{id: c.ID}
		e.srv.vreg.Register(old)
		fresh := &fakeHV{id: c.ID}
		b.script(c.ID, func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
			// While the new provider is being built the old one must already be gone.
			if _, still := e.srv.vreg.Get(c.ID); still {
				t.Errorf("old provider still registered during reconnect")
			}
			if old.closed.Load() != 1 {
				t.Errorf("old provider not closed before reconnecting (closed=%d)", old.closed.Load())
			}
			return fresh, nil
		})
		code, body := post(c.ID)
		if code != 200 || body["status"] != hvStatusConnected {
			t.Fatalf("got %d %v", code, body)
		}
		if got, _ := e.srv.vreg.Get(c.ID); got != vprovider.HypervisorProvider(fresh) {
			t.Errorf("fresh provider not registered")
		}
		if old.closed.Load() != 1 || fresh.closed.Load() != 0 {
			t.Errorf("closed: old=%d fresh=%d", old.closed.Load(), fresh.closed.Load())
		}
	})

	t.Run("failed reconnect reports error honestly and leaks no credential", func(t *testing.T) {
		c := seedConn(t, e, "xcp", true)
		sealed, err := authz.SealSecret(e.srv.cfg.SecretKey, []byte("Sup3rS3cret!"))
		if err != nil {
			t.Fatal(err)
		}
		// Store a sealed secret on the row so the connect path opens it.
		if _, err := e.st.DB().ExecContext(context.Background(), `UPDATE hypervisor_connections SET secret_enc = ?, username = 'root' WHERE id = ?`, sealed, c.ID); err != nil {
			t.Fatal(err)
		}
		old := &fakeHV{id: c.ID}
		e.srv.vreg.Register(old)
		b.script(c.ID, func(conn hvconnect.Conn) (vprovider.HypervisorProvider, error) {
			if conn.Password != "Sup3rS3cret!" {
				t.Errorf("builder did not receive the opened secret")
			}
			return nil, fmt.Errorf(`xapi: login at https://root:%s@xcp1/ failed: SESSION_AUTHENTICATION_FAILED [root, %s]: %w`,
				conn.Password, conn.Password, syscall.ECONNREFUSED)
		})
		rec := e.do(t, http.MethodPost, "/api/v1/vm/connections/"+c.ID+"/reconnect", nil, cookies, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("a failed reconnect is still a 200 carrying the connection state, got %d %s", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		if body["status"] != hvStatusError || body["registered"] != false {
			t.Errorf("must report error + not registered, got %+v", body)
		}
		lastErr, _ := body["lastError"].(string)
		if !strings.Contains(lastErr, "SESSION_AUTHENTICATION_FAILED") {
			t.Errorf("lastError lost the hypervisor's message: %q", lastErr)
		}
		if strings.Contains(rec.Body.String(), "Sup3rS3cret!") || strings.Contains(getConn(t, e, c.ID).LastError, "Sup3rS3cret!") {
			t.Fatalf("credential leaked: body=%s stored=%q", rec.Body.String(), getConn(t, e, c.ID).LastError)
		}
		if _, still := e.srv.vreg.Get(c.ID); still || old.closed.Load() != 1 {
			t.Errorf("old provider must be dropped even when the reconnect fails")
		}
	})

	t.Run("unhealthy hypervisor is not registered", func(t *testing.T) {
		c := seedConn(t, e, "sick", true)
		p := &fakeHV{id: c.ID}
		p.setHealthErr(errors.New("libvirt: authentication failed"))
		b.script(c.ID, buildOK(p))
		code, body := post(c.ID)
		if code != 200 || body["status"] != hvStatusError || body["registered"] != false {
			t.Fatalf("got %d %v", code, body)
		}
		if p.closed.Load() != 1 {
			t.Errorf("a provider that failed its first health check must be closed")
		}
	})

	t.Run("a hanging hypervisor is bounded by the connect timeout", func(t *testing.T) {
		c := seedConn(t, e, "blackhole", true)
		release := make(chan struct{})
		late := &fakeHV{id: c.ID}
		b.script(c.ID, func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
			<-release // a constructor that ignores timeouts
			return late, nil
		})
		start := time.Now()
		code, body := post(c.ID)
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("reconnect blocked for %s", d)
		}
		if code != 200 || body["status"] != hvStatusError {
			t.Fatalf("got %d %v", code, body)
		}
		if le, _ := body["lastError"].(string); !strings.Contains(le, "no answer within") {
			t.Errorf("lastError = %q", le)
		}
		// When the stuck constructor finally returns, its provider is released, not
		// registered behind the caller's back.
		close(release)
		waitFor(t, "late provider closed", func() bool { return late.closed.Load() == 1 })
		if _, reg := e.srv.vreg.Get(c.ID); reg {
			t.Errorf("a provider built after the timeout must not be registered")
		}
	})

	t.Run("requires the vm.create permission chain (CSRF)", func(t *testing.T) {
		c := seedConn(t, e, "csrf", true)
		rec := e.do(t, http.MethodPost, "/api/v1/vm/connections/"+c.ID+"/reconnect", nil, cookies, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("missing CSRF token must be refused, got %d", rec.Code)
		}
		rec = e.do(t, http.MethodPost, "/api/v1/vm/connections/"+c.ID+"/reconnect", nil, nil, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated must be 401, got %d", rec.Code)
		}
	})
}

// TestConcurrentReconnectsAreSerialized: N simultaneous reconnects of the same
// connection never build two providers at once and leave exactly one registered.
func TestConcurrentReconnectsAreSerialized(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	b := newScriptedBuilder()
	e.srv.hv.build = b.build
	c := seedConn(t, e, "busy", true)

	var mu sync.Mutex
	var built []*fakeHV
	b.script(c.ID, func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
		time.Sleep(15 * time.Millisecond) // widen the race window
		p := &fakeHV{id: c.ID}
		mu.Lock()
		built = append(built, p)
		mu.Unlock()
		return p, nil
	})

	const n = 6
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := e.do(t, http.MethodPost, "/api/v1/vm/connections/"+c.ID+"/reconnect", nil, cookies, csrf)
			if rec.Code != 200 {
				t.Errorf("reconnect = %d %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()

	if got := b.maxSeen.Load(); got != 1 {
		t.Fatalf("%d builds of the same connection ran concurrently", got)
	}
	live, ok := e.srv.vreg.Get(c.ID)
	if !ok {
		t.Fatal("no provider registered")
	}
	open := 0
	for _, p := range built {
		if p.closed.Load() == 0 {
			open++
			if vprovider.HypervisorProvider(p) != live {
				t.Errorf("an unregistered provider was left open (leak)")
			}
		}
	}
	if len(built) != n || open != 1 {
		t.Errorf("built=%d open=%d, want %d built and exactly 1 open", len(built), open, n)
	}
}

// TestSupervisorStartDoesNotBlockAndConnectsInBackground: Start returns at once
// even when a hypervisor never answers, the reachable one is connected in the
// background, and the stale status of a previous run is not shown as current.
func TestSupervisorStartDoesNotBlockAndConnectsInBackground(t *testing.T) {
	e := newTestEnv(t)
	b := newScriptedBuilder()
	fastSupervisor(e, b)

	good := seedConn(t, e, "good", true)
	dead := seedConn(t, e, "dead", true)
	off := seedConn(t, e, "off", false)
	// Statuses left by a previous process run.
	_ = e.st.UpdateHypervisorConnStatus(context.Background(), good.ID, hvStatusConnected, "")
	_ = e.st.UpdateHypervisorConnStatus(context.Background(), dead.ID, hvStatusConnected, "")

	gate := make(chan struct{})
	b.script(good.ID, func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
		<-gate
		return &fakeHV{id: good.ID}, nil
	})
	hang := make(chan struct{})
	defer close(hang)
	b.script(dead.ID, func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
		<-hang
		return nil, errors.New("never")
	})

	start := time.Now()
	e.srv.StartHypervisorSupervisor(context.Background())
	defer e.srv.StopHypervisorSupervisor()
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("StartHypervisorSupervisor blocked for %s (must return before any hypervisor answers)", d)
	}
	// Nothing is registered yet, so nothing may claim to be connected.
	if s := getConn(t, e, good.ID).Status; s != hvStatusPending {
		t.Errorf("status before the first attempt = %q, want pending (not the stale value)", s)
	}
	if s := getConn(t, e, dead.ID).Status; s != hvStatusPending {
		t.Errorf("status before the first attempt = %q, want pending", s)
	}

	close(gate)
	waitFor(t, "good connection connected", func() bool {
		_, reg := e.srv.vreg.Get(good.ID)
		return reg && getConn(t, e, good.ID).Status == hvStatusConnected
	})
	waitFor(t, "dead connection marked error by the timeout", func() bool {
		c := getConn(t, e, dead.ID)
		return c.Status == hvStatusError && strings.Contains(c.LastError, "no answer within")
	})
	if _, reg := e.srv.vreg.Get(dead.ID); reg {
		t.Errorf("unreachable hypervisor registered")
	}
	if b.count(off.ID) != 0 || getConn(t, e, off.ID).Status != hvStatusPending {
		t.Errorf("a disabled connection must be left alone")
	}
}

// TestSupervisorRetriesFailedConnections: a connection that fails at startup is
// retried in the background (with backoff) and becomes connected once the
// hypervisor answers — it does not stay "error" forever.
func TestSupervisorRetriesFailedConnections(t *testing.T) {
	e := newTestEnv(t)
	b := newScriptedBuilder()
	fastSupervisor(e, b)
	c := seedConn(t, e, "flaky", true)
	p := &fakeHV{id: c.ID}
	down := fmt.Errorf("dial tcp 10.0.0.9:16509: %w", syscall.ECONNREFUSED)
	b.script(c.ID, buildErr(down), buildErr(down), buildOK(p))

	e.srv.StartHypervisorSupervisor(context.Background())
	defer e.srv.StopHypervisorSupervisor()

	waitFor(t, "first failure recorded", func() bool {
		cur := getConn(t, e, c.ID)
		return cur.Status == hvStatusError && strings.Contains(cur.LastError, "connection refused")
	})
	waitFor(t, "connected after retries", func() bool {
		_, reg := e.srv.vreg.Get(c.ID)
		cur := getConn(t, e, c.ID)
		return reg && cur.Status == hvStatusConnected && cur.LastError == "" && cur.LastSeenAt > 0
	})
	if n := b.count(c.ID); n != 3 {
		t.Errorf("builds = %d, want exactly 3 (2 failures then success; no further dialing once connected)", n)
	}
}

// TestSupervisorHealthCheckFlipsStatus: a registered connection that drops is
// flagged "error" on the first failed health check, deregistered after repeated
// failures, then reconnected and re-registered when the hypervisor is back.
func TestSupervisorHealthCheckFlipsStatus(t *testing.T) {
	e := newTestEnv(t)
	b := newScriptedBuilder()
	fastSupervisor(e, b)
	c := seedConn(t, e, "drops", true)
	first := &fakeHV{id: c.ID}
	second := &fakeHV{id: c.ID}
	gate := make(chan struct{})
	b.script(c.ID, buildOK(first), func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
		select {
		case <-gate:
			return second, nil
		default:
			return nil, errors.New("libvirt: connection lost")
		}
	})

	e.srv.StartHypervisorSupervisor(context.Background())
	defer e.srv.StopHypervisorSupervisor()
	waitFor(t, "initially connected", func() bool { return getConn(t, e, c.ID).Status == hvStatusConnected })
	seenBefore := getConn(t, e, c.ID).LastSeenAt

	// The hypervisor drops.
	first.setHealthErr(fmt.Errorf("read tcp: %w", syscall.ECONNRESET))
	waitFor(t, "flagged error while still registered or after deregistration", func() bool {
		cur := getConn(t, e, c.ID)
		return cur.Status == hvStatusError && strings.Contains(cur.LastError, "connection reset")
	})
	waitFor(t, "deregistered + closed after repeated failures", func() bool {
		_, reg := e.srv.vreg.Get(c.ID)
		return !reg && first.closed.Load() == 1
	})
	if s := getConn(t, e, c.ID).Status; s != hvStatusError {
		t.Errorf("status while down = %q, want error", s)
	}
	if getConn(t, e, c.ID).LastSeenAt < seenBefore {
		t.Errorf("lastSeenAt must keep the last time the hypervisor answered")
	}

	// The hypervisor comes back.
	close(gate)
	waitFor(t, "re-registered on recovery", func() bool {
		got, reg := e.srv.vreg.Get(c.ID)
		cur := getConn(t, e, c.ID)
		return reg && got == vprovider.HypervisorProvider(second) && cur.Status == hvStatusConnected && cur.LastError == ""
	})
}

// TestSupervisorTransientHealthFailureRecovers: one failed health check flips
// the status to error but keeps the provider; the next good check flips it back
// without a reconnect.
func TestSupervisorTransientHealthFailureRecovers(t *testing.T) {
	e := newTestEnv(t)
	b := newScriptedBuilder()
	fastSupervisor(e, b)
	e.srv.hv.interval = time.Hour // drive passes by hand
	c := seedConn(t, e, "blip", true)
	p := &fakeHV{id: c.ID}
	b.script(c.ID, buildOK(p))
	ctx := context.Background()

	e.srv.supervisePass(ctx)
	if getConn(t, e, c.ID).Status != hvStatusConnected {
		t.Fatalf("not connected after first pass")
	}
	p.setHealthErr(errors.New("libvirt: timeout"))
	e.srv.supervisePass(ctx)
	if cur := getConn(t, e, c.ID); cur.Status != hvStatusError || !strings.Contains(cur.LastError, "libvirt: timeout") {
		t.Fatalf("after one failed check: %+v", cur)
	}
	if _, reg := e.srv.vreg.Get(c.ID); !reg {
		t.Fatalf("a single failed health check must not deregister the provider")
	}
	p.setHealthErr(nil)
	e.srv.supervisePass(ctx)
	if cur := getConn(t, e, c.ID); cur.Status != hvStatusConnected || cur.LastError != "" {
		t.Fatalf("after recovery: %+v", cur)
	}
	if b.count(c.ID) != 1 || p.closed.Load() != 0 {
		t.Errorf("recovery must not rebuild/close the provider (builds=%d closed=%d)", b.count(c.ID), p.closed.Load())
	}
}

// TestSupervisorSkipsConnectionBusyWithReconnect: while the reconnect endpoint
// holds a connection, a supervisor pass must not dial the same id concurrently.
func TestSupervisorSkipsConnectionBusyWithReconnect(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	b := newScriptedBuilder()
	fastSupervisor(e, b)
	c := seedConn(t, e, "held", true)

	entered := make(chan struct{})
	release := make(chan struct{})
	p := &fakeHV{id: c.ID}
	b.script(c.ID, func(hvconnect.Conn) (vprovider.HypervisorProvider, error) {
		close(entered)
		<-release
		return p, nil
	})
	e.srv.hv.connectTimeout = 5 * time.Second

	done := make(chan int, 1)
	go func() {
		rec := e.do(t, http.MethodPost, "/api/v1/vm/connections/"+c.ID+"/reconnect", nil, cookies, csrf)
		done <- rec.Code
	}()
	<-entered
	// The reconnect is mid-dial: passes must return immediately and not dial.
	for i := 0; i < 3; i++ {
		start := time.Now()
		e.srv.supervisePass(context.Background())
		if d := time.Since(start); d > time.Second {
			t.Fatalf("supervisor pass blocked %s behind the reconnect", d)
		}
	}
	if n := b.count(c.ID); n != 1 {
		t.Fatalf("builds while reconnect in flight = %d, want 1", n)
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatalf("reconnect = %d", code)
	}
	if b.maxSeen.Load() != 1 {
		t.Errorf("concurrent builds of the same id: %d", b.maxSeen.Load())
	}
}

// TestSupervisorStopLeavesNoGoroutines: Stop waits for the loop, and a deleted
// connection is not resurrected by an in-flight pass.
func TestSupervisorStopLeavesNoGoroutines(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	b := newScriptedBuilder()
	fastSupervisor(e, b)
	c := seedConn(t, e, "gone", true)
	b.script(c.ID, buildOK(&fakeHV{id: c.ID}))

	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	e.srv.StartHypervisorSupervisor(ctx)
	e.srv.StartHypervisorSupervisor(ctx) // second start is a no-op
	waitFor(t, "connected", func() bool { _, reg := e.srv.vreg.Get(c.ID); return reg })

	rec := e.do(t, http.MethodDelete, "/api/v1/vm/connections/"+c.ID, nil, cookies, csrf)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	builds := b.count(c.ID)
	time.Sleep(100 * time.Millisecond) // several supervisor periods
	if _, reg := e.srv.vreg.Get(c.ID); reg || b.count(c.ID) != builds {
		t.Fatalf("deleted connection was reconnected by the supervisor")
	}
	// Deleting it again is a clean 404 (not a 500).
	if rec := e.do(t, http.MethodDelete, "/api/v1/vm/connections/"+c.ID, nil, cookies, csrf); rec.Code != http.StatusNotFound {
		t.Errorf("second delete = %d, want 404", rec.Code)
	}

	cancel()
	e.srv.StopHypervisorSupervisor()
	waitFor(t, "supervisor goroutines gone", func() bool { return runtime.NumGoroutine() <= before })
}

// TestCreateHypervisorConnReportsRegistered covers the create path through the
// shared connect code (view fields the UI relies on).
func TestCreateHypervisorConnReportsRegistered(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	e.srv.hv.build = func(c hvconnect.Conn) (vprovider.HypervisorProvider, error) {
		if c.Password != "pw-from-form" {
			return nil, errors.New("wrong password handed to the builder")
		}
		return &fakeHV{id: c.ID}, nil
	}
	rec := e.do(t, http.MethodPost, "/api/v1/vm/connections", map[string]any{
		"name": "new", "kind": "kvm", "endpoint": "qemu+tcp://h/system", "secret": "pw-from-form", "enabled": true,
	}, cookies, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["status"] != hvStatusConnected || body["registered"] != true || body["hasSecret"] != true {
		t.Errorf("created view: %+v", body)
	}
	if strings.Contains(rec.Body.String(), "pw-from-form") {
		t.Errorf("secret echoed back")
	}
	// It shows up in the list with the same runtime fields.
	list, _ := decodeAny(t, e.do(t, http.MethodGet, "/api/v1/vm/connections", nil, cookies, "")).([]any)
	if len(list) != 1 || list[0].(map[string]any)["registered"] != true {
		t.Errorf("list: %v", list)
	}
}

// TestCreateDuplicateHypervisorConnIsConflict: the (kind, endpoint, username)
// uniqueness of connections surfaces as a 409, not an opaque 500.
func TestCreateDuplicateHypervisorConnIsConflict(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	in := map[string]any{"name": "a", "kind": "kvm", "endpoint": "qemu+tcp://dup/system", "enabled": false}
	if rec := e.do(t, http.MethodPost, "/api/v1/vm/connections", in, cookies, csrf); rec.Code != http.StatusCreated {
		t.Fatalf("first create = %d %s", rec.Code, rec.Body.String())
	}
	in["name"] = "b"
	rec := e.do(t, http.MethodPost, "/api/v1/vm/connections", in, cookies, csrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate create = %d %s, want 409", rec.Code, rec.Body.String())
	}
}
