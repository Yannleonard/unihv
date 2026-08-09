// Package backup implements UniHV SCHEDULED VM BACKUPS (Lot 5B): point-in-time,
// crash/app-consistent backups of a VM's disks pushed to a pluggable storage
// backend (S3 / Azure Blob / SAN-NAS / local filesystem), with retention pruning
// and on-demand integrity verification. Restore is NOT implemented (see below): no
// provider can import a disk image yet, so the engine refuses rather than creating
// an empty VM and calling it a restore.
//
// A backup is composed from the SAME primitives the V2V/replication engines use:
//
//	BackupNow(vm) =
//	  0. resolve the AES-256 backup encryption key. There is NO plaintext mode: a
//	     backup with no key configured refuses to start, before any snapshot is
//	     taken and before any row is recorded (see ErrEncryptionKeyMissing),
//	  1. consistency snapshot on the source (quiesced via the guest agent when
//	     available; best-effort — a crash-consistent export still protects data),
//	  2. export each disk (provider.ExportVM) and convert to qcow2 (qemu-img),
//	  3. encrypt the artifact (AES-256-GCM, chunked) and upload it to the chosen
//	     storage backend under a keyed path vm/<vmId>/<timestamp>/<disk>.qcow2,
//	     alongside a manifest.json that carries the SHA-256 of the stored bytes AND
//	     of the plaintext qcow2,
//	  4. record a Backup row (vm, provider, backend, size, disks[]) ,
//	  5. drop the snapshot.
//
//	VerifyBackup(backupId) =
//	  re-read the stored artifact and check it against the manifest digests, so a
//	  truncated or corrupted upload is discovered on demand rather than during the
//	  incident it was taken for.
//
//	Restore(backupId, targetProvider) =
//	  REFUSED (ErrRestoreUnsupported). No provider in this tree exposes a
//	  disk-import seam, so the only VM this engine could create on the target is an
//	  EMPTY one; it used to do exactly that, sizing the disks from a temp file it
//	  then deleted. Restore now validates the backup, reads the manifest and fails
//	  naming the artifact key + digest so an operator can restore by hand. The seam
//	  (vprovider.ImportProvider) is wave V4 of docs/PLAN-LIVRAISON-2026-08-09.md.
//
// Every refusal this engine can produce carries a typed sentinel (the var block
// below), because a refusal the API cannot classify comes out as HTTP 500 and a
// capability gap reported as a server fault teaches an operator to ignore 500s. The
// sentinels split the failures by what the operator must DO about them:
//
//	ErrCapabilityMissing      the hypervisor cannot do this            -> 405
//	ErrDiskLayoutUnsupported  this VM's disks cannot be captured       -> 422
//	ErrRestoreUnsupported     no import seam exists on any provider    -> 422
//	ErrEncryptionKeyMissing   a required setting is absent             -> 409
//	ErrEncryptionKeyInvalid   that setting holds an unusable value     -> 409
//	ErrIntegrityMismatch      stored bytes != what the manifest says   -> 409
//	ErrBackupUnusable         the stored backup cannot be read back    -> 409
//	ErrNotFound               an id in the request names nothing       -> 404
//	ErrBackendUnavailable     the backend refused a write              -> 503
//
// The statuses live in api/errors.go (engineError); what is normative here is the
// KIND. Failures with no sentinel are deliberate: a failed database write, a full
// staging filesystem and a nil Recorder really are faults in this server, so they
// stay 500 — with their own sentence preserved, which is what separates them from
// the blanket "An internal error occurred." they used to share with the refusals.
//
// Scheduling mirrors server/internal/replication: one goroutine per enabled
// policy runs BackupNow on its interval, then prunes backups beyond
// retentionCount. The engine is concurrency-safe; durable definitions live in the
// store (the engine resumes enabled policies at boot).
package backup

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gtek-it/castor/server/internal/migrate"
	"github.com/gtek-it/castor/server/internal/storage"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// ProviderResolver resolves a provider id (satisfied by *vprovider.Registry).
type ProviderResolver interface {
	Get(id string) (vp.HypervisorProvider, bool)
}

// BackendResolver opens a storage backend (as an object store) by its registered
// id. The API layer satisfies this by loading the store.StorageBackend, opening
// the sealed secret, and building storage.New(...). Tests pass an in-memory impl.
type BackendResolver interface {
	// ObjectStore returns the data-plane store for backend id.
	ObjectStore(ctx context.Context, backendID string) (storage.ObjectStore, error)
}

// Recorder persists backup rows + policy run state. *store.Store satisfies it; a
// nil Recorder makes the engine in-memory only (tests).
type Recorder interface {
	RecordBackup(ctx context.Context, b *Record) error
	UpdateBackupResult(ctx context.Context, id, status string, sizeBytes int64, diskCount int, disksJSON, errMsg string) error
	ListPolicyBackups(ctx context.Context, policyID string) ([]*Record, error)
	DeleteBackupRow(ctx context.Context, id string) error
	GetBackupRecord(ctx context.Context, id string) (*Record, error)
	UpdatePolicyState(ctx context.Context, id, status, lastErr string, lastRunAt int64) error
}

// DiskArtifact is one stored disk image inside a backup.
type DiskArtifact struct {
	Key       string        `json:"key"`
	SizeBytes int64         `json:"sizeBytes"`
	Format    vp.DiskFormat `json:"format"`
	// Encrypted is true when the stored bytes are AES-256-GCM ciphertext (the
	// logical Format above still describes the plaintext, e.g. qcow2). Every
	// artifact written by this engine is encrypted; the field stays because
	// manifests written before encryption became mandatory carry false.
	Encrypted bool `json:"encrypted,omitempty"`
	// SHA256 is the hex digest of the bytes AS STORED in the backend (ciphertext
	// when Encrypted). VerifyBackup recomputes it WITHOUT needing the encryption
	// key, so a truncated or corrupted upload is caught on demand instead of being
	// discovered during the incident the backup was taken for.
	SHA256 string `json:"sha256,omitempty"`
	// PlainSHA256 is the hex digest of the plaintext qcow2 before encryption. SHA256
	// proves the backend returned the bytes we uploaded; this one proves the image
	// that comes OUT of the decryptor is the image that went in — the check a restore
	// must run once an import seam exists. It also survives key rotation, which
	// rewrites the ciphertext and therefore SHA256.
	PlainSHA256 string `json:"plainSha256,omitempty"`
}

// Record is the engine's view of a persisted backup (mirrors store.VMBackup).
type Record struct {
	ID         string         `json:"id"`
	VMID       string         `json:"vmId"`
	VMName     string         `json:"vmName,omitempty"`
	ProviderID string         `json:"providerId"`
	BackendID  string         `json:"backendId"`
	PolicyID   string         `json:"policyId,omitempty"`
	KeyPrefix  string         `json:"keyPrefix"`
	SizeBytes  int64          `json:"sizeBytes"`
	DiskCount  int            `json:"diskCount"`
	Disks      []DiskArtifact `json:"disks,omitempty"`
	GuestOS    string         `json:"guestOs,omitempty"`
	Firmware   vp.Firmware    `json:"firmware,omitempty"`
	Status     string         `json:"status"`
	Error      string         `json:"error,omitempty"`
	CreatedAt  int64          `json:"createdAt"`
}

// manifest is the JSON descriptor uploaded alongside the disk artifacts. It is the
// authoritative description of what was stored: Restore and VerifyBackup read it,
// and a backup whose manifest is missing or disk-less is treated as unusable rather
// than reconstructed from the database row.
type manifest struct {
	VMID     string         `json:"vmId"`
	VMName   string         `json:"vmName"`
	GuestOS  string         `json:"guestOs,omitempty"`
	Firmware vp.Firmware    `json:"firmware,omitempty"`
	Disks    []DiskArtifact `json:"disks"`
	// Encrypted is true when the disk artifacts are AES-256-GCM ciphertext (always,
	// for anything this engine writes today). The manifest itself stays plaintext:
	// it holds VM metadata and the artifact digests, which VerifyBackup must be able
	// to read without the encryption key.
	Encrypted bool  `json:"encrypted,omitempty"`
	CreatedAt int64 `json:"createdAt"`
}

const manifestKey = "manifest.json"

// SettingBackupEncryptionKey is the settings key the API/config layer MUST provide
// so the engine can encrypt artifacts. Its value is a 32-byte AES-256 key encoded
// as 64 hex characters or standard base64 (see ParseEncryptionKey), stored sealed
// under CASTOR_SECRET_KEY and handed to Engine.SetEncryptionKey at boot. It is
// declared here, next to the code that refuses without it, so the error message
// and the settings row cannot drift apart.
const SettingBackupEncryptionKey = "backup.encryption_key"

// aes256KeyLen is the only accepted key length (AES-256).
const aes256KeyLen = 32

var (
	// ErrEncryptionKeyMissing is returned by BackupNow when no encryption key is
	// configured. The engine has NO plaintext fallback: pushing an unencrypted
	// qcow2 to S3/Azure/NFS is the failure this refusal exists to prevent, and a
	// client under HDS/PCI DSS/NIS2 cannot accept it. Callers should surface this
	// as a configuration error naming SettingBackupEncryptionKey, not as a
	// transient backup failure.
	ErrEncryptionKeyMissing = errors.New("backup: refusing to run: no backup encryption key is configured, the artifact would be stored in plaintext")

	// ErrRestoreUnsupported is returned by Restore. No provider exposes a
	// disk-import seam yet (vprovider.ImportProvider, wave V4), so this engine
	// cannot place the backed-up bytes on a target. It refuses instead of creating
	// an empty VM and calling that a restore.
	ErrRestoreUnsupported = errors.New("backup: restore cannot import disk data: no target provider exposes a disk-import seam")

	// ErrIntegrityMismatch is returned by VerifyBackup when a stored artifact does
	// not match the digest recorded in its manifest.
	ErrIntegrityMismatch = errors.New("backup: artifact integrity check failed")

	// The six sentinels below exist for ONE reason: every refusal this engine can
	// produce must reach the operator carrying its own kind. They were bare
	// fmt.Errorf strings, which api.engineError could not recognise, so a VM the
	// engine deliberately declined to back up came out of the API as
	// 500 "An internal error occurred." — the one answer that teaches an operator to
	// ignore the message and file the wrong bug. Callers branch on them with
	// errors.Is; the sentence wrapped around each one names the provider, the VM or
	// the artifact and is what actually reaches the wire.

	// ErrCapabilityMissing means the hypervisor named in the request does not
	// advertise a capability this operation requires: CapExport on the source of a
	// backup (nothing to stream), CapGetVM to establish how many disks that source
	// has, CapCreateVM on the target of a restore. Neither the request nor the server
	// is wrong — that hypervisor cannot do this — which is the same claim
	// vprovider.ErrUnsupported makes, so it takes the same answer (405).
	ErrCapabilityMissing = errors.New("backup: the hypervisor does not support this operation")

	// ErrDiskLayoutUnsupported is returned by BackupNow when the VM does not have
	// EXACTLY one disk — the multi-disk refusal, plus the VM whose provider reports
	// no disks at all. ExportVM yields ONE image stream, so either case would be
	// recorded "completed" while covering something other than the whole VM, and the
	// loss would surface at restore time. It is a property of the VM in the request,
	// not of the hypervisor — the same provider backs up a single-disk VM correctly —
	// so it is a 422 and not a 405: telling the operator to change hypervisor would be
	// false advice. A multi-disk export container is wave V4 of
	// docs/PLAN-LIVRAISON-2026-08-09.md.
	ErrDiskLayoutUnsupported = errors.New("backup: this VM's disk layout cannot be backed up: the export pipeline yields a single image stream")

	// ErrBackendUnavailable means the storage backend could not be opened, or refused
	// a WRITE (PutObject). It is deliberately limited to those two: nothing was
	// stored, so "the backend did not accept it, try again once it is back" is
	// unambiguously true, which is what a 503 promises. Read failures do NOT use it
	// (see ErrBackupUnusable). It wraps the underlying error with %w so a caller can
	// still see an unknown-backend-id underneath and answer 404 instead.
	ErrBackendUnavailable = errors.New("backup: the storage backend is unavailable")

	// ErrBackupUnusable means the backup row exists but what is in the backend cannot
	// be used: it is not in a completed state, its manifest is missing/unparseable/
	// disk-less, or the artifact the manifest points at cannot be read back.
	//
	// It is NOT ErrBackendUnavailable even though a backend outage is one possible
	// cause, because storage.ObjectStore returns untyped errors and this engine
	// genuinely cannot tell "the object was deleted or was never written" from "the
	// bucket is unreachable right now". A 503 would promise that waiting fixes a
	// deleted object; the 409 this maps to promises nothing and the wrapped sentence
	// carries the backend's own words ("connection refused", "NoSuchKey") so the
	// operator can tell the two apart themselves.
	ErrBackupUnusable = errors.New("backup: the stored backup cannot be used")

	// ErrNotFound means an id in the request names nothing this engine knows: a
	// backup policy, a source hypervisor, a restore target. Reachable mostly as
	// defence in depth — the API handlers resolve those ids first — but a 500 for a
	// stale id in a bookmarked URL is exactly the misdirection this set removes.
	ErrNotFound = errors.New("backup: not found")

	// ErrEncryptionKeyInvalid is the twin of ErrEncryptionKeyMissing for a key that IS
	// present but unusable: wrong length, or a settings value that decodes to neither
	// 64 hex characters nor 32 base64 bytes. Same answer as missing (409
	// not_configured naming SettingBackupEncryptionKey), because the operator's next
	// action is identical: fix the setting. It is a separate sentinel so the message
	// can say "invalid" rather than "missing", which sends someone hunting an empty
	// row that is not empty.
	ErrEncryptionKeyInvalid = errors.New("backup: the configured encryption key is not usable")
)

// Policy is the engine's scheduled-backup definition (mirrors store.VMBackupPolicy).
type Policy struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ProviderID      string `json:"providerId"`
	VMID            string `json:"vmId"`
	BackendID       string `json:"backendId"`
	IntervalSeconds int    `json:"intervalSeconds"`
	RetentionCount  int    `json:"retentionCount"`
	Enabled         bool   `json:"enabled"`
}

// IDGen mints new backup ids (the store's NewUUID, injected to avoid an import).
type IDGen func() string

// job is the per-policy runtime state guarded by the engine mutex.
type job struct {
	policy Policy
	cancel context.CancelFunc
	runMu  sync.Mutex // serializes runs of ONE policy (manual vs. tick)
}

// Engine schedules + runs VM backups across a provider registry + storage backends.
type Engine struct {
	reg      ProviderResolver
	backends BackendResolver
	rec      Recorder
	conv     migrate.Converter
	newID    IDGen
	now      func() time.Time
	encKey   []byte // REQUIRED default AES-256 backup encryption key (see SetEncryptionKey)

	mu      sync.RWMutex
	jobs    map[string]*job
	running bool
}

// New builds an Engine. conv nil -> qemu-img converter (passthrough fallback).
// newID nil -> a time-based fallback id generator (tests). rec may be nil.
func New(reg ProviderResolver, backends BackendResolver, rec Recorder, conv migrate.Converter, newID IDGen) *Engine {
	if conv == nil {
		conv = migrate.QemuImgConverter{}
	}
	if newID == nil {
		var seq int64
		newID = func() string { seq++; return fmt.Sprintf("bkp-%d-%d", time.Now().UnixNano(), seq) }
	}
	return &Engine{
		reg: reg, backends: backends, rec: rec, conv: conv, newID: newID,
		now:  func() time.Time { return time.Now().UTC() },
		jobs: map[string]*job{},
	}
}

// Start marks the engine running (policies Upserted with Enabled=true schedule).
func (e *Engine) Start() {
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
}

// Stop halts all policy schedulers.
func (e *Engine) Stop() {
	e.mu.Lock()
	e.running = false
	for _, j := range e.jobs {
		if j.cancel != nil {
			j.cancel()
			j.cancel = nil
		}
	}
	e.mu.Unlock()
}

// Upsert registers/updates a policy; (re)schedules it if enabled and running.
func (e *Engine) Upsert(p Policy) {
	e.mu.Lock()
	j, ok := e.jobs[p.ID]
	if !ok {
		j = &job{}
		e.jobs[p.ID] = j
	}
	j.policy = p
	if j.cancel != nil {
		j.cancel()
		j.cancel = nil
	}
	if e.running && p.Enabled {
		e.scheduleLocked(p.ID, j)
	}
	e.mu.Unlock()
}

// Remove stops + forgets a policy (durable deletion is the caller's job).
func (e *Engine) Remove(id string) {
	e.mu.Lock()
	if j, ok := e.jobs[id]; ok {
		if j.cancel != nil {
			j.cancel()
		}
		delete(e.jobs, id)
	}
	e.mu.Unlock()
}

// scheduleLocked launches the per-policy ticker goroutine. Caller holds e.mu.
func (e *Engine) scheduleLocked(id string, j *job) {
	interval := time.Duration(j.policy.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cctx, ccancel := context.WithTimeout(ctx, 2*time.Hour)
				_ = e.runPolicy(cctx, id)
				ccancel()
			}
		}
	}()
}

// RunPolicyNow triggers a policy's backup immediately (the scheduled flow:
// BackupNow + retention prune + state persistence). Blocks until done.
func (e *Engine) RunPolicyNow(ctx context.Context, id string) error {
	return e.runPolicy(ctx, id)
}

// runPolicy runs one scheduled backup for a policy and prunes old backups.
func (e *Engine) runPolicy(ctx context.Context, id string) error {
	e.mu.RLock()
	j, ok := e.jobs[id]
	e.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: unknown backup policy %q", ErrNotFound, id)
	}
	j.runMu.Lock()
	defer j.runMu.Unlock()
	pol := j.policy

	e.persistPolicy(ctx, id, "running", "", 0)
	rec, err := e.BackupNow(ctx, BackupRequest{
		ProviderID: pol.ProviderID, VMID: pol.VMID, BackendID: pol.BackendID, PolicyID: pol.ID,
	})
	if err != nil {
		e.persistPolicy(ctx, id, "error", err.Error(), 0)
		return err
	}
	// Retention prune: drop completed backups beyond RetentionCount (oldest first).
	if err := e.pruneRetention(ctx, pol.ID, pol.RetentionCount); err != nil {
		// Non-fatal: the backup succeeded; record the prune warning.
		e.persistPolicy(ctx, id, "idle", "retention prune warning: "+err.Error(), rec.CreatedAt)
		return nil
	}
	e.persistPolicy(ctx, id, "idle", "", rec.CreatedAt)
	return nil
}

// pruneRetention deletes a policy's completed backups beyond keep (keeping the
// newest keep). keep<=0 disables pruning.
func (e *Engine) pruneRetention(ctx context.Context, policyID string, keep int) error {
	if e.rec == nil || keep <= 0 {
		return nil
	}
	rows, err := e.rec.ListPolicyBackups(ctx, policyID) // oldest first
	if err != nil {
		return err
	}
	if len(rows) <= keep {
		return nil
	}
	excess := rows[:len(rows)-keep]
	var firstErr error
	for _, r := range excess {
		if err := e.deleteBackupArtifactsAndRow(ctx, r); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// BackupRequest parameterizes a one-shot backup.
type BackupRequest struct {
	ProviderID string
	VMID       string
	BackendID  string
	PolicyID   string // empty for ad-hoc backups
	// EncryptKey overrides the engine default for this one backup (32 bytes,
	// AES-256). When nil the engine default installed by SetEncryptionKey is used.
	// When NEITHER is set the backup does not run: see ErrEncryptionKeyMissing.
	EncryptKey []byte
}

// BackupNow performs a single backup: snapshot -> export+convert -> upload ->
// record -> drop snapshot. Returns the completed Record.
func (e *Engine) BackupNow(ctx context.Context, req BackupRequest) (*Record, error) {
	// Resolve the encryption key BEFORE anything observable happens. A backup with
	// no key would push a plaintext qcow2 to S3/Azure/NFS, so it must not start at
	// all: no snapshot on the source, no "pending" row in the store, no object in
	// the backend. Failing here is the whole point — the previous code silently
	// fell back to plaintext because no caller ever supplied a key.
	encKey, err := e.resolveEncryptionKey(req.EncryptKey)
	if err != nil {
		return nil, err
	}
	src, ok := e.reg.Get(req.ProviderID)
	if !ok {
		return nil, fmt.Errorf("%w: unknown hypervisor %q", ErrNotFound, req.ProviderID)
	}
	if !src.Capabilities().Has(vp.CapExport) {
		return nil, fmt.Errorf("%w: hypervisor %q (%s) cannot export disk images (no CapExport), so there is nothing to back up",
			ErrCapabilityMissing, req.ProviderID, src.Kind())
	}
	objs, err := e.backends.ObjectStore(ctx, req.BackendID)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open storage backend %q: %w", ErrBackendUnavailable, req.BackendID, err)
	}

	// Resolve VM metadata (name, disk count, firmware) for the manifest.
	//
	// This read is NOT best-effort, because diskCount decides whether the backup is
	// honest at all: the multi-disk guard below is the only thing standing between a
	// four-disk VM and a "completed" backup holding one of its disks. The old code
	// swallowed derr and left diskCount at its literal 1, which published an
	// unmeasured value as if the VM had been inspected — a GetVM that timed out and a
	// genuinely single-disk VM were indistinguishable, and only the second one is
	// safe to back up. Both the missing capability and the failed call are refusals.
	if !src.Capabilities().Has(vp.CapGetVM) {
		return nil, fmt.Errorf("%w: hypervisor %q (%s) cannot describe VM %q (no CapGetVM), so the number of disks to back up is unknown",
			ErrCapabilityMissing, req.ProviderID, src.Kind(), req.VMID)
	}
	d, derr := src.GetVM(ctx, req.VMID)
	if derr != nil {
		// Returned unwrapped in kind (the provider sentinel survives %w) so the API
		// layer answers 404 for a VM that is gone and 503 for a hypervisor that is
		// unreachable, instead of one flat status for both.
		return nil, fmt.Errorf("backup: cannot read VM %q on hypervisor %q before backing it up: %w", req.VMID, req.ProviderID, derr)
	}
	if d == nil {
		return nil, fmt.Errorf("%w: hypervisor %q returned no description for VM %q", ErrNotFound, req.ProviderID, req.VMID)
	}
	vmName, guestOS, firmware := d.Name, d.GuestOS, d.Firmware
	diskCount := len(d.Disks)

	// Zero disks is not "one disk" either. The provider either described a VM with
	// nothing to back up, or did not populate Disks at all; in both cases the export
	// below would produce an artifact nobody can match against a disk layout, and
	// recording it "completed" is the same lie as dropping disks 2..N.
	if diskCount == 0 {
		return nil, fmt.Errorf("%w: hypervisor %q reports no disks for VM %q, so there is nothing to back up (or its inventory does not describe disks)",
			ErrDiskLayoutUnsupported, req.ProviderID, req.VMID)
	}
	// ExportVM yields ONE image stream, so a multi-disk VM would be recorded as a
	// completed one-disk backup and the other disks would be silently absent at
	// restore time. Refuse instead: a multi-disk export container is wave V4.
	if diskCount > 1 {
		return nil, fmt.Errorf("%w: VM %q has %d disks, so backing it up would silently drop %d of them",
			ErrDiskLayoutUnsupported, req.VMID, diskCount, diskCount-1)
	}

	ts := e.now()
	id := e.newID()
	// The prefix carries the backup id, not just the timestamp: two backups of the
	// same VM in the same second (a manual run racing a tick, or a retention test)
	// would otherwise share a prefix, overwrite each other's disk-0.qcow2, and then
	// pruning the older row would delete the newer row's only artifact.
	keyPrefix := fmt.Sprintf("vm/%s/%d-%s/", req.VMID, ts.Unix(), id)

	rec := &Record{
		ID: id, VMID: req.VMID, VMName: vmName, ProviderID: req.ProviderID,
		BackendID: req.BackendID, PolicyID: req.PolicyID, KeyPrefix: keyPrefix,
		GuestOS: guestOS, Firmware: firmware, Status: "pending", CreatedAt: ts.Unix(),
	}
	if e.rec != nil {
		// Deliberately NOT given a sentinel: a failed INSERT into UniHV's own database
		// is a fault in this server, and 500 is the true answer. The sentence still
		// reaches the operator (writeEngineError preserves it) and the request id is
		// logged with it, which is what distinguishes a qualified 500 from the blanket
		// one this wave removed.
		if err := e.rec.RecordBackup(ctx, rec); err != nil {
			return nil, fmt.Errorf("backup: record: %w", err)
		}
	}

	// --- step 1: consistency snapshot (quiesce via guest agent when available) ---
	snapName := fmt.Sprintf("unihv-backup-%d", ts.Unix())
	snapTaken := false
	if src.Capabilities().Has(vp.CapSnapshot) {
		quiesce := src.Capabilities().Has(vp.CapGuestAgent)
		if _, serr := src.Snapshot(ctx, req.VMID, vp.SnapshotOptions{
			Name: snapName, Description: "UniHV backup consistency point", Quiesce: quiesce,
		}); serr == nil {
			snapTaken = true
		}
		// A failed snapshot is non-fatal (crash-consistent export still protects data).
	}

	// --- steps 2-3: export the disk -> convert to qcow2 -> encrypt -> upload ---
	disks, total, err := e.exportAndUpload(ctx, src, objs, req.VMID, keyPrefix, encKey)

	// --- step 5: drop the snapshot (best-effort) ---
	if snapTaken {
		if snaps, lerr := src.ListSnapshots(ctx, req.VMID); lerr == nil {
			for _, s := range snaps {
				if s.Name == snapName {
					_ = e.dropSnapshot(ctx, src, req.VMID, s.ID)
				}
			}
		}
	}

	if err != nil {
		rec.Status = "error"
		rec.Error = err.Error()
		if e.rec != nil {
			_ = e.rec.UpdateBackupResult(ctx, id, "error", 0, 0, "", err.Error())
		}
		return rec, err
	}

	// --- step 4: write the manifest + finalize the record ---
	// Encrypted is unconditionally true: exportAndUpload cannot have returned without
	// a 32-byte key (resolveEncryptionKey gated it above, and exportAndUpload
	// re-checks). The manifest itself stays plaintext — it holds VM metadata and the
	// artifact digests, which Restore/VerifyBackup must read without the key.
	man := manifest{VMID: req.VMID, VMName: vmName, GuestOS: guestOS, Firmware: firmware, Disks: disks, Encrypted: true, CreatedAt: ts.Unix()}
	manBytes, _ := json.Marshal(man)
	if _, perr := objs.PutObject(ctx, keyPrefix+manifestKey, byteReader(manBytes), int64(len(manBytes))); perr != nil {
		rec.Status = "error"
		rec.Error = "upload manifest: " + perr.Error()
		if e.rec != nil {
			_ = e.rec.UpdateBackupResult(ctx, id, "error", 0, 0, "", rec.Error)
		}
		// A write the backend refused: nothing was stored, so ErrBackendUnavailable's
		// "come back when the backend is up" is true here (unlike a failed READ, see
		// ErrBackupUnusable). Without a manifest the disk artifact above is already
		// unusable, which is why this is a hard error and the row is finalized "error".
		return rec, fmt.Errorf("%w: cannot store %s under %q: %w", ErrBackendUnavailable, manifestKey, keyPrefix, perr)
	}

	rec.Disks = disks
	rec.DiskCount = len(disks)
	rec.SizeBytes = total
	rec.Status = "completed"
	disksJSON, _ := json.Marshal(disks)
	if e.rec != nil {
		if err := e.rec.UpdateBackupResult(ctx, id, "completed", total, len(disks), string(disksJSON), ""); err != nil {
			return rec, fmt.Errorf("backup: finalize record: %w", err)
		}
	}
	return rec, nil
}

// exportAndUpload exports the disk, converts it to qcow2, encrypts it, and uploads
// it. The stream is staged to a temp file so the upload has a known content length
// (Azure) and so qemu-img (which needs seekable files) can run. The staged qcow2 is
// then encrypted (AES-256-GCM, chunked) into a second temp file, which is what
// reaches the backend — the artifact at rest is always ciphertext. Both temp files
// are hashed in the same pass that writes the ciphertext, so the returned artifact
// carries the digest of the stored bytes and of the plaintext image at no extra I/O.
func (e *Engine) exportAndUpload(ctx context.Context, src vp.HypervisorProvider, objs storage.ObjectStore, vmID, keyPrefix string, encKey []byte) ([]DiskArtifact, int64, error) {
	// BackupNow already gated this through resolveEncryptionKey; re-check so that no
	// future caller of this unexported helper can slip a plaintext artifact past it.
	if len(encKey) != aes256KeyLen {
		return nil, 0, fmt.Errorf("backup: internal: exportAndUpload requires a %d-byte key, got %d", aes256KeyLen, len(encKey))
	}
	srcFmt := nativeFormat(src.Kind())
	// No sentinel: the provider's own error is what matters here, and it carries its
	// own kind (vprovider.ErrUnsupported/ErrNotFound, an unreachable Hyper-V agent).
	// Wrapping it in a backup sentinel would REPLACE that classification with a
	// coarser one — the API layer already maps these to 405/404/503 through
	// vmProviderError once engineError declines them.
	rc, info, err := src.ExportVM(ctx, vmID, srcFmt)
	if err != nil {
		return nil, 0, fmt.Errorf("export: %w", err)
	}
	defer func() { _ = rc.Close() }()
	if info != nil && info.Format != "" {
		srcFmt = info.Format
	}

	// Convert the export stream to qcow2 and stage it to a temp file.
	//
	// The staging failures below (temp file, conversion, close, reopen, encrypt) stay
	// unclassified on purpose: they are faults in THIS server's workspace — a full
	// /tmp, a missing qemu-img in the image, a broken disk — and 500 with the sentence
	// preserved is the honest answer. Nothing the caller sends and no hypervisor
	// setting changes them.
	tmp, err := os.CreateTemp("", "unihv-backup-*.qcow2")
	if err != nil {
		return nil, 0, fmt.Errorf("stage: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, cerr := e.conv.Convert(ctx, rc, tmp, srcFmt, vp.DiskQcow2); cerr != nil {
		_ = tmp.Close()
		return nil, 0, fmt.Errorf("convert: %w", cerr)
	}
	if err := tmp.Close(); err != nil {
		return nil, 0, fmt.Errorf("stage close: %w", err)
	}

	// Encrypt the staged artifact at rest (P0: never push plaintext qcow2 to
	// S3/Azure/NFS). encryptFile produces a ciphertext temp file whose size becomes
	// the upload's content length, and returns the SHA-256 of both the plaintext it
	// read and the ciphertext it wrote — computed in the copy that was happening
	// anyway, so integrity costs no extra pass over the image.
	encPath, encSize, plainSHA, cipherSHA, encErr := encryptFile(tmpPath, encKey)
	if encErr != nil {
		return nil, 0, fmt.Errorf("encrypt: %w", encErr)
	}
	defer os.Remove(encPath)

	f, err := os.Open(encPath)
	if err != nil {
		return nil, 0, fmt.Errorf("stage open: %w", err)
	}
	defer func() { _ = f.Close() }()

	// The export pipeline yields ONE image stream; store it as disk-0. BackupNow
	// refuses multi-disk VMs outright rather than recording this single artifact as
	// if it covered all of them.
	key := keyPrefix + "disk-0.qcow2"
	n, perr := objs.PutObject(ctx, key, f, encSize)
	if perr != nil {
		return nil, 0, fmt.Errorf("%w: cannot store artifact %q: %w", ErrBackendUnavailable, key, perr)
	}
	// A backend that reports fewer bytes than we staged stored a truncated artifact.
	// Recording that as a completed backup is precisely the failure mode this engine
	// must never produce, so it is a hard error and the row is finalized as "error".
	// It carries ErrIntegrityMismatch rather than ErrBackendUnavailable: the backend
	// answered, and what it holds now does not match what was sent — the same claim
	// VerifyBackup makes about a corrupted object, and the same 409.
	if n != encSize {
		return nil, 0, fmt.Errorf("%w: upload of %q was truncated: backend stored %d of %d bytes", ErrIntegrityMismatch, key, n, encSize)
	}
	disks := []DiskArtifact{{
		Key: key, SizeBytes: n, Format: vp.DiskQcow2, Encrypted: true,
		SHA256: cipherSHA, PlainSHA256: plainSHA,
	}}
	return disks, n, nil
}

// dropSnapshot removes a snapshot best-effort (providers expose deletion via the
// extended SnapshotManager; absent that, the snapshot is left for the operator).
func (e *Engine) dropSnapshot(ctx context.Context, src vp.HypervisorProvider, vmID, snapID string) error {
	if sm, ok := src.(interface {
		DeleteSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error)
	}); ok {
		_, err := sm.DeleteSnapshot(ctx, vmID, snapID)
		return err
	}
	return nil
}

// RestoreRequest parameterizes a restore. TargetHostID, TargetName and
// PowerOnAfter describe the VM Restore WOULD create; they are carried so the API
// surface does not have to change when the import seam lands, and are not consumed
// today because Restore refuses before creating anything (ErrRestoreUnsupported).
type RestoreRequest struct {
	BackupID         string
	TargetProviderID string
	TargetHostID     string
	TargetName       string // would default to "<vmName>-restored"
	PowerOnAfter     bool
}

// Restore is REFUSED. Restoring a backup means writing the backed-up bytes onto the
// target hypervisor's storage, and no provider in this tree exposes a seam that can
// do it (see vprovider.ImportProvider, wave V4). The previous implementation hid
// that: it downloaded the artifact, converted it to a temp file, read the file's
// SIZE, deleted the file, and created a VM with a hardcoded 2 vCPU / 4096 MB and
// disks sized from that number — an empty VM, reported to the operator as a
// successful restore, discovered during the incident the backup existed for.
//
// Restore now validates everything it can cheaply validate (record, status, target
// provider, backend, manifest, artifact presence) so the operator learns about a
// broken backup here rather than later, then fails with ErrRestoreUnsupported
// naming the artifact key and its SHA-256 so the image can be recovered by hand.
// Use VerifyBackup to prove the artifact is intact before relying on it.
//
// It never creates, powers on, or otherwise touches a VM on the target.
func (e *Engine) Restore(ctx context.Context, req RestoreRequest) (string, error) {
	if e.rec == nil {
		// Unclassified 500 by design: the server always builds the engine with a
		// Recorder (api.Server.backupEng), so a nil one is a wiring bug in this
		// process, not something an operator can act on.
		return "", fmt.Errorf("backup: restore requires a persistence layer")
	}
	rec, err := e.rec.GetBackupRecord(ctx, req.BackupID)
	if err != nil {
		// Returned unwrapped so store.ErrNotFound survives to the API layer's 404.
		return "", err
	}
	if rec.Status != "completed" {
		return "", fmt.Errorf("%w: backup %q is %s, not completed", ErrBackupUnusable, req.BackupID, rec.Status)
	}
	tgt, ok := e.reg.Get(req.TargetProviderID)
	if !ok {
		return "", fmt.Errorf("%w: unknown target hypervisor %q", ErrNotFound, req.TargetProviderID)
	}
	if !tgt.Capabilities().Has(vp.CapCreateVM) {
		return "", fmt.Errorf("%w: target hypervisor %q (%s) cannot create VMs (no CapCreateVM)",
			ErrCapabilityMissing, req.TargetProviderID, tgt.Kind())
	}
	objs, err := e.backends.ObjectStore(ctx, rec.BackendID)
	if err != nil {
		return "", fmt.Errorf("%w: cannot open storage backend %q: %w", ErrBackendUnavailable, rec.BackendID, err)
	}
	man, err := e.readManifest(ctx, objs, rec)
	if err != nil {
		return "", err
	}
	art := man.Disks[0]
	// Confirm the artifact is actually addressable on the backend before reporting a
	// recovery path that names it — a manifest pointing at a deleted object is a
	// separate, worse problem and the operator must hear about that one instead.
	ar, aerr := objs.GetObject(ctx, art.Key)
	if aerr != nil {
		return "", fmt.Errorf("%w: backup %q manifest references artifact %q which the backend cannot serve: %w",
			ErrBackupUnusable, req.BackupID, art.Key, aerr)
	}
	_ = ar.Close()

	digest := art.SHA256
	if digest == "" {
		digest = "none recorded (artifact predates integrity digests)"
	}
	recovery := "qemu-img convert the qcow2 onto the target"
	if art.Encrypted || man.Encrypted {
		recovery = "decrypt it with the " + SettingBackupEncryptionKey + " key (AES-256-GCM, UNIHBK1 framing), then qemu-img convert the qcow2 onto the target"
	}
	return "", fmt.Errorf("%w: target provider %q (%s) cannot import a disk image. The backup itself is present on backend %q: artifact %q, %d bytes, sha256 %s — recover it by hand: %s",
		ErrRestoreUnsupported, req.TargetProviderID, tgt.Kind(), rec.BackendID, art.Key, art.SizeBytes, digest, recovery)
}

// readManifest loads and parses a backup's manifest.json. A manifest that is
// missing, unparseable or disk-less is a hard ErrBackupUnusable: the previous code
// silently fell back to the database row's disk list, which meant a backup whose
// manifest had never been written still looked restorable.
func (e *Engine) readManifest(ctx context.Context, objs storage.ObjectStore, rec *Record) (manifest, error) {
	var man manifest
	mr, merr := objs.GetObject(ctx, rec.KeyPrefix+manifestKey)
	if merr != nil {
		return man, fmt.Errorf("%w: backup %q has no readable %s under %q: %w", ErrBackupUnusable, rec.ID, manifestKey, rec.KeyPrefix, merr)
	}
	mb, rerr := io.ReadAll(mr)
	_ = mr.Close()
	if rerr != nil {
		return man, fmt.Errorf("%w: cannot read %s for backup %q: %w", ErrBackupUnusable, manifestKey, rec.ID, rerr)
	}
	if uerr := json.Unmarshal(mb, &man); uerr != nil {
		return man, fmt.Errorf("%w: %s for backup %q is not valid JSON: %w", ErrBackupUnusable, manifestKey, rec.ID, uerr)
	}
	if len(man.Disks) == 0 {
		return man, fmt.Errorf("%w: backup %q has no disk artifacts", ErrBackupUnusable, rec.ID)
	}
	return man, nil
}

// VerifyBackup re-reads a backup's stored artifact and checks it against the
// digests recorded in its manifest. This is the integrity gate a restore would run;
// it is exported so an operator can prove a backup is usable BEFORE the incident
// instead of discovering a truncated upload during it.
//
// With key nil it verifies the stored bytes against DiskArtifact.SHA256, which needs
// no secret and catches a truncated or corrupted upload — including a ciphertext cut
// on a GCM frame boundary, which decrypts without an authentication error. With the
// AES-256 key it additionally decrypts the stream and checks PlainSHA256, proving the
// key on file still yields the image that was captured.
//
// A backup written before digests existed cannot be verified; that is reported as
// an error rather than passing silently.
func (e *Engine) VerifyBackup(ctx context.Context, backupID string, key []byte) error {
	if e.rec == nil {
		// See Restore: a nil Recorder is a wiring bug in this process, so it stays an
		// unclassified 500 rather than being dressed up as an operator-fixable refusal.
		return fmt.Errorf("backup: verify requires a persistence layer")
	}
	rec, err := e.rec.GetBackupRecord(ctx, backupID)
	if err != nil {
		return err
	}
	objs, err := e.backends.ObjectStore(ctx, rec.BackendID)
	if err != nil {
		return fmt.Errorf("%w: cannot open storage backend %q: %w", ErrBackendUnavailable, rec.BackendID, err)
	}
	man, err := e.readManifest(ctx, objs, rec)
	if err != nil {
		return err
	}
	for _, art := range man.Disks {
		if art.SHA256 == "" {
			return fmt.Errorf("%w: artifact %q carries no sha256 (written before integrity digests existed); it cannot be verified", ErrIntegrityMismatch, art.Key)
		}
		if err := e.verifyArtifact(ctx, objs, art, key); err != nil {
			return err
		}
	}
	return nil
}

// verifyArtifact streams one artifact and compares its digests to the manifest.
func (e *Engine) verifyArtifact(ctx context.Context, objs storage.ObjectStore, art DiskArtifact, key []byte) error {
	rc, err := objs.GetObject(ctx, art.Key)
	if err != nil {
		return fmt.Errorf("%w: cannot download artifact %q for verification: %w", ErrBackupUnusable, art.Key, err)
	}
	defer func() { _ = rc.Close() }()

	// Hash the stored bytes as they stream past; when a key is supplied the same
	// stream is decrypted on the way through, so both digests cost one download.
	cipherHash := sha256.New()
	var stored io.Reader = io.TeeReader(rc, cipherHash)
	plainHash := sha256.New()
	verifyPlain := len(key) > 0 && art.Encrypted && art.PlainSHA256 != ""
	var sink io.Writer = io.Discard
	src := stored
	if verifyPlain {
		dec, derr := decryptStream(key, stored)
		if derr != nil {
			// Only reachable for a key of the wrong length, which is a configuration
			// answer, not a statement about the artifact.
			return fmt.Errorf("%w: cannot set up decryption for %q: %w", ErrEncryptionKeyInvalid, art.Key, derr)
		}
		src = dec
		sink = plainHash
	}
	n, cerr := io.Copy(sink, src)
	if cerr != nil {
		// This one error covers two causes that cannot be told apart here: the backend
		// stopped serving mid-stream, or (when verifyPlain) a GCM frame failed
		// authentication because the object is corrupted or the installed key is not
		// the one it was written with. Both mean "this backup did not verify", which is
		// what ErrBackupUnusable claims; the wrapped sentence names which one it was.
		return fmt.Errorf("%w: artifact %q could not be read back in full: %w", ErrBackupUnusable, art.Key, cerr)
	}
	if !verifyPlain && n != art.SizeBytes {
		return fmt.Errorf("%w: artifact %q is %d bytes, manifest records %d", ErrIntegrityMismatch, art.Key, n, art.SizeBytes)
	}
	if got := hex.EncodeToString(cipherHash.Sum(nil)); got != art.SHA256 {
		return fmt.Errorf("%w: artifact %q sha256 is %s, manifest records %s", ErrIntegrityMismatch, art.Key, got, art.SHA256)
	}
	if verifyPlain {
		if got := hex.EncodeToString(plainHash.Sum(nil)); got != art.PlainSHA256 {
			return fmt.Errorf("%w: artifact %q decrypts to plaintext sha256 %s, manifest records %s", ErrIntegrityMismatch, art.Key, got, art.PlainSHA256)
		}
	}
	return nil
}

// DeleteBackup removes a backup's artifacts from the backend AND its row.
func (e *Engine) DeleteBackup(ctx context.Context, id string) error {
	if e.rec == nil {
		// See Restore: a wiring bug in this process, deliberately left as a 500.
		return fmt.Errorf("backup: delete requires a persistence layer")
	}
	rec, err := e.rec.GetBackupRecord(ctx, id)
	if err != nil {
		return err
	}
	return e.deleteBackupArtifactsAndRow(ctx, rec)
}

// deleteBackupArtifactsAndRow deletes every artifact under the backup's key prefix
// (best-effort) then removes the row.
func (e *Engine) deleteBackupArtifactsAndRow(ctx context.Context, rec *Record) error {
	if objs, err := e.backends.ObjectStore(ctx, rec.BackendID); err == nil {
		if list, lerr := objs.ListObjects(ctx, rec.KeyPrefix); lerr == nil {
			for _, o := range list {
				_ = objs.DeleteObject(ctx, o.Key)
			}
		} else {
			// Fall back to the known keys from the record.
			for _, d := range rec.Disks {
				_ = objs.DeleteObject(ctx, d.Key)
			}
			_ = objs.DeleteObject(ctx, rec.KeyPrefix+manifestKey)
		}
	}
	if e.rec != nil {
		return e.rec.DeleteBackupRow(ctx, rec.ID)
	}
	return nil
}

func (e *Engine) persistPolicy(ctx context.Context, id, status, lastErr string, lastRunAt int64) {
	if e.rec == nil {
		return
	}
	_ = e.rec.UpdatePolicyState(ctx, id, status, lastErr, lastRunAt)
}

// nativeFormat returns a hypervisor family's native disk format (matches migrate).
func nativeFormat(k vp.HypervisorKind) vp.DiskFormat {
	switch k {
	case vp.KindVMware:
		return vp.DiskVMDK
	case vp.KindHyperV:
		return vp.DiskVHDX
	case vp.KindKVM, vp.KindXen:
		return vp.DiskQcow2
	default:
		return vp.DiskRaw
	}
}

// byteReader wraps a byte slice as an io.Reader.
func byteReader(b []byte) io.Reader { return &sliceReader{b: b} }

type sliceReader struct {
	b   []byte
	off int
}

func (s *sliceReader) Read(p []byte) (int, error) {
	if s.off >= len(s.b) {
		return 0, io.EOF
	}
	n := copy(p, s.b[s.off:])
	s.off += n
	return n, nil
}

// --- at-rest encryption for backup artifacts (P0) ---
//
// Backup artifacts (qcow2 disk images) MUST NOT be pushed to S3/Azure/NFS in
// plaintext, so encryption is not optional: exportAndUpload encrypts every staged
// artifact with AES-256-GCM before upload, and BackupNow refuses to run at all when
// no key is configured. The format is a simple framed stream:
//
//	magic("UNIHBK1\n") { frame: uint32 BE len || nonce(12) || ciphertext || tag(16) }*
//
// Each 64KB plaintext chunk gets a fresh random nonce + its own GCM tag, so the
// stream is integrity-protected end-to-end. The manifest stays plaintext (it holds
// only VM metadata: name/guestOS/firmware/disk keys plus the artifact digests, all
// of which VerifyBackup must read without the key); it records `encrypted:true`.
// The encrypt/decrypt readers are pull-based (no io.Pipe goroutine), so they cannot
// leak on early termination.
//
// GCM authenticates each frame, but NOT the number of frames: a ciphertext cut on a
// frame boundary decrypts cleanly to a SHORT image with no authentication error. The
// artifact's stored SHA-256 is what catches that, which is why an artifact without a
// digest is treated as unverifiable rather than assumed good (see VerifyBackup).
const (
	backupEncMagic  = "UNIHBK1\n"          // 8-byte magic identifying an encrypted artifact
	backupChunkSize = 64 * 1024            // 64KB plaintext chunks (AES-GCM per chunk)
	backupMaxFrame  = backupChunkSize + 28 // max frame: nonce(12) + ct(chunk) + tag(16)
)

// SetEncryptionKey installs the default AES-256 (32-byte) backup encryption key,
// used whenever a BackupRequest does not carry its own EncryptKey. The API/config
// layer MUST call this at boot with the value of the SettingBackupEncryptionKey
// setting (sealed under CASTOR_SECRET_KEY); until it does, every backup fails with
// ErrEncryptionKeyMissing rather than storing plaintext. Passing a nil/empty key
// clears it (returning the engine to the refusing state); any other length than 32
// is rejected here instead of hours later at upload time.
func (e *Engine) SetEncryptionKey(key []byte) error {
	if len(key) != 0 && len(key) != aes256KeyLen {
		return fmt.Errorf("%w: it must be %d bytes (AES-256), got %d — check the %q setting",
			ErrEncryptionKeyInvalid, aes256KeyLen, len(key), SettingBackupEncryptionKey)
	}
	e.mu.Lock()
	e.encKey = key
	e.mu.Unlock()
	return nil
}

// EncryptionConfigured reports whether a usable default key is installed. The API
// layer uses it to tell the operator that backups are disabled for a named,
// fixable reason instead of letting every "Back up now" click fail.
func (e *Engine) EncryptionConfigured() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.encKey) == aes256KeyLen
}

// resolveEncryptionKey picks the per-request key, else the engine default, and
// validates its length. It is the single gate that makes a plaintext backup
// impossible; BackupNow calls it before touching the source VM or the store.
func (e *Engine) resolveEncryptionKey(reqKey []byte) ([]byte, error) {
	key := reqKey
	if len(key) == 0 {
		e.mu.RLock()
		key = e.encKey
		e.mu.RUnlock()
	}
	if len(key) == 0 {
		return nil, fmt.Errorf("%w: set the %q setting (a 32-byte AES-256 key as 64 hex chars or base64, sealed under CASTOR_SECRET_KEY) so the server can install it with backup.Engine.SetEncryptionKey at boot",
			ErrEncryptionKeyMissing, SettingBackupEncryptionKey)
	}
	if len(key) != aes256KeyLen {
		return nil, fmt.Errorf("%w: it must be %d bytes (AES-256), got %d — check the %q setting",
			ErrEncryptionKeyInvalid, aes256KeyLen, len(key), SettingBackupEncryptionKey)
	}
	return key, nil
}

// ParseEncryptionKey decodes the stored form of SettingBackupEncryptionKey (64 hex
// characters, or standard/URL base64 of 32 bytes) into a raw AES-256 key. It lives
// here so the API layer and this engine cannot disagree on the encoding, and so a
// mistyped setting is rejected at boot with a message naming the setting rather
// than producing a key that silently fails every backup.
func ParseEncryptionKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("%w: the %q setting is empty", ErrEncryptionKeyMissing, SettingBackupEncryptionKey)
	}
	if len(s) == 2*aes256KeyLen {
		if b, err := hex.DecodeString(s); err == nil {
			return b, nil
		}
	}
	for _, dec := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := dec.DecodeString(s); err == nil && len(b) == aes256KeyLen {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%w: the %q setting is not a 32-byte AES-256 key: expected 64 hex characters or base64 decoding to %d bytes",
		ErrEncryptionKeyInvalid, SettingBackupEncryptionKey, aes256KeyLen)
}

// NewEncryptionKey mints a fresh random AES-256 key in the stored (hex) form, so
// the API layer can offer "generate a key" without reimplementing the encoding.
func NewEncryptionKey() (string, error) {
	b := make([]byte, aes256KeyLen)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// encryptStream wraps r as a streaming AES-256-GCM ciphertext (framed format
// above). The returned reader pulls plaintext from r on demand and emits framed
// ciphertext; io.Copy it into a file or upload pipe. Goroutine-free (no io.Pipe).
func encryptStream(key []byte, r io.Reader) (io.Reader, error) {
	if len(key) != aes256KeyLen {
		return nil, fmt.Errorf("backup: encryption key must be %d bytes (AES-256)", aes256KeyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &encryptReader{r: r, gcm: gcm, buf: make([]byte, backupChunkSize)}, nil
}

// encryptReader is the pull-based streaming AES-GCM encryptor.
type encryptReader struct {
	r   io.Reader
	gcm cipher.AEAD
	buf []byte // plaintext chunk buffer
	out []byte // pending ciphertext (header or a full frame) to emit
	off int    // read offset into out
	hdr bool   // magic header emitted
	eof bool   // plaintext source reached EOF
	err error  // sticky error
}

func (e *encryptReader) Read(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	// 1) Drain any pending ciphertext (a partially-served header/frame).
	if e.off < len(e.out) {
		n := copy(p, e.out[e.off:])
		e.off += n
		return n, nil
	}
	if e.eof {
		return 0, io.EOF
	}
	// 2) Emit the magic header exactly once.
	if !e.hdr {
		e.out = []byte(backupEncMagic)
		e.off = 0
		e.hdr = true
		n := copy(p, e.out)
		e.off = n
		return n, nil
	}
	// 3) Read one plaintext chunk and frame it.
	n, rerr := e.r.Read(e.buf)
	if n > 0 {
		nonce := make([]byte, e.gcm.NonceSize())
		if _, nerr := io.ReadFull(rand.Reader, nonce); nerr != nil {
			e.err = nerr
			return 0, nerr
		}
		ct := e.gcm.Seal(nonce, nonce, e.buf[:n], nil) // nonce || ct || tag
		e.out = make([]byte, 4+len(ct))
		binary.BigEndian.PutUint32(e.out[:4], uint32(len(ct)))
		copy(e.out[4:], ct)
		e.off = 0
		served := copy(p, e.out)
		e.off = served
		if rerr == io.EOF {
			e.eof = true // data + EOF in one read: this was the last chunk
		}
		return served, nil
	}
	if rerr == io.EOF {
		e.eof = true
		return 0, io.EOF
	}
	if rerr != nil {
		e.err = rerr
		return 0, rerr
	}
	return 0, nil // n==0, rerr==nil: let the caller retry (io.Reader contract)
}

// decryptStream wraps r (a ciphertext artifact produced by encryptStream) and
// returns a plaintext reader. It verifies the magic header and each frame's GCM
// tag; a bad key or corrupted byte fails authentication (the backup then errors
// rather than importing a tampered disk). Goroutine-free (no io.Pipe leak).
func decryptStream(key []byte, r io.Reader) (io.Reader, error) {
	if len(key) != aes256KeyLen {
		return nil, fmt.Errorf("backup: decryption key must be %d bytes (AES-256)", aes256KeyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &decryptReader{r: r, gcm: gcm, ns: gcm.NonceSize()}, nil
}

// decryptReader is the pull-based streaming AES-GCM decryptor.
type decryptReader struct {
	r     io.Reader
	gcm   cipher.AEAD
	ns    int    // nonce size
	plain []byte // decrypted plaintext pending to serve
	off   int    // read offset into plain
	hdr   bool   // magic header read + verified
	eof   bool   // no more frames
	err   error  // sticky error
}

func (d *decryptReader) Read(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	// 1) Drain any pending decrypted plaintext.
	if d.off < len(d.plain) {
		n := copy(p, d.plain[d.off:])
		d.off += n
		return n, nil
	}
	if d.eof {
		return 0, io.EOF
	}
	// 2) Read + verify the magic header once.
	if !d.hdr {
		hdr := make([]byte, len(backupEncMagic))
		if _, err := io.ReadFull(d.r, hdr); err != nil {
			d.err = fmt.Errorf("backup: decrypt: missing/short header: %w", err)
			return 0, d.err
		}
		if string(hdr) != backupEncMagic {
			d.err = fmt.Errorf("backup: decrypt: not an encrypted backup artifact (bad magic)")
			return 0, d.err
		}
		d.hdr = true
	}
	// 3) Read the next frame length.
	var lenBuf [4]byte
	_, err := io.ReadFull(d.r, lenBuf[:])
	if err == io.EOF {
		d.eof = true // clean end: exactly at a frame boundary
		d.plain = nil
		d.off = 0
		return 0, io.EOF
	}
	if err == io.ErrUnexpectedEOF {
		d.err = fmt.Errorf("backup: decrypt: truncated frame length (corrupted artifact)")
		return 0, d.err
	}
	if err != nil {
		d.err = fmt.Errorf("backup: decrypt: read frame length: %w", err)
		return 0, d.err
	}
	ctLen := binary.BigEndian.Uint32(lenBuf[:])
	if ctLen == 0 || ctLen > backupMaxFrame {
		d.err = fmt.Errorf("backup: decrypt: invalid frame length %d", ctLen)
		return 0, d.err
	}
	// 4) Read + decrypt the frame body (nonce || ciphertext || tag).
	frame := make([]byte, ctLen)
	if _, err := io.ReadFull(d.r, frame); err != nil {
		d.err = fmt.Errorf("backup: decrypt: read frame body: %w", err)
		return 0, d.err
	}
	if len(frame) < d.ns {
		d.err = fmt.Errorf("backup: decrypt: frame too short for nonce")
		return 0, d.err
	}
	nonce, ct := frame[:d.ns], frame[d.ns:]
	pt, err := d.gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		d.err = fmt.Errorf("backup: decrypt: authentication failed (wrong key or corrupted): %w", err)
		return 0, d.err
	}
	d.plain = pt
	d.off = 0
	n := copy(p, d.plain)
	d.off = n
	return n, nil
}

// encryptFile stages the encrypted form of srcPath into a new temp file and returns
// its path, its size, and the SHA-256 of the plaintext it read and of the ciphertext
// it wrote. Used by exportAndUpload so the upload keeps a known content length
// (Azure), the plaintext qcow2 never touches the backend, and the manifest can carry
// integrity digests without a second pass over a multi-GB image: the plaintext is
// hashed by a TeeReader on the way into the encryptor and the ciphertext by a
// MultiWriter on the way out of it, both inside the copy that had to happen anyway.
func encryptFile(srcPath string, key []byte) (path string, size int64, plainSHA, cipherSHA string, err error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return "", 0, "", "", err
	}
	defer in.Close()
	plainHash := sha256.New()
	enc, err := encryptStream(key, io.TeeReader(in, plainHash))
	if err != nil {
		return "", 0, "", "", err
	}
	out, err := os.CreateTemp("", "unihv-backup-*.enc")
	if err != nil {
		return "", 0, "", "", err
	}
	outPath := out.Name()
	success := false
	defer func() {
		_ = out.Close()
		if !success {
			_ = os.Remove(outPath)
		}
	}()
	cipherHash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, cipherHash), enc)
	if err != nil {
		return "", 0, "", "", err
	}
	// Flush to disk before the caller reopens the file for upload: a short read here
	// would upload fewer bytes than cipherSHA describes, and the artifact would fail
	// its own verification.
	if err := out.Sync(); err != nil {
		return "", 0, "", "", err
	}
	success = true
	return outPath, n, hex.EncodeToString(plainHash.Sum(nil)), hex.EncodeToString(cipherHash.Sum(nil)), nil
}
