// Package migrate implements the UniHV V2V (virtual-to-virtual) cross-hypervisor
// migration engine (prompt §4, Migration Engineer). It moves a VM from a source
// HypervisorProvider to a target one of a DIFFERENT family by:
//
//  1. pre-flight checks (capabilities, target host/storage, disk formats),
//  2. export of the source VM's disk(s) (source.ExportVM),
//  3. disk-format conversion to the target's native format (VMDK <-> qcow2 <->
//     raw <-> VHDX) via qemu-img, with a pure-Go passthrough for already-matching
//     formats and for the in-memory simulator path used in tests,
//  4. hardware mapping (firmware/NIC/disk-bus normalization) into a target VMSpec,
//  5. create on the target (target.CreateVM),
//  6. progress reporting + error recovery (each step is idempotent/cleanable).
//
// The engine depends only on the vprovider contract, so it works across ANY pair
// of providers (real or simulator) without knowing the hypervisor specifics.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// Phase is a coarse migration stage for progress reporting.
type Phase string

const (
	PhasePreflight  Phase = "preflight"
	PhaseExport     Phase = "export"
	PhaseConvert    Phase = "convert"
	PhaseImport     Phase = "import"
	PhaseFinalize   Phase = "finalize"
	PhaseDone       Phase = "done"
	PhaseFailed     Phase = "failed"
)

// Request describes one V2V migration.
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
// implementation shells out to qemu-img; tests inject a passthrough.
type Converter interface {
	// Convert reads src (in `from` format) and writes the result (in `to` format)
	// to dst. If from==to it may copy through. Returns bytes written.
	Convert(ctx context.Context, src io.Reader, dst io.Writer, from, to vp.DiskFormat) (int64, error)
}

// Engine runs V2V migrations against a provider registry.
type Engine struct {
	reg  ProviderResolver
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

// Preflight validates a Request WITHOUT mutating anything and returns the chosen
// target disk format + any blocking issues. It is also the first step of Run.
type PreflightResult struct {
	OK              bool       `json:"ok"`
	Issues          []string   `json:"issues"`
	SourceFormat    vp.DiskFormat `json:"sourceFormat"`
	TargetFormat    vp.DiskFormat `json:"targetFormat"`
	SourceKind      vp.HypervisorKind `json:"sourceKind"`
	TargetKind      vp.HypervisorKind `json:"targetKind"`
}

// Preflight performs the read-only checks.
func (e *Engine) Preflight(ctx context.Context, req Request) (*PreflightResult, error) {
	res := &PreflightResult{OK: true}
	src, ok := e.reg.Get(req.SourceProviderID)
	if !ok {
		return nil, fmt.Errorf("migrate: unknown source provider %q", req.SourceProviderID)
	}
	tgt, ok := e.reg.Get(req.TargetProviderID)
	if !ok {
		return nil, fmt.Errorf("migrate: unknown target provider %q", req.TargetProviderID)
	}
	res.SourceKind, res.TargetKind = src.Kind(), tgt.Kind()

	if req.SourceProviderID == req.TargetProviderID {
		res.OK = false
		res.Issues = append(res.Issues, "source and target providers are identical (use intra-hypervisor migrate instead)")
	}
	if !src.Capabilities().Has(vp.CapExport) {
		res.OK = false
		res.Issues = append(res.Issues, "source hypervisor cannot export disks (no export capability)")
	}
	if !tgt.Capabilities().Has(vp.CapCreateVM) {
		res.OK = false
		res.Issues = append(res.Issues, "target hypervisor cannot create VMs (no create capability)")
	}
	// Source VM must exist.
	if src.Capabilities().Has(vp.CapGetVM) {
		if _, err := src.GetVM(ctx, req.SourceVMID); err != nil {
			res.OK = false
			res.Issues = append(res.Issues, "source VM not found: "+req.SourceVMID)
		}
	}
	// The converted disk must actually land on the target. Without a disk-import
	// path the only thing the engine could do is create a VM with BLANK disks and
	// call it migrated, so that is refused up front.
	if _, ok := tgt.(vp.DiskImporter); !ok || !tgt.Capabilities().Has(vp.CapDiskImport) {
		res.OK = false
		res.Issues = append(res.Issues, "target hypervisor cannot receive disk images (no disk_import capability): the VM's data could not be transferred")
	}
	res.SourceFormat = nativeFormat(src.Kind())
	res.TargetFormat = nativeFormat(tgt.Kind())
	return res, nil
}

// Run executes a full migration synchronously, updating the job progress as it
// goes, and returns the final Progress. Use Start for async.
func (e *Engine) Run(ctx context.Context, req Request) (*Progress, error) {
	id := e.newID()
	prog := &Progress{ID: id, Phase: PhasePreflight, SourceVMID: req.SourceVMID,
		StartedAt: e.now(), UpdatedAt: e.now(), Message: "running pre-flight checks"}
	e.put(prog)
	return e.run(ctx, id, req)
}

// run executes the migration under an already-registered job id.
func (e *Engine) run(ctx context.Context, id string, req Request) (*Progress, error) {
	src, okSrc := e.reg.Get(req.SourceProviderID)
	tgt, okTgt := e.reg.Get(req.TargetProviderID)
	if !okSrc || !okTgt {
		err := fmt.Errorf("migrate: unknown source or target provider")
		return e.fail(id, err.Error()), err
	}

	pf, err := e.Preflight(ctx, req)
	if err != nil {
		return e.fail(id, err.Error()), err
	}
	if !pf.OK {
		msg := "pre-flight failed: "
		for i, is := range pf.Issues {
			if i > 0 {
				msg += "; "
			}
			msg += is
		}
		return e.fail(id, msg), errors.New(msg)
	}

	// --- export ---
	e.update(id, PhaseExport, 10, "exporting source disks")
	rc, info, err := src.ExportVM(ctx, req.SourceVMID, pf.SourceFormat)
	if err != nil {
		return e.fail(id, "export failed: "+err.Error()), err
	}
	defer rc.Close()

	// ExportVM yields ONE disk stream. Migrating a multi-disk VM through it would
	// silently drop every disk but the first, so refuse rather than lose data.
	if info != nil && info.DiskCount > 1 {
		err := fmt.Errorf("source VM has %d disks; only single-disk VMs can be migrated (the export carries one disk)", info.DiskCount)
		return e.fail(id, err.Error()), err
	}

	// Source hardware, so the target VM is sized like the source (best effort: a
	// provider without GetVM leaves the defaults).
	var srcVM *vp.VM
	if src.Capabilities().Has(vp.CapGetVM) {
		if d, gerr := src.GetVM(ctx, req.SourceVMID); gerr == nil && d != nil {
			srcVM = &d.VM
		}
	}

	// --- convert (spooled to the staging dir so its exact size is known) ---
	e.update(id, PhaseConvert, 40, fmt.Sprintf("converting %s -> %s", pf.SourceFormat, pf.TargetFormat))
	spool, err := os.CreateTemp(StagingDir(), "unihv-v2v-disk-*.img")
	if err != nil {
		return e.fail(id, "staging failed: "+err.Error()), err
	}
	spoolPath := spool.Name()
	defer func() { _ = spool.Close(); _ = os.Remove(spoolPath) }()
	convertedBytes, err := e.conv.Convert(ctx, rc, spool, pf.SourceFormat, pf.TargetFormat)
	if err != nil {
		return e.fail(id, "conversion failed: "+err.Error()), err
	}
	if convertedBytes <= 0 {
		err := errors.New("export produced no disk data")
		return e.fail(id, err.Error()), err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return e.fail(id, "staging failed: "+err.Error()), err
	}

	// --- import: push the converted image into the target's storage ---
	e.update(id, PhaseImport, 65, "uploading disk to target storage")
	name := targetName(req, srcVM)
	imp := tgt.(vp.DiskImporter) // guaranteed by Preflight
	vol, err := imp.ImportDisk(ctx, vp.DiskImportSpec{
		StorageID: req.TargetStorageID, Name: name + "-disk0",
		Format: pf.TargetFormat, SizeBytes: convertedBytes,
	}, spool)
	if err != nil {
		return e.fail(id, "disk import failed: "+err.Error()), err
	}
	if vol == nil || vol.Path == "" {
		err := errors.New("target returned no volume for the imported disk")
		return e.fail(id, "disk import failed: "+err.Error()), err
	}

	e.update(id, PhaseImport, 85, "creating VM on target hypervisor")
	spec := mapToTargetSpec(req, info, srcVM, name, pf.TargetFormat, vol)
	task, err := tgt.CreateVM(ctx, spec)
	if err != nil {
		// Do not leave the uploaded image orphaned on the target.
		if sp, ok := tgt.(vp.StorageProvider); ok && tgt.Capabilities().Has(vp.CapStorageWrite) {
			_, _ = sp.DeleteVolume(ctx, vol.StorageID, vol.ID)
		}
		return e.fail(id, "target create failed: "+err.Error()), err
	}
	targetVMID := task.EntityID

	// --- finalize (optional power-on) ---
	e.update(id, PhaseFinalize, 95, "finalizing")
	if req.PowerOnAfter && tgt.Capabilities().Has(vp.CapPowerStart) {
		if _, err := tgt.PowerOp(ctx, targetVMID, vp.PowerStart); err != nil {
			// Non-fatal: the VM exists; record but do not fail the migration.
			e.annotate(id, "warning: power-on after migrate failed: "+err.Error())
		}
	}

	final := e.finishOK(id, targetVMID)
	return final, nil
}

// Start runs a migration asynchronously and returns the initial Progress + job id.
func (e *Engine) Start(req Request) string {
	id := e.newID()
	prog := &Progress{ID: id, Phase: PhasePreflight, SourceVMID: req.SourceVMID,
		StartedAt: e.now(), UpdatedAt: e.now(), Message: "queued"}
	e.put(prog)
	go func() {
		// Detached from the HTTP request. The cap is generous because a real disk
		// has to be exported, converted and uploaded.
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
		defer cancel()
		// Progress is reported live under the id returned to the caller.
		_, _ = e.run(ctx, id, req)
	}()
	return id
}

// StagingDir is where disk images are spooled during conversion. It honours
// UNIHV_STAGING_DIR so a deployment can point it at a real disk: the default
// (os.TempDir) is often a small RAM-backed tmpfs in containers. "" lets the os
// package pick its default.
func StagingDir() string {
	return os.Getenv("UNIHV_STAGING_DIR")
}

// targetName picks the new VM's name: the request's, else "<source name>-migrated".
func targetName(req Request, srcVM *vp.VM) string {
	if req.TargetName != "" {
		return req.TargetName
	}
	if srcVM != nil && srcVM.Name != "" {
		return srcVM.Name + "-migrated"
	}
	return req.SourceVMID + "-migrated"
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

func (e *Engine) update(id string, ph Phase, pct int, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j, ok := e.jobs[id]; ok {
		j.Phase, j.Percent, j.Message, j.UpdatedAt = ph, pct, msg, e.now()
	}
}

func (e *Engine) annotate(id, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j, ok := e.jobs[id]; ok {
		j.Message = msg
		j.UpdatedAt = e.now()
	}
}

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

func (e *Engine) finishOK(id, targetVMID string) *Progress {
	e.mu.Lock()
	defer e.mu.Unlock()
	j := e.jobs[id]
	j.Phase, j.Percent, j.TargetVMID, j.Message, j.UpdatedAt =
		PhaseDone, 100, targetVMID, "migration complete", e.now()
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
	case vp.KindKVM:
		return vp.DiskQcow2
	case vp.KindXen:
		// XAPI exports and imports VHD (export_raw_vdi), not qcow2.
		return vp.DiskVHD
	default:
		return vp.DiskRaw
	}
}

// mapToTargetSpec performs hardware mapping from the exported source into a target
// VMSpec (firmware preserved, disks re-formatted to the target's native format).
//
// The single disk points at the IMPORTED volume (SourcePath), so the target VM
// boots the migrated image. vCPU/memory come from the source VM when known; the
// 2 vCPU / 4 GiB fallback only applies to a source that cannot report them.
func mapToTargetSpec(req Request, info *vp.ExportInfo, srcVM *vp.VM, name string, targetFmt vp.DiskFormat, vol *vp.Volume) vp.VMSpec {
	fw := vp.FirmwareUEFI
	gos := ""
	if info != nil {
		if info.Firmware != "" {
			fw = info.Firmware
		}
		gos = info.GuestOS
	}
	spec := vp.VMSpec{
		Name: name, HostID: req.TargetHostID, VCPUs: 2, MemoryMB: 4096,
		GuestOS: gos, Firmware: fw,
	}
	capGB := vol.CapacityGB
	if srcVM != nil {
		if srcVM.VCPUs > 0 {
			spec.VCPUs = srcVM.VCPUs
		}
		if srcVM.MemoryMB > 0 {
			spec.MemoryMB = srcVM.MemoryMB
		}
		if len(srcVM.Disks) > 0 && srcVM.Disks[0].CapacityGB > 0 {
			capGB = srcVM.Disks[0].CapacityGB
		}
	}
	storageID := vol.StorageID
	if storageID == "" {
		storageID = req.TargetStorageID
	}
	spec.Disks = []vp.DiskSpec{{CapacityGB: capGB, Format: targetFmt, StorageID: storageID, SourcePath: vol.Path}}
	return spec
}
