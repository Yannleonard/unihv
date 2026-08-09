// Package migrate implements the UniHV V2V (virtual-to-virtual) cross-hypervisor
// migration engine (prompt §4, Migration Engineer). Moving a VM from a source
// HypervisorProvider to a target one of a DIFFERENT family needs four things:
//
//  1. pre-flight checks (capabilities, target host/storage, disk formats),
//  2. export of the source VM's disk(s) (source.ExportVM),
//  3. disk-format conversion to the target's native format (VMDK <-> qcow2 <->
//     raw <-> VHDX) via qemu-img (see convert.go),
//  4. an IMPORT of the converted disk into the target's storage, so that the VM
//     created there boots the migrated data.
//
// Step 4 DOES NOT EXIST. No provider in this repository exposes a disk-import
// seam (the planned vprovider.ImportProvider / ImportDisk), so there is nowhere
// to put the converted bytes. This engine therefore refuses every migration —
// see ErrNoImportSeam — in Preflight (so the UI shows the reason before the
// operator clicks) and again in Run. There is deliberately NO call to
// target.CreateVM anywhere in this package: a refused V2V cannot leave a VM, a
// disk or any other partial state behind on the target.
//
// What was removed, so it does not come back: Run used to export, convert, pipe
// the converted stream into io.Discard, keep only the byte COUNT, size a brand
// new empty disk from that count, create that VM on the target and report
// "migration complete". That is a total loss of the migrated data presented to
// the operator as a success — the exact failure mode this package now refuses.
// Its hardware mapper (mapToTargetSpec) is deleted rather than commented out: it
// hardcoded 2 vCPUs / 4096 MB and clamped the disk to 20 GB whenever the byte
// count was small. Bringing it back requires a real read of the source VM
// (vCPUs, memory, per-disk capacity, firmware, one NIC per source NIC) and a
// real disk import, or it recreates the same empty VM.
//
// The engine depends only on the vprovider contract, so it works across ANY pair
// of providers (real or simulator) without knowing the hypervisor specifics.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// ErrNoImportSeam is the reason every migration is refused today: the vprovider
// contract has no way to write a disk image INTO a hypervisor. Export exists
// (vp.CapExport / ExportVM), conversion exists (convert.go), but the matching
// ImportDisk seam is unimplemented on all four providers (planned as
// vprovider.ImportProvider — docs/PLAN-LIVRAISON-2026-08-09.md, wave V4).
//
// Without it the only thing the engine could still do is create a VM whose disks
// are empty, which is worse than an error: the operator believes the workload
// moved. Run wraps this sentinel so callers driving the engine (the replication
// engine) can branch on the cause instead of matching on the message.
var ErrNoImportSeam = errors.New("v2v: target hypervisor has no disk import seam; a migration would create a VM with empty disks")

// Phase is a coarse migration stage for progress reporting.
type Phase string

const (
	// PhasePreflight and PhaseFailed are the ONLY phases this engine emits: every
	// migration is refused during pre-flight (ErrNoImportSeam), so a job goes
	// "preflight" -> "failed" and stops there.
	PhasePreflight Phase = "preflight"
	PhaseFailed    Phase = "failed"

	// The phases below are the wire vocabulary of a COMPLETE V2V. Nothing in this
	// package sets them today; they are kept because the UI already renders them
	// (ui/src/views/Migration.tsx) and because the import pipeline that emits them
	// is the next wave of work. Do not read a job's phase as proof a stage ran.
	PhaseExport   Phase = "export"
	PhaseConvert  Phase = "convert"
	PhaseImport   Phase = "import"
	PhaseFinalize Phase = "finalize"
	PhaseDone     Phase = "done"
)

// Request describes one V2V migration. Every field is validated by Preflight;
// none of them is acted upon today, because Run refuses before touching either
// hypervisor (ErrNoImportSeam).
type Request struct {
	SourceProviderID string
	SourceVMID       string
	TargetProviderID string
	// TargetHostID / TargetStorageID place the new VM on the target (optional).
	TargetHostID    string
	TargetStorageID string
	// TargetName is the new VM's name (defaults to the source name + "-migrated").
	TargetName string
	// PowerOnAfter starts the migrated VM on the target when true.
	PowerOnAfter bool
}

// Progress is a snapshot of a migration job's state (polled or streamed).
type Progress struct {
	ID         string    `json:"id"`
	Phase      Phase     `json:"phase"`
	Percent    int       `json:"percent"`
	Message    string    `json:"message"`
	SourceVMID string    `json:"sourceVmId"`
	TargetVMID string    `json:"targetVmId,omitempty"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// done reports a terminal phase.
func (p Progress) done() bool { return p.Phase == PhaseDone || p.Phase == PhaseFailed }

// Converter converts a disk stream from one format to another. The default
// implementation shells out to qemu-img (convert.go); tests inject a passthrough.
// The V2V engine does not call it today (it refuses before export), but the type
// and both implementations are live code: the backup engine converts through a
// migrate.Converter (backup.New's fourth argument).
type Converter interface {
	// Convert reads src (in `from` format) and writes the result (in `to` format)
	// to dst. If from==to it may copy through. Returns bytes written.
	Convert(ctx context.Context, src io.Reader, dst io.Writer, from, to vp.DiskFormat) (int64, error)
}

// Engine evaluates V2V migrations against a provider registry. It currently
// refuses all of them (ErrNoImportSeam) and keeps the refusal in its job list so
// the UI can show it.
type Engine struct {
	reg ProviderResolver
	// conv is the disk-format converter New was wired with. The engine does not run
	// it: Run refuses before the export step. It is kept because New's signature is
	// the wiring contract of api/server.go and the replication engine, and because
	// it is the converter the import pipeline will use once a provider can receive
	// a disk.
	conv Converter
	now  func() time.Time

	mu   sync.RWMutex
	jobs map[string]*Progress
	seq  int64
}

// ProviderResolver resolves a provider id to a HypervisorProvider (satisfied by
// *vprovider.Registry).
type ProviderResolver interface {
	Get(id string) (vp.HypervisorProvider, bool)
}

// New builds an Engine. If conv is nil, a qemu-img converter is used.
func New(reg ProviderResolver, conv Converter) *Engine {
	if conv == nil {
		conv = QemuImgConverter{}
	}
	return &Engine{reg: reg, conv: conv, now: func() time.Time { return time.Now().UTC() }, jobs: map[string]*Progress{}}
}

// PreflightResult is Preflight's read-only verdict: the disk-format conversion a
// migration would need, and every blocking issue found. OK is true only when
// Issues is empty.
type PreflightResult struct {
	OK              bool       `json:"ok"`
	Issues          []string   `json:"issues"`
	SourceFormat    vp.DiskFormat `json:"sourceFormat"`
	TargetFormat    vp.DiskFormat `json:"targetFormat"`
	SourceKind      vp.HypervisorKind `json:"sourceKind"`
	TargetKind      vp.HypervisorKind `json:"targetKind"`
}

// Preflight performs the read-only checks. It ALWAYS reports at least one
// blocking issue — the absent disk-import seam (ErrNoImportSeam) — so OK is
// never true and the UI greys the Migrate button out with the reason attached,
// rather than letting the operator start a job that cannot move any data.
func (e *Engine) Preflight(ctx context.Context, req Request) (*PreflightResult, error) {
	// OK is computed from Issues at the end, never seeded to true: a check added
	// later that forgets to clear it cannot turn a blocked migration into a green
	// pre-flight.
	res := &PreflightResult{}
	src, ok := e.reg.Get(req.SourceProviderID)
	if !ok {
		return nil, fmt.Errorf("migrate: unknown source provider %q", req.SourceProviderID)
	}
	tgt, ok := e.reg.Get(req.TargetProviderID)
	if !ok {
		return nil, fmt.Errorf("migrate: unknown target provider %q", req.TargetProviderID)
	}
	res.SourceKind, res.TargetKind = src.Kind(), tgt.Kind()

	// The blocking issue, listed first because it is the one the operator cannot
	// work around by choosing a different host, datastore or name: nothing in UniHV
	// can write a converted disk into a hypervisor's storage. Named per-target so
	// the operator sees WHICH provider is refusing and WHY.
	res.Issues = append(res.Issues, fmt.Sprintf(
		"target provider %q (%s) has no disk-import path: UniHV can export and convert the source disk but cannot write it to a %s target, so the migration would create a VM with EMPTY disks — refused",
		req.TargetProviderID, res.TargetKind, res.TargetKind))

	if req.SourceProviderID == req.TargetProviderID {
		res.Issues = append(res.Issues, "source and target providers are identical (use intra-hypervisor migrate instead)")
	}
	if !src.Capabilities().Has(vp.CapExport) {
		res.Issues = append(res.Issues, "source hypervisor cannot export disks (no export capability)")
	}
	if !tgt.Capabilities().Has(vp.CapCreateVM) {
		res.Issues = append(res.Issues, "target hypervisor cannot create VMs (no create capability)")
	}
	// Source VM must exist.
	if src.Capabilities().Has(vp.CapGetVM) {
		if _, err := src.GetVM(ctx, req.SourceVMID); err != nil {
			res.Issues = append(res.Issues, "source VM not found: "+req.SourceVMID)
		}
	}
	res.SourceFormat = nativeFormat(src.Kind())
	res.TargetFormat = nativeFormat(tgt.Kind())
	res.OK = len(res.Issues) == 0
	return res, nil
}

// Run evaluates a migration and REFUSES it, returning the failed Progress and an
// error wrapping ErrNoImportSeam.
//
// It runs the read-only pre-flight first so the operator gets every blocking
// reason in one message, then stops. It does not export, does not convert and —
// most importantly — never calls target.CreateVM: a refused V2V leaves nothing
// at all on the target, which is the whole difference between this and the
// previous behaviour, where a "complete" migration produced an empty VM.
func (e *Engine) Run(ctx context.Context, req Request) (*Progress, error) {
	id := e.newID()
	prog := &Progress{ID: id, Phase: PhasePreflight, SourceVMID: req.SourceVMID,
		StartedAt: e.now(), UpdatedAt: e.now(), Message: "running pre-flight checks"}
	e.put(prog)

	pf, err := e.Preflight(ctx, req)
	if err != nil {
		// Unknown provider id: the request is malformed, report that as-is.
		return e.fail(id, err.Error()), err
	}
	// Preflight unconditionally appends the import-seam issue, so pf.OK is always
	// false and pf.Issues is never empty; every reason is surfaced at once because
	// an operator who fixes only the first one still cannot migrate.
	msg := "v2v refused: " + strings.Join(pf.Issues, "; ")
	return e.fail(id, msg), fmt.Errorf("%w (%s)", ErrNoImportSeam, msg)
}

// Start queues a migration asynchronously and returns the job id. The job calls
// Run, which refuses, so it reaches PhaseFailed immediately and Get/List expose
// the reason to the UI. Callers wanting the reason synchronously (an HTTP handler
// answering 4xx) should call Preflight, which returns the same issues.
func (e *Engine) Start(req Request) string {
	id := e.newID()
	prog := &Progress{ID: id, Phase: PhasePreflight, SourceVMID: req.SourceVMID,
		StartedAt: e.now(), UpdatedAt: e.now(), Message: "queued"}
	e.put(prog)
	go func() {
		// Detached context: Start's caller is an HTTP handler that has already
		// returned, so the job cannot inherit the request context. The cap is
		// generous because it will bound the export/convert/import pipeline once
		// that exists; today the job only runs the read-only pre-flight. There is
		// no cancellation surface (no tasks table, no /tasks route).
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		// Re-run under the existing id by mutating its progress in place.
		e.runUnder(ctx, id, req)
	}()
	return id
}

// runUnder executes a migration reusing an already-created job id (for Start).
func (e *Engine) runUnder(ctx context.Context, id string, req Request) {
	// Delegate to Run but adopt its phases onto the existing id by copying.
	res, _ := e.Run(ctx, req)
	if res != nil {
		e.mu.Lock()
		// Map the freshly-run job's terminal state onto the public id.
		if j, ok := e.jobs[res.ID]; ok && res.ID != id {
			cp := *j
			cp.ID = id
			e.jobs[id] = &cp
			delete(e.jobs, res.ID)
		}
		e.mu.Unlock()
	}
}

// Get returns a job's progress.
func (e *Engine) Get(id string) (*Progress, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	j, ok := e.jobs[id]
	if !ok {
		return nil, false
	}
	cp := *j
	return &cp, true
}

// List returns all known jobs (copies).
func (e *Engine) List() []Progress {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Progress, 0, len(e.jobs))
	for _, j := range e.jobs {
		out = append(out, *j)
	}
	return out
}

// --- internal job state helpers ---

func (e *Engine) newID() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	return fmt.Sprintf("mig-%d", e.seq)
}

func (e *Engine) put(p *Progress) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.jobs[p.ID] = p
}

// fail marks a job failed. It is the ONLY terminal transition in this package:
// there is no helper that can write PhaseDone, so no code path can report a
// migration as complete.
func (e *Engine) fail(id, msg string) *Progress {
	e.mu.Lock()
	defer e.mu.Unlock()
	j, ok := e.jobs[id]
	if !ok {
		return nil
	}
	j.Phase, j.Error, j.Message, j.UpdatedAt = PhaseFailed, msg, msg, e.now()
	cp := *j
	return &cp
}

// nativeFormat returns a hypervisor family's native disk format.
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
