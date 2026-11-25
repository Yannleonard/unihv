package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/storage"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// memStore is an in-memory ObjectStore for tests (verifies Put/Get/List/Delete).
type memStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func newMemStore() *memStore { return &memStore{objs: map[string][]byte{}} }

func (m *memStore) PutObject(_ context.Context, key string, r io.Reader, _ int64) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	m.objs[key] = b
	m.mu.Unlock()
	return int64(len(b)), nil
}

func (m *memStore) GetObject(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, io.EOF
	}
	return io.NopCloser(strings.NewReader(string(b))), nil
}

func (m *memStore) ListObjects(_ context.Context, prefix string) ([]storage.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []storage.ObjectInfo
	for k, v := range m.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, storage.ObjectInfo{Key: k, SizeBytes: int64(len(v))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *memStore) DeleteObject(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objs, key)
	m.mu.Unlock()
	return nil
}

type fixedBackends struct{ store *memStore }

func (f fixedBackends) ObjectStore(context.Context, string) (storage.ObjectStore, error) {
	return f.store, nil
}

// memRecorder is an in-memory Recorder.
type memRecorder struct {
	mu      sync.Mutex
	rows    map[string]*Record
	pstate  map[string]string // policyID -> status
	order   []string
}

func newMemRecorder() *memRecorder {
	return &memRecorder{rows: map[string]*Record{}, pstate: map[string]string{}}
}

func (r *memRecorder) RecordBackup(_ context.Context, b *Record) error {
	r.mu.Lock()
	cp := *b
	r.rows[b.ID] = &cp
	r.order = append(r.order, b.ID)
	r.mu.Unlock()
	return nil
}

func (r *memRecorder) UpdateBackupResult(_ context.Context, id, status string, size int64, dc int, disks, errMsg string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if row, ok := r.rows[id]; ok {
		row.Status, row.SizeBytes, row.DiskCount, row.Error = status, size, dc, errMsg
	}
	return nil
}

func (r *memRecorder) GetBackupRecord(_ context.Context, id string) (*Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[id]
	if !ok {
		return nil, io.EOF
	}
	cp := *row
	return &cp, nil
}

func (r *memRecorder) ListPolicyBackups(_ context.Context, policyID string) ([]*Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*Record
	for _, id := range r.order {
		row := r.rows[id]
		if row != nil && row.PolicyID == policyID && row.Status == "completed" {
			cp := *row
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *memRecorder) DeleteBackupRow(_ context.Context, id string) error {
	r.mu.Lock()
	delete(r.rows, id)
	for i, x := range r.order {
		if x == id {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *memRecorder) UpdatePolicyState(_ context.Context, id, status, _ string, _ int64) error {
	r.mu.Lock()
	r.pstate[id] = status
	r.mu.Unlock()
	return nil
}

func (r *memRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, row := range r.rows {
		if row.Status == "completed" {
			n++
		}
	}
	return n
}

// newEngine wires the sim provider + in-memory store/recorder + passthrough conv.
func newEngine(t *testing.T) (*Engine, *sim.Provider, *memStore, *memRecorder) {
	t.Helper()
	p := sim.New("sim-1")
	reg := &singleReg{id: "sim-1", p: p}
	ms := newMemStore()
	mr := newMemRecorder()
	var seq int
	idGen := func() string { seq++; return "bkp-" + time.Now().Format("150405.000000") + "-" + itoa(seq) }
	e := New(reg, fixedBackends{store: ms}, mr, migrate.PassthroughConverter{}, idGen)
	return e, p, ms, mr
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// singleReg is a one-provider ProviderResolver.
type singleReg struct {
	id string
	p  vp.HypervisorProvider
}

func (r *singleReg) Get(id string) (vp.HypervisorProvider, bool) {
	if id == r.id {
		return r.p, true
	}
	return nil, false
}

// firstVMID returns a VM id from the sim provider.
func firstVMID(t *testing.T, p *sim.Provider) string {
	t.Helper()
	vms, err := p.ListVMs(context.Background(), vp.ListOptions{})
	if err != nil || len(vms) == 0 {
		t.Fatalf("sim has no VMs: %v", err)
	}
	return vms[0].ID
}

func TestBackupNowLifecycle(t *testing.T) {
	e, p, ms, mr := newEngine(t)
	vmID := firstVMID(t, p)

	rec, err := e.BackupNow(context.Background(), BackupRequest{
		ProviderID: "sim-1", VMID: vmID, BackendID: "be-1",
	})
	if err != nil {
		t.Fatalf("BackupNow: %v", err)
	}
	if rec.Status != "completed" {
		t.Fatalf("status=%q want completed (err=%q)", rec.Status, rec.Error)
	}
	if rec.SizeBytes <= 0 || len(rec.Disks) == 0 {
		t.Fatalf("backup has no artifacts: %+v", rec)
	}
	// Manifest + disk artifact must exist in the object store under the key prefix.
	objs, _ := ms.ListObjects(context.Background(), rec.KeyPrefix)
	if len(objs) < 2 {
		t.Fatalf("expected manifest + disk artifact, got %d objects", len(objs))
	}
	foundManifest := false
	for _, o := range objs {
		if strings.HasSuffix(o.Key, manifestKey) {
			foundManifest = true
		}
	}
	if !foundManifest {
		t.Fatal("manifest.json not stored")
	}
	// The recorder finalized the row as completed.
	got, err := mr.GetBackupRecord(context.Background(), rec.ID)
	if err != nil || got.Status != "completed" {
		t.Fatalf("recorder row not completed: %+v err=%v", got, err)
	}
}

func TestStoragePutGetRoundTripLocal(t *testing.T) {
	dir := t.TempDir()
	be, err := storage.New(storage.Config{Type: storage.TypeLocal, Name: "local", Target: dir})
	if err != nil {
		t.Fatalf("New local: %v", err)
	}
	if err := be.Test(context.Background()); err != nil {
		t.Fatalf("Test: %v", err)
	}
	os, ok := storage.AsObjectStore(be)
	if !ok {
		t.Fatal("local backend is not an ObjectStore")
	}
	ctx := context.Background()
	payload := "hello-unihv-backup-artifact"
	key := "vm/v1/123/disk-0.qcow2"
	n, err := os.PutObject(ctx, key, strings.NewReader(payload), int64(len(payload)))
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("PutObject n=%d err=%v", n, err)
	}
	rc, err := os.GetObject(ctx, key)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != payload {
		t.Fatalf("round-trip mismatch: %q != %q", string(got), payload)
	}
	list, err := os.ListObjects(ctx, "vm/v1/")
	if err != nil || len(list) != 1 || list[0].Key != key {
		t.Fatalf("ListObjects=%+v err=%v", list, err)
	}
	if err := os.DeleteObject(ctx, key); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := os.GetObject(ctx, key); err == nil {
		t.Fatal("expected error after delete")
	}
}

func TestRetentionPruning(t *testing.T) {
	e, p, ms, mr := newEngine(t)
	vmID := firstVMID(t, p)
	ctx := context.Background()

	// Create 5 completed backups for policy p1.
	for i := 0; i < 5; i++ {
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1", PolicyID: "p1"})
		if err != nil {
			t.Fatalf("BackupNow %d: %v", i, err)
		}
		_ = rec
	}
	if mr.count() != 5 {
		t.Fatalf("expected 5 backups, got %d", mr.count())
	}
	// Prune to retention=2: 3 oldest dropped (rows + artifacts).
	if err := e.pruneRetention(ctx, "p1", 2); err != nil {
		t.Fatalf("pruneRetention: %v", err)
	}
	if mr.count() != 2 {
		t.Fatalf("after prune expected 2 backups, got %d", mr.count())
	}
	// Pruned artifacts must be gone from the object store.
	remaining, _ := mr.ListPolicyBackups(ctx, "p1")
	keptPrefixes := map[string]bool{}
	for _, r := range remaining {
		keptPrefixes[r.KeyPrefix] = true
	}
	all, _ := ms.ListObjects(ctx, "vm/")
	for _, o := range all {
		kept := false
		for kp := range keptPrefixes {
			if strings.HasPrefix(o.Key, kp) {
				kept = true
			}
		}
		if !kept {
			t.Fatalf("orphan artifact survived prune: %s", o.Key)
		}
	}
}

func TestRestoreCreatesNewVM(t *testing.T) {
	e, p, _, _ := newEngine(t)
	vmID := firstVMID(t, p)
	ctx := context.Background()

	rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1"})
	if err != nil {
		t.Fatalf("BackupNow: %v", err)
	}
	newID, err := e.Restore(ctx, RestoreRequest{
		BackupID: rec.ID, TargetProviderID: "sim-1", TargetName: "restored-vm",
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if newID == "" {
		t.Fatal("Restore returned empty VM id")
	}
	// The restored VM must exist on the target with the requested name. (We assert
	// presence + name rather than a count delta: the sim's id generator can reuse a
	// seeded id, which is a sim quirk unrelated to the restore import path.)
	d, err := p.GetVM(ctx, newID)
	if err != nil {
		t.Fatalf("restored VM %q not found: %v", newID, err)
	}
	if d.Name != "restored-vm" {
		t.Fatalf("restored VM name=%q want restored-vm", d.Name)
	}
	// Regression test for "restore creates a VM with a blank disk": the restored VM's
	// disk must point at a volume holding every byte of the backup artifact.
	if len(d.Disks) != 1 || d.Disks[0].Path == "" {
		t.Fatalf("restored VM has no imported disk: %+v", d.Disks)
	}
	got, ok := p.ImportedBytes(d.Disks[0].Path)
	if !ok || got != rec.SizeBytes || got == 0 {
		t.Fatalf("restored disk bytes = %d (found=%v), want the artifact size %d", got, ok, rec.SizeBytes)
	}
}

func TestPolicySchedulingTick(t *testing.T) {
	e, p, _, mr := newEngine(t)
	vmID := firstVMID(t, p)

	e.Start()
	e.Upsert(Policy{
		ID: "p-tick", Name: "tick", ProviderID: "sim-1", VMID: vmID, BackendID: "be-1",
		IntervalSeconds: 1, RetentionCount: 3, Enabled: true,
	})
	defer e.Stop()

	// Wait for at least one scheduled tick to produce a completed backup.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if mr.count() >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mr.count() < 1 {
		t.Fatal("scheduler did not produce a backup within the deadline")
	}
}

// quiesceRefusingProvider is the sim provider with a hypervisor that advertises
// the guest agent but refuses quiesced snapshots (what XCP-ng 8.3 answers to
// VM.snapshot_with_quiesce). failPlain makes the plain snapshot fail as well.
type quiesceRefusingProvider struct {
	*sim.Provider
	failPlain bool
	calls     []vp.SnapshotOptions
}

func (q *quiesceRefusingProvider) Snapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	q.calls = append(q.calls, opts)
	if opts.Quiesce {
		return nil, fmt.Errorf("%w: a quiesced snapshot is not available for this guest", vp.ErrUnsupported)
	}
	if q.failPlain {
		return nil, vp.ErrConflict
	}
	return q.Provider.Snapshot(ctx, vmID, opts)
}

// readManifest returns the manifest uploaded for rec.
func readManifest(t *testing.T, ms *memStore, rec *Record) manifest {
	t.Helper()
	rc, err := ms.GetObject(context.Background(), rec.KeyPrefix+manifestKey)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	defer rc.Close()
	var m manifest
	if err := json.NewDecoder(rc).Decode(&m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	return m
}

// TestBackupQuiesceFallback: a refused quiesced snapshot falls back to a plain
// one and the backup says it is crash-consistent; it never claims a quiescing
// that did not happen. With no snapshot at all the backup still runs and says so.
func TestBackupQuiesceFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("quiesced snapshot accepted", func(t *testing.T) {
		e, p, ms, _ := newEngine(t)
		if !p.Capabilities().Has(vp.CapGuestAgent) {
			t.Skip("sim provider does not advertise the guest agent")
		}
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: firstVMID(t, p), BackendID: "be-1"})
		if err != nil || rec.Consistency != ConsistencyApplication || rec.ConsistencyNote != "" {
			t.Fatalf("rec = %+v, %v; want application-consistent", rec, err)
		}
		if m := readManifest(t, ms, rec); m.Consistency != ConsistencyApplication {
			t.Errorf("manifest consistency = %q", m.Consistency)
		}
	})

	newRefusing := func(t *testing.T, failPlain bool) (*Engine, *quiesceRefusingProvider, *memStore) {
		p := &quiesceRefusingProvider{Provider: sim.New("sim-1"), failPlain: failPlain}
		if !p.Capabilities().Has(vp.CapGuestAgent) || !p.Capabilities().Has(vp.CapSnapshot) {
			t.Skip("sim provider does not advertise guest agent + snapshot")
		}
		ms := newMemStore()
		return New(&singleReg{id: "sim-1", p: p}, fixedBackends{store: ms}, newMemRecorder(), migrate.PassthroughConverter{}, nil), p, ms
	}

	t.Run("quiesce refused -> plain snapshot, crash-consistent", func(t *testing.T) {
		e, p, ms := newRefusing(t, false)
		vmID := firstVMID(t, p.Provider)
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1"})
		if err != nil || rec.Status != "completed" {
			t.Fatalf("BackupNow = %+v, %v", rec, err)
		}
		if len(p.calls) != 2 || !p.calls[0].Quiesce || p.calls[1].Quiesce || p.calls[0].Name != p.calls[1].Name {
			t.Fatalf("snapshot calls = %+v; want a quiesced attempt then a plain one with the same name", p.calls)
		}
		if rec.Consistency != ConsistencyCrash || !strings.Contains(rec.ConsistencyNote, "quiesced snapshot refused") {
			t.Errorf("record consistency = %q (%q); want crash + the refusal", rec.Consistency, rec.ConsistencyNote)
		}
		m := readManifest(t, ms, rec)
		if m.Consistency != ConsistencyCrash || !strings.Contains(m.ConsistencyNote, "not available for this guest") {
			t.Errorf("manifest consistency = %q (%q)", m.Consistency, m.ConsistencyNote)
		}
		// the fallback snapshot is dropped like any backup snapshot
		if snaps, _ := p.ListSnapshots(ctx, vmID); len(snaps) != 0 {
			for _, s := range snaps {
				if s.Name == p.calls[1].Name {
					t.Errorf("backup snapshot %q was left behind", s.Name)
				}
			}
		}
	})

	t.Run("no snapshot at all -> recorded as none", func(t *testing.T) {
		e, p, ms := newRefusing(t, true)
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: firstVMID(t, p.Provider), BackendID: "be-1"})
		if err != nil || rec.Status != "completed" {
			t.Fatalf("BackupNow = %+v, %v", rec, err)
		}
		if rec.Consistency != ConsistencyNone || !strings.Contains(rec.ConsistencyNote, "without a consistency point") {
			t.Errorf("record consistency = %q (%q); want none", rec.Consistency, rec.ConsistencyNote)
		}
		if m := readManifest(t, ms, rec); m.Consistency != ConsistencyNone {
			t.Errorf("manifest consistency = %q", m.Consistency)
		}
	})
}
