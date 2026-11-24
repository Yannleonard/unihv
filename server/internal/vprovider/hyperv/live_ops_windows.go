//go:build windows

package hyperv

// VM lifecycle, power, reconfigure and checkpoints of the live WMI backend. Every
// function either made Hyper-V do the work (method ReturnValue checked, job waited
// for, result read back) or returns the error.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	ole "github.com/go-ole/go-ole"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const (
	classVSMS = "Msvm_VirtualSystemManagementService"
	classVSSS = "Msvm_VirtualSystemSnapshotService"
	classIMS  = "Msvm_ImageManagementService"
)

func firstOf(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

// cleanupCtx is used for rollbacks, which must run even when the caller's context
// is already cancelled.
func cleanupCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

// serviceCall invokes a method of one of the Hyper-V service singletons.
func (l *liveBackend) serviceCall(ctx context.Context, what, class, method string,
	in func(c *wmiConn) ([]wmiProp, error), outs ...string) (map[string][]string, error) {
	return l.invoke(ctx, wmiCall{
		what:   what,
		target: func(c *wmiConn) (*ole.IDispatch, error) { return c.service(class) },
		method: method,
		in:     in,
		outs:   outs,
	})
}

// --- small on-thread lookups ---------------------------------------------------------

func (c *wmiConn) vmPath(vmID string) (string, error) {
	o, err := c.vmObject(vmID)
	if err != nil {
		return "", err
	}
	defer o.Release()
	if p := objPath(o); p != "" {
		return p, nil
	}
	return "", errors.New("VM object has no WMI path")
}

func (c *wmiConn) vssdPath(vmID string) (string, error) {
	o, err := c.vmSettings(vmID)
	if err != nil {
		return "", err
	}
	defer o.Release()
	if p := objPath(o); p != "" {
		return p, nil
	}
	return "", errors.New("VM settings object has no WMI path")
}

// switchPath resolves a network id (the switch GUID, or its display name when that
// is unambiguous) to the switch's WMI path.
func (c *wmiConn) switchPath(networkID string) (string, error) {
	objs, err := c.query(fmt.Sprintf(
		"SELECT * FROM Msvm_VirtualEthernetSwitch WHERE Name='%s' OR ElementName='%s'",
		wqlEscape(networkID), wqlEscape(networkID)))
	if err != nil {
		return "", err
	}
	defer releaseAll(objs)
	switch len(objs) {
	case 0:
		return "", fmt.Errorf("%w: virtual switch %q does not exist", vp.ErrNotFound, networkID)
	case 1:
		return objPath(objs[0]), nil
	}
	for _, o := range objs {
		if strings.EqualFold(prop(o, "Name"), networkID) {
			return objPath(o), nil
		}
	}
	return "", fmt.Errorf("%w: several virtual switches are named %q; use the switch id", vp.ErrInvalidSpec, networkID)
}

// sameInstance compares two WMI object paths by their InstanceID key.
func sameInstance(a, b string) bool {
	ia, ib := wmiPathKey(a, "InstanceID"), wmiPathKey(b, "InstanceID")
	return ia != "" && strings.EqualFold(ia, ib)
}

// controllerPath finds a VM's controller of a sub-type (and address, when not "").
func (c *wmiConn) controllerPath(vmID, subType, address string) (string, error) {
	vssd, err := c.vssdPath(vmID)
	if err != nil {
		return "", err
	}
	objs, err := c.children(vssd, classRASD)
	if err != nil {
		return "", err
	}
	defer releaseAll(objs)
	for _, o := range objs {
		if prop(o, "ResourceSubType") != subType {
			continue
		}
		if address != "" && prop(o, "Address") != address {
			continue
		}
		return objPath(o), nil
	}
	return "", nil
}

// usedAddresses lists the AddressOnParent values already taken on a controller.
func (c *wmiConn) usedAddresses(vmID, controller string) ([]string, error) {
	vssd, err := c.vssdPath(vmID)
	if err != nil {
		return nil, err
	}
	objs, err := c.children(vssd, classRASD)
	if err != nil {
		return nil, err
	}
	defer releaseAll(objs)
	var used []string
	for _, o := range objs {
		if sameInstance(prop(o, "Parent"), controller) {
			used = append(used, prop(o, "AddressOnParent"))
		}
	}
	return used, nil
}

// findAdded locates a resource that was just added when the method did not return
// its path: the instance of the spec's class carrying the spec's identifying values.
func (c *wmiConn) findAdded(vmID string, spec wmiInstance) (string, error) {
	vssd, err := c.vssdPath(vmID)
	if err != nil {
		return "", err
	}
	objs, err := c.children(vssd, spec.Class)
	if err != nil {
		return "", err
	}
	defer releaseAll(objs)
	for _, o := range objs {
		match, checked := true, false
		for _, p := range spec.Props {
			switch p.Name {
			case "Parent":
				checked = true
				match = match && sameInstance(prop(o, "Parent"), p.Value.(string))
			case "AddressOnParent":
				checked = true
				match = match && prop(o, "AddressOnParent") == p.Value.(string)
			case "VirtualSystemIdentifiers", "HostResource":
				checked = true
				want := p.Value.([]string)
				got := propStrings(o, p.Name)
				match = match && len(got) > 0 && len(want) > 0 && strings.EqualFold(got[0], want[0])
			}
		}
		if checked && match && prop(o, "ResourceSubType") == spec.SubType {
			return objPath(o), nil
		}
	}
	return "", errors.New("the added resource was not found on the VM")
}

// --- resource / settings writes ---------------------------------------------------------

// addResource adds one resource to a VM (AddResourceSettings) and returns its path.
func (l *liveBackend) addResource(ctx context.Context, what, vmID string, spec wmiInstance) (string, error) {
	outs, err := l.serviceCall(ctx, what, classVSMS, "AddResourceSettings", func(c *wmiConn) ([]wmiProp, error) {
		vssd, err := c.vssdPath(vmID)
		if err != nil {
			return nil, err
		}
		text, err := c.instanceText(spec)
		if err != nil {
			return nil, err
		}
		return []wmiProp{{"AffectedConfiguration", vssd}, {"ResourceSettings", []string{text}}}, nil
	}, "ResultingResourceSettings")
	if err != nil {
		return "", err
	}
	if p := firstOf(outs["ResultingResourceSettings"]); p != "" {
		return p, nil
	}
	var path string
	err = l.run(func(c *wmiConn) error {
		var ferr error
		path, ferr = c.findAdded(vmID, spec)
		return ferr
	})
	if err != nil {
		return "", fmt.Errorf("hyperv: %s: %w", what, err)
	}
	return path, nil
}

// modifyObject fetches a setting-data object, applies props in memory and submits it
// with ModifyResourceSettings (resource=true) or ModifySystemSettings.
func (l *liveBackend) modifyObject(ctx context.Context, what string, resource bool,
	fetch func(c *wmiConn) (*ole.IDispatch, error), props []wmiProp) error {
	method, param := "ModifySystemSettings", "SystemSettings"
	if resource {
		method, param = "ModifyResourceSettings", "ResourceSettings"
	}
	_, err := l.serviceCall(ctx, what, classVSMS, method, func(c *wmiConn) ([]wmiProp, error) {
		o, err := fetch(c)
		if err != nil {
			return nil, err
		}
		defer o.Release()
		for _, p := range props {
			if err := putProp(o, p.Name, p.Value); err != nil {
				return nil, err
			}
		}
		text, err := objText(o)
		if err != nil {
			return nil, err
		}
		if resource {
			return []wmiProp{{param, []string{text}}}, nil
		}
		return []wmiProp{{param, text}}, nil
	})
	return err
}

// vmChild fetches the single child setting-data object of a class of a VM.
func vmChild(vmID, class string) func(c *wmiConn) (*ole.IDispatch, error) {
	return func(c *wmiConn) (*ole.IDispatch, error) {
		vssd, err := c.vssdPath(vmID)
		if err != nil {
			return nil, err
		}
		objs, err := c.children(vssd, class)
		if err != nil {
			return nil, err
		}
		if len(objs) == 0 {
			return nil, fmt.Errorf("VM has no %s", class)
		}
		releaseAll(objs[1:])
		return objs[0], nil
	}
}

func (l *liveBackend) setCPU(ctx context.Context, vmID string, vcpus int) error {
	return l.modifyObject(ctx, fmt.Sprintf("set %d vCPU", vcpus), true,
		vmChild(vmID, "Msvm_ProcessorSettingData"),
		[]wmiProp{{"VirtualQuantity", strconv.Itoa(vcpus)}})
}

// setMemory sets the startup memory. forceStatic (VM creation) also turns dynamic memory
// off: a freshly defined VM has it ON with a 1 TB maximum on current Windows builds,
// which is not the fixed amount the caller asked for. Otherwise the VM keeps its mode.
func (l *liveBackend) setMemory(ctx context.Context, vmID string, mb int64, forceStatic bool) error {
	mb = alignMemoryMB(mb)
	v := strconv.FormatInt(mb, 10)
	fetch := vmChild(vmID, "Msvm_MemorySettingData")
	dynamic := false
	if err := l.run(func(c *wmiConn) error {
		o, err := fetch(c)
		if err != nil {
			return err
		}
		dynamic = propBool(o, "DynamicMemoryEnabled")
		o.Release()
		return nil
	}); err != nil {
		return fmt.Errorf("hyperv: set memory: %w", err)
	}
	props := []wmiProp{{"VirtualQuantity", v}}
	if forceStatic && dynamic {
		dynamic = false
		props = append([]wmiProp{{"DynamicMemoryEnabled", false}}, props...)
	}
	if !dynamic {
		// Static memory: startup, minimum and maximum are the same amount.
		props = append(props, wmiProp{"Reservation", v}, wmiProp{"Limit", v})
	}
	return l.modifyObject(ctx, fmt.Sprintf("set memory to %d MB", mb), true, fetch, props)
}

// --- disks and NICs ---------------------------------------------------------------------

// diskPlan is one disk to attach: an existing image, or a new one to create first.
type diskPlan struct {
	path   string
	create bool
	size   int64
	format vp.DiskFormat
	fixed  bool
}

// planDisk resolves where disk number index of a VM goes, before anything is created.
func (l *liveBackend) planDisk(vmName string, index int, d vp.DiskSpec, roots []storageRoot) (diskPlan, error) {
	if err := validateLiveDiskSpec(d); err != nil {
		return diskPlan{}, err
	}
	if d.SourcePath != "" {
		p, _ := winClean(d.SourcePath)
		return diskPlan{path: p}, nil
	}
	storage := d.StorageID
	if strings.TrimSpace(storage) == "" {
		if len(roots) == 0 {
			return diskPlan{}, fmt.Errorf("%w: the host has no default virtual hard disk path; give a storage id", vp.ErrInvalidSpec)
		}
		storage = roots[0].ID
	}
	dir, err := resolveStorageDir(storage, roots)
	if err != nil {
		return diskPlan{}, err
	}
	for n := index; n < index+100; n++ {
		full, err := resolveNewFile(dir, vmDiskFileName(vmName, n, d.Format))
		if err != nil {
			return diskPlan{}, err
		}
		exists, err := l.hostFileExists(full)
		if err != nil {
			return diskPlan{}, err
		}
		if !exists {
			return diskPlan{path: full, create: true, size: diskSizeBytes(d.CapacityGB),
				format: diskFormatOrDefault(d.Format), fixed: strings.EqualFold(d.Provisioning, "thick")}, nil
		}
	}
	return diskPlan{}, fmt.Errorf("%w: no free disk file name for VM %q in %s", vp.ErrConflict, vmName, dir)
}

// hostFileExists checks a file on the Hyper-V host. When neither WMI nor (for a local
// connection) the filesystem can answer, it is an error rather than a guess.
func (l *liveBackend) hostFileExists(path string) (bool, error) {
	var exists, known bool
	if err := l.run(func(c *wmiConn) error {
		exists, known = c.fileExists(path)
		return nil
	}); err != nil {
		return false, err
	}
	if known {
		return exists, nil
	}
	if l.remote {
		return false, fmt.Errorf("hyperv: cannot check whether %q exists on the remote host", path)
	}
	if _, err := os.Stat(path); err == nil {
		return true, nil
	} else if os.IsNotExist(err) {
		return false, nil
	} else {
		return false, err
	}
}

// createVHD creates a virtual hard disk file through
// Msvm_ImageManagementService.CreateVirtualHardDisk and waits for the job.
func (l *liveBackend) createVHD(ctx context.Context, p diskPlan) error {
	spec, err := vhdSpec(p.path, p.size, p.format, p.fixed)
	if err != nil {
		return err
	}
	_, err = l.serviceCall(ctx, "create virtual disk "+p.path, classIMS, "CreateVirtualHardDisk",
		func(c *wmiConn) ([]wmiProp, error) {
			text, err := c.instanceText(spec)
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"VirtualDiskSettingData", text}}, nil
		})
	if err != nil {
		return err
	}
	exists, err := l.hostFileExists(p.path)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("hyperv: Hyper-V reported %s as created but the file is not there", p.path)
	}
	return nil
}

// removeLocalFile deletes a file on the local host, retrying while a just-finished
// Hyper-V job still holds it. A file that is already gone is a success.
func removeLocalFile(ctx context.Context, path string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ensureSCSI returns the VM's first SCSI controller, adding one when it has none.
func (l *liveBackend) ensureSCSI(ctx context.Context, vmID string) (string, error) {
	var path string
	if err := l.run(func(c *wmiConn) error {
		var err error
		path, err = c.controllerPath(vmID, subTypeSCSIController, "")
		return err
	}); err != nil {
		return "", fmt.Errorf("hyperv: looking for a SCSI controller: %w", err)
	}
	if path != "" {
		return path, nil
	}
	guid, err := newGUID()
	if err != nil {
		return "", err
	}
	return l.addResource(ctx, "add SCSI controller", vmID, scsiControllerSpec(guid))
}

// attachImage inserts an image (virtual disk or ISO) into a new drive of the VM.
// A generation-1 VM boots from IDE only, so its first disk goes on IDE 0 and its
// DVD on IDE 1; everything else goes on the SCSI controller.
func (l *liveBackend) attachImage(ctx context.Context, vmID string, generation int, image string, iso, bootDisk bool) error {
	var ctrl string
	slots := 64
	if generation == 1 && (bootDisk || iso) {
		addr := "0"
		if iso {
			addr = "1"
		}
		if err := l.run(func(c *wmiConn) error {
			var err error
			ctrl, err = c.controllerPath(vmID, subTypeIDEController, addr)
			return err
		}); err != nil {
			return fmt.Errorf("hyperv: looking for IDE controller %s: %w", addr, err)
		}
		if ctrl == "" {
			return fmt.Errorf("hyperv: the VM has no IDE controller %s", addr)
		}
		slots = 2
	} else {
		var err error
		if ctrl, err = l.ensureSCSI(ctx, vmID); err != nil {
			return err
		}
	}
	var used []string
	if err := l.run(func(c *wmiConn) error {
		var err error
		used, err = c.usedAddresses(vmID, ctrl)
		return err
	}); err != nil {
		return fmt.Errorf("hyperv: reading the controller slots: %w", err)
	}
	lun, err := firstFreeAddress(used, slots)
	if err != nil {
		return err
	}
	drive, err := l.addResource(ctx, "add drive for "+image, vmID, driveSpec(ctrl, lun, iso))
	if err != nil {
		return err
	}
	_, err = l.addResource(ctx, "attach "+image, vmID, mediaSpec(drive, image, iso))
	return err
}

// attachNIC adds a synthetic adapter and, when a network is given, connects it. It
// returns the WMI path of the new adapter setting.
func (l *liveBackend) attachNIC(ctx context.Context, vmID string, n vp.NICSpec, switchPath string) (string, error) {
	guid, err := newGUID()
	if err != nil {
		return "", err
	}
	spec, err := nicSpec("Network Adapter", n.MAC, guid)
	if err != nil {
		return "", err
	}
	port, err := l.addResource(ctx, "add network adapter", vmID, spec)
	if err != nil {
		return "", err
	}
	if switchPath == "" {
		return port, nil
	}
	_, err = l.addResource(ctx, "connect network adapter to "+n.NetworkID, vmID, nicConnectionSpec(port, switchPath))
	return port, err
}

// placeNICOptions re-keys the options given for NEW adapters (keyed by their
// position in the request, offset by base) to the index each adapter really has on
// the VM, found by the adapter setting path returned when it was added.
func (l *liveBackend) placeNICOptions(vmID string, o *hwOptions, base int, ports []string) error {
	pending := false
	for idx := range o.NICs {
		if idx >= base {
			pending = true
		}
	}
	if !pending {
		return nil
	}
	vm, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	placed := map[int]*nicOptions{}
	for idx, n := range o.NICs {
		if idx < base {
			placed[idx] = n
			continue
		}
		if idx-base >= len(ports) {
			return fmt.Errorf("%w: the VM has no network adapter %d", vp.ErrInvalidSpec, idx)
		}
		found := -1
		for _, nic := range vm.NICs {
			if sameInstance(nic.PortPath, ports[idx-base]) {
				found = nic.Index
			}
		}
		if found < 0 {
			return fmt.Errorf("hyperv: the adapter that was just added to VM %s was not found again", vmID)
		}
		placed[found] = n
	}
	o.NICs = placed
	return nil
}

// resolveSwitches resolves the switch of each NIC up front ("" = not connected).
func (l *liveBackend) resolveSwitches(nics []vp.NICSpec) ([]string, error) {
	paths := make([]string, len(nics))
	err := l.run(func(c *wmiConn) error {
		for i, n := range nics {
			if strings.TrimSpace(n.NetworkID) == "" {
				continue
			}
			p, err := c.switchPath(n.NetworkID)
			if errors.Is(err, vp.ErrNotFound) {
				// A missing switch makes the request invalid; it is not a missing VM.
				return fmt.Errorf("%w: nic %d: virtual switch %q does not exist", vp.ErrInvalidSpec, i, n.NetworkID)
			}
			if err != nil {
				return fmt.Errorf("nic %d: %w", i, err)
			}
			if p == "" {
				return fmt.Errorf("nic %d: switch %q has no WMI path", i, n.NetworkID)
			}
			paths[i] = p
		}
		return nil
	})
	return paths, err
}

func (l *liveBackend) resolveISO(bootISO string) (string, error) {
	if strings.TrimSpace(bootISO) == "" {
		return "", nil
	}
	p, ok := winClean(bootISO)
	if !ok || !winIsAbs(p) || winExt(p) != ".iso" {
		return "", fmt.Errorf("%w: boot ISO %q must be an absolute .iso path on the host", vp.ErrInvalidSpec, bootISO)
	}
	exists, err := l.hostFileExists(p)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("%w: boot ISO %q does not exist on the host", vp.ErrInvalidSpec, bootISO)
	}
	return p, nil
}

// --- create ------------------------------------------------------------------------------

// createVM realizes a VM with its CPU, memory, disks and NICs:
//
//	DefineSystem                 -> the VM (generation, Secure Boot)
//	ModifyResourceSettings       -> vCPU count, memory
//	CreateVirtualHardDisk        -> each new VHDX
//	AddResourceSettings          -> SCSI controller, disk drive, disk image, DVD/ISO,
//	                                network adapter, switch connection
//
// Everything that can be checked is checked before DefineSystem. If a later step
// fails, the VM that was just defined and the disk files that were just created are
// removed again and the error is returned: there is no half-built VM reported as
// created. On success vm.VMID holds the GUID Hyper-V assigned.
func (l *liveBackend) createVM(ctx context.Context, vm *hypervVM, spec vp.VMSpec) (err error) {
	if err := validateLiveCreateSpec(spec, l.unproven); err != nil {
		return err
	}
	if err := l.maintenanceError("creating a VM"); err != nil {
		return err
	}
	var opts hwOptions
	var meta vmMeta
	if l.unproven {
		if opts, meta, err = createOptions(spec); err != nil {
			return err
		}
	}
	generation := vm.Generation
	if generation != 1 {
		generation = 2
	}
	roots, err := l.storageRoots()
	if err != nil {
		return err
	}
	plans := make([]diskPlan, 0, len(spec.Disks))
	for i, d := range spec.Disks {
		p, err := l.planDisk(spec.Name, i, d, roots)
		if err != nil {
			return fmt.Errorf("disk %d: %w", i, err)
		}
		for _, q := range plans {
			if strings.EqualFold(q.path, p.path) {
				return fmt.Errorf("%w: disk %d resolves to the same file as another disk (%s)", vp.ErrInvalidSpec, i, p.path)
			}
		}
		plans = append(plans, p)
	}
	switches, err := l.resolveSwitches(spec.NICs)
	if err != nil {
		return err
	}
	iso, err := l.resolveISO(spec.BootISO)
	if err != nil {
		return err
	}

	outs, err := l.serviceCall(ctx, "create VM "+spec.Name, classVSMS, "DefineSystem",
		func(c *wmiConn) ([]wmiProp, error) {
			text, err := c.instanceText(systemSettingsSpec(spec.Name, generation, spec.SecureBoot))
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"SystemSettings", text}}, nil
		}, "ResultingSystem")
	if err != nil {
		return err
	}
	vmPath := firstOf(outs["ResultingSystem"])
	if vmPath == "" {
		_ = l.run(func(c *wmiConn) error {
			vmPath = firstOf(c.jobAffected(firstOf(outs["Job"]), "Msvm_ComputerSystem"))
			return nil
		})
	}
	vmID := wmiPathKey(vmPath, "Name")
	if !isGUID(vmID) {
		return fmt.Errorf("hyperv: VM %q was defined but Hyper-V did not return its id; it was left in place and has no disks or NICs", spec.Name)
	}

	var created []string // disk files created by this call
	defer func() {
		if err == nil {
			return
		}
		// Roll back: remove the VM this call defined and the files it created.
		cctx, cancel := cleanupCtx()
		defer cancel()
		var left []string
		if derr := l.destroySystem(cctx, vmID); derr != nil {
			left = append(left, fmt.Sprintf("VM %s (%v)", vmID, derr))
		}
		for _, f := range created {
			if l.remote {
				left = append(left, f+" (remote host)")
			} else if rerr := removeLocalFile(cctx, f, 20*time.Second); rerr != nil {
				left = append(left, fmt.Sprintf("%s (%v)", f, rerr))
			}
		}
		if len(left) > 0 {
			err = fmt.Errorf("%w; rollback left behind: %s", err, strings.Join(left, ", "))
		}
	}()

	if err = l.setCPU(ctx, vmID, spec.VCPUs); err != nil {
		return err
	}
	if err = l.setMemory(ctx, vmID, spec.MemoryMB, true); err != nil {
		return err
	}
	for i, p := range plans {
		if p.create {
			if err = l.createVHD(ctx, p); err != nil {
				return err
			}
			created = append(created, p.path)
		}
		if err = l.attachImage(ctx, vmID, generation, p.path, false, i == 0); err != nil {
			return err
		}
	}
	if iso != "" {
		if err = l.attachImage(ctx, vmID, generation, iso, true, false); err != nil {
			return err
		}
	}
	nicPorts := make([]string, len(spec.NICs))
	for i, n := range spec.NICs {
		if nicPorts[i], err = l.attachNIC(ctx, vmID, n, switches[i]); err != nil {
			return err
		}
	}
	// Hardware options, labels and the template marker .
	if !opts.empty() || !meta.empty() {
		if err = l.placeNICOptions(vmID, &opts, 0, nicPorts); err != nil {
			return err
		}
		var m *vmMeta
		if !meta.empty() {
			m = &meta
		}
		if err = l.applyOptions(ctx, vmID, nil, opts, m); err != nil {
			return err
		}
	}

	// Read the VM back: it must really have what was asked for.
	got, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	switch {
	case got.VCPUs != spec.VCPUs:
		err = fmt.Errorf("hyperv: VM %q has %d vCPU after creation, wanted %d", spec.Name, got.VCPUs, spec.VCPUs)
	case got.MemoryMB != alignMemoryMB(spec.MemoryMB):
		err = fmt.Errorf("hyperv: VM %q has %d MB after creation, wanted %d", spec.Name, got.MemoryMB, alignMemoryMB(spec.MemoryMB))
	case len(got.Disks) != len(plans):
		err = fmt.Errorf("hyperv: VM %q has %d disks after creation, wanted %d", spec.Name, len(got.Disks), len(plans))
	case len(got.NICs) != len(spec.NICs):
		err = fmt.Errorf("hyperv: VM %q has %d NICs after creation, wanted %d", spec.Name, len(got.NICs), len(spec.NICs))
	}
	if err != nil {
		return err
	}
	*vm = *got
	return nil
}

// --- delete ------------------------------------------------------------------------------

// destroySystem removes a VM (DestroySystem), waits for the job and confirms the VM
// is gone.
func (l *liveBackend) destroySystem(ctx context.Context, vmID string) error {
	_, err := l.serviceCall(ctx, "delete VM "+vmID, classVSMS, "DestroySystem",
		func(c *wmiConn) ([]wmiProp, error) {
			p, err := c.vmPath(vmID)
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"AffectedSystem", p}}, nil
		})
	if err != nil {
		return err
	}
	return waitUntil(ctx, "confirm VM "+vmID+" is gone", func() (bool, error) {
		_, err := l.vmState(vmID)
		if errors.Is(err, vp.ErrNotFound) {
			return true, nil
		}
		return false, err
	}, jobPollInterval, stateWaitTimeout)
}

// vhdParentPath returns the parent image of a differencing disk ("" when it has none
// or it cannot be read). COM thread only.
func (c *wmiConn) vhdParentPath(path string) string {
	svc, err := c.service(classIMS)
	if err != nil {
		return ""
	}
	defer svc.Release()
	rv, out, err := c.exec(svc, "GetVirtualHardDiskSettingData", []wmiProp{{"Path", path}})
	if err != nil {
		return ""
	}
	defer out.Release()
	if rv != wmiCompleted {
		return ""
	}
	parent, _ := cimXMLProperty(prop(out, "SettingData"), "ParentPath")
	return strings.TrimSpace(parent)
}

// vhdParent returns the parent image of a differencing disk ("" when it has none).
func (l *liveBackend) vhdParent(path string) string {
	var parent string
	_ = l.run(func(c *wmiConn) error {
		parent = c.vhdParentPath(path)
		return nil
	})
	return parent
}

// diskFilesOf lists the files to remove with a VM: each attached virtual disk and,
// for a checkpoint differencing disk (.avhdx), its ancestors up to and including the
// first regular disk — those belong to the VM alone. The parent of a regular
// differencing disk (a possibly shared base image) is never included.
func (l *liveBackend) diskFilesOf(vm *hypervVM) []string {
	var files []string
	seen := map[string]bool{}
	add := func(p string) bool {
		k := strings.ToLower(p)
		if p == "" || seen[k] || !diskExtensions[winExt(p)] {
			return false
		}
		seen[k] = true
		files = append(files, p)
		return true
	}
	for _, d := range vm.Disks {
		p := d.Path
		for depth := 0; depth < 64 && add(p); depth++ {
			if winExt(p) != ".avhdx" {
				break
			}
			p = l.vhdParent(p)
		}
	}
	return files
}

// destroyVM deletes a VM. With opts.Force a VM that is not off is powered off first.
// With opts.DeleteDisks the VM's virtual disk files are removed afterwards (local
// connections only: the files are deleted through the local filesystem).
func (l *liveBackend) destroyVM(ctx context.Context, vmID string, opts vp.DeleteOptions) error {
	if opts.DeleteDisks {
		if err := localFileOpError(l.remote, "deleting a VM's disk files", l.computerName); err != nil {
			return err
		}
	}
	vm, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	var files []string
	if opts.DeleteDisks {
		files = l.diskFilesOf(vm)
	}
	if vm.State != enabledStopped && vm.State != enabledSaved {
		if !opts.Force {
			return fmt.Errorf("%w: VM %q is not stopped (EnabledState %s)", vp.ErrConflict, vm.Name, vm.StateRaw)
		}
		if err := l.requestState(ctx, vmID, reqStateOff, enabledStopped); err != nil {
			return err
		}
	}
	if err := l.destroySystem(ctx, vmID); err != nil {
		return err
	}
	var failed []string
	for _, f := range files {
		if err := removeLocalFile(ctx, f, 60*time.Second); err != nil {
			failed = append(failed, fmt.Sprintf("%s (%v)", f, err))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("hyperv: VM %q was deleted but these disk files could not be removed: %s",
			vm.Name, strings.Join(failed, ", "))
	}
	return nil
}

// --- power -------------------------------------------------------------------------------

// requestState calls Msvm_ComputerSystem.RequestStateChange, waits for the job and
// then for the VM to be read back in the wanted state.
func (l *liveBackend) requestState(ctx context.Context, vmID string, requested int, want enabledState) error {
	what := fmt.Sprintf("change VM %s to state %d", vmID, requested)
	_, err := l.invoke(ctx, wmiCall{
		what:   what,
		target: func(c *wmiConn) (*ole.IDispatch, error) { return c.vmObject(vmID) },
		method: "RequestStateChange",
		in: func(*wmiConn) ([]wmiProp, error) {
			return []wmiProp{{"RequestedState", requested}}, nil
		},
	})
	if err != nil {
		return err
	}
	return l.waitState(ctx, vmID, want, stateWaitTimeout)
}

func (l *liveBackend) waitState(ctx context.Context, vmID string, want enabledState, timeout time.Duration) error {
	return waitUntil(ctx, fmt.Sprintf("VM %s to reach EnabledState %s", vmID, want.raw()), func() (bool, error) {
		s, err := l.vmState(vmID)
		return s == want, err
	}, jobPollInterval, timeout)
}

// guestShutdown asks the guest to shut down through the Shutdown integration
// service (Msvm_ShutdownComponent.InitiateShutdown). initiated is false when the
// service is absent, not operational, or refused the request — the cases in which
// the caller falls back to a power-off.
func (l *liveBackend) guestShutdown(ctx context.Context, vmID string) (initiated bool, err error) {
	present := false
	err = l.run(func(c *wmiConn) error {
		o, err := c.first(fmt.Sprintf("SELECT * FROM Msvm_ShutdownComponent WHERE SystemName='%s'", wqlEscape(vmID)))
		if err != nil {
			return err
		}
		if o == nil {
			return nil
		}
		defer o.Release()
		// EnabledState 2 = the service is enabled and its guest side is running.
		present = propInt(o, "EnabledState") == 2
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("hyperv: looking for the shutdown integration service: %w", err)
	}
	if !present {
		return false, nil
	}
	_, err = l.invoke(ctx, wmiCall{
		what: "guest shutdown of VM " + vmID,
		target: func(c *wmiConn) (*ole.IDispatch, error) {
			o, err := c.first(fmt.Sprintf("SELECT * FROM Msvm_ShutdownComponent WHERE SystemName='%s'", wqlEscape(vmID)))
			if err == nil && o == nil {
				err = errors.New("the shutdown integration service went away")
			}
			return o, err
		},
		method: "InitiateShutdown",
		in: func(*wmiConn) ([]wmiProp, error) {
			return []wmiProp{{"Force", true}, {"Reason", "Shutdown requested through UniHV"}}, nil
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		return false, nil // the guest refused: fall back
	}
	return true, nil
}

// powerOp performs a power operation and returns only once the VM is in the
// requested state.
//
//	start / resume -> RequestStateChange(2)
//	stop           -> guest shutdown through the integration service; a power-off
//	                  (RequestStateChange(3)) only when the guest cannot be asked
//	reset          -> RequestStateChange(11), a real hard reset
//	suspend        -> RequestStateChange(6), save state
func (l *liveBackend) powerOp(ctx context.Context, vmID string, op vp.PowerOp) error {
	cur, err := l.vmState(vmID)
	if err != nil {
		return err
	}
	plan, err := planPowerOp(op, cur)
	if err != nil {
		return err
	}
	if plan.Noop {
		return nil
	}
	if plan.RequestedState == reqStateRunning && cur != enabledPaused && cur != enabledSaved {
		// Starting a VM: not on a host in maintenance, and never a template.
		if err := l.maintenanceError("starting a VM"); err != nil {
			return err
		}
		vm, err := l.getVM(vmID)
		if err != nil {
			return err
		}
		if vm.Meta.Template {
			return fmt.Errorf("%w: VM %q is a template; clone it, or unmark it, before starting it", vp.ErrConflict, vm.Name)
		}
	}
	if plan.GuestShutdown {
		initiated, err := l.guestShutdown(ctx, vmID)
		if err != nil {
			return err
		}
		if initiated {
			if err := l.waitState(ctx, vmID, plan.Want, shutdownTimeout); err != nil {
				return fmt.Errorf("%w (the guest accepted the shutdown request but has not powered off)", err)
			}
			return nil
		}
	}
	return l.requestState(ctx, vmID, plan.RequestedState, plan.Want)
}

// --- reconfigure -------------------------------------------------------------------------

// reconfigureVM applies vCPU / memory changes and adds disks and NICs on the host.
// Hyper-V itself refuses what the VM's state does not allow (e.g. changing the vCPU
// count of a running VM); that refusal is returned.
func (l *liveBackend) reconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) error {
	supported := []string{"VCPUs", "MemoryMB", "AddDisks", "AddNICs", "Labels", "Resources"}
	if !l.unproven {
		if len(spec.Labels) > 0 {
			return fmt.Errorf("%w: storing labels is not implemented for Hyper-V VMs", vp.ErrUnsupported)
		}
		if spec.Resources != nil && *spec.Resources != (vp.ResourceSpec{}) {
			return fmt.Errorf("%w: CPU / memory shares, reservations and limits are not implemented for Hyper-V VMs", vp.ErrUnsupported)
		}
	} else {
		supported = append(supported, "RemoveLabels", "BootOrder", "Autostart")
	}
	if err := refuseUnsupportedFields("reconfigure", spec, supported...); err != nil {
		return err
	}
	vm, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	var opts hwOptions
	var meta *vmMeta
	if l.unproven {
		var user map[string]string
		if opts, user, err = splitLabels(spec.Labels); err != nil {
			return err
		}
		autostart := spec.Autostart != nil && *spec.Autostart
		if err = opts.mergeTyped(spec.BootOrder, autostart); err != nil {
			return err
		}
		if spec.Autostart != nil && !*spec.Autostart && opts.AutoStart == nil {
			s := "nothing"
			opts.AutoStart = &s
		}
		for i, n := range spec.AddNICs {
			if err = opts.mergeNICSpec(len(vm.NICs)+i, n); err != nil {
				return fmt.Errorf("nic %d: %w", i, err)
			}
		}
		if spec.Resources != nil && *spec.Resources != (vp.ResourceSpec{}) {
			vcpus := vm.VCPUs
			if spec.VCPUs != nil {
				vcpus = *spec.VCPUs
			}
			dynamic := vm.Mem.Dynamic
			if opts.DynamicMemory != nil {
				dynamic = *opts.DynamicMemory
			}
			ro, rerr := resourceOptions(*spec.Resources, vcpus, l.listHosts()[0].CPUMHz, dynamic)
			if rerr != nil {
				return rerr
			}
			opts.fillFrom(ro)
		}
		if len(user) > 0 || len(spec.RemoveLabels) > 0 {
			labels, lerr := mergeLabels(vm.Meta.Labels, user, spec.RemoveLabels)
			if lerr != nil {
				return lerr
			}
			meta = &vmMeta{Labels: labels, Template: vm.Meta.Template}
		}
		for idx := range opts.NICs {
			if idx >= len(vm.NICs)+len(spec.AddNICs) {
				return fmt.Errorf("%w: the VM has no network adapter %d", vp.ErrInvalidSpec, idx)
			}
		}
	}
	roots, err := l.storageRoots()
	if err != nil {
		return err
	}
	var plans []diskPlan
	for i, d := range spec.AddDisks {
		p, err := l.planDisk(vm.Name, len(vm.Disks)+i, d, roots)
		if err != nil {
			return fmt.Errorf("disk %d: %w", i, err)
		}
		for _, q := range plans {
			if strings.EqualFold(q.path, p.path) {
				// Same free name picked twice: take the next index.
				if p, err = l.planDisk(vm.Name, len(vm.Disks)+len(spec.AddDisks)+i, d, roots); err != nil {
					return fmt.Errorf("disk %d: %w", i, err)
				}
			}
		}
		plans = append(plans, p)
	}
	for i, n := range spec.AddNICs {
		if err := validateLiveNICSpec(n, l.unproven); err != nil {
			return fmt.Errorf("nic %d: %w", i, err)
		}
	}
	switches, err := l.resolveSwitches(spec.AddNICs)
	if err != nil {
		return err
	}
	// Everything about the options that can be checked is checked before the first
	// change, so a request that cannot be honoured changes nothing.
	if err := l.precheckOptions(vm, spec.MemoryMB, opts, spec.AddNICs); err != nil {
		return err
	}

	if spec.VCPUs != nil && *spec.VCPUs != vm.VCPUs {
		if err := l.setCPU(ctx, vmID, *spec.VCPUs); err != nil {
			return err
		}
	}
	// With memory options the startup size is applied together with them (the
	// minimum / maximum must stay consistent with it).
	var startup *int64
	if opts.memoryOptions() {
		startup = spec.MemoryMB
	} else if spec.MemoryMB != nil && alignMemoryMB(*spec.MemoryMB) != vm.MemoryMB {
		if err := l.setMemory(ctx, vmID, *spec.MemoryMB, false); err != nil {
			return err
		}
	}
	for _, p := range plans {
		if p.create {
			if err := l.createVHD(ctx, p); err != nil {
				return err
			}
		}
		if err := l.attachImage(ctx, vmID, vm.Generation, p.path, false, false); err != nil {
			if p.create && !l.remote {
				cctx, cancel := cleanupCtx()
				if rerr := removeLocalFile(cctx, p.path, 20*time.Second); rerr != nil {
					err = fmt.Errorf("%w; the new disk file %s could not be removed: %v", err, p.path, rerr)
				}
				cancel()
			}
			return err
		}
	}
	nicPorts := make([]string, len(spec.AddNICs))
	for i, n := range spec.AddNICs {
		port, err := l.attachNIC(ctx, vmID, n, switches[i])
		if err != nil {
			return err
		}
		nicPorts[i] = port
	}
	if !opts.empty() || meta != nil || startup != nil {
		if err := l.placeNICOptions(vmID, &opts, len(vm.NICs), nicPorts); err != nil {
			return err
		}
		if err := l.applyOptions(ctx, vmID, startup, opts, meta); err != nil {
			return err
		}
	}

	got, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	switch {
	case spec.VCPUs != nil && got.VCPUs != *spec.VCPUs:
		return fmt.Errorf("hyperv: VM has %d vCPU after reconfigure, wanted %d", got.VCPUs, *spec.VCPUs)
	case spec.MemoryMB != nil && got.MemoryMB != alignMemoryMB(*spec.MemoryMB):
		return fmt.Errorf("hyperv: VM has %d MB after reconfigure, wanted %d", got.MemoryMB, alignMemoryMB(*spec.MemoryMB))
	case len(got.Disks) != len(vm.Disks)+len(plans):
		return fmt.Errorf("hyperv: VM has %d disks after reconfigure, wanted %d", len(got.Disks), len(vm.Disks)+len(plans))
	case len(got.NICs) != len(vm.NICs)+len(spec.AddNICs):
		return fmt.Errorf("hyperv: VM has %d NICs after reconfigure, wanted %d", len(got.NICs), len(vm.NICs)+len(spec.AddNICs))
	}
	return nil
}

// --- checkpoints -------------------------------------------------------------------------

// listSnapshots returns a VM's checkpoints with their tree (ParentID) and which one
// the VM currently derives from (IsCurrent).
func (l *liveBackend) listSnapshots(vmID string) ([]vp.Snapshot, error) {
	var out []vp.Snapshot
	err := l.run(func(c *wmiConn) error {
		vmPath, err := c.vmPath(vmID)
		if err != nil {
			return err
		}
		current := map[string]bool{}
		cur, err := c.query(fmt.Sprintf(
			"ASSOCIATORS OF {%s} WHERE AssocClass=Msvm_MostCurrentSnapshotInBranch ResultClass=Msvm_VirtualSystemSettingData",
			vmPath))
		if err != nil {
			return err
		}
		for _, o := range cur {
			current[strings.ToLower(prop(o, "ConfigurationID"))] = true
		}
		releaseAll(cur)
		snaps, err := c.vmSnapshots(vmPath)
		if err != nil {
			return err
		}
		defer releaseAll(snaps)
		for _, s := range snaps {
			id := prop(s, "ConfigurationID")
			snap := vp.Snapshot{
				ID:          id,
				VMID:        vmID,
				Name:        prop(s, "ElementName"),
				Description: strings.Join(propStrings(s, "Notes"), "\n"),
				IsCurrent:   current[strings.ToLower(id)],
				// IsSaved: the checkpoint carries a saved memory state (standard
				// checkpoint of a running VM); production checkpoints do not.
				HasMemory: propBool(s, "IsSaved"),
				CreatedAt: time.Unix(parseCIMDate(prop(s, "CreationTime")), 0).UTC(),
			}
			if parent := prop(s, "Parent"); parent != "" {
				snap.ParentID = instanceGUID(wmiPathKey(parent, "InstanceID"))
			}
			out = append(out, snap)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, vp.ErrNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("hyperv: listing checkpoints of %s: %w", vmID, err)
	}
	return out, nil
}

// snapshotPath resolves a checkpoint id to its WMI path, but only among the
// checkpoints of the given VM: an id belonging to another VM is "not found".
func (c *wmiConn) snapshotPath(vmID, snapID string) (string, error) {
	vmPath, err := c.vmPath(vmID)
	if err != nil {
		return "", err
	}
	snaps, err := c.vmSnapshots(vmPath)
	if err != nil {
		return "", err
	}
	defer releaseAll(snaps)
	for _, s := range snaps {
		if snapID != "" && strings.EqualFold(prop(s, "ConfigurationID"), snapID) {
			return objPath(s), nil
		}
	}
	return "", vp.ErrNotFound
}

func (l *liveBackend) snapshotIDs(vmID string) (map[string]string, error) {
	ids := map[string]string{}
	err := l.run(func(c *wmiConn) error {
		vmPath, err := c.vmPath(vmID)
		if err != nil {
			return err
		}
		snaps, err := c.vmSnapshots(vmPath)
		if err != nil {
			return err
		}
		for _, s := range snaps {
			ids[strings.ToLower(prop(s, "ConfigurationID"))] = objPath(s)
		}
		releaseAll(snaps)
		return nil
	})
	return ids, err
}

// createSnapshot takes a checkpoint (Msvm_VirtualSystemSnapshotService.CreateSnapshot)
// and names it. Hyper-V takes the checkpoint KIND from the VM's configuration
// (UserSnapshotType); when the request asks for a specific kind (opts.Quiesce ->
// production only, opts.Memory -> standard) and the VM is configured otherwise, the
// VM is switched for the call and switched back afterwards.
func (l *liveBackend) createSnapshot(ctx context.Context, vmID string, snap vp.Snapshot, opts vp.SnapshotOptions) (err error) {
	current := 0
	if rerr := l.run(func(c *wmiConn) error {
		o, err := c.vmSettings(vmID)
		if err != nil {
			return err
		}
		current = int(propInt(o, "UserSnapshotType"))
		o.Release()
		return nil
	}); rerr != nil {
		return fmt.Errorf("hyperv: reading the checkpoint type of %s: %w", vmID, rerr)
	}
	want, change, err := checkpointTypeFor(opts, current)
	if err != nil {
		return err
	}
	settings := func(c *wmiConn) (*ole.IDispatch, error) { return c.vmSettings(vmID) }
	if change {
		if err := l.modifyObject(ctx, "switch checkpoint type", false, settings,
			[]wmiProp{{"UserSnapshotType", want}}); err != nil {
			return err
		}
		defer func() {
			cctx, cancel := cleanupCtx()
			defer cancel()
			if rerr := l.modifyObject(cctx, "restore checkpoint type", false, settings,
				[]wmiProp{{"UserSnapshotType", current}}); rerr != nil {
				if err == nil {
					err = fmt.Errorf("hyperv: the checkpoint was taken but the VM's checkpoint type could not be restored to %d: %w", current, rerr)
				} else {
					err = fmt.Errorf("%w; in addition the VM's checkpoint type could not be restored to %d: %v", err, current, rerr)
				}
			}
		}()
	}

	before, err := l.snapshotIDs(vmID)
	if err != nil {
		return fmt.Errorf("hyperv: listing checkpoints of %s: %w", vmID, err)
	}
	const snapshotTypeFull = 2
	outs, err := l.serviceCall(ctx, "checkpoint VM "+vmID, classVSSS, "CreateSnapshot",
		func(c *wmiConn) ([]wmiProp, error) {
			p, err := c.vmPath(vmID)
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"AffectedSystem", p}, {"SnapshotSettings", ""}, {"SnapshotType", snapshotTypeFull}}, nil
		}, "ResultingSnapshot")
	if err != nil {
		return err
	}
	snapPath := firstOf(outs["ResultingSnapshot"])
	if snapPath == "" {
		after, aerr := l.snapshotIDs(vmID)
		if aerr != nil {
			return fmt.Errorf("hyperv: listing checkpoints of %s: %w", vmID, aerr)
		}
		for id, p := range after {
			if _, old := before[id]; !old {
				snapPath = p
			}
		}
	}
	if snapPath == "" {
		return fmt.Errorf("hyperv: the checkpoint job of VM %s completed but no new checkpoint exists", vmID)
	}
	var props []wmiProp
	if strings.TrimSpace(snap.Name) != "" {
		props = append(props, wmiProp{"ElementName", snap.Name})
	}
	if snap.Description != "" {
		props = append(props, wmiProp{"Notes", []string{snap.Description}})
	}
	if len(props) == 0 {
		return nil
	}
	if err := l.modifyObject(ctx, "name the checkpoint", false,
		func(c *wmiConn) (*ole.IDispatch, error) { return c.get(snapPath) }, props); err != nil {
		return fmt.Errorf("the checkpoint was taken but could not be named: %w", err)
	}
	return nil
}

// applySnapshot reverts a VM to one of its checkpoints (ApplySnapshot). Hyper-V
// requires the VM to be off or saved and refuses otherwise.
func (l *liveBackend) applySnapshot(ctx context.Context, vmID, snapID string) error {
	_, err := l.serviceCall(ctx, "apply checkpoint "+snapID, classVSSS, "ApplySnapshot",
		func(c *wmiConn) ([]wmiProp, error) {
			p, err := c.snapshotPath(vmID, snapID)
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"Snapshot", p}}, nil
		})
	return err
}

// deleteSnapshot removes ONE checkpoint (DestroySnapshot) and confirms it is gone.
func (l *liveBackend) deleteSnapshot(ctx context.Context, vmID, snapID string) error {
	_, err := l.serviceCall(ctx, "delete checkpoint "+snapID, classVSSS, "DestroySnapshot",
		func(c *wmiConn) ([]wmiProp, error) {
			p, err := c.snapshotPath(vmID, snapID)
			if err != nil {
				return nil, err
			}
			return []wmiProp{{"AffectedSnapshot", p}}, nil
		})
	if err != nil {
		return err
	}
	return waitUntil(ctx, "confirm checkpoint "+snapID+" is gone", func() (bool, error) {
		ids, err := l.snapshotIDs(vmID)
		if err != nil {
			return false, err
		}
		_, still := ids[strings.ToLower(snapID)]
		return !still, nil
	}, jobPollInterval, stateWaitTimeout)
}
