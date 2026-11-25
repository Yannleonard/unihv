// live_provider.go wires the Provider to the real govmomi backend: the model
// accessors that return errors on the live path, the live variants of the core
// operations, and the OPTIONAL capability interfaces (extended.go) implemented for
// vSphere. Every optional method is gated twice — by its capability bit AND by a
// live backend — exactly like the KVM provider: the in-memory simulator neither
// implements nor advertises them, so they return ErrUnsupported there.
package esxi

import (
	"context"
	"errors"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// live returns the real govmomi backend when the Provider is connected to one.
func (p *Provider) live() (*liveBackend, bool) {
	lb, ok := p.backend.(*liveBackend)
	return lb, ok
}

// --- model accessors (LIVE: real call + real error; simulator: in-memory model) ---

func (p *Provider) vmModel(ctx context.Context, id string) (*vsphereVM, error) {
	if lb, ok := p.live(); ok {
		return lb.vm(ctx, id)
	}
	vm, ok := p.backend.getVM(id)
	if !ok {
		return nil, vp.ErrNotFound
	}
	return vm, nil
}

func (p *Provider) vmModels(ctx context.Context) ([]*vsphereVM, error) {
	if lb, ok := p.live(); ok {
		return lb.vms(ctx)
	}
	return p.backend.listVMs(), nil
}

func (p *Provider) hostModel(ctx context.Context, id string) (*vsphereHost, error) {
	if lb, ok := p.live(); ok {
		return lb.host(ctx, id)
	}
	h, ok := p.backend.getHost(id)
	if !ok {
		return nil, vp.ErrNotFound
	}
	return h, nil
}

func (p *Provider) hostModels(ctx context.Context) ([]*vsphereHost, error) {
	if lb, ok := p.live(); ok {
		return lb.hosts(ctx)
	}
	return p.backend.listHosts(), nil
}

func (p *Provider) clusterModel(ctx context.Context, id string) (*vsphereCluster, error) {
	if lb, ok := p.live(); ok {
		return lb.cluster(ctx, id)
	}
	c, ok := p.backend.getCluster(id)
	if !ok {
		return nil, vp.ErrNotFound
	}
	return c, nil
}

func (p *Provider) clusterModels(ctx context.Context) ([]*vsphereCluster, error) {
	if lb, ok := p.live(); ok {
		return lb.clusters(ctx)
	}
	return p.backend.listClusters(), nil
}

func (p *Provider) datastoreModels(ctx context.Context) ([]*vsphereDatastore, error) {
	if lb, ok := p.live(); ok {
		return lb.datastores(ctx)
	}
	return p.backend.listDatastores(), nil
}

func (p *Provider) networkModels(ctx context.Context) ([]*vsphereNetwork, error) {
	if lb, ok := p.live(); ok {
		return lb.networks(ctx)
	}
	return p.backend.listNetworks(), nil
}

// --- live variants of core operations ---

// livePowerOp runs the real vSphere power transition for op:
//
//	start   PowerOnVM_Task
//	resume  PowerOnVM_Task, only from the suspended state (ErrConflict otherwise)
//	reset   ResetVM_Task (hard reset; a VM that is not running faults -> ErrConflict)
//	suspend SuspendVM_Task
//	stop    ShutdownGuest when VMware Tools are running, else PowerOffVM_Task
//	        (see liveBackend.powerStop)
func (p *Provider) livePowerOp(ctx context.Context, lb *liveBackend, vm *vsphereVM, op vp.PowerOp) (*vp.Task, error) {
	var (
		err  error
		note string
	)
	switch op {
	case vp.PowerStart:
		err = lb.powerOn(ctx, vm.MoRef)
	case vp.PowerResume:
		if vm.Power != powerSuspended {
			return nil, vp.ErrConflict
		}
		err = lb.powerOn(ctx, vm.MoRef)
	case vp.PowerReset:
		err = lb.reset(ctx, vm.MoRef)
	case vp.PowerSuspend:
		err = lb.suspend(ctx, vm.MoRef)
	case vp.PowerOff:
		// Hard power-off (PowerOffVM_Task): the guest is not asked.
		note, err = lb.powerStop(ctx, vm.MoRef, false)
	case vp.PowerStop:
		// Only a RUNNING guest can be shut down from inside; a suspended VM is
		// powered off.
		note, err = lb.powerStop(ctx, vm.MoRef, vm.Power == powerOn && vm.ToolsRunning)
	}
	if err != nil {
		return nil, err
	}
	t := p.finishTask("powerOp", vm.MoRef)
	t.Message = note
	return t, nil
}

// liveMetrics returns REAL PerformanceManager statistics for a VM or a host. A VM
// that is not powered on has no statistics: the series is empty, never invented.
func (p *Provider) liveMetrics(ctx context.Context, lb *liveBackend, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	series := &vp.MetricSeries{EntityID: entityID, Samples: []vp.MetricSample{}}
	vm, err := lb.vm(ctx, entityID)
	switch {
	case err == nil:
		if vm.Power != powerOn {
			return series, nil
		}
		samples, err := lb.metrics(ctx, vmRef(entityID), window, uint64(vm.MemoryMB)<<20)
		if err != nil {
			return nil, err
		}
		series.Samples = samples
		return series, nil
	case !errors.Is(err, vp.ErrNotFound):
		return nil, err
	}
	h, err := lb.host(ctx, entityID)
	if err != nil {
		return nil, err // ErrNotFound when it is neither a VM nor a host
	}
	if h.ConnectionState != "connected" {
		return series, nil
	}
	samples, err := lb.metrics(ctx, hostRef(entityID), window, uint64(h.MemoryBytes))
	if err != nil {
		return nil, err
	}
	series.Samples = samples
	return series, nil
}

// liveEvents subscribes to the vSphere EventManager and forwards real events until
// ctx is cancelled. If the subscription itself fails, ONE alert event carrying the
// real error is delivered before the channel closes.
func (p *Provider) liveEvents(ctx context.Context, lb *liveBackend) <-chan vp.Event {
	ch := make(chan vp.Event, 64)
	go func() {
		defer close(ch)
		emit := func(ev vp.Event) bool {
			select {
			case ch <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if err := lb.streamEvents(ctx, p.id, emit); err != nil && ctx.Err() == nil {
			emit(vp.Event{Kind: vp.EventAlert, ProviderID: p.id,
				Message:   "vSphere event stream ended: " + err.Error(),
				Timestamp: time.Now().UTC()})
		}
	}()
	return ch
}

// --- optional interfaces ---

// liveExt gates an optional operation: the capability bit must be advertised and
// the backend must be the real one.
func (p *Provider) liveExt(cap vp.CapabilityMatrix) (*liveBackend, error) {
	if !p.caps.Has(cap) {
		return nil, vp.ErrUnsupported
	}
	lb, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	return lb, nil
}

// DeleteSnapshot removes a single snapshot (RemoveSnapshot_Task; children are kept).
// Requires CapSnapshot + a live backend.
func (p *Provider) DeleteSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapSnapshot)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(snapID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := lb.deleteSnapshot(ctx, vmID, snapID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteSnapshot", vmID), nil
}

// EnterMaintenance puts a host into vSphere maintenance mode
// (EnterMaintenanceMode_Task). vSphere cannot enter maintenance while VMs run on
// the host: with evacuate=false and running VMs it returns ErrConflict; with
// evacuate=true the running VMs are first vMotioned to another host of the same
// cluster (ErrConflict when there is none). Requires CapMaintenance.
func (p *Provider) EnterMaintenance(ctx context.Context, hostID string, evacuate bool) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapMaintenance)
	if err != nil {
		return nil, err
	}
	note, err := lb.enterMaintenance(ctx, hostID, evacuate)
	if err != nil {
		return nil, err
	}
	t := p.finishTask("enterMaintenance", hostID)
	t.Message = note
	return t, nil
}

// ExitMaintenance takes a host out of maintenance mode (ExitMaintenanceMode_Task).
// It is idempotent. Requires CapMaintenance.
func (p *Provider) ExitMaintenance(ctx context.Context, hostID string) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapMaintenance)
	if err != nil {
		return nil, err
	}
	h, err := lb.host(ctx, hostID)
	if err != nil {
		return nil, err
	}
	if h.InMaintenance {
		if err := lb.exitMaintenance(ctx, hostID); err != nil {
			return nil, err
		}
	}
	return p.finishTask("exitMaintenance", hostID), nil
}

// ResizeDisk grows a VM's virtual disk (ReconfigVM_Task editing the disk capacity).
// Shrinking is rejected with ErrInvalidSpec. Requires CapDiskResize.
func (p *Provider) ResizeDisk(ctx context.Context, vmID, diskID string, newCapacityGB float64) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapDiskResize)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(diskID) == "" || newCapacityGB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if err := lb.resizeDisk(ctx, vmID, diskID, newCapacityGB); err != nil {
		return nil, err
	}
	return p.finishTask("resizeDisk", vmID), nil
}

// MarkTemplate converts a VM to a template (MarkAsTemplate) or back
// (MarkAsVirtualMachine). The VM must be powered off (ErrConflict otherwise).
// Requires CapTemplates.
func (p *Provider) MarkTemplate(ctx context.Context, vmID string, isTemplate bool) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapTemplates)
	if err != nil {
		return nil, err
	}
	vm, err := lb.vm(ctx, vmID)
	if err != nil {
		return nil, err
	}
	if vm.Power != powerOff {
		return nil, vp.ErrConflict
	}
	if vm.Template != isTemplate {
		if err := lb.markTemplate(ctx, vmID, isTemplate); err != nil {
			return nil, err
		}
	}
	return p.finishTask("markTemplate", vmID), nil
}

// SetResources applies CPU/memory reservation, limit and shares
// (ReconfigVM_Task cpuAllocation / memoryAllocation). Requires CapResourceControl.
func (p *Provider) SetResources(ctx context.Context, vmID string, spec vp.ResourceSpec) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapResourceControl)
	if err != nil {
		return nil, err
	}
	if spec.CPUShares < 0 || spec.CPUReservationMHz < 0 || spec.CPULimitMHz < 0 ||
		spec.MemoryShares < 0 || spec.MemoryReservationMB < 0 || spec.MemoryLimitMB < 0 {
		return nil, vp.ErrInvalidSpec
	}
	if err := lb.reconfigure(ctx, vmID, vp.VMReconfigureSpec{Resources: &spec}); err != nil {
		return nil, err
	}
	return p.finishTask("setResources", vmID), nil
}

// --- DeviceManager (CapHotPlug): vSphere hot-adds/removes these on a running VM ---

// AttachDisk adds a disk (a new thin VMDK, or an existing one via SourcePath).
func (p *Provider) AttachDisk(ctx context.Context, vmID string, spec vp.DiskSpec) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if err := lb.attachDisk(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("attachDisk", vmID), nil
}

// DetachDisk removes the disk from the VM; its VMDK stays on the datastore.
func (p *Provider) DetachDisk(ctx context.Context, vmID, diskID string) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(diskID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := lb.detachDisk(ctx, vmID, diskID); err != nil {
		return nil, err
	}
	return p.finishTask("detachDisk", vmID), nil
}

// AttachNIC adds a virtual NIC on the requested network.
func (p *Provider) AttachNIC(ctx context.Context, vmID string, spec vp.NICSpec) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if err := lb.attachNIC(ctx, vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("attachNIC", vmID), nil
}

// DetachNIC removes the NIC identified by nicID.
func (p *Provider) DetachNIC(ctx context.Context, vmID, nicID string) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(nicID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := lb.detachNIC(ctx, vmID, nicID); err != nil {
		return nil, err
	}
	return p.finishTask("detachNIC", vmID), nil
}

// MountISO inserts the ISO at isoPath (a datastore path) into the VM's CD-ROM.
func (p *Provider) MountISO(ctx context.Context, vmID, isoPath string) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(isoPath) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := lb.mountISO(ctx, vmID, isoPath); err != nil {
		return nil, err
	}
	return p.finishTask("mountISO", vmID), nil
}

// UnmountISO ejects the media from the VM's CD-ROM.
func (p *Provider) UnmountISO(ctx context.Context, vmID string) (*vp.Task, error) {
	lb, err := p.liveExt(vp.CapHotPlug)
	if err != nil {
		return nil, err
	}
	if err := lb.unmountISO(ctx, vmID); err != nil {
		return nil, err
	}
	return p.finishTask("unmountISO", vmID), nil
}

// compile-time assertions: *Provider satisfies the optional contracts it advertises
// on a live backend (see LiveCaps).
var (
	_ vp.SnapshotManager     = (*Provider)(nil)
	_ vp.MaintenanceProvider = (*Provider)(nil)
	_ vp.DiskResizer         = (*Provider)(nil)
	_ vp.TemplateManager     = (*Provider)(nil)
	_ vp.ResourceController  = (*Provider)(nil)
	_ vp.DeviceManager       = (*Provider)(nil)
)
