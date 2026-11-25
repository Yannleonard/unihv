package api

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/hvconnect"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// fakeHV is a TEST-ONLY HypervisorProvider whose answers (data or errors) are
// scripted per method. It embeds the interface so unscripted methods panic
// loudly instead of silently "working". It never runs outside _test.go files.
type fakeHV struct {
	vprovider.HypervisorProvider // nil: any unscripted method panics

	id   string
	caps vprovider.CapabilityMatrix

	mu        sync.Mutex
	healthErr error
	closed    atomic.Int32
	healthN   atomic.Int32

	// healthBlock, when non-nil, makes HealthCheck wait for it (or ctx).
	healthBlock chan struct{}

	vmsErr   error
	snapsErr error
	metrics  *vprovider.MetricSeries
	metErr   error
	clusErr  error
	createFn func() (*vprovider.Task, error)
}

func (f *fakeHV) Kind() vprovider.HypervisorKind           { return vprovider.KindKVM }
func (f *fakeHV) ID() string                               { return f.id }
func (f *fakeHV) Capabilities() vprovider.CapabilityMatrix { return f.caps }
func (f *fakeHV) Close() error                             { f.closed.Add(1); return nil }

func (f *fakeHV) setHealthErr(err error) {
	f.mu.Lock()
	f.healthErr = err
	f.mu.Unlock()
}

func (f *fakeHV) HealthCheck(ctx context.Context) (vprovider.HealthStatus, error) {
	f.healthN.Add(1)
	if f.healthBlock != nil {
		select {
		case <-f.healthBlock:
		case <-ctx.Done():
			return vprovider.HealthStatus{}, ctx.Err()
		}
	}
	f.mu.Lock()
	err := f.healthErr
	f.mu.Unlock()
	if err != nil {
		return vprovider.HealthStatus{}, err
	}
	return vprovider.HealthStatus{Healthy: true, CheckedAt: time.Now()}, nil
}

func (f *fakeHV) ListVMs(context.Context, vprovider.ListOptions) ([]vprovider.VM, error) {
	return nil, f.vmsErr
}

func (f *fakeHV) ListSnapshots(context.Context, string) ([]vprovider.Snapshot, error) {
	return nil, f.snapsErr
}

func (f *fakeHV) GetMetrics(context.Context, string, vprovider.MetricWindow) (*vprovider.MetricSeries, error) {
	return f.metrics, f.metErr
}

func (f *fakeHV) ListClusters(context.Context) ([]vprovider.Cluster, error) {
	return nil, f.clusErr
}

func (f *fakeHV) CreateVM(context.Context, vprovider.VMSpec) (*vprovider.Task, error) {
	return f.createFn()
}

// fakeHVGuest adds the optional guest-agent contract.
type fakeHVGuest struct {
	*fakeHV
	gi    *vprovider.GuestInfo
	giErr error
}

func (f *fakeHVGuest) GuestInfo(context.Context, string) (*vprovider.GuestInfo, error) {
	return f.gi, f.giErr
}

type buildFn = func(hvconnect.Conn) (vprovider.HypervisorProvider, error)

// scriptedBuilder replaces hvconnect.Build in supervisor tests: each connection
// id maps to a queue of outcomes consumed one per build attempt (the last one
// repeats). It records the Conn it was given so tests can assert on it.
type scriptedBuilder struct {
	mu       sync.Mutex
	outcomes map[string][]buildFn
	calls    map[string]int
	lastConn map[string]hvconnect.Conn

	inflight atomic.Int32
	maxSeen  atomic.Int32
}

func newScriptedBuilder() *scriptedBuilder {
	return &scriptedBuilder{
		outcomes: map[string][]buildFn{},
		calls:    map[string]int{},
		lastConn: map[string]hvconnect.Conn{},
	}
}

func (b *scriptedBuilder) script(id string, fns ...buildFn) {
	b.mu.Lock()
	b.outcomes[id] = fns
	b.calls[id] = 0
	b.mu.Unlock()
}

func (b *scriptedBuilder) count(id string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[id]
}

func (b *scriptedBuilder) build(c hvconnect.Conn) (vprovider.HypervisorProvider, error) {
	n := b.inflight.Add(1)
	defer b.inflight.Add(-1)
	for {
		cur := b.maxSeen.Load()
		if n <= cur || b.maxSeen.CompareAndSwap(cur, n) {
			break
		}
	}
	b.mu.Lock()
	fns := b.outcomes[c.ID]
	i := b.calls[c.ID]
	b.calls[c.ID] = i + 1
	b.lastConn[c.ID] = c
	b.mu.Unlock()
	if len(fns) == 0 {
		panic("scriptedBuilder: no outcome scripted for " + c.ID)
	}
	if i >= len(fns) {
		i = len(fns) - 1
	}
	return fns[i](c)
}

func buildOK(p vprovider.HypervisorProvider) buildFn {
	return func(hvconnect.Conn) (vprovider.HypervisorProvider, error) { return p, nil }
}

func buildErr(err error) buildFn {
	return func(hvconnect.Conn) (vprovider.HypervisorProvider, error) { return nil, err }
}

// seedConn inserts a hypervisor connection row directly (no connect attempt).
func seedConn(t *testing.T, e *testEnv, name string, enabled bool) *store.HypervisorConn {
	t.Helper()
	rec := &store.HypervisorConn{
		ID: store.NewUUID(), Name: name, Kind: "kvm", Endpoint: "qemu+tcp://" + name + ".lab/system",
		Enabled: enabled, Status: hvStatusPending,
	}
	if err := e.st.CreateHypervisorConn(context.Background(), rec); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return rec
}

func getConn(t *testing.T, e *testEnv, id string) *store.HypervisorConn {
	t.Helper()
	c, err := e.st.GetHypervisorConn(context.Background(), id)
	if err != nil {
		t.Fatalf("get connection %s: %v", id, err)
	}
	return c
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// errBody returns the {code,message} of an error envelope.
func errBody(t *testing.T, body map[string]any) (code, message string) {
	t.Helper()
	eo, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("not an error envelope: %+v", body)
	}
	code, _ = eo["code"].(string)
	message, _ = eo["message"].(string)
	return code, message
}
