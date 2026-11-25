// xen_live.go is the Provider's LIVE path: when a real XAPI session is attached
// (p.live != nil) every contract method is served here, by real XAPI calls that
// return errors. The in-memory simulator (xapiBackend seam, xen.go) is never
// consulted on this path, and *liveBackend does not implement that seam, so a live
// operation can never be "performed" by mutating a local struct.
//
// It also implements the optional extended.go interfaces that are direct XAPI
// calls: SnapshotManager, MaintenanceProvider, DiskResizer, TemplateManager,
// DeviceManager, StorageProvider (volumes = VDIs), GuestAgentProvider (the Xen guest
// tools) and ResourceController.
package xen

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// withLive attaches a real XAPI backend (used by NewLive).
func withLive(b *liveBackend) Option { return func(p *Provider) { p.live = b } }

// liveCluster returns the pool ref (the contract cluster id), resolving and caching
// it on first use.
func (p *Provider) liveCluster(ctx context.Context) (string, error) {
	p.mu.Lock()
	id := p.clusterID
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	pl, err := p.live.fetchPool(ctx)
	if err != nil {
		return "", err
	}
	if pl == nil {
		return "", nil
	}
	p.mu.Lock()
	p.clusterID = pl.Ref
	p.mu.Unlock()
	return pl.Ref, nil
}

func (p *Provider) liveHealth(ctx context.Context) (vp.HealthStatus, error) {
	now := time.Now().UTC()
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return vp.HealthStatus{Healthy: false, Message: "XAPI session closed", CheckedAt: now}, nil
	}
	if err := p.live.ping(ctx); err != nil {
		return vp.HealthStatus{Healthy: false, Message: "XAPI session unavailable: " + err.Error(), CheckedAt: now}, nil
	}
	return vp.HealthStatus{Healthy: true, Version: p.live.version(), CheckedAt: now}, nil
}

// --- inventory ---

func (p *Provider) liveListHosts(ctx context.Context) ([]vp.Host, error) {
	if _, err := p.liveCluster(ctx); err != nil {
		return nil, err
	}
	hosts, err := p.live.fetchHosts(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := p.live.residentCounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]vp.Host, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, p.normalizeHostWith(h, counts[h.Ref]))
	}
	return out, nil
}

func (p *Provider) liveListVMs(ctx context.Context, opts vp.ListOptions) ([]vp.VM, error) {
	if _, err := p.liveCluster(ctx); err != nil {
		return nil, err
	}
	vms, err := p.live.fetchVMs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]vp.VM, 0, len(vms))
	for _, raw := range vms {
		v := p.normalizeVMWith(raw, len(raw.Snapshots))
		if opts.HostID != "" && v.HostID != opts.HostID {
			continue
		}
		if opts.ClusterID != "" && v.ClusterID != opts.ClusterID {
			continue
		}
		if opts.State != "" && v.State != opts.State {
			continue
		}
		if !labelsMatch(v.Labels, opts.Labels) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

func (p *Provider) liveGetVM(ctx context.Context, id string) (*vp.VMDetail, error) {
	if _, err := p.liveCluster(ctx); err != nil {
		return nil, err
	}
	raw, err := p.live.fetchVM(ctx, id)
	if err != nil {
		return nil, err
	}
	v := p.normalizeVMWith(raw, len(raw.Snapshots))
	rawJSON, _ := json.Marshal(map[string]any{
		"ref":               raw.Ref,
		"uuid":              raw.UUID,
		"name_label":        raw.NameLabel,
		"power_state":       string(raw.PowerState),
		"VCPUs_max":         raw.VCPUsMax,
		"memory_static_max": raw.MemoryB,
		"resident_on":       raw.ResidentOn,
		"affinity":          raw.Affinity,
		"HVM":               raw.HVM,
		"is_control_domain": raw.IsControl,
		"is_a_template":     raw.IsTemplate,
	})
	return &vp.VMDetail{VM: v, Raw: rawJSON}, nil
}

func (p *Provider) liveListClusters(ctx context.Context) ([]vp.Cluster, error) {
	pl, err := p.live.fetchPool(ctx)
	if err != nil {
		return nil, err
	}
	if pl == nil {
		return []vp.Cluster{}, nil
	}
	// A fresh XCP-ng pool has an empty name_label (XenCenter / XO show the master's
	// name instead): name the cluster after the pool master so it is not blank.
	name := pl.NameLabel
	if strings.TrimSpace(name) == "" && pl.MasterRef != "" {
		hosts, herr := p.live.records(ctx, "host")
		if herr != nil {
			return nil, herr
		}
		if m, ok := hosts[pl.MasterRef]; ok {
			name = m.field("name_label").text()
		}
	}
	return []vp.Cluster{{
		ID: pl.Ref, Name: name, Kind: p.kind, ProviderID: p.id,
		HostIDs: append([]string{}, pl.HostRefs...), HAEnabled: pl.HAEnabled,
	}}, nil
}

func (p *Provider) liveListStorage(ctx context.Context) ([]vp.StoragePool, error) {
	srs, err := p.live.fetchSRs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]vp.StoragePool, 0, len(srs))
	for _, s := range srs {
		out = append(out, p.normalizeSR(s))
	}
	return out, nil
}

func (p *Provider) liveListNetworks(ctx context.Context) ([]vp.Network, error) {
	nets, err := p.live.fetchNetworks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]vp.Network, 0, len(nets))
	for _, n := range nets {
		out = append(out, p.normalizeNetwork(n))
	}
	return out, nil
}

// --- lifecycle ---

func (p *Provider) liveCreateVM(ctx context.Context, spec vp.VMSpec) (*vp.Task, error) {
	ref, err := p.live.createVM(ctx, spec)
	if err != nil {
		return nil, err
	}
	return p.finishTask("createVM", ref), nil
}

func (p *Provider) livePowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if err := p.live.power(ctx, vmID, op); err != nil {
		return nil, err
	}
	return p.finishTask("powerOp", vmID), nil
}

func (p *Provider) liveDeleteVM(ctx context.Context, vmID string, opts vp.DeleteOptions) (*vp.Task, error) {
	if err := p.live.destroyVM(ctx, vmID, opts.Force, opts.DeleteDisks); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVM", vmID), nil
}

func (p *Provider) liveReconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) (*vp.Task, error) {
	if err := p.live.reconfigure(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("reconfigureVM", vmID), nil
}

// --- snapshots / clone / migrate / export ---

func (p *Provider) liveSnapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	if _, err := p.live.createSnapshot(ctx, vmID, opts); err != nil {
		return nil, err
	}
	return p.finishTask("snapshot", vmID), nil
}

func (p *Provider) liveRevertSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if _, err := p.live.record(ctx, "VM", vmID); err != nil {
		return nil, err
	}
	if err := p.live.revertSnapshot(ctx, vmID, snapID); err != nil {
		return nil, err
	}
	return p.finishTask("revertSnapshot", vmID), nil
}

func (p *Provider) liveClone(ctx context.Context, vmID string, spec vp.CloneSpec) (*vp.Task, error) {
	if strings.TrimSpace(spec.Name) == "" {
		if _, err := p.live.record(ctx, "VM", vmID); err != nil {
			return nil, err
		}
		return nil, vp.ErrInvalidSpec
	}
	ref, err := p.live.clone(ctx, vmID, spec)
	if err != nil {
		return nil, err
	}
	return p.finishTask("clone", ref), nil
}

func (p *Provider) liveMigrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) (*vp.Task, error) {
	if _, err := p.live.record(ctx, "VM", vmID); err != nil {
		return nil, err
	}
	if err := p.live.migrate(ctx, vmID, targetHost, opts); err != nil {
		return nil, err
	}
	return p.finishTask("migrate", vmID), nil
}

func (p *Provider) liveExportVM(ctx context.Context, vmID string, format vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	v, err := p.live.fetchVM(ctx, vmID)
	if err != nil {
		return nil, nil, err
	}
	body, size, err := p.live.exportDisk(ctx, vmID, format)
	if err != nil {
		return nil, nil, err
	}
	// Format is the TRUE format of the bytes (/export_raw_vdi produced exactly the
	// requested vhd or raw image); DiskCount is 1 because exportDisk refuses
	// multi-disk VMs.
	return body, &vp.ExportInfo{
		Format:     format,
		SizeBytes:  size,
		DiskCount:  1,
		SourceVMID: vmID,
		GuestOS:    v.OSDistro,
		Firmware:   normalizeFirmware(v),
	}, nil
}

// --- cluster / observability ---

func (p *Provider) liveTopology(ctx context.Context, clusterID string) (*vp.Topology, error) {
	pl, err := p.live.fetchPool(ctx)
	if err != nil {
		return nil, err
	}
	if pl == nil || clusterID != pl.Ref {
		return nil, vp.ErrNotFound
	}
	hosts, err := p.liveListHosts(ctx)
	if err != nil {
		return nil, err
	}
	vms, err := p.live.fetchVMs(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	top := &vp.Topology{ClusterID: clusterID, Placement: map[string]string{}}
	for _, h := range hosts {
		top.Nodes = append(top.Nodes, vp.NodeState{NodeID: h.ID, State: h.State, VMCount: h.VMCount, UpdatedAt: now})
	}
	for _, v := range vms {
		if v.ResidentOn != "" {
			top.Placement[v.Ref] = v.ResidentOn
		}
	}
	return top, nil
}

func (p *Provider) liveNodeState(ctx context.Context, nodeID string) (*vp.NodeState, error) {
	hosts, err := p.liveListHosts(ctx)
	if err != nil {
		return nil, err
	}
	for _, h := range hosts {
		if h.ID == nodeID {
			return &vp.NodeState{NodeID: nodeID, State: h.State, VMCount: h.VMCount, UpdatedAt: time.Now().UTC()}, nil
		}
	}
	return nil, vp.ErrNotFound
}

// liveGetMetrics serves a VM or host series from the XAPI RRDs. The entity is
// looked up as a VM first, then as a host.
func (p *Provider) liveGetMetrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	kind, uuid, host := "vm", "", ""
	var memLimit uint64
	rec, err := p.live.record(ctx, "VM", entityID)
	switch {
	case err == nil:
		uuid = rec.field("uuid").text()
		host = nonNullRef(rec.field("resident_on").text())
		// The memory ceiling XAPI enforces on the VM, used when the RRD has no "memory"
		// column for a sample (it comes from the VM record, it is not estimated).
		if n := atoi64Safe(rec.field("memory_dynamic_max").text()); n > 0 {
			memLimit = uint64(n)
		} else if n := atoi64Safe(rec.field("memory_static_max").text()); n > 0 {
			memLimit = uint64(n)
		}
		if host == "" {
			// Not resident anywhere (halted): no host is sampling it. Empty, not invented.
			return &vp.MetricSeries{EntityID: entityID, Samples: []vp.MetricSample{}}, nil
		}
	case isNotFound(err):
		hrec, herr := p.live.record(ctx, "host", entityID)
		if herr != nil {
			return nil, herr
		}
		kind, uuid, host = "host", hrec.field("uuid").text(), entityID
	default:
		return nil, err
	}
	base, err := p.live.hostBase(ctx, host)
	if err != nil {
		return nil, err
	}
	samples, err := p.live.metrics(ctx, base, kind, uuid, window)
	if err != nil {
		return nil, err
	}
	for i := range samples {
		if samples[i].MemLimitBytes == 0 {
			samples[i].MemLimitBytes = memLimit
		}
	}
	if samples == nil {
		samples = []vp.MetricSample{}
	}
	return &vp.MetricSeries{EntityID: entityID, Samples: samples}, nil
}

func (p *Provider) liveStreamEvents(ctx context.Context) (<-chan vp.Event, error) {
	if err := p.live.ping(ctx); err != nil {
		return nil, err
	}
	ch := make(chan vp.Event, 16)
	go func() {
		defer close(ch)
		p.live.streamEvents(ctx, p.id, func(ev vp.Event) bool {
			select {
			case ch <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	return ch, nil
}

// --- optional interfaces (extended.go) ---

// liveOnly gates an optional operation: it needs its capability bit AND a real XAPI
// session (the simulator does not implement these).
func (p *Provider) liveOnly(bit vp.CapabilityMatrix) error {
	if !p.caps.Has(bit) {
		return vp.ErrUnsupported
	}
	if p.live == nil {
		return fmt.Errorf("%w: only available on a live XAPI connection", vp.ErrUnsupported)
	}
	return nil
}

// DeleteSnapshot implements vp.SnapshotManager (VM.destroy of the snapshot VM +
// VDI.destroy of its disks). Requires CapSnapshot.
func (p *Provider) DeleteSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if p.live == nil {
		if _, ok := p.backend.getVM(vmID); !ok {
			return nil, vp.ErrNotFound
		}
		sim, ok := p.backend.(*simBackend)
		if !ok {
			return nil, vp.ErrUnsupported
		}
		if !sim.deleteSnapshot(vmID, snapID) {
			return nil, vp.ErrNotFound
		}
		return p.finishTask("deleteSnapshot", vmID), nil
	}
	if _, err := p.live.record(ctx, "VM", vmID); err != nil {
		return nil, err
	}
	if err := p.live.deleteSnapshot(ctx, vmID, snapID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteSnapshot", vmID), nil
}

// EnterMaintenance implements vp.MaintenanceProvider (host.disable, then
// host.evacuate when evacuate is set). Requires CapMaintenance.
func (p *Provider) EnterMaintenance(ctx context.Context, hostID string, evacuate bool) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapMaintenance); err != nil {
		return nil, err
	}
	if err := p.live.enterMaintenance(ctx, hostID, evacuate); err != nil {
		return nil, err
	}
	return p.finishTask("enterMaintenance", hostID), nil
}

// ExitMaintenance implements vp.MaintenanceProvider (host.enable).
func (p *Provider) ExitMaintenance(ctx context.Context, hostID string) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapMaintenance); err != nil {
		return nil, err
	}
	if err := p.live.exitMaintenance(ctx, hostID); err != nil {
		return nil, err
	}
	return p.finishTask("exitMaintenance", hostID), nil
}

// ResizeDisk implements vp.DiskResizer (VDI.resize). diskID is the Disk.ID surfaced
// by GetVM (the VBD ref). Requires CapDiskResize.
func (p *Provider) ResizeDisk(ctx context.Context, vmID, diskID string, newCapacityGB float64) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapDiskResize); err != nil {
		return nil, err
	}
	if err := p.live.resizeDisk(ctx, vmID, diskID, newCapacityGB); err != nil {
		return nil, err
	}
	return p.finishTask("resizeDisk", vmID), nil
}

// MarkTemplate implements vp.TemplateManager (VM.set_is_a_template). Requires
// CapTemplates; a VM that is not shut off is ErrConflict.
func (p *Provider) MarkTemplate(ctx context.Context, vmID string, isTemplate bool) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapTemplates); err != nil {
		return nil, err
	}
	if err := p.live.markTemplate(ctx, vmID, isTemplate); err != nil {
		return nil, err
	}
	return p.finishTask("markTemplate", vmID), nil
}

// AttachDisk implements vp.DeviceManager (VDI.create + VBD.create + VBD.plug).
func (p *Provider) AttachDisk(ctx context.Context, vmID string, spec vp.DiskSpec) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapHotPlug); err != nil {
		return nil, err
	}
	if _, err := p.live.attachDisk(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("attachDisk", vmID), nil
}

// DetachDisk implements vp.DeviceManager (VBD.unplug + VBD.destroy). The VDI is kept:
// it stays listed by ListVolumes and is removed with DeleteVolume.
func (p *Provider) DetachDisk(ctx context.Context, vmID, diskID string) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapHotPlug); err != nil {
		return nil, err
	}
	if err := p.live.detachDisk(ctx, vmID, diskID); err != nil {
		return nil, err
	}
	return p.finishTask("detachDisk", vmID), nil
}

// AttachNIC implements vp.DeviceManager (VIF.create + VIF.plug).
func (p *Provider) AttachNIC(ctx context.Context, vmID string, spec vp.NICSpec) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapHotPlug); err != nil {
		return nil, err
	}
	if _, err := p.live.attachNIC(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("attachNIC", vmID), nil
}

// DetachNIC implements vp.DeviceManager (VIF.unplug + VIF.destroy).
func (p *Provider) DetachNIC(ctx context.Context, vmID, nicID string) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapHotPlug); err != nil {
		return nil, err
	}
	if err := p.live.detachNIC(ctx, vmID, nicID); err != nil {
		return nil, err
	}
	return p.finishTask("detachNIC", vmID), nil
}

// MountISO implements vp.DeviceManager (VBD.insert into the VM's CD drive, which is
// created - and hot-plugged on a running VM - when the VM has none). isoPath is an
// ISO VDI ref, uuid (Volume.ID / Volume.Path from ListVolumes) or unique name.
func (p *Provider) MountISO(ctx context.Context, vmID, isoPath string) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapHotPlug); err != nil {
		return nil, err
	}
	if err := p.live.mountISO(ctx, vmID, isoPath); err != nil {
		return nil, err
	}
	return p.finishTask("mountISO", vmID), nil
}

// UnmountISO implements vp.DeviceManager (VBD.eject).
func (p *Provider) UnmountISO(ctx context.Context, vmID string) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapHotPlug); err != nil {
		return nil, err
	}
	if err := p.live.unmountISO(ctx, vmID); err != nil {
		return nil, err
	}
	return p.finishTask("unmountISO", vmID), nil
}

// --- storage volumes (vp.StorageProvider) ---

// ListVolumes implements vp.StorageProvider: the VDIs of a storage repository. The
// media of an ISO library or of the host's DVD drives are flagged IsISO; Volume.ID
// (= Volume.Path) is the VDI uuid that BootISO, DiskSpec.SourcePath and MountISO
// accept. Requires CapListStorage.
func (p *Provider) ListVolumes(ctx context.Context, storageID string) ([]vp.Volume, error) {
	if err := p.liveOnly(vp.CapListStorage); err != nil {
		return nil, err
	}
	return p.live.listVolumes(ctx, storageID)
}

// CreateVolume implements vp.StorageProvider (VDI.create). The task's EntityID is
// the new volume's id (VDI uuid). Requires CapStorageWrite.
func (p *Provider) CreateVolume(ctx context.Context, spec vp.VolumeSpec) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapStorageWrite); err != nil {
		return nil, err
	}
	id, err := p.live.createVolume(ctx, spec)
	if err != nil {
		return nil, err
	}
	return p.finishTask("createVolume", id), nil
}

// DeleteVolume implements vp.StorageProvider (VDI.destroy). A volume still attached
// to a VM is ErrConflict: detach it first. Requires CapStorageWrite.
func (p *Provider) DeleteVolume(ctx context.Context, storageID, volumeID string) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapStorageWrite); err != nil {
		return nil, err
	}
	if err := p.live.deleteVolume(ctx, storageID, volumeID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVolume", volumeID), nil
}

// UploadISO implements vp.StorageProvider. Streaming an image INTO an SR over XAPI
// is not implemented, so it always answers ErrUnsupported (never a volume that does
// not hold the image).
func (p *Provider) UploadISO(ctx context.Context, storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	if err := p.liveOnly(vp.CapStorageWrite); err != nil {
		return nil, err
	}
	return nil, unsupported("uploading an ISO through XAPI is not implemented: copy the file into the ISO library's share (or use the host DVD drive) and it is listed after the SR is rescanned")
}

// --- guest tools / resources / console ---

// GuestInfo implements vp.GuestAgentProvider from the VM_guest_metrics record the
// Xen guest tools publish. No tools (or a stopped VM) is AgentConnected=false with a
// Note, not an error. Requires CapGuestAgent.
func (p *Provider) GuestInfo(ctx context.Context, vmID string) (*vp.GuestInfo, error) {
	if err := p.liveOnly(vp.CapGuestAgent); err != nil {
		return nil, err
	}
	return p.live.guestInfo(ctx, vmID)
}

// SetResources implements vp.ResourceController (scheduler weight / cap in
// VCPUs_params, memory dynamic range). Requires CapResourceControl.
func (p *Provider) SetResources(ctx context.Context, vmID string, spec vp.ResourceSpec) (*vp.Task, error) {
	if err := p.liveOnly(vp.CapResourceControl); err != nil {
		return nil, err
	}
	if err := p.live.setResources(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("setResources", vmID), nil
}

// ConsoleStream implements vp.ConsoleStreamProvider: it opens the VM's VNC console
// as a raw RFB byte stream, tunnelled by XAPI over an HTTP CONNECT (the caller
// closes it). The stream starts at the RFB banner. Requires CapConsoleStream.
// vp.ConsoleProvider (a host:port a VNC client dials) is NOT implemented: XAPI has
// no such port, so CapConsole stays unadvertised.
func (p *Provider) ConsoleStream(ctx context.Context, vmID string) (io.ReadWriteCloser, error) {
	if p.live == nil {
		return nil, fmt.Errorf("%w: only available on a live XAPI connection", vp.ErrUnsupported)
	}
	return p.live.consoleStream(ctx, vmID)
}

// compile-time assertions: the optional interfaces implemented for live XAPI.
var (
	_ vp.SnapshotManager       = (*Provider)(nil)
	_ vp.MaintenanceProvider   = (*Provider)(nil)
	_ vp.DiskResizer           = (*Provider)(nil)
	_ vp.TemplateManager       = (*Provider)(nil)
	_ vp.DeviceManager         = (*Provider)(nil)
	_ vp.StorageProvider       = (*Provider)(nil)
	_ vp.GuestAgentProvider    = (*Provider)(nil)
	_ vp.ResourceController    = (*Provider)(nil)
	_ vp.ConsoleStreamProvider = (*Provider)(nil)
)
