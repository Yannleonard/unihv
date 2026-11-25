package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/hvconnect"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// Hypervisor connection runtime statuses (store.HypervisorConn.Status).
const (
	hvStatusPending   = "pending"   // not attempted yet, or an attempt is in progress
	hvStatusConnected = "connected" // live provider registered and healthy
	hvStatusError     = "error"     // last connect / health check failed (see lastError)
)

// Supervisor tuning. Variables only so tests can shrink them; production never
// changes them after NewServer.
const (
	hvDefaultInterval       = 45 * time.Second // supervision period (jittered +/-20%)
	hvDefaultConnectTimeout = 20 * time.Second // build + first health check, per connection
	hvDefaultHealthTimeout  = 15 * time.Second // periodic health check, per connection
	hvDefaultMaxBackoff     = 5 * time.Minute  // cap of the reconnect backoff
	hvDeregisterAfter       = 3                // consecutive failed health checks before deregistering
	hvStoreTimeout          = 5 * time.Second  // status writes (detached from request contexts)
)

// hvConnState is the supervisor's in-memory bookkeeping for one connection.
type hvConnState struct {
	failures  int           // consecutive failed health checks while registered
	backoff   time.Duration // current reconnect backoff (0 = retry at next pass)
	nextRetry time.Time     // do not attempt a reconnect before this
	inflight  bool          // a health check goroutine has not returned yet
	lastLog   string        // last failure text logged (log on change only)
}

// hvSupervisor owns everything about the LIFE of hypervisor connections after
// they are persisted: serialized connects (one per connection id at a time,
// shared by create / reconnect / delete / the background loop), the periodic
// health check, and the reconnect backoff.
type hvSupervisor struct {
	// build instantiates the live provider. hvconnect.Build in production; a seam
	// so the supervisor can be exercised without a real hypervisor.
	build func(hvconnect.Conn) (vprovider.HypervisorProvider, error)

	interval       time.Duration
	connectTimeout time.Duration
	healthTimeout  time.Duration
	maxBackoff     time.Duration

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	state map[string]*hvConnState

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newHVSupervisor() *hvSupervisor {
	return &hvSupervisor{
		build:          hvconnect.Build,
		interval:       hvDefaultInterval,
		connectTimeout: hvDefaultConnectTimeout,
		healthTimeout:  hvDefaultHealthTimeout,
		maxBackoff:     hvDefaultMaxBackoff,
		locks:          make(map[string]*sync.Mutex),
		state:          make(map[string]*hvConnState),
	}
}

// lock returns the mutex serializing connect/disconnect of one connection id.
func (h *hvSupervisor) lock(id string) *sync.Mutex {
	h.mu.Lock()
	defer h.mu.Unlock()
	lk, ok := h.locks[id]
	if !ok {
		lk = &sync.Mutex{}
		h.locks[id] = lk
	}
	return lk
}

// st returns (creating) the bookkeeping entry. Caller holds h.mu.
func (h *hvSupervisor) st(id string) *hvConnState {
	s, ok := h.state[id]
	if !ok {
		s = &hvConnState{}
		h.state[id] = s
	}
	return s
}

// reset clears failure/backoff bookkeeping (after an explicit reconnect).
func (h *hvSupervisor) reset(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.st(id)
	s.failures, s.backoff, s.nextRetry, s.lastLog = 0, 0, time.Time{}, ""
}

// forget drops the bookkeeping of a deleted connection. The per-id mutex is
// kept: another goroutine may still be blocked on it.
func (h *hvSupervisor) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.state, id)
}

// hvConnView builds the API view of a connection, including whether a live
// provider is registered for it right now.
func (s *Server) hvConnView(h *store.HypervisorConn) hvConnView {
	v := toHVConnView(h)
	_, v.Registered = s.vreg.Get(h.ID)
	return v
}

// setHVStatus persists a status transition. It deliberately uses a context
// detached from the caller's: the outcome of a connect must be recorded even
// when the HTTP request that triggered it was cancelled meanwhile.
func (s *Server) setHVStatus(id, status, lastErr string) {
	ctx, cancel := context.WithTimeout(context.Background(), hvStoreTimeout)
	defer cancel()
	if err := s.store.UpdateHypervisorConnStatus(ctx, id, status, lastErr); err != nil {
		log.Printf("hypervisor: could not record status %q for connection %s: %v", status, id, err)
	}
}

// connectHypervisor serializes on the connection id, then connects.
func (s *Server) connectHypervisor(ctx context.Context, rec *store.HypervisorConn, plaintextSecret string) error {
	lk := s.hv.lock(rec.ID)
	lk.Lock()
	defer lk.Unlock()
	return s.connectHypervisorLocked(ctx, rec, plaintextSecret)
}

// connectHypervisorLocked opens the sealed secret (or uses the plaintext given
// on create), builds the LIVE provider, health-checks it, registers it and
// records the status. The whole attempt is bounded by the supervisor's connect
// timeout even when the provider constructor ignores contexts. The caller holds
// the connection's lock. Never logs or stores the secret; the returned error and
// the stored lastError are sanitized.
func (s *Server) connectHypervisorLocked(ctx context.Context, rec *store.HypervisorConn, plaintextSecret string) error {
	fail := func(err error, secrets ...string) error {
		msg := sanitizeHVMessage(err.Error(), secrets...)
		s.setHVStatus(rec.ID, hvStatusError, msg)
		return errors.New(msg)
	}

	pass := plaintextSecret
	if pass == "" && len(rec.SecretEnc) > 0 {
		opened, err := authz.OpenSecret(s.cfg.SecretKey, rec.SecretEnc)
		if err != nil {
			// Typically the instance secret key changed: say so instead of dialing
			// with an empty password and reporting a misleading auth failure.
			return fail(errors.New("stored credential cannot be decrypted (was the instance secret key changed?); delete and re-create this connection"))
		}
		pass = string(opened)
	}
	conn := hvconnect.Conn{ID: rec.ID, Name: rec.Name, Kind: rec.Kind, Endpoint: rec.Endpoint,
		Username: rec.Username, Password: pass, InsecureTLS: rec.InsecureTLS}

	cctx, cancel := context.WithTimeout(ctx, s.hv.connectTimeout)
	defer cancel()

	type result struct {
		p   vprovider.HypervisorProvider
		err error
	}
	done := make(chan result, 1)
	build := s.hv.build
	go func() {
		p, err := build(conn)
		if err != nil {
			done <- result{nil, err}
			return
		}
		hs, err := p.HealthCheck(cctx)
		if err == nil && !hs.Healthy {
			err = fmt.Errorf("hypervisor unhealthy: %s", hs.Message)
		}
		if err != nil {
			_ = p.Close()
			done <- result{nil, err}
			return
		}
		done <- result{p, nil}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			return fail(res.err, pass)
		}
		// Replace (and release) any provider still registered under this id.
		if old, had := s.vreg.Get(rec.ID); had && old != res.p {
			_ = old.Close()
		}
		s.vreg.Register(res.p)
		s.setHVStatus(rec.ID, hvStatusConnected, "")
		return nil
	case <-cctx.Done():
		// The provider constructor is still dialing. It is bounded by the provider's
		// own network timeouts; when it returns, release whatever it built.
		go func() {
			if res := <-done; res.p != nil {
				_ = res.p.Close()
			}
		}()
		if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(errors.New("connection attempt cancelled"))
		}
		return fail(fmt.Errorf("hypervisor unreachable: no answer within %s", s.hv.connectTimeout))
	}
}

// healthCheck runs p.HealthCheck bounded by the health timeout (some hypervisor
// APIs ignore contexts). If the previous check of this connection has still not
// returned, no new one is started and that is itself reported as a failure.
func (s *Server) healthCheck(ctx context.Context, id string, p vprovider.HypervisorProvider) error {
	h := s.hv
	h.mu.Lock()
	st := h.st(id)
	if st.inflight {
		h.mu.Unlock()
		return errors.New("the previous health check is still unanswered")
	}
	st.inflight = true
	h.mu.Unlock()

	hctx, cancel := context.WithTimeout(ctx, h.healthTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		hs, err := p.HealthCheck(hctx)
		if err == nil && !hs.Healthy {
			err = fmt.Errorf("hypervisor unhealthy: %s", hs.Message)
		}
		h.mu.Lock()
		if cur, ok := h.state[id]; ok {
			cur.inflight = false
		}
		h.mu.Unlock()
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-hctx.Done():
		return fmt.Errorf("health check got no answer within %s", h.healthTimeout)
	}
}

// superviseConn is one supervision step for one connection: health-check a
// registered provider (flip status, deregister after repeated failures) or try
// to (re)connect an unregistered one, honoring its backoff. It never blocks on
// a connection that the reconnect endpoint (or a previous step) is working on.
func (s *Server) superviseConn(ctx context.Context, id string) {
	h := s.hv
	lk := h.lock(id)
	if !lk.TryLock() {
		return
	}
	defer lk.Unlock()

	// Re-read under the lock: the row may have been deleted or changed since the
	// pass listed it.
	rctx, cancel := context.WithTimeout(ctx, hvStoreTimeout)
	rec, err := s.store.GetHypervisorConn(rctx, id)
	cancel()
	if err != nil || !rec.Enabled {
		return
	}

	if p, registered := s.vreg.Get(id); registered {
		herr := s.healthCheck(ctx, id, p)
		if ctx.Err() != nil {
			return
		}
		if herr == nil {
			h.mu.Lock()
			st := h.st(id)
			recovered := st.failures > 0
			st.failures, st.lastLog = 0, ""
			h.mu.Unlock()
			if recovered || rec.Status != hvStatusConnected {
				log.Printf("hypervisor: connection %q (%s) is healthy again", rec.Name, rec.Kind)
			}
			// Also refreshes lastSeenAt.
			s.setHVStatus(id, hvStatusConnected, "")
			return
		}
		msg := sanitizeHVMessage(herr.Error())
		h.mu.Lock()
		st := h.st(id)
		st.failures++
		failures := st.failures
		if failures >= hvDeregisterAfter {
			st.failures, st.backoff, st.nextRetry = 0, 0, time.Time{}
		}
		h.mu.Unlock()
		if failures == 1 {
			log.Printf("hypervisor: connection %q (%s) failed its health check: %s", rec.Name, rec.Kind, msg)
		}
		s.setHVStatus(id, hvStatusError, msg)
		if failures >= hvDeregisterAfter {
			if old, had := s.vreg.Deregister(id); had {
				_ = old.Close()
			}
			log.Printf("hypervisor: connection %q (%s) deregistered after %d failed health checks; reconnecting in the background", rec.Name, rec.Kind, failures)
		}
		return
	}

	// Not registered: (re)connect, unless still backing off.
	h.mu.Lock()
	wait := time.Until(h.st(id).nextRetry)
	h.mu.Unlock()
	if wait > 0 {
		return
	}
	cerr := s.connectHypervisorLocked(ctx, rec, "")
	if ctx.Err() != nil {
		return
	}
	h.mu.Lock()
	st := h.st(id)
	if cerr == nil {
		st.failures, st.backoff, st.nextRetry, st.lastLog = 0, 0, time.Time{}, ""
		h.mu.Unlock()
		log.Printf("hypervisor: connection %q (%s) connected", rec.Name, rec.Kind)
		return
	}
	// Exponential backoff: interval, 2x, 4x ... capped.
	if st.backoff == 0 {
		st.backoff = h.interval
	} else if st.backoff *= 2; st.backoff > h.maxBackoff {
		st.backoff = h.maxBackoff
	}
	st.nextRetry = time.Now().Add(st.backoff)
	changed := st.lastLog != cerr.Error()
	st.lastLog = cerr.Error()
	backoff := st.backoff
	h.mu.Unlock()
	if changed {
		log.Printf("hypervisor: connection %q (%s) not connected: %v (retrying in the background, next attempt in ~%s)",
			rec.Name, rec.Kind, cerr, backoff.Round(time.Second))
	}
}

// supervisePass runs one supervision step for every enabled connection, in
// parallel (a slow hypervisor never delays the others), and waits for them.
func (s *Server) supervisePass(ctx context.Context) {
	lctx, cancel := context.WithTimeout(ctx, hvStoreTimeout)
	conns, err := s.store.ListHypervisorConns(lctx)
	cancel()
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, c := range conns {
		if !c.Enabled {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			s.superviseConn(ctx, id)
		}(c.ID)
	}
	wg.Wait()
}

// StartHypervisorSupervisor starts the background supervision of hypervisor
// connections and returns immediately: enabled connections are connected in the
// background (each bounded by a timeout), so an unreachable hypervisor never
// delays the HTTP listener. The loop then re-checks every interval (jittered):
// registered providers are health-checked, failed/unregistered ones are retried
// with exponential backoff. Stop it with StopHypervisorSupervisor (or by
// cancelling ctx). Calling it twice is a no-op.
func (s *Server) StartHypervisorSupervisor(ctx context.Context) {
	h := s.hv
	h.mu.Lock()
	if h.cancel != nil {
		h.mu.Unlock()
		return
	}
	sctx, cancel := context.WithCancel(ctx)
	h.cancel = cancel
	h.mu.Unlock()

	// A status persisted by a previous run says nothing about this process: no
	// provider is registered yet. Show enabled connections as pending until their
	// first attempt completes rather than a stale "connected".
	lctx, lcancel := context.WithTimeout(sctx, hvStoreTimeout)
	conns, err := s.store.ListHypervisorConns(lctx)
	lcancel()
	if err == nil {
		for _, c := range conns {
			if c.Enabled && c.Status != hvStatusPending {
				s.setHVStatus(c.ID, hvStatusPending, "")
			}
		}
	}

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		s.supervisePass(sctx) // initial connect of every enabled connection
		for {
			// +/-20% jitter so many instances/connections do not probe in lockstep.
			d := h.interval + time.Duration((rand.Float64()*0.4-0.2)*float64(h.interval))
			t := time.NewTimer(d)
			select {
			case <-sctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			s.supervisePass(sctx)
		}
	}()
}

// StopHypervisorSupervisor stops the supervision loop and waits for it to exit.
// Registered providers are left as they are (the process is shutting down, or a
// test is tearing down). Safe to call when the supervisor was never started.
func (s *Server) StopHypervisorSupervisor() {
	h := s.hv
	h.mu.Lock()
	cancel := h.cancel
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	h.wg.Wait()
}
