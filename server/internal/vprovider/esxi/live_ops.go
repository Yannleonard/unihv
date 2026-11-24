// live_ops.go holds the WRITE operations (and metrics / events) of the real govmomi
// vSphere backend. Every function here performs the official vSphere call, waits for
// the vSphere task and returns its error mapped to a contract sentinel (mapVimErr).
// Nothing reports success unless vSphere did.
package esxi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vmware/govmomi/event"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/performance"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const (
	// taskTimeout bounds a vSphere task when the caller's context has no deadline.
	taskTimeout = 30 * time.Minute
	// defaultGuestID is used when a create spec carries no guest OS id.
	defaultGuestID = "otherGuest64"
)

// vmObject returns the govmomi handle for a VM moRef.
func (b *liveBackend) vmObject(id string) (*vim25.Client, *object.VirtualMachine, error) {
	c, err := b.vim()
	if err != nil {
		return nil, nil, err
	}
	return c, object.NewVirtualMachine(c, vmRef(id)), nil
}

// wait waits for a vSphere task started by a govmomi call and maps its error.
func wait(ctx context.Context, t *object.Task, err error) (*types.TaskInfo, error) {
	if err != nil {
		return nil, mapVimErr(err)
	}
	info, err := t.WaitForResult(ctx, nil)
	if err != nil {
		return nil, mapVimErr(err)
	}
	return info, nil
}

// --- reference resolution ---

// resolveDatastore resolves a datastore given by moRef value or by name.
func (b *liveBackend) resolveDatastore(ctx context.Context, idOrName string) (types.ManagedObjectReference, string, error) {
	var dss []mo.Datastore
	if err := b.retrieve(ctx, "Datastore", []string{"name"}, &dss); err != nil {
		return types.ManagedObjectReference{}, "", err
	}
	for i := range dss {
		if dss[i].Self.Value == idOrName || dss[i].Name == idOrName {
			return dss[i].Self, dss[i].Name, nil
		}
	}
	return types.ManagedObjectReference{}, "", fmt.Errorf("%w: datastore %q does not exist", vp.ErrInvalidSpec, idOrName)
}

// resolveNetwork resolves a network (standard port group, distributed port group or
// opaque network) given by moRef value or by name, and returns the matching
// ethernet-card backing.
func (b *liveBackend) resolveNetwork(ctx context.Context, idOrName string) (types.BaseVirtualDeviceBackingInfo, error) {
	c, err := b.vim()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(idOrName) == "" {
		return nil, fmt.Errorf("%w: a NIC needs a network id", vp.ErrInvalidSpec)
	}
	var nets []mo.Network
	if err := b.retrieve(ctx, "Network", []string{"name"}, &nets); err != nil {
		return nil, err
	}
	for i := range nets {
		if nets[i].Self.Value != idOrName && nets[i].Name != idOrName {
			continue
		}
		ref, ok := object.NewReference(c, nets[i].Self).(object.NetworkReference)
		if !ok {
			return nil, fmt.Errorf("%w: %s is not a network a NIC can attach to", vp.ErrInvalidSpec, idOrName)
		}
		backing, err := ref.EthernetCardBackingInfo(ctx)
		if err != nil {
			return nil, mapVimErr(err)
		}
		return backing, nil
	}
	return nil, fmt.Errorf("%w: network %q does not exist", vp.ErrInvalidSpec, idOrName)
}

// placement is where a new VM goes.
type placement struct {
	pool   types.ManagedObjectReference
	host   *types.ManagedObjectReference // nil = let the cluster place it
	folder types.ManagedObjectReference  // the datacenter's VM folder
	crRef  types.ManagedObjectReference  // owning (Cluster)ComputeResource
}

// computeResourcePool returns the root resource pool of a (Cluster)ComputeResource.
func (b *liveBackend) computeResourcePool(ctx context.Context, cr types.ManagedObjectReference) (types.ManagedObjectReference, error) {
	var moCR mo.ComputeResource
	if err := b.retrieveOne(ctx, cr, []string{"resourcePool"}, &moCR); err != nil {
		return types.ManagedObjectReference{}, err
	}
	if moCR.ResourcePool == nil {
		return types.ManagedObjectReference{}, fmt.Errorf("esxi: compute resource %s has no resource pool", cr.Value)
	}
	return *moCR.ResourcePool, nil
}

// hostComputeResource returns the (Cluster)ComputeResource owning a host.
func (b *liveBackend) hostComputeResource(ctx context.Context, hostID string) (types.ManagedObjectReference, error) {
	var h mo.HostSystem
	if err := b.retrieveOne(ctx, hostRef(hostID), []string{"parent"}, &h); err != nil {
		return types.ManagedObjectReference{}, err
	}
	if h.Parent == nil {
		return types.ManagedObjectReference{}, fmt.Errorf("esxi: host %s has no compute resource", hostID)
	}
	return *h.Parent, nil
}

// vmFolderOf returns the VM folder of the datacenter that contains ref.
func (b *liveBackend) vmFolderOf(ctx context.Context, ref types.ManagedObjectReference) (types.ManagedObjectReference, error) {
	c, err := b.vim()
	if err != nil {
		return types.ManagedObjectReference{}, err
	}
	ancestors, err := mo.Ancestors(ctx, c, c.ServiceContent.PropertyCollector, ref)
	if err != nil {
		return types.ManagedObjectReference{}, mapVimErr(err)
	}
	for _, a := range ancestors {
		if a.Self.Type != "Datacenter" {
			continue
		}
		var dc mo.Datacenter
		if err := b.retrieveOne(ctx, a.Self, []string{"vmFolder"}, &dc); err != nil {
			return types.ManagedObjectReference{}, err
		}
		return dc.VmFolder, nil
	}
	return types.ManagedObjectReference{}, fmt.Errorf("esxi: no datacenter found above %s", ref.Value)
}

// place resolves the placement of a new VM: the requested host, else the requested
// cluster, else the first compute resource (by name) of the inventory.
func (b *liveBackend) place(ctx context.Context, hostID, clusterID string) (*placement, error) {
	pl := &placement{}
	switch {
	case hostID != "":
		cr, err := b.hostComputeResource(ctx, hostID)
		if err != nil {
			if errors.Is(err, vp.ErrNotFound) {
				return nil, fmt.Errorf("%w: host %q does not exist", vp.ErrInvalidSpec, hostID)
			}
			return nil, err
		}
		h := hostRef(hostID)
		pl.host, pl.crRef = &h, cr
	case clusterID != "":
		pl.crRef = types.ManagedObjectReference{Type: "ClusterComputeResource", Value: clusterID}
	default:
		var crs []mo.ComputeResource
		if err := b.retrieve(ctx, "ComputeResource", []string{"name"}, &crs); err != nil {
			return nil, err
		}
		if len(crs) == 0 {
			return nil, fmt.Errorf("%w: the inventory has no host or cluster to place the VM on", vp.ErrConflict)
		}
		sort.Slice(crs, func(i, j int) bool { return crs[i].Name < crs[j].Name })
		pl.crRef = crs[0].Self
	}
	pool, err := b.computeResourcePool(ctx, pl.crRef)
	if err != nil {
		if errors.Is(err, vp.ErrNotFound) {
			return nil, fmt.Errorf("%w: cluster %q does not exist", vp.ErrInvalidSpec, clusterID)
		}
		return nil, err
	}
	pl.pool = pool
	folder, err := b.vmFolderOf(ctx, pl.crRef)
	if err != nil {
		return nil, err
	}
	pl.folder = folder
	return pl, nil
}

// homeDatastore picks the datastore of the VM home directory when the spec names
// none: the accessible datastore of the target compute resource with the most free
// space.
func (b *liveBackend) homeDatastore(ctx context.Context, cr types.ManagedObjectReference) (string, error) {
	var moCR mo.ComputeResource
	if err := b.retrieveOne(ctx, cr, []string{"datastore"}, &moCR); err != nil {
		return "", err
	}
	c, err := b.vim()
	if err != nil {
		return "", err
	}
	best, bestFree := "", int64(-1)
	for _, ref := range moCR.Datastore {
		var ds mo.Datastore
		if err := b.retrieveOne(ctx, ref, []string{"name", "summary"}, &ds); err != nil {
			return "", err
		}
		if !ds.Summary.Accessible {
			continue
		}
		if ds.Summary.FreeSpace > bestFree {
			best, bestFree = ds.Name, ds.Summary.FreeSpace
		}
	}
	_ = c
	if best == "" {
		return "", fmt.Errorf("%w: no accessible datastore on the target host/cluster", vp.ErrConflict)
	}
	return best, nil
}

// --- device builders ---

// newDisk builds a VirtualDisk for spec attached to controller. A size-only spec
// creates a new VMDK (thin unless Provisioning == "thick") on the requested
// datastore (the VM home when none is given); a SourcePath spec attaches that
// existing VMDK. devices is the working device list (used for unit numbers).
func (b *liveBackend) newDisk(ctx context.Context, devices object.VirtualDeviceList, controller types.BaseVirtualController, spec vp.DiskSpec) (*types.VirtualDisk, error) {
	if spec.Format != "" && spec.Format != vp.DiskVMDK {
		return nil, fmt.Errorf("%w: vSphere disks are VMDK, not %q", vp.ErrInvalidSpec, spec.Format)
	}
	thin := true
	switch strings.ToLower(spec.Provisioning) {
	case "", "thin":
	case "thick":
		thin = false
	default:
		return nil, fmt.Errorf("%w: unknown provisioning %q (thin|thick)", vp.ErrInvalidSpec, spec.Provisioning)
	}
	var dsRef types.ManagedObjectReference
	fileName := ""
	switch {
	case spec.SourcePath != "":
		fileName = spec.SourcePath
	case spec.CapacityGB <= 0:
		return nil, fmt.Errorf("%w: a new disk needs a capacity", vp.ErrInvalidSpec)
	case spec.StorageID != "":
		ref, name, err := b.resolveDatastore(ctx, spec.StorageID)
		if err != nil {
			return nil, err
		}
		dsRef, fileName = ref, fmt.Sprintf("[%s]", name)
	}
	disk := devices.CreateDisk(controller, dsRef, "")
	backing := disk.Backing.(*types.VirtualDiskFlatVer2BackingInfo)
	backing.FileName = fileName
	backing.ThinProvisioned = types.NewBool(thin)
	if spec.SourcePath == "" {
		kb := int64(spec.CapacityGB * bytesPerGB / 1024)
		disk.CapacityInKB = kb
		disk.CapacityInBytes = kb * 1024
	}
	if q := spec.QoS; q != nil {
		if q.ReadIOPS != 0 || q.WriteIOPS != 0 || q.ReadBytesSec != 0 || q.WriteBytesSec != 0 || q.TotalBytesSec != 0 {
			return nil, fmt.Errorf("%w: vSphere only supports a total IOPS limit per disk", vp.ErrInvalidSpec)
		}
		if q.TotalIOPS > 0 {
			disk.StorageIOAllocation = &types.StorageIOAllocationInfo{Limit: types.NewInt64(q.TotalIOPS)}
		}
	}
	return disk, nil
}

// newNIC builds an ethernet card for spec on the requested network.
func (b *liveBackend) newNIC(ctx context.Context, devices object.VirtualDeviceList, spec vp.NICSpec) (types.BaseVirtualDevice, error) {
	backing, err := b.resolveNetwork(ctx, spec.NetworkID)
	if err != nil {
		return nil, err
	}
	nic, err := devices.CreateEthernetCard(nicModelOrDefault(strings.ToLower(spec.Model)), backing)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", vp.ErrInvalidSpec, err)
	}
	card := nic.(types.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	card.Key = devices.NewKey()
	if spec.MAC != "" {
		card.AddressType = string(types.VirtualEthernetCardMacTypeManual)
		card.MacAddress = spec.MAC
	} else {
		card.AddressType = string(types.VirtualEthernetCardMacTypeGenerated)
	}
	card.Connectable = &types.VirtualDeviceConnectInfo{StartConnected: true, Connected: true, AllowGuestControl: true}
	return nic, nil
}

// addSpecs turns new devices into "add" device changes (new disks get the create
// file operation; an attached existing VMDK gets none).
func addSpecs(devs object.VirtualDeviceList) ([]types.BaseVirtualDeviceConfigSpec, error) {
	return devs.ConfigSpec(types.VirtualDeviceConfigSpecOperationAdd)
}

// labelOptions converts labels into ExtraConfig options (an empty value removes the
// key, which is how vSphere deletes an ExtraConfig entry).
func labelOptions(labels map[string]string) []types.BaseOptionValue {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]types.BaseOptionValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, &types.OptionValue{Key: labelExtraConfigPrefix + k, Value: labels[k]})
	}
	return out
}

// --- lifecycle ---

// vmCreate creates a VM with CreateVM_Task: name, CPU, memory, firmware, a
// paravirtual SCSI controller, every requested disk (on its datastore, thin by
// default) and every requested NIC (on its network). It returns the moRef vCenter
// assigned. A failure in a post-create step (boot ISO, mark-as-template) destroys
// the half-built VM so no partial VM is left behind.
func (b *liveBackend) vmCreate(ctx context.Context, spec vp.VMSpec) (string, error) {
	c, err := b.vim()
	if err != nil {
		return "", err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()

	if spec.TPM {
		return "", fmt.Errorf("%w: a vTPM needs a vSphere key provider, which this provider does not configure", vp.ErrInvalidSpec)
	}
	if spec.CloudInit != nil || spec.Sysprep != nil {
		return "", fmt.Errorf("%w: guest customization (cloud-init / sysprep) is not implemented for vSphere", vp.ErrInvalidSpec)
	}

	pl, err := b.place(ctx, spec.HostID, spec.ClusterID)
	if err != nil {
		return "", err
	}

	// VM home datastore: the first new disk's datastore, else the roomiest one.
	homeDS := ""
	for _, d := range spec.Disks {
		if d.StorageID != "" && d.SourcePath == "" {
			_, name, err := b.resolveDatastore(ctx, d.StorageID)
			if err != nil {
				return "", err
			}
			homeDS = name
			break
		}
	}
	if homeDS == "" {
		if homeDS, err = b.homeDatastore(ctx, pl.crRef); err != nil {
			return "", err
		}
	}

	cfg := types.VirtualMachineConfigSpec{
		Name:     spec.Name,
		NumCPUs:  int32(spec.VCPUs),
		MemoryMB: spec.MemoryMB,
		GuestId:  spec.GuestOS,
		Files:    &types.VirtualMachineFileInfo{VmPathName: fmt.Sprintf("[%s]", homeDS)},
	}
	if cfg.GuestId == "" {
		cfg.GuestId = defaultGuestID
	}
	firmware := spec.Firmware
	if spec.SecureBoot {
		firmware = vp.FirmwareUEFI
		cfg.BootOptions = &types.VirtualMachineBootOptions{EfiSecureBootEnabled: types.NewBool(true)}
	}
	switch firmware {
	case vp.FirmwareUEFI:
		cfg.Firmware = string(types.GuestOsDescriptorFirmwareTypeEfi)
	case vp.FirmwareBIOS:
		cfg.Firmware = string(types.GuestOsDescriptorFirmwareTypeBios)
	case "":
	default:
		return "", fmt.Errorf("%w: unknown firmware %q", vp.ErrInvalidSpec, firmware)
	}
	if cpu := spec.CPU; cpu != nil && cpu.Sockets > 0 && cpu.CoresPerSocket > 0 {
		threads := cpu.ThreadsPerCore
		if threads <= 0 {
			threads = 1
		}
		perSocket := int32(cpu.CoresPerSocket * threads)
		cfg.NumCoresPerSocket = &perSocket
		cfg.NumCPUs = int32(cpu.Sockets) * perSocket
	}
	if len(spec.Labels) > 0 {
		cfg.ExtraConfig = labelOptions(spec.Labels)
	}

	var devices object.VirtualDeviceList
	if len(spec.Disks) > 0 {
		scsi, err := devices.CreateSCSIController("pvscsi")
		if err != nil {
			return "", fmt.Errorf("esxi: build SCSI controller: %w", err)
		}
		devices = append(devices, scsi)
		controller := scsi.(types.BaseVirtualController)
		for _, d := range spec.Disks {
			disk, err := b.newDisk(ctx, devices, controller, d)
			if err != nil {
				return "", err
			}
			devices = append(devices, disk)
		}
	}
	for _, n := range spec.NICs {
		nic, err := b.newNIC(ctx, devices, n)
		if err != nil {
			return "", err
		}
		devices = append(devices, nic)
	}
	if cfg.DeviceChange, err = addSpecs(devices); err != nil {
		return "", err
	}

	// vCenter refuses two VMs of the same name in one folder (DuplicateName). Check
	// it up front so the caller gets a clean conflict before any file is created.
	existing, err := object.NewSearchIndex(c).FindChild(ctx, pl.folder, spec.Name)
	if err != nil {
		return "", mapVimErr(err)
	}
	if existing != nil {
		return "", fmt.Errorf("%w: a VM named %q already exists (%s)", vp.ErrConflict, spec.Name, existing.Reference().Value)
	}

	folder := object.NewFolder(c, pl.folder)
	pool := object.NewResourcePool(c, pl.pool)
	var hostObj *object.HostSystem
	if pl.host != nil {
		hostObj = object.NewHostSystem(c, *pl.host)
	}
	t, err := folder.CreateVM(ctx, cfg, pool, hostObj)
	info, err := wait(ctx, t, err)
	if err != nil {
		return "", err
	}
	ref, ok := info.Result.(types.ManagedObjectReference)
	if !ok || ref.Value == "" {
		return "", fmt.Errorf("esxi: CreateVM_Task succeeded but returned no VM reference")
	}

	// Post-create steps; undo the VM if one fails.
	rollback := func(cause error) (string, error) {
		rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer rcancel()
		if derr := b.vmDestroy(rctx, ref.Value, true); derr != nil {
			return "", fmt.Errorf("%w (and the partially created VM %s could not be removed: %v)", cause, ref.Value, derr)
		}
		return "", cause
	}
	if spec.BootISO != "" {
		if err := b.mountISO(ctx, ref.Value, spec.BootISO); err != nil {
			return rollback(fmt.Errorf("esxi: attach boot ISO: %w", err))
		}
	}
	if spec.IsTemplate {
		if err := b.markTemplate(ctx, ref.Value, true); err != nil {
			return rollback(fmt.Errorf("esxi: mark as template: %w", err))
		}
	}
	return ref.Value, nil
}

// vmDestroy removes a VM. deleteDisks=true is Destroy_Task (VM + its files);
// deleteDisks=false is UnregisterVM (the VM leaves the inventory, its disks stay on
// the datastore).
func (b *liveBackend) vmDestroy(ctx context.Context, id string, deleteDisks bool) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	if !deleteDisks {
		return mapVimErr(vm.Unregister(ctx))
	}
	t, err := vm.Destroy(ctx)
	_, err = wait(ctx, t, err)
	return err
}

// powerOn / powerOff / suspend / reset are the hard power transitions.
func (b *liveBackend) powerOn(ctx context.Context, id string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	t, err := vm.PowerOn(ctx)
	_, err = wait(ctx, t, err)
	return err
}

func (b *liveBackend) powerOff(ctx context.Context, id string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	t, err := vm.PowerOff(ctx)
	_, err = wait(ctx, t, err)
	return err
}

func (b *liveBackend) suspend(ctx context.Context, id string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	t, err := vm.Suspend(ctx)
	_, err = wait(ctx, t, err)
	return err
}

// reset is ResetVM_Task (a hard reset of a running VM).
func (b *liveBackend) reset(ctx context.Context, id string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	t, err := vm.Reset(ctx)
	_, err = wait(ctx, t, err)
	return err
}

// powerStop stops a VM, gracefully when it can:
//
//   - VMware Tools running  -> ShutdownGuest, then wait (guestShutdownTimeout) for
//     the guest to reach poweredOff. If it does not, an ERROR is returned — the VM
//     is NOT hard-killed behind the caller's back.
//   - VMware Tools not running (or not installed) -> PowerOffVM_Task, the documented
//     contract fallback ("graceful guest shutdown where supported, else power-off").
//
// It returns the method used ("guest-shutdown" | "power-off").
func (b *liveBackend) powerStop(ctx context.Context, id string, toolsRunning bool) (string, error) {
	if !toolsRunning {
		return "power-off", b.powerOff(ctx, id)
	}
	_, vm, err := b.vmObject(id)
	if err != nil {
		return "", err
	}
	if err := vm.ShutdownGuest(ctx); err != nil {
		return "", mapVimErr(err)
	}
	wctx, cancel := context.WithTimeout(ctx, b.guestShutdownTimeout)
	defer cancel()
	if err := vm.WaitForPowerState(wctx, types.VirtualMachinePowerStatePoweredOff); err != nil {
		return "", fmt.Errorf("esxi: guest shutdown was requested but the VM did not power off within %s: %w",
			b.guestShutdownTimeout, err)
	}
	return "guest-shutdown", nil
}

// reconfigure applies a partial reconfigure with ReconfigVM_Task: CPU, memory, new
// disks, new NICs, labels (ExtraConfig) and CPU/memory resource allocation.
func (b *liveBackend) reconfigure(ctx context.Context, id string, spec vp.VMReconfigureSpec) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()

	var cfg types.VirtualMachineConfigSpec
	if spec.VCPUs != nil {
		cfg.NumCPUs = int32(*spec.VCPUs)
	}
	if spec.MemoryMB != nil {
		cfg.MemoryMB = *spec.MemoryMB
	}
	if len(spec.Labels) > 0 {
		cfg.ExtraConfig = labelOptions(spec.Labels)
	}
	if spec.Resources != nil {
		cfg.CpuAllocation, cfg.MemoryAllocation = resourceAllocations(*spec.Resources)
	}
	if len(spec.AddDisks) > 0 || len(spec.AddNICs) > 0 {
		devices, err := vm.Device(ctx)
		if err != nil {
			return mapVimErr(err)
		}
		var added object.VirtualDeviceList
		if len(spec.AddDisks) > 0 {
			controller, cdev, err := diskController(devices)
			if err != nil {
				return err
			}
			if cdev != nil {
				added = append(added, cdev)
				devices = append(devices, cdev)
			}
			for _, d := range spec.AddDisks {
				disk, err := b.newDisk(ctx, devices, controller, d)
				if err != nil {
					return err
				}
				added = append(added, disk)
				devices = append(devices, disk)
			}
		}
		for _, n := range spec.AddNICs {
			nic, err := b.newNIC(ctx, devices, n)
			if err != nil {
				return err
			}
			added = append(added, nic)
			devices = append(devices, nic)
		}
		if cfg.DeviceChange, err = addSpecs(added); err != nil {
			return err
		}
	}
	t, err := vm.Reconfigure(ctx, cfg)
	_, err = wait(ctx, t, err)
	return err
}

// diskController returns the SCSI controller new disks attach to. When the VM has
// none, a new paravirtual controller device is returned as well (to be added in the
// same reconfigure).
func diskController(devices object.VirtualDeviceList) (types.BaseVirtualController, types.BaseVirtualDevice, error) {
	if c := devices.PickController((*types.VirtualSCSIController)(nil)); c != nil {
		return c, nil, nil
	}
	scsi, err := devices.CreateSCSIController("pvscsi")
	if err != nil {
		return nil, nil, fmt.Errorf("esxi: build SCSI controller: %w", err)
	}
	return scsi.(types.BaseVirtualController), scsi, nil
}

// resourceAllocations converts the normalized resource spec into vSphere CPU and
// memory allocations. Zero fields stay unset (nil = leave unchanged).
func resourceAllocations(r vp.ResourceSpec) (*types.ResourceAllocationInfo, *types.ResourceAllocationInfo) {
	build := func(shares, reservation, limit int64) *types.ResourceAllocationInfo {
		if shares == 0 && reservation == 0 && limit == 0 {
			return nil
		}
		a := &types.ResourceAllocationInfo{}
		if shares > 0 {
			a.Shares = &types.SharesInfo{Level: types.SharesLevelCustom, Shares: int32(shares)}
		}
		if reservation > 0 {
			a.Reservation = types.NewInt64(reservation)
		}
		if limit > 0 {
			a.Limit = types.NewInt64(limit)
		}
		return a
	}
	return build(r.CPUShares, r.CPUReservationMHz, r.CPULimitMHz),
		build(r.MemoryShares, r.MemoryReservationMB, r.MemoryLimitMB)
}

// --- snapshots ---

// snapshotTree reads a VM's snapshot info (nil when it has none).
func (b *liveBackend) snapshotTree(ctx context.Context, id string) (*types.VirtualMachineSnapshotInfo, error) {
	var moVM mo.VirtualMachine
	if err := b.retrieveOne(ctx, vmRef(id), []string{"snapshot"}, &moVM); err != nil {
		return nil, err
	}
	if moVM.Self.Value == "" {
		return nil, vp.ErrNotFound
	}
	return moVM.Snapshot, nil
}

func (b *liveBackend) snapshots(ctx context.Context, id string) ([]vp.Snapshot, error) {
	info, err := b.snapshotTree(ctx, id)
	if err != nil {
		return nil, err
	}
	out := []vp.Snapshot{}
	if info == nil {
		return out, nil
	}
	current := ""
	if info.CurrentSnapshot != nil {
		current = info.CurrentSnapshot.Value
	}
	var walk func(tree []types.VirtualMachineSnapshotTree, parent string)
	walk = func(tree []types.VirtualMachineSnapshotTree, parent string) {
		for i := range tree {
			node := &tree[i]
			out = append(out, vp.Snapshot{
				ID:          node.Snapshot.Value,
				VMID:        id,
				Name:        node.Name,
				Description: node.Description,
				ParentID:    parent,
				// A snapshot taken with memory records the VM as powered on.
				HasMemory: node.State == types.VirtualMachinePowerStatePoweredOn,
				IsCurrent: node.Snapshot.Value == current,
				CreatedAt: node.CreateTime,
			})
			walk(node.ChildSnapshotList, node.Snapshot.Value)
		}
	}
	walk(info.RootSnapshotList, "")
	return out, nil
}

// snapshotCreate is CreateSnapshot_Task honouring the memory and quiesce options;
// it returns the new snapshot's moRef.
func (b *liveBackend) snapshotCreate(ctx context.Context, id string, opts vp.SnapshotOptions) (string, error) {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return "", err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	t, err := vm.CreateSnapshot(ctx, opts.Name, opts.Description, opts.Memory, opts.Quiesce)
	info, err := wait(ctx, t, err)
	if err != nil {
		return "", err
	}
	if ref, ok := info.Result.(types.ManagedObjectReference); ok {
		return ref.Value, nil
	}
	return "", nil
}

// snapshotRef verifies snapID belongs to the VM and returns its reference.
func (b *liveBackend) snapshotRef(ctx context.Context, id, snapID string) (types.ManagedObjectReference, error) {
	info, err := b.snapshotTree(ctx, id)
	if err != nil {
		return types.ManagedObjectReference{}, err
	}
	if info == nil || !snapshotExists(info.RootSnapshotList, snapID) {
		return types.ManagedObjectReference{}, fmt.Errorf("%w: snapshot %q", vp.ErrNotFound, snapID)
	}
	return types.ManagedObjectReference{Type: "VirtualMachineSnapshot", Value: snapID}, nil
}

// revertSnapshot is RevertToSnapshot_Task on the snapshot object.
func (b *liveBackend) revertSnapshot(ctx context.Context, id, snapID string) error {
	c, err := b.vim()
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	ref, err := b.snapshotRef(ctx, id, snapID)
	if err != nil {
		return err
	}
	res, err := methods.RevertToSnapshot_Task(ctx, c, &types.RevertToSnapshot_Task{This: ref})
	if err != nil {
		return mapVimErr(err)
	}
	_, err = wait(ctx, object.NewTask(c, res.Returnval), nil)
	return err
}

// deleteSnapshot is RemoveSnapshot_Task on a single snapshot (children are kept and
// re-parented; the disk chain is consolidated).
func (b *liveBackend) deleteSnapshot(ctx context.Context, id, snapID string) error {
	c, err := b.vim()
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	ref, err := b.snapshotRef(ctx, id, snapID)
	if err != nil {
		return err
	}
	res, err := methods.RemoveSnapshot_Task(ctx, c, &types.RemoveSnapshot_Task{
		This:           ref,
		RemoveChildren: false,
		Consolidate:    types.NewBool(true),
	})
	if err != nil {
		return mapVimErr(err)
	}
	_, err = wait(ctx, object.NewTask(c, res.Returnval), nil)
	return err
}

func snapshotExists(tree []types.VirtualMachineSnapshotTree, id string) bool {
	for i := range tree {
		if tree[i].Snapshot.Value == id {
			return true
		}
		if snapshotExists(tree[i].ChildSnapshotList, id) {
			return true
		}
	}
	return false
}

// --- clone ---

// buildCloneSpec assembles the CloneVM_Task spec. A LINKED clone is requested only
// when asked for AND the source has a current snapshot to anchor the child disks on
// (DiskMoveType createNewChildDiskBacking); otherwise the clone is a full,
// independent copy.
func buildCloneSpec(spec vp.CloneSpec, currentSnapshot, host, pool, datastore *types.ManagedObjectReference) types.VirtualMachineCloneSpec {
	cs := types.VirtualMachineCloneSpec{
		PowerOn: spec.PowerOn,
		Location: types.VirtualMachineRelocateSpec{
			Host:      host,
			Pool:      pool,
			Datastore: datastore,
		},
	}
	if spec.Linked && currentSnapshot != nil {
		cs.Snapshot = currentSnapshot
		cs.Location.DiskMoveType = string(types.VirtualMachineRelocateDiskMoveOptionsCreateNewChildDiskBacking)
	}
	return cs
}

// clone is CloneVM_Task. It returns the new VM's moRef.
func (b *liveBackend) clone(ctx context.Context, id string, spec vp.CloneSpec) (string, error) {
	c, vm, err := b.vmObject(id)
	if err != nil {
		return "", err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()

	var src mo.VirtualMachine
	if err := b.retrieveOne(ctx, vmRef(id), []string{"parent", "snapshot", "resourcePool", "runtime.host"}, &src); err != nil {
		return "", err
	}
	// Destination folder: the source VM's folder (the datacenter VM folder when the
	// source lives in a vApp).
	var folderRef types.ManagedObjectReference
	if src.Parent != nil && src.Parent.Type == "Folder" {
		folderRef = *src.Parent
	} else if folderRef, err = b.vmFolderOf(ctx, vmRef(id)); err != nil {
		return "", err
	}

	var host, pool, datastore *types.ManagedObjectReference
	poolHost := ""
	switch {
	case spec.HostID != "":
		h := hostRef(spec.HostID)
		host = &h
		poolHost = spec.HostID
	case src.ResourcePool == nil && src.Runtime.Host != nil:
		// A template has no resource pool: the clone needs one.
		poolHost = src.Runtime.Host.Value
	}
	if poolHost != "" {
		cr, err := b.hostComputeResource(ctx, poolHost)
		if err != nil {
			if errors.Is(err, vp.ErrNotFound) {
				return "", fmt.Errorf("%w: host %q does not exist", vp.ErrInvalidSpec, poolHost)
			}
			return "", err
		}
		p, err := b.computeResourcePool(ctx, cr)
		if err != nil {
			return "", err
		}
		pool = &p
	}
	if spec.StorageID != "" {
		ref, _, err := b.resolveDatastore(ctx, spec.StorageID)
		if err != nil {
			return "", err
		}
		datastore = &ref
	}
	var current *types.ManagedObjectReference
	if src.Snapshot != nil {
		current = src.Snapshot.CurrentSnapshot
	}

	t, err := vm.Clone(ctx, object.NewFolder(c, folderRef), spec.Name, buildCloneSpec(spec, current, host, pool, datastore))
	info, err := wait(ctx, t, err)
	if err != nil {
		return "", err
	}
	ref, ok := info.Result.(types.ManagedObjectReference)
	if !ok || ref.Value == "" {
		return "", fmt.Errorf("esxi: CloneVM_Task succeeded but returned no VM reference")
	}
	if spec.PowerOn {
		// CloneSpec.powerOn is honoured by vCenter; verify it and power the clone on
		// explicitly if the server left it off, so "powered on" is never assumed.
		clone := object.NewVirtualMachine(c, ref)
		state, err := clone.PowerState(ctx)
		if err != nil {
			return ref.Value, fmt.Errorf("esxi: clone %s created but its power state is unknown: %w", ref.Value, mapVimErr(err))
		}
		if state != types.VirtualMachinePowerStatePoweredOn {
			if err := b.powerOn(ctx, ref.Value); err != nil {
				return ref.Value, fmt.Errorf("esxi: clone %s created but could not be powered on: %w", ref.Value, err)
			}
		}
	}
	return ref.Value, nil
}

// --- migration ---

// migrate performs a real vMotion / relocate (RelocateVM_Task) to targetHost, and to
// targetStorage when given (storage vMotion). vSphere migrates a powered-on VM live
// and a powered-off one cold; the VM's power state is never changed here.
func (b *liveBackend) migrate(ctx context.Context, id, targetHost, targetStorage string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()

	var src mo.VirtualMachine
	if err := b.retrieveOne(ctx, vmRef(id), []string{"runtime.host", "resourcePool"}, &src); err != nil {
		return err
	}
	target := hostRef(targetHost)
	spec := types.VirtualMachineRelocateSpec{Host: &target}

	// Moving to a host of ANOTHER compute resource requires the destination pool.
	dstCR, err := b.hostComputeResource(ctx, targetHost)
	if err != nil {
		return err
	}
	srcCR := types.ManagedObjectReference{}
	if src.Runtime.Host != nil {
		if srcCR, err = b.hostComputeResource(ctx, src.Runtime.Host.Value); err != nil {
			return err
		}
	}
	if srcCR != dstCR {
		pool, err := b.computeResourcePool(ctx, dstCR)
		if err != nil {
			return err
		}
		spec.Pool = &pool
	}
	if targetStorage != "" {
		ds, _, err := b.resolveDatastore(ctx, targetStorage)
		if err != nil {
			return err
		}
		spec.Datastore = &ds
	}
	t, err := vm.Relocate(ctx, spec, types.VirtualMachineMovePriorityDefaultPriority)
	_, err = wait(ctx, t, err)
	return err
}

// --- host maintenance ---

// enterMaintenance puts a host into maintenance mode (EnterMaintenanceMode_Task).
// vSphere cannot complete that task while VMs are running on the host, so:
//
//   - evacuate=false with running VMs -> vp.ErrConflict (nothing is changed);
//   - evacuate=true -> every running VM is first vMotioned to another connected,
//     non-maintenance host of the SAME cluster; if there is none, vp.ErrConflict.
//
// It returns a human-readable note describing what was done.
func (b *liveBackend) enterMaintenance(ctx context.Context, hostID string, evacuate bool) (string, error) {
	c, err := b.vim()
	if err != nil {
		return "", err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()

	h, err := b.host(ctx, hostID)
	if err != nil {
		return "", err
	}
	if h.InMaintenance {
		return "host is already in maintenance mode", nil
	}
	vms, err := b.vms(ctx)
	if err != nil {
		return "", err
	}
	var running []*vsphereVM
	for _, vm := range vms {
		if vm.HostRef == hostID && vm.Power == powerOn {
			running = append(running, vm)
		}
	}
	note := "host entered maintenance mode"
	if len(running) > 0 {
		if !evacuate {
			return "", fmt.Errorf("%w: %d VM(s) are running on host %s; evacuate them or power them off first",
				vp.ErrConflict, len(running), hostID)
		}
		hosts, err := b.hosts(ctx)
		if err != nil {
			return "", err
		}
		var targets []string
		for _, o := range hosts {
			if o.MoRef != hostID && h.ClusterID != "" && o.ClusterID == h.ClusterID &&
				o.ConnectionState == "connected" && !o.InMaintenance {
				targets = append(targets, o.MoRef)
			}
		}
		if len(targets) == 0 {
			return "", fmt.Errorf("%w: no other connected host in the cluster to evacuate %d running VM(s) to",
				vp.ErrConflict, len(running))
		}
		sort.Strings(targets)
		for i, vm := range running {
			target := targets[i%len(targets)]
			if err := b.migrate(ctx, vm.MoRef, target, ""); err != nil {
				return "", fmt.Errorf("esxi: evacuation stopped after %d of %d VM(s): migrating %s to %s: %w",
					i, len(running), vm.MoRef, target, err)
			}
		}
		note = fmt.Sprintf("evacuated %d running VM(s); host entered maintenance mode", len(running))
	}
	timeout := int32(0) // 0 = no server-side timeout; the context bounds the wait
	t, err := object.NewHostSystem(c, hostRef(hostID)).EnterMaintenanceMode(ctx, timeout, evacuate, nil)
	if _, err := wait(ctx, t, err); err != nil {
		return "", err
	}
	return note, nil
}

// exitMaintenance is ExitMaintenanceMode_Task.
func (b *liveBackend) exitMaintenance(ctx context.Context, hostID string) error {
	c, err := b.vim()
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	t, err := object.NewHostSystem(c, hostRef(hostID)).ExitMaintenanceMode(ctx, 0)
	_, err = wait(ctx, t, err)
	return err
}

// --- templates ---

// markTemplate is MarkAsTemplate / MarkAsVirtualMachine. Converting a template back
// needs a resource pool: the root pool of the compute resource of the host the
// template is registered on.
func (b *liveBackend) markTemplate(ctx context.Context, id string, isTemplate bool) error {
	c, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	if isTemplate {
		return mapVimErr(vm.MarkAsTemplate(ctx))
	}
	var src mo.VirtualMachine
	if err := b.retrieveOne(ctx, vmRef(id), []string{"runtime.host"}, &src); err != nil {
		return err
	}
	if src.Runtime.Host == nil {
		return fmt.Errorf("%w: template %s is not registered on a host", vp.ErrConflict, id)
	}
	cr, err := b.hostComputeResource(ctx, src.Runtime.Host.Value)
	if err != nil {
		return err
	}
	pool, err := b.computeResourcePool(ctx, cr)
	if err != nil {
		return err
	}
	host := object.NewHostSystem(c, *src.Runtime.Host)
	return mapVimErr(vm.MarkAsVirtualMachine(ctx, *object.NewResourcePool(c, pool), host))
}

// --- devices (hot-plug: vSphere applies these to a running VM without a reboot) ---

// deviceKey extracts the vSphere device key from a normalized Disk.ID / NIC.ID
// ("<vmMoRef>-disk-<key>" / "<vmMoRef>-nic-<key>") or from a bare key.
func deviceKey(vmID, kind, deviceID string) (int32, error) {
	raw := strings.TrimPrefix(deviceID, vmID+"-"+kind+"-")
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("%w: %q is not a %s id of VM %s", vp.ErrInvalidSpec, deviceID, kind, vmID)
	}
	return int32(n), nil
}

// attachDisk adds a disk (new VMDK or an existing one via SourcePath).
func (b *liveBackend) attachDisk(ctx context.Context, id string, spec vp.DiskSpec) error {
	return b.reconfigure(ctx, id, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{spec}})
}

// attachNIC adds an ethernet card.
func (b *liveBackend) attachNIC(ctx context.Context, id string, spec vp.NICSpec) error {
	return b.reconfigure(ctx, id, vp.VMReconfigureSpec{AddNICs: []vp.NICSpec{spec}})
}

// detachDisk removes a disk device from the VM and KEEPS its VMDK on the datastore
// (detach is not delete).
func (b *liveBackend) detachDisk(ctx context.Context, id, diskID string) error {
	key, err := deviceKey(id, "disk", diskID)
	if err != nil {
		return err
	}
	return b.removeDevice(ctx, id, key, true, func(d types.BaseVirtualDevice) bool {
		_, ok := d.(*types.VirtualDisk)
		return ok
	})
}

// detachNIC removes an ethernet card.
func (b *liveBackend) detachNIC(ctx context.Context, id, nicID string) error {
	key, err := deviceKey(id, "nic", nicID)
	if err != nil {
		return err
	}
	return b.removeDevice(ctx, id, key, true, func(d types.BaseVirtualDevice) bool {
		_, ok := d.(types.BaseVirtualEthernetCard)
		return ok
	})
}

func (b *liveBackend) removeDevice(ctx context.Context, id string, key int32, keepFiles bool, isKind func(types.BaseVirtualDevice) bool) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	devices, err := vm.Device(ctx)
	if err != nil {
		return mapVimErr(err)
	}
	dev := devices.FindByKey(key)
	if dev == nil || !isKind(dev) {
		return fmt.Errorf("%w: device %d on VM %s", vp.ErrNotFound, key, id)
	}
	return mapVimErr(vm.RemoveDevice(ctx, keepFiles, dev))
}

// resizeDisk grows a virtual disk to newCapacityGB. Shrinking is refused.
func (b *liveBackend) resizeDisk(ctx context.Context, id, diskID string, newCapacityGB float64) error {
	key, err := deviceKey(id, "disk", diskID)
	if err != nil {
		return err
	}
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	devices, err := vm.Device(ctx)
	if err != nil {
		return mapVimErr(err)
	}
	disk, ok := devices.FindByKey(key).(*types.VirtualDisk)
	if !ok || disk == nil {
		return fmt.Errorf("%w: disk %d on VM %s", vp.ErrNotFound, key, id)
	}
	newKB := int64(newCapacityGB * bytesPerGB / 1024)
	if newKB <= disk.CapacityInKB {
		return fmt.Errorf("%w: a disk can only grow (current %d KB, requested %d KB)", vp.ErrInvalidSpec, disk.CapacityInKB, newKB)
	}
	disk.CapacityInKB = newKB
	disk.CapacityInBytes = newKB * 1024
	return mapVimErr(vm.EditDevice(ctx, disk))
}

// mountISO inserts isoPath (a datastore path, "[datastore] dir/file.iso") into the
// VM's CD-ROM, adding a CD-ROM drive when the VM has none.
func (b *liveBackend) mountISO(ctx context.Context, id, isoPath string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	devices, err := vm.Device(ctx)
	if err != nil {
		return mapVimErr(err)
	}
	if cdrom, err := devices.FindCdrom(""); err == nil {
		devices.InsertIso(cdrom, isoPath)
		if cdrom.Connectable == nil {
			cdrom.Connectable = &types.VirtualDeviceConnectInfo{AllowGuestControl: true}
		}
		cdrom.Connectable.StartConnected = true
		return mapVimErr(vm.EditDevice(ctx, cdrom))
	}
	ide, err := devices.FindIDEController("")
	if err != nil {
		return fmt.Errorf("%w: VM %s has no IDE controller for a CD-ROM drive: %v", vp.ErrConflict, id, err)
	}
	cdrom, err := devices.CreateCdrom(ide)
	if err != nil {
		return fmt.Errorf("esxi: build CD-ROM: %w", err)
	}
	devices.InsertIso(cdrom, isoPath)
	return mapVimErr(vm.AddDevice(ctx, cdrom))
}

// unmountISO ejects the media from the VM's CD-ROM (the empty drive stays).
func (b *liveBackend) unmountISO(ctx context.Context, id string) error {
	_, vm, err := b.vmObject(id)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx(ctx, taskTimeout)
	defer cancel()
	devices, err := vm.Device(ctx)
	if err != nil {
		return mapVimErr(err)
	}
	cdrom, err := devices.FindCdrom("")
	if err != nil {
		return fmt.Errorf("%w: VM %s has no CD-ROM drive", vp.ErrNotFound, id)
	}
	devices.EjectIso(cdrom)
	return mapVimErr(vm.EditDevice(ctx, cdrom))
}

// --- metrics (PerformanceManager) ---

// perfCounters are the aggregated counters a normalized MetricSample is built from.
var perfCounters = []string{
	"cpu.usage.average",    // hundredths of a percent
	"mem.consumed.average", // KB
	"net.bytesRx.average",  // KB/s
	"net.bytesTx.average",  // KB/s
	"disk.read.average",    // KB/s
	"disk.write.average",   // KB/s
}

// realtimeInterval is the vSphere real-time sampling period; real-time samples are
// retained for one hour.
const (
	realtimeInterval  = 20
	realtimeRetention = time.Hour
	maxPerfSamples    = 5000
)

func (b *liveBackend) perfManager() (*performance.Manager, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client == nil {
		return nil, errClosed
	}
	if b.perf == nil {
		b.perf = performance.NewManager(b.client.Client)
	}
	return b.perf, nil
}

// metrics queries PerformanceManager.QueryPerf for entity over the window and
// returns one sample per vSphere sampling interval, oldest first. Rates (network,
// disk) are reported as the bytes transferred during each interval. It returns only
// what vSphere returns: an entity with no statistics yields an empty slice.
func (b *liveBackend) metrics(ctx context.Context, entity types.ManagedObjectReference, window vp.MetricWindow, memLimitBytes uint64) ([]vp.MetricSample, error) {
	pm, err := b.perfManager()
	if err != nil {
		return nil, err
	}
	ctx, cancel := opCtx(ctx, 60*time.Second)
	defer cancel()

	until := window.Until
	if until.IsZero() {
		until = time.Now()
	}
	since := window.Since
	if since.IsZero() {
		since = until.Add(-5 * time.Minute)
	}
	if !since.Before(until) {
		return nil, fmt.Errorf("%w: metric window is empty (since >= until)", vp.ErrInvalidSpec)
	}

	// Pick the sampling interval: real-time (20 s, kept one hour) when the window is
	// recent and no coarser step was asked for, else the finest historical interval
	// that still retains data back to `since`.
	interval := int32(realtimeInterval)
	age := time.Since(since)
	if age > realtimeRetention || window.StepSecond >= 300 {
		hist, err := pm.HistoricalInterval(ctx)
		if err != nil {
			return nil, mapVimErr(err)
		}
		sort.Slice(hist, func(i, j int) bool { return hist[i].SamplingPeriod < hist[j].SamplingPeriod })
		picked := false
		for _, hi := range hist {
			if !hi.Enabled {
				continue
			}
			interval, picked = hi.SamplingPeriod, true
			if time.Duration(hi.Length)*time.Second >= age && int(hi.SamplingPeriod) >= window.StepSecond {
				break
			}
		}
		if !picked {
			return nil, fmt.Errorf("%w: vSphere has no enabled historical statistics interval", vp.ErrConflict)
		}
	}

	known, err := pm.CounterInfoByName(ctx)
	if err != nil {
		return nil, mapVimErr(err)
	}
	var names []string
	for _, n := range perfCounters {
		if _, ok := known[n]; ok {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("esxi: vSphere exposes none of the expected performance counters")
	}

	n := int64(until.Sub(since)/(time.Duration(interval)*time.Second)) + 1
	if n > maxPerfSamples {
		n = maxPerfSamples
	}
	spec := types.PerfQuerySpec{
		StartTime:  &since,
		EndTime:    &until,
		IntervalId: interval,
		MaxSample:  int32(n),
		MetricId:   []types.PerfMetricId{{Instance: ""}}, // aggregated instance only
	}
	raw, err := pm.SampleByName(ctx, spec, names, []types.ManagedObjectReference{entity})
	if err != nil {
		return nil, mapVimErr(err)
	}
	series, err := pm.ToMetricSeries(ctx, raw)
	if err != nil {
		return nil, mapVimErr(err)
	}
	out := []vp.MetricSample{}
	for _, em := range series {
		if em.Entity != entity {
			continue
		}
		for i, si := range em.SampleInfo {
			s := vp.MetricSample{Timestamp: si.Timestamp.UTC(), MemLimitBytes: memLimitBytes}
			secs := uint64(si.Interval)
			for _, v := range em.Value {
				if v.Instance != "" || i >= len(v.Value) || v.Value[i] < 0 {
					continue // per-instance series or "no data" marker (-1)
				}
				val := uint64(v.Value[i])
				switch v.Name {
				case "cpu.usage.average":
					s.CPUPercent = float64(v.Value[i]) / 100
				case "mem.consumed.average":
					s.MemUsageBytes = val * 1024
				case "net.bytesRx.average":
					s.NetRxBytes = val * 1024 * secs
				case "net.bytesTx.average":
					s.NetTxBytes = val * 1024 * secs
				case "disk.read.average":
					s.DiskReadBytes = val * 1024 * secs
				case "disk.write.average":
					s.DiskWriteBytes = val * 1024 * secs
				}
			}
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out, nil
}

// --- events (EventManager) ---

// streamEvents tails the vCenter/ESXi EventManager (an EventHistoryCollector on the
// root folder, followed through the property collector) and calls emit for every
// event created after the stream started, until ctx is cancelled or emit returns
// false. Only real vSphere events are forwarded.
func (b *liveBackend) streamEvents(ctx context.Context, providerID string, emit func(vp.Event) bool) error {
	c, err := b.vim()
	if err != nil {
		return err
	}
	// Events are compared against the SERVER clock so pre-existing history is not
	// replayed as new.
	start, err := methods.GetCurrentTime(ctx, c)
	if err != nil {
		return mapVimErr(err)
	}
	errStop := errors.New("stop")
	mgr := event.NewManager(c)
	err = mgr.Events(ctx, []types.ManagedObjectReference{c.ServiceContent.RootFolder}, 100, true, false,
		func(_ types.ManagedObjectReference, page []types.BaseEvent) error {
			for _, be := range page {
				ev, ok := normalizeEvent(providerID, be)
				if !ok || ev.Timestamp.Before(*start) {
					continue
				}
				if !emit(ev) {
					return errStop
				}
			}
			return nil
		})
	if err == nil || errors.Is(err, errStop) || ctx.Err() != nil {
		return nil
	}
	return mapVimErr(err)
}

// normalizeEvent maps a vSphere event to a contract Event. Events with no
// counterpart in the contract are skipped (ok=false).
func normalizeEvent(providerID string, be types.BaseEvent) (vp.Event, bool) {
	if be == nil {
		return vp.Event{}, false
	}
	e := be.GetEvent()
	if e == nil {
		return vp.Event{}, false
	}
	vmID, hostID := "", ""
	if e.Vm != nil {
		vmID = e.Vm.Vm.Value
	}
	if e.Host != nil {
		hostID = e.Host.Host.Value
	}
	var kind vp.EventKind
	entity := vmID
	switch be.(type) {
	case *types.VmPoweredOnEvent, *types.VmPoweredOffEvent, *types.VmSuspendedEvent,
		*types.VmGuestShutdownEvent, *types.VmGuestRebootEvent, *types.VmGuestStandbyEvent,
		*types.VmResettingEvent, *types.VmMigratedEvent, *types.DrsVmMigratedEvent,
		*types.VmRelocatedEvent, *types.VmReconfiguredEvent, *types.VmRenamedEvent,
		*types.VmDisconnectedEvent, *types.VmConnectedEvent:
		kind = vp.EventVMStateChanged
	case *types.VmCreatedEvent, *types.VmClonedEvent, *types.VmRegisteredEvent, *types.VmDeployedEvent:
		kind = vp.EventVMCreated
	case *types.VmRemovedEvent:
		kind = vp.EventVMDeleted
	case *types.EnteredMaintenanceModeEvent, *types.ExitMaintenanceModeEvent,
		*types.HostConnectedEvent, *types.HostDisconnectedEvent, *types.HostConnectionLostEvent,
		*types.HostShutdownEvent:
		kind, entity = vp.EventHostStateChanged, hostID
	case *types.AlarmStatusChangedEvent:
		kind = vp.EventAlert
		if entity == "" {
			entity = hostID
		}
	default:
		return vp.Event{}, false
	}
	typeName := reflect.TypeOf(be).Elem().Name()
	msg := strings.TrimSpace(e.FullFormattedMessage)
	if msg == "" {
		msg = typeName
	}
	data, _ := json.Marshal(map[string]any{"type": typeName, "key": e.Key, "user": e.UserName})
	return vp.Event{
		Kind:       kind,
		ProviderID: providerID,
		EntityID:   entity,
		Message:    msg,
		Timestamp:  e.CreatedTime.UTC(),
		Data:       data,
	}, true
}
