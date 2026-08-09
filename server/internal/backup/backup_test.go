package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/storage"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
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
	mu     sync.Mutex
	rows   map[string]*Record
	pstate map[string]string // policyID -> status
	order  []string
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

// testEncKey is the AES-256 key the test engines install. Encryption is NOT optional
// in this engine: BackupNow refuses without a key, so every test that expects a
// backup to happen must configure one. TestBackupNowRefusesWithoutEncryptionKey
// covers the refusing path on purpose.
func testEncKey() []byte { return bytes.Repeat([]byte{0x42}, aes256KeyLen) }

// newEngine wires the sim provider + in-memory store/recorder + passthrough conv,
// with an encryption key installed (see testEncKey).
func newEngine(t *testing.T) (*Engine, *sim.Provider, *memStore, *memRecorder) {
	t.Helper()
	e, p, ms, mr := newEngineNoKey(t)
	if err := e.SetEncryptionKey(testEncKey()); err != nil {
		t.Fatalf("SetEncryptionKey: %v", err)
	}
	return e, p, ms, mr
}

// newEngineNoKey builds the same wiring WITHOUT an encryption key, for the tests
// that assert the engine refuses to produce a plaintext artifact.
func newEngineNoKey(t *testing.T) (*Engine, *sim.Provider, *memStore, *memRecorder) {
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
	// Every artifact carries an integrity digest and is stored as ciphertext: an
	// artifact without a digest cannot be told apart from a truncated upload, and a
	// plaintext qcow2 on the backend is the failure the encryption gate exists for.
	art := rec.Disks[0]
	if art.SHA256 == "" || art.PlainSHA256 == "" {
		t.Fatalf("artifact has no integrity digests: %+v", art)
	}
	if !art.Encrypted {
		t.Fatalf("artifact is not marked encrypted: %+v", art)
	}
	stored := ms.objs[art.Key]
	if !bytes.HasPrefix(stored, []byte(backupEncMagic)) {
		t.Fatalf("stored artifact is not ciphertext: %d bytes starting %x", len(stored), stored)
	}
	if sum := sha256.Sum256(stored); hex.EncodeToString(sum[:]) != art.SHA256 {
		t.Fatalf("recorded sha256 %s does not match the stored bytes %s", art.SHA256, hex.EncodeToString(sum[:]))
	}
}

// TestBackupNowRefusesWithoutEncryptionKey pins the V1 decision: with no key
// configured the backup does NOT run and does NOT fall back to plaintext. Nothing
// observable may be left behind — no object in the backend, no row in the store —
// and the message must name the setting the operator has to fill in.
func TestBackupNowRefusesWithoutEncryptionKey(t *testing.T) {
	e, p, ms, mr := newEngineNoKey(t)
	vmID := firstVMID(t, p)
	ctx := context.Background()

	rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1"})
	if err == nil {
		t.Fatalf("BackupNow succeeded without an encryption key: %+v", rec)
	}
	if !errors.Is(err, ErrEncryptionKeyMissing) {
		t.Fatalf("error is not ErrEncryptionKeyMissing: %v", err)
	}
	if !strings.Contains(err.Error(), SettingBackupEncryptionKey) {
		t.Fatalf("error does not name the missing setting %q: %v", SettingBackupEncryptionKey, err)
	}
	// The refusal happens before anything is written.
	if objs, _ := ms.ListObjects(ctx, ""); len(objs) != 0 {
		t.Fatalf("objects were written despite the refusal: %+v", objs)
	}
	mr.mu.Lock()
	rows := len(mr.rows)
	mr.mu.Unlock()
	if rows != 0 {
		t.Fatalf("%d backup row(s) recorded despite the refusal", rows)
	}

	// A per-request key unblocks the same call, proving the gate is the key and not
	// something else in the pipeline.
	if _, err := e.BackupNow(ctx, BackupRequest{
		ProviderID: "sim-1", VMID: vmID, BackendID: "be-1", EncryptKey: testEncKey(),
	}); err != nil {
		t.Fatalf("BackupNow with a per-request key: %v", err)
	}
}

// TestEncryptionKeyPlumbing covers the helpers the API/config layer uses to turn the
// SettingBackupEncryptionKey value into a usable key.
func TestEncryptionKeyPlumbing(t *testing.T) {
	e, _, _, _ := newEngineNoKey(t)
	if e.EncryptionConfigured() {
		t.Fatal("a fresh engine must report no encryption key")
	}
	if err := e.SetEncryptionKey([]byte("too-short")); err == nil {
		t.Fatal("SetEncryptionKey accepted a key that is not 32 bytes")
	}
	if e.EncryptionConfigured() {
		t.Fatal("a rejected key must not be installed")
	}
	if err := e.SetEncryptionKey(testEncKey()); err != nil {
		t.Fatalf("SetEncryptionKey: %v", err)
	}
	if !e.EncryptionConfigured() {
		t.Fatal("EncryptionConfigured is false after installing a valid key")
	}

	gen, err := NewEncryptionKey()
	if err != nil {
		t.Fatalf("NewEncryptionKey: %v", err)
	}
	parsed, err := ParseEncryptionKey(gen)
	if err != nil || len(parsed) != aes256KeyLen {
		t.Fatalf("ParseEncryptionKey(hex)=%d bytes err=%v", len(parsed), err)
	}
	b64, err := ParseEncryptionKey(base64.StdEncoding.EncodeToString(parsed))
	if err != nil || !bytes.Equal(b64, parsed) {
		t.Fatalf("ParseEncryptionKey(base64) mismatch: err=%v", err)
	}
	if _, err := ParseEncryptionKey(""); !errors.Is(err, ErrEncryptionKeyMissing) {
		t.Fatalf("empty setting must report ErrEncryptionKeyMissing, got %v", err)
	}
	if _, err := ParseEncryptionKey("not-a-key"); err == nil {
		t.Fatal("ParseEncryptionKey accepted garbage")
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

	// Create 5 completed backups for policy p1. These all run inside the same second,
	// which is exactly the case that used to collapse them onto one key prefix.
	prefixes := map[string]bool{}
	for i := 0; i < 5; i++ {
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1", PolicyID: "p1"})
		if err != nil {
			t.Fatalf("BackupNow %d: %v", i, err)
		}
		if prefixes[rec.KeyPrefix] {
			t.Fatalf("backup %d reuses key prefix %q: the two backups overwrite each other's artifact", i, rec.KeyPrefix)
		}
		prefixes[rec.KeyPrefix] = true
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
	// ...and the SURVIVING backups must still have their artifacts. The previous
	// assertion only looked for orphans, so a prune that deleted every artifact under
	// a shared prefix — which is what same-second backups produced — passed.
	for _, r := range remaining {
		kept, _ := ms.ListObjects(ctx, r.KeyPrefix)
		if len(kept) < 2 {
			t.Fatalf("retained backup %s lost its artifacts: %d object(s) under %q", r.ID, len(kept), r.KeyPrefix)
		}
		if err := e.VerifyBackup(ctx, r.ID, testEncKey()); err != nil {
			t.Fatalf("retained backup %s no longer verifies after prune: %v", r.ID, err)
		}
	}
}

// TestRestoreRefusesInsteadOfCreatingAnEmptyVM INVERTS the former
// TestRestoreCreatesNewVM, which asserted that Restore returned a new VM id and that
// a VM by that name existed on the target. That assertion pinned the lie: the engine
// deleted the converted disk and created a hardcoded 2 vCPU / 4096 MB VM with no
// data in it, and the test called that a successful restore because the sim happily
// creates empty VMs. There is no disk-import seam on any provider, so the only
// correct behaviour today is a refusal — and, above all, NOT creating a VM.
func TestRestoreRefusesInsteadOfCreatingAnEmptyVM(t *testing.T) {
	e, p, _, _ := newEngine(t)
	vmID := firstVMID(t, p)
	ctx := context.Background()

	rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1"})
	if err != nil {
		t.Fatalf("BackupNow: %v", err)
	}
	before, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}

	newID, err := e.Restore(ctx, RestoreRequest{
		BackupID: rec.ID, TargetProviderID: "sim-1", TargetName: "restored-vm", PowerOnAfter: true,
	})
	if err == nil {
		t.Fatalf("Restore reported success (%q) — it cannot import disk data", newID)
	}
	if !errors.Is(err, ErrRestoreUnsupported) {
		t.Fatalf("error is not ErrRestoreUnsupported: %v", err)
	}
	if newID != "" {
		t.Fatalf("Restore returned a VM id (%q) alongside its refusal", newID)
	}
	// The refusal must name the artifact so the operator can recover it by hand.
	if !strings.Contains(err.Error(), rec.Disks[0].Key) || !strings.Contains(err.Error(), rec.Disks[0].SHA256) {
		t.Fatalf("refusal does not name the artifact key + digest: %v", err)
	}

	// Nothing was created on the target: no VM added, and none named as requested.
	after, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("Restore created %d VM(s) on the target despite refusing", len(after)-len(before))
	}
	for _, d := range after {
		if d.Name == "restored-vm" {
			t.Fatalf("Restore created VM %q on the target despite refusing", d.ID)
		}
	}
}

// failingPut is an ObjectStore that accepts reads but refuses every write, the way
// an S3 bucket with revoked credentials or an unmounted NFS export does.
type failingPut struct {
	*memStore
	err error
}

func (f failingPut) PutObject(context.Context, string, io.Reader, int64) (int64, error) {
	return 0, f.err
}

// TestRefusalsCarryTheirKind pins the sentinel on every refusal this engine can
// produce. Before this change they were bare fmt.Errorf strings: api.engineError
// could not recognise them, so writeEngineError fell through to
// 500 "An internal error occurred." for a VM the engine had deliberately declined to
// back up. A capability refusal delivered as a server fault is worse than no message
// at all — it teaches an operator that UniHV's 500s are noise, and it sends the bug
// report to the wrong team.
//
// The assertion is errors.Is, not a substring of the message: the message is for the
// operator and is expected to change, the kind is the contract api/errors.go maps.
func TestRefusalsCarryTheirKind(t *testing.T) {
	ctx := context.Background()

	// engineWith builds an engine (key installed) over a sim with the given caps.
	engineWith := func(t *testing.T, caps vp.CapabilityMatrix) (*Engine, *sim.Provider, *memRecorder) {
		t.Helper()
		p := sim.New("sim-1", sim.WithCaps(caps))
		mr := newMemRecorder()
		e := New(&singleReg{id: "sim-1", p: p}, fixedBackends{store: newMemStore()}, mr,
			migrate.PassthroughConverter{}, func() string { return "bkp-fixed" })
		if err := e.SetEncryptionKey(testEncKey()); err != nil {
			t.Fatalf("SetEncryptionKey: %v", err)
		}
		return e, p, mr
	}

	t.Run("source cannot export", func(t *testing.T) {
		e, p, _ := engineWith(t, sim.FullCaps&^vp.CapExport)
		_, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: firstVMID(t, p), BackendID: "be-1"})
		if !errors.Is(err, ErrCapabilityMissing) {
			t.Fatalf("a hypervisor without CapExport must refuse with ErrCapabilityMissing, got %v", err)
		}
	})

	t.Run("source cannot describe the VM", func(t *testing.T) {
		// Without CapGetVM the disk count is unknowable, so a single-stream export
		// cannot be proven to cover the VM. This used to leave diskCount at its
		// literal 1 and back the VM up anyway.
		e, p, _ := engineWith(t, sim.FullCaps&^vp.CapGetVM)
		vms, lerr := p.ListVMs(ctx, vp.ListOptions{})
		if lerr != nil || len(vms) == 0 {
			t.Fatalf("sim has no VMs: %v", lerr)
		}
		_, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vms[0].ID, BackendID: "be-1"})
		if !errors.Is(err, ErrCapabilityMissing) {
			t.Fatalf("a hypervisor without CapGetVM must refuse with ErrCapabilityMissing, got %v", err)
		}
	})

	t.Run("multi-disk VM", func(t *testing.T) {
		e, p, mr := engineWith(t, sim.FullCaps)
		task, cerr := p.CreateVM(ctx, vp.VMSpec{
			Name: "two-disk", VCPUs: 2, MemoryMB: 2048,
			Disks: []vp.DiskSpec{{CapacityGB: 10}, {CapacityGB: 20}},
		})
		if cerr != nil {
			t.Fatalf("seed a 2-disk VM: %v", cerr)
		}
		_, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: task.EntityID, BackendID: "be-1"})
		if !errors.Is(err, ErrDiskLayoutUnsupported) {
			t.Fatalf("a 2-disk VM must refuse with ErrDiskLayoutUnsupported, got %v", err)
		}
		if errors.Is(err, ErrCapabilityMissing) {
			t.Fatal("the multi-disk refusal must not claim the hypervisor is at fault: it backs up 1-disk VMs correctly")
		}
		// The refusal precedes every side effect: no row, therefore nothing that a
		// later "list backups" can present as a backup of that VM.
		mr.mu.Lock()
		rows := len(mr.rows)
		mr.mu.Unlock()
		if rows != 0 {
			t.Fatalf("%d row(s) recorded for a VM the engine refused to back up", rows)
		}
	})

	t.Run("unknown hypervisor", func(t *testing.T) {
		e, _, _ := engineWith(t, sim.FullCaps)
		if _, err := e.BackupNow(ctx, BackupRequest{ProviderID: "ghost", VMID: "vm-1", BackendID: "be-1"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("an unknown hypervisor id must refuse with ErrNotFound, got %v", err)
		}
		if err := e.RunPolicyNow(ctx, "no-such-policy"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("an unknown policy id must refuse with ErrNotFound, got %v", err)
		}
	})

	t.Run("backend refuses the write", func(t *testing.T) {
		p := sim.New("sim-1")
		be := failingPut{memStore: newMemStore(), err: errors.New("dial tcp 10.0.0.9:9000: connect: no route to host")}
		e := New(&singleReg{id: "sim-1", p: p}, injectedBackend{be}, newMemRecorder(),
			migrate.PassthroughConverter{}, func() string { return "bkp-fixed" })
		if err := e.SetEncryptionKey(testEncKey()); err != nil {
			t.Fatalf("SetEncryptionKey: %v", err)
		}
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: firstVMID(t, p), BackendID: "be-1"})
		if !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("a backend that refuses the upload must refuse with ErrBackendUnavailable, got %v", err)
		}
		// The row must be finalized "error": a backup whose artifact never landed is
		// the exact thing that must not be discoverable as "completed".
		if rec == nil || rec.Status != "error" {
			t.Fatalf("row was not finalized as an error: %+v", rec)
		}
	})

	t.Run("restore of a backup that is not completed", func(t *testing.T) {
		e, p, mr := engineWith(t, sim.FullCaps)
		mr.mu.Lock()
		mr.rows["half-done"] = &Record{ID: "half-done", VMID: firstVMID(t, p), BackendID: "be-1", Status: "pending"}
		mr.mu.Unlock()
		_, err := e.Restore(ctx, RestoreRequest{BackupID: "half-done", TargetProviderID: "sim-1"})
		if !errors.Is(err, ErrBackupUnusable) {
			t.Fatalf("restoring a pending backup must refuse with ErrBackupUnusable, got %v", err)
		}
	})

	t.Run("restore target cannot create VMs", func(t *testing.T) {
		e, p, mr := engineWith(t, sim.FullCaps&^vp.CapCreateVM)
		mr.mu.Lock()
		mr.rows["done"] = &Record{ID: "done", VMID: firstVMID(t, p), BackendID: "be-1", Status: "completed"}
		mr.mu.Unlock()
		_, err := e.Restore(ctx, RestoreRequest{BackupID: "done", TargetProviderID: "sim-1"})
		if !errors.Is(err, ErrCapabilityMissing) {
			t.Fatalf("a target without CapCreateVM must refuse with ErrCapabilityMissing, got %v", err)
		}
	})

	t.Run("unusable encryption key is not a missing one", func(t *testing.T) {
		e, p, _ := engineWith(t, sim.FullCaps)
		_, err := e.BackupNow(ctx, BackupRequest{
			ProviderID: "sim-1", VMID: firstVMID(t, p), BackendID: "be-1", EncryptKey: []byte("16-bytes-exactly"),
		})
		if !errors.Is(err, ErrEncryptionKeyInvalid) {
			t.Fatalf("a wrong-length key must refuse with ErrEncryptionKeyInvalid, got %v", err)
		}
		if errors.Is(err, ErrEncryptionKeyMissing) {
			t.Fatal("a key that is present but wrong must not be reported as missing: the operator would go looking for an empty setting")
		}
	})
}

// injectedBackend is a BackendResolver returning a caller-supplied ObjectStore (used
// to inject a backend that fails writes).
type injectedBackend struct{ o storage.ObjectStore }

func (f injectedBackend) ObjectStore(context.Context, string) (storage.ObjectStore, error) {
	return f.o, nil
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

// TestBackupEncryptionStreamRoundTrip validates the AES-256-GCM chunked stream
// format directly: encrypt then decrypt yields the original plaintext, the
// ciphertext is framed (magic header) and is not the raw plaintext, a wrong key
// fails GCM authentication, and a tampered byte fails authentication.
func TestBackupEncryptionStreamRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)                                                              // 32-byte AES-256 key
	plaintext := []byte("the quick brown fox jumps over the lazy dog. " + strings.Repeat("X", 200000)) // >1 chunk

	var enc bytes.Buffer
	encR, err := encryptStream(key, bytes.NewReader(plaintext))
	if err != nil {
		t.Fatalf("encryptStream: %v", err)
	}
	if _, err := io.Copy(&enc, encR); err != nil {
		t.Fatalf("copy ciphertext: %v", err)
	}
	if !bytes.HasPrefix(enc.Bytes(), []byte(backupEncMagic)) {
		t.Fatal("ciphertext missing magic header")
	}
	if bytes.Equal(enc.Bytes(), plaintext) {
		t.Fatal("ciphertext equals plaintext (no encryption happened)")
	}
	if enc.Len() <= len(plaintext) {
		t.Fatalf("ciphertext should be larger than plaintext (frames+tags): %d <= %d", enc.Len(), len(plaintext))
	}

	// Round-trip decrypt with the correct key.
	decR, err := decryptStream(key, bytes.NewReader(enc.Bytes()))
	if err != nil {
		t.Fatalf("decryptStream: %v", err)
	}
	got, err := io.ReadAll(decR)
	if err != nil {
		t.Fatalf("decrypt read: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("round-trip mismatch: got %d bytes want %d", len(got), len(plaintext))
	}

	// Wrong key must fail authentication.
	wrongKey := bytes.Repeat([]byte{0x99}, 32)
	badR, err := decryptStream(wrongKey, bytes.NewReader(enc.Bytes()))
	if err != nil {
		t.Fatalf("decryptStream(wrong): %v", err)
	}
	if _, err := io.ReadAll(badR); err == nil {
		t.Fatal("expected authentication failure with wrong key")
	}

	// Tampered ciphertext (flip a byte inside the first frame body) must fail.
	tampered := append([]byte{}, enc.Bytes()...)
	tampered[len(backupEncMagic)+4+12] ^= 0x01 // first ciphertext byte after header+len+nonce
	tamR, err := decryptStream(key, bytes.NewReader(tampered))
	if err != nil {
		t.Fatalf("decryptStream(tampered): %v", err)
	}
	if _, err := io.ReadAll(tamR); err == nil {
		t.Fatal("expected authentication failure on tampered ciphertext")
	}
}

// TestBackupArtifactIsEncryptedAtRest checks what actually lands on the backend: the
// disk object is UNIHBK1 ciphertext (never a plaintext qcow2), the manifest records
// encrypted=true, and the manifest itself stays readable without the key because
// VerifyBackup and Restore have to read the digests from it.
//
// This replaces the encrypted-backup half of the former
// TestBackupEncryptedBackupRoundTrip; its restore half moved to
// TestRestoreRefusesInsteadOfCreatingAnEmptyVM, because a restore that "succeeds"
// against the sim was the lie, not the proof.
func TestBackupArtifactIsEncryptedAtRest(t *testing.T) {
	e, p, ms, _ := newEngine(t)
	vmID := firstVMID(t, p)
	key := bytes.Repeat([]byte{0x07}, aes256KeyLen)
	if err := e.SetEncryptionKey(key); err != nil {
		t.Fatalf("SetEncryptionKey: %v", err)
	}
	ctx := context.Background()

	rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: vmID, BackendID: "be-1"})
	if err != nil {
		t.Fatalf("BackupNow: %v (err=%q)", err, rec.Error)
	}
	if rec.Status != "completed" {
		t.Fatalf("status=%q err=%q", rec.Status, rec.Error)
	}
	if len(rec.Disks) == 0 || !rec.Disks[0].Encrypted {
		t.Fatalf("expected an encrypted disk artifact, got %+v", rec.Disks)
	}
	// The stored artifact must be ciphertext, not the plaintext qcow2.
	stored, ok := ms.objs[rec.Disks[0].Key]
	if !ok {
		t.Fatal("encrypted artifact not stored")
	}
	if !bytes.HasPrefix(stored, []byte(backupEncMagic)) {
		t.Fatalf("stored artifact is not encrypted (missing magic header): %d bytes starting %x", len(stored), stored)
	}
	// The manifest must record encrypted=true and stay plaintext JSON.
	manBytes, ok := ms.objs[rec.KeyPrefix+manifestKey]
	if !ok {
		t.Fatal("manifest not stored")
	}
	if !strings.Contains(string(manBytes), `"encrypted":true`) {
		t.Fatalf("manifest did not record encryption: %s", manBytes)
	}
	var man manifest
	if err := json.Unmarshal(manBytes, &man); err != nil {
		t.Fatalf("manifest is not readable without the key: %v", err)
	}
	if len(man.Disks) != 1 || man.Disks[0].SHA256 != rec.Disks[0].SHA256 {
		t.Fatalf("manifest digests do not match the record: %+v vs %+v", man.Disks, rec.Disks)
	}

	// Verification passes both without the key (stored bytes) and with it (plaintext).
	if err := e.VerifyBackup(ctx, rec.ID, nil); err != nil {
		t.Fatalf("VerifyBackup without key: %v", err)
	}
	if err := e.VerifyBackup(ctx, rec.ID, key); err != nil {
		t.Fatalf("VerifyBackup with key: %v", err)
	}
	// A wrong key must fail GCM authentication rather than reporting a good backup.
	wrong := bytes.Repeat([]byte{0xEE}, aes256KeyLen)
	if err := e.VerifyBackup(ctx, rec.ID, wrong); err == nil {
		t.Fatal("VerifyBackup accepted a wrong decryption key")
	}
}

// TestVerifyBackupDetectsTruncationAndCorruption is the point of storing a digest at
// all: before this change a truncated upload was recorded "completed" and the loss
// was discovered during the incident. Each case mutates the object in the backend
// exactly as a broken upload or a bit-rotted bucket would.
func TestVerifyBackupDetectsTruncationAndCorruption(t *testing.T) {
	ctx := context.Background()

	newBackup := func(t *testing.T) (*Engine, *memStore, *Record) {
		t.Helper()
		e, p, ms, _ := newEngine(t)
		rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "sim-1", VMID: firstVMID(t, p), BackendID: "be-1"})
		if err != nil {
			t.Fatalf("BackupNow: %v", err)
		}
		return e, ms, rec
	}

	t.Run("flipped byte", func(t *testing.T) {
		e, ms, rec := newBackup(t)
		key := rec.Disks[0].Key
		b := append([]byte{}, ms.objs[key]...)
		b[len(b)-1] ^= 0x01 // inside the last frame's GCM tag
		ms.objs[key] = b
		err := e.VerifyBackup(ctx, rec.ID, nil)
		if !errors.Is(err, ErrIntegrityMismatch) {
			t.Fatalf("a corrupted artifact was not reported as an integrity mismatch: %v", err)
		}
	})

	t.Run("truncated upload", func(t *testing.T) {
		e, ms, rec := newBackup(t)
		key := rec.Disks[0].Key
		b := ms.objs[key]
		ms.objs[key] = b[:len(b)/2]
		err := e.VerifyBackup(ctx, rec.ID, nil)
		if !errors.Is(err, ErrIntegrityMismatch) {
			t.Fatalf("a truncated artifact was not reported as an integrity mismatch: %v", err)
		}
	})

	t.Run("artifact without a digest is unverifiable, not assumed good", func(t *testing.T) {
		e, ms, rec := newBackup(t)
		// Rewrite the manifest as one written before digests existed.
		var man manifest
		if err := json.Unmarshal(ms.objs[rec.KeyPrefix+manifestKey], &man); err != nil {
			t.Fatalf("unmarshal manifest: %v", err)
		}
		man.Disks[0].SHA256 = ""
		man.Disks[0].PlainSHA256 = ""
		mb, _ := json.Marshal(man)
		ms.objs[rec.KeyPrefix+manifestKey] = mb
		if err := e.VerifyBackup(ctx, rec.ID, nil); !errors.Is(err, ErrIntegrityMismatch) {
			t.Fatalf("a digest-less artifact was reported verifiable: %v", err)
		}
	})

	t.Run("missing manifest", func(t *testing.T) {
		e, ms, rec := newBackup(t)
		delete(ms.objs, rec.KeyPrefix+manifestKey)
		if err := e.VerifyBackup(ctx, rec.ID, nil); err == nil {
			t.Fatal("VerifyBackup passed with no manifest in the backend")
		}
		// Restore must not fall back to the database row either.
		if _, err := e.Restore(ctx, RestoreRequest{BackupID: rec.ID, TargetProviderID: "sim-1"}); err == nil {
			t.Fatal("Restore accepted a backup whose manifest is gone")
		} else if errors.Is(err, ErrRestoreUnsupported) {
			t.Fatalf("Restore reported the import-seam refusal instead of the missing manifest: %v", err)
		}
	})
}
