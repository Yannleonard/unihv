package cache

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/config"
	"github.com/gtek-it/castor/server/internal/provider"
)

// captureLog redirects the standard logger for the duration of the test.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := strings.TrimSpace(s.b.String())
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// scriptedEngine is the engine probe seam: it answers ListWorkloads from a
// switchable error.
type scriptedEngine struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (s *scriptedEngine) set(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *scriptedEngine) n() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *scriptedEngine) list(context.Context, provider.ListOptions) ([]provider.Workload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return []provider.Workload{{ID: "c1"}}, nil
}

func newEngineTestManager(eng *scriptedEngine, interval time.Duration) *Manager {
	m := NewManager(&config.Config{DockerSnapshotInterval: interval}, nil, nil, nil)
	m.listWorkloads = eng.list
	return m
}

var errNoDocker = errors.New(`error during connect: Get "http://%2F%2F.%2Fpipe%2Fdocker_engine/v1.45/containers/json": open //./pipe/docker_engine: The system cannot find the file specified.`)

// TestAbsentEngineIsLoggedOnceAndNotDegraded: on a host without Docker, polling
// forever produces ONE log line, and the host is "engine not connected" — not
// degraded.
func TestAbsentEngineIsLoggedOnceAndNotDegraded(t *testing.T) {
	logs := captureLog(t)
	eng := &scriptedEngine{err: errNoDocker}
	m := newEngineTestManager(eng, time.Second)
	ctx := context.Background()

	for i := 0; i < 25; i++ {
		if m.pollDocker(ctx) {
			t.Fatalf("poll %d reported success with no engine", i)
		}
	}
	if got := logs.lines(); len(got) != 1 || !strings.Contains(got[0], "no container engine (Docker) reachable") {
		t.Fatalf("want exactly one log line for an absent engine, got %d:\n%s", len(got), strings.Join(got, "\n"))
	}
	st := m.Store().EngineState(HostID)
	if st.Connected || st.EverConnected || !strings.Contains(st.Error, "docker_engine") {
		t.Errorf("engine state = %+v", st)
	}
	if m.Store().IsDegraded(HostID) {
		t.Errorf("a host that never had an engine must not be degraded")
	}
	snap, _ := m.Store().Get(HostID)
	if snap.Degraded || snap.EngineConnected || len(snap.Workloads) != 0 {
		t.Errorf("snapshot = degraded:%v connected:%v workloads:%d", snap.Degraded, snap.EngineConnected, len(snap.Workloads))
	}
}

// TestEngineTransitionsLogOncePerChange walks up -> down -> up -> down and
// checks one line per transition, the degraded flag only for a LOST engine, and
// that a state-change event is published for subscribers.
func TestEngineTransitionsLogOncePerChange(t *testing.T) {
	logs := captureLog(t)
	eng := &scriptedEngine{}
	m := newEngineTestManager(eng, time.Second)
	ctx := context.Background()
	events, cancel := m.Broker().Subscribe()
	defer cancel()
	drain := func() int {
		n := 0
		for {
			select {
			case <-events:
				n++
			default:
				return n
			}
		}
	}

	steps := []struct {
		name      string
		err       error
		polls     int
		wantLog   string // "" = no new line
		connected bool
		degraded  bool
	}{
		{"starts up", nil, 3, "", true, false},
		{"goes down", errors.New("Cannot connect to the Docker daemon"), 5, "became unreachable", false, true},
		{"comes back", nil, 4, "reachable again", true, false},
		{"goes down again", errors.New("EOF"), 5, "became unreachable", false, true},
	}
	seen := 0
	for _, s := range steps {
		eng.set(s.err)
		drain()
		for i := 0; i < s.polls; i++ {
			if ok := m.pollDocker(ctx); ok != (s.err == nil) {
				t.Fatalf("%s: pollDocker = %v", s.name, ok)
			}
		}
		lines := logs.lines()
		added := lines[seen:]
		seen = len(lines)
		switch {
		case s.wantLog == "" && len(added) != 0:
			t.Errorf("%s: unexpected log lines: %v", s.name, added)
		case s.wantLog != "" && (len(added) != 1 || !strings.Contains(added[0], s.wantLog)):
			t.Errorf("%s: want exactly one line containing %q over %d polls, got %v", s.name, s.wantLog, s.polls, added)
		}
		st := m.Store().EngineState(HostID)
		if st.Connected != s.connected || m.Store().IsDegraded(HostID) != s.degraded {
			t.Errorf("%s: connected=%v degraded=%v, want %v/%v", s.name, st.Connected, m.Store().IsDegraded(HostID), s.connected, s.degraded)
		}
		if s.err != nil {
			// Down: exactly one event (the transition), then silence. Last-good data kept.
			if n := drain(); n != 1 {
				t.Errorf("%s: %d events published while down, want 1 (the transition)", s.name, n)
			}
			if snap, _ := m.Store().Get(HostID); len(snap.Workloads) != 1 {
				t.Errorf("%s: last-good workloads dropped", s.name)
			}
		}
	}
}

// TestPollerBacksOffWhileEngineIsDown: with the engine down the poller probes
// with a growing interval instead of every snapshot tick, and resumes the
// normal rhythm as soon as it is back.
func TestPollerBacksOffWhileEngineIsDown(t *testing.T) {
	captureLog(t)
	const tick = 10 * time.Millisecond
	eng := &scriptedEngine{err: errNoDocker}
	m := newEngineTestManager(eng, tick)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.runDockerPoller(ctx); close(done) }()

	time.Sleep(60 * tick)
	down := eng.n()
	// Unthrottled this would be ~60 probes. Backoff 10,20,40,80,160,320ms... gives ~6.
	if down < 2 || down > 12 {
		t.Errorf("%d probes in 60 ticks while down, want a backed-off handful (2..12)", down)
	}

	eng.set(nil)
	deadline := time.Now().Add(5 * time.Second)
	for !m.Store().EngineState(HostID).Connected {
		if time.Now().After(deadline) {
			t.Fatal("engine recovery never noticed")
		}
		time.Sleep(tick)
	}
	base := eng.n()
	time.Sleep(40 * tick)
	if got := eng.n() - base; got < 15 {
		t.Errorf("%d probes in 40 ticks after recovery, want the normal per-tick rhythm back", got)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("poller goroutine did not stop on context cancel")
	}
}

func TestNextDownBackoff(t *testing.T) {
	cases := []struct {
		cur, base, want time.Duration
	}{
		{0, 5 * time.Second, 5 * time.Second},
		{5 * time.Second, 5 * time.Second, 10 * time.Second},
		{40 * time.Second, 5 * time.Second, maxDownProbeInterval},
		{maxDownProbeInterval, 5 * time.Second, maxDownProbeInterval},
		{0, 2 * time.Minute, 2 * time.Minute},               // base above the cap is kept
		{2 * time.Minute, 2 * time.Minute, 2 * time.Minute}, // and never shortened
	}
	for _, c := range cases {
		if got := nextDownBackoff(c.cur, c.base); got != c.want {
			t.Errorf("nextDownBackoff(%s, %s) = %s, want %s", c.cur, c.base, got, c.want)
		}
	}
}

// TestShutdownIsNotAnEngineOutage: a poll failing because the context is being
// cancelled must not flip the engine state or log.
func TestShutdownIsNotAnEngineOutage(t *testing.T) {
	logs := captureLog(t)
	eng := &scriptedEngine{}
	m := newEngineTestManager(eng, time.Second)
	m.pollDocker(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eng.set(context.Canceled)
	m.pollDocker(ctx)
	if !m.Store().EngineState(HostID).Connected || len(logs.lines()) != 0 {
		t.Errorf("shutdown treated as an outage: state=%+v logs=%v", m.Store().EngineState(HostID), logs.lines())
	}
}
