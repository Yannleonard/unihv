// live_ops.go holds the MUTATING operations of the live XAPI backend. Each one
// performs the real XAPI call(s) and returns an error when XAPI refuses: there is
// no local model to mutate, so a success here always means XAPI accepted the call.
//
// XAPI message signatures used (session ref is always the first argument):
//
//	VM.create(record)                          -> VM ref
//	VM.start(vm, start_paused, force)          VM.start_on(vm, host, start_paused, force)
//	VM.clean_shutdown(vm)  VM.hard_shutdown(vm)  VM.hard_reboot(vm)
//	VM.suspend(vm)  VM.resume(vm, start_paused, force)  VM.unpause(vm)
//	VM.destroy(vm)
//	VM.set_VCPUs_max(vm, int)  VM.set_VCPUs_at_startup(vm, int)
//	VM.set_memory_limits(vm, static_min, static_max, dynamic_min, dynamic_max)
//	VM.remove_from_other_config(vm, key)  VM.add_to_other_config(vm, key, value)
//	VM.snapshot(vm, new_name)  VM.snapshot_with_quiesce(vm, new_name)
//	VM.checkpoint(vm, new_name)  VM.revert(snapshot)
//	VM.clone(vm, new_name)  VM.copy(vm, new_name, sr)  VM.provision(vm)
//	VM.pool_migrate(vm, host, options)
//	VM.set_is_a_template(vm, bool)  VM.set_affinity(vm, host)
//	VM.get_allowed_VBD_devices(vm)  VM.get_allowed_VIF_devices(vm)
//	VDI.create(record)  VDI.destroy(vdi)  VDI.resize(vdi, size)
//	VBD.create(record)  VBD.plug(vbd)  VBD.unplug(vbd)  VBD.destroy(vbd)
//	VBD.insert(vbd, vdi)  VBD.eject(vbd)
//	VIF.create(record)  VIF.plug(vif)  VIF.unplug(vif)  VIF.destroy(vif)
//	host.disable(host)  host.evacuate(host)  host.enable(host)
//
// XAPI "int" values travel as XML-RPC strings (xmlrpcInt64).
package xen

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// cleanupCtx returns a context for rollback / cleanup calls that must still run
// when the caller's context is already cancelled.
func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
}

func invalidSpec(format string, args ...any) error {
	return fmt.Errorf("%w: %s", vp.ErrInvalidSpec, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("%w: %s", vp.ErrUnsupported, fmt.Sprintf(format, args...))
}

func conflict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", vp.ErrConflict, fmt.Sprintf(format, args...))
}

// asInvalidSpec turns "the referenced object does not exist" into ErrInvalidSpec:
// a bad SR / network / host id inside a SPEC is an invalid spec, not a missing
// target entity.
func asInvalidSpec(err error, what, id string) error {
	if errors.Is(err, vp.ErrNotFound) {
		return invalidSpec("%s %q does not exist", what, id)
	}
	return err
}

// --- disks ---

// diskPlan is a validated DiskSpec: either an existing VDI to attach or a new VDI
// to create on an SR.
type diskPlan struct {
	existingVDI string
	sr          string
	sizeB       int64
}

// planDisk validates a DiskSpec against XAPI BEFORE anything is created.
func (b *liveBackend) planDisk(ctx context.Context, d vp.DiskSpec) (diskPlan, error) {
	if d.QoS != nil {
		return diskPlan{}, unsupported("per-disk QoS is not implemented for XAPI")
	}
	if strings.TrimSpace(d.SourcePath) != "" {
		vdi, err := b.resolveVDI(ctx, d.SourcePath)
		if err != nil {
			return diskPlan{}, asInvalidSpec(err, "source disk (VDI)", d.SourcePath)
		}
		return diskPlan{existingVDI: vdi}, nil
	}
	if d.CapacityGB <= 0 {
		return diskPlan{}, invalidSpec("disk capacity must be > 0")
	}
	sr := d.StorageID
	if sr == "" {
		def, err := b.defaultSR(ctx)
		if err != nil {
			return diskPlan{}, err
		}
		if def == "" {
			return diskPlan{}, invalidSpec("no storageId given and the pool has no default SR")
		}
		sr = def
	}
	if _, err := b.record(ctx, "SR", sr); err != nil {
		return diskPlan{}, asInvalidSpec(err, "storage (SR)", sr)
	}
	return diskPlan{sr: sr, sizeB: int64(d.CapacityGB * bytesPerGB)}, nil
}

// resolveVDI turns a VDI identifier (opaque ref, uuid, or unique name_label) into a
// VDI ref.
func (b *liveBackend) resolveVDI(ctx context.Context, id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", vp.ErrNotFound
	}
	if strings.HasPrefix(id, "OpaqueRef:") {
		if _, err := b.record(ctx, "VDI", id); err != nil {
			return "", err
		}
		return id, nil
	}
	if ref, err := b.refCall(ctx, "VDI.get_by_uuid", xmlrpcString(id)); err == nil {
		return ref, nil
	} else if !errors.Is(err, vp.ErrNotFound) {
		return "", err
	}
	val, err := b.callSession(ctx, "VDI.get_by_name_label", xmlrpcString(id))
	if err != nil {
		return "", err
	}
	switch refs := refArray(val); len(refs) {
	case 0:
		return "", vp.ErrNotFound
	case 1:
		return refs[0], nil
	default:
		return "", conflict("%d VDIs are named %q; use the VDI uuid", len(refs), id)
	}
}

// createVDI provisions a new virtual disk on an SR.
func (b *liveBackend) createVDI(ctx context.Context, sr, name string, sizeB int64) (string, error) {
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"name_label":       xmlrpcString(name),
		"name_description": xmlrpcString("Created by UniHV"),
		"SR":               xmlrpcString(sr),
		"virtual_size":     xmlrpcInt64(sizeB),
		"type":             xmlrpcString("user"),
		"sharable":         xmlrpcBool(false),
		"read_only":        xmlrpcBool(false),
		"other_config":     xmlrpcStringMap(nil),
		"xenstore_data":    xmlrpcStringMap(nil),
		"sm_config":        xmlrpcStringMap(nil),
		"tags":             xmlrpcStringSet(),
	})
	return b.refCall(ctx, "VDI.create", rec)
}

// freeDevice picks a free userdevice / device number for a new VBD or VIF. Device
// "3" is conventionally the CD drive: disks avoid it, the CD prefers it.
func (b *liveBackend) freeDevice(ctx context.Context, vm, kind string, cd bool) (string, error) {
	val, err := b.callSession(ctx, "VM.get_allowed_"+kind+"_devices", xmlrpcString(vm))
	if err != nil {
		return "", err
	}
	var devs []string
	for _, it := range val.arrayValues() {
		if d := it.text(); d != "" {
			devs = append(devs, d)
		}
	}
	sort.Slice(devs, func(i, j int) bool { return deviceLess(devs[i], devs[j]) })
	if kind == "VBD" {
		if cd {
			for _, d := range devs {
				if d == "3" {
					return d, nil
				}
			}
		} else {
			for _, d := range devs {
				if d != "3" {
					return d, nil
				}
			}
		}
	}
	if len(devs) == 0 {
		return "", conflict("the VM has no free %s device slot", kind)
	}
	return devs[0], nil
}

// createVBD attaches a VDI (or an empty CD drive when vdi == "") to a VM.
func (b *liveBackend) createVBD(ctx context.Context, vm, vdi string, cd, bootable bool) (string, error) {
	dev, err := b.freeDevice(ctx, vm, "VBD", cd)
	if err != nil {
		return "", err
	}
	rec := map[string]xmlrpcValue{
		"VM":                   xmlrpcString(vm),
		"VDI":                  xmlrpcString(vdi),
		"userdevice":           xmlrpcString(dev),
		"bootable":             xmlrpcBool(bootable),
		"mode":                 xmlrpcString("RW"),
		"type":                 xmlrpcString("Disk"),
		"unpluggable":          xmlrpcBool(true),
		"empty":                xmlrpcBool(false),
		"other_config":         xmlrpcStringMap(nil),
		"qos_algorithm_type":   xmlrpcString(""),
		"qos_algorithm_params": xmlrpcStringMap(nil),
	}
	if cd {
		rec["mode"] = xmlrpcString("RO")
		rec["type"] = xmlrpcString("CD")
		if vdi == "" {
			rec["VDI"] = xmlrpcString(nullRef)
			rec["empty"] = xmlrpcBool(true)
		}
	}
	return b.refCall(ctx, "VBD.create", xmlrpcStruct(rec))
}

// addDisk realizes a diskPlan on a VM: create the VDI if needed, create the VBD and
// hot-plug it when the VM is running. On failure everything it created is removed.
func (b *liveBackend) addDisk(ctx context.Context, vm, name string, plan diskPlan, bootable, plug bool) (vbd string, err error) {
	vdi := plan.existingVDI
	created := ""
	if vdi == "" {
		if vdi, err = b.createVDI(ctx, plan.sr, name, plan.sizeB); err != nil {
			return "", err
		}
		created = vdi
	}
	undo := func(cause error) error {
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		if vbd != "" {
			if derr := b.void(cctx, "VBD.destroy", xmlrpcString(vbd)); derr != nil {
				cause = fmt.Errorf("%w (rollback: %v)", cause, derr)
			}
		}
		if created != "" {
			if derr := b.void(cctx, "VDI.destroy", xmlrpcString(created)); derr != nil {
				cause = fmt.Errorf("%w (rollback: %v)", cause, derr)
			}
		}
		return cause
	}
	if vbd, err = b.createVBD(ctx, vm, vdi, false, bootable); err != nil {
		return "", undo(err)
	}
	if plug {
		if err = b.void(ctx, "VBD.plug", xmlrpcString(vbd)); err != nil {
			return "", undo(err)
		}
	}
	return vbd, nil
}

// --- NICs ---

// planNIC validates a NICSpec and returns the network MTU to use for the VIF.
func (b *liveBackend) planNIC(ctx context.Context, n vp.NICSpec) (mtu string, err error) {
	if strings.TrimSpace(n.NetworkID) == "" {
		return "", invalidSpec("NIC networkId is required")
	}
	rec, err := b.record(ctx, "network", n.NetworkID)
	if err != nil {
		return "", asInvalidSpec(err, "network", n.NetworkID)
	}
	mtu = rec.field("MTU").text()
	if mtu == "" {
		mtu = "1500"
	}
	return mtu, nil
}

// addNIC creates a VIF on a VM (MAC "" lets XAPI generate one) and hot-plugs it when
// the VM is running.
func (b *liveBackend) addNIC(ctx context.Context, vm string, n vp.NICSpec, mtu string, plug bool) (string, error) {
	dev, err := b.freeDevice(ctx, vm, "VIF", false)
	if err != nil {
		return "", err
	}
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"device":               xmlrpcString(dev),
		"network":              xmlrpcString(n.NetworkID),
		"VM":                   xmlrpcString(vm),
		"MAC":                  xmlrpcString(n.MAC),
		"MTU":                  xmlrpcString(mtu),
		"other_config":         xmlrpcStringMap(nil),
		"qos_algorithm_type":   xmlrpcString(""),
		"qos_algorithm_params": xmlrpcStringMap(nil),
	})
	vif, err := b.refCall(ctx, "VIF.create", rec)
	if err != nil {
		return "", err
	}
	if plug {
		if err := b.void(ctx, "VIF.plug", xmlrpcString(vif)); err != nil {
			cctx, cancel := cleanupCtx(ctx)
			defer cancel()
			if derr := b.void(cctx, "VIF.destroy", xmlrpcString(vif)); derr != nil {
				err = fmt.Errorf("%w (rollback: %v)", err, derr)
			}
			return "", err
		}
	}
	return vif, nil
}

// --- VM create / destroy / reconfigure ---

// createVM builds a VM with VM.create, then its disks (VDI.create + VBD.create on
// the requested SR) and NICs (VIF.create on the requested network). Everything in
// the spec is validated first; if a later step fails the VM and the disks created
// for it are destroyed, so a failed create leaves nothing behind.
func (b *liveBackend) createVM(ctx context.Context, spec vp.VMSpec) (string, error) {
	switch {
	case spec.TPM:
		return "", unsupported("vTPM is not implemented for XAPI")
	case spec.CloudInit != nil:
		return "", unsupported("cloud-init seeding is not implemented for XAPI")
	case spec.Sysprep != nil:
		return "", unsupported("sysprep customization is not implemented for XAPI")
	case spec.CPU != nil && spec.CPU.Model != "":
		return "", unsupported("a CPU model cannot be selected on XAPI")
	case spec.SecureBoot && spec.Firmware != vp.FirmwareUEFI:
		return "", invalidSpec("secure boot requires UEFI firmware")
	}
	if spec.HostID != "" {
		if _, err := b.record(ctx, "host", spec.HostID); err != nil {
			return "", asInvalidSpec(err, "host", spec.HostID)
		}
	}
	plans := make([]diskPlan, 0, len(spec.Disks))
	for _, d := range spec.Disks {
		pl, err := b.planDisk(ctx, d)
		if err != nil {
			return "", err
		}
		plans = append(plans, pl)
	}
	mtus := make([]string, 0, len(spec.NICs))
	for _, n := range spec.NICs {
		mtu, err := b.planNIC(ctx, n)
		if err != nil {
			return "", err
		}
		mtus = append(mtus, mtu)
	}
	iso := ""
	if strings.TrimSpace(spec.BootISO) != "" {
		var err error
		if iso, err = b.resolveVDI(ctx, spec.BootISO); err != nil {
			return "", asInvalidSpec(err, "boot ISO (VDI)", spec.BootISO)
		}
	}

	mem := xmlrpcInt64(spec.MemoryMB * (1 << 20))
	bootParams := map[string]string{"order": "cdn"}
	if spec.Firmware == vp.FirmwareUEFI {
		bootParams["firmware"] = "uefi"
	}
	platform := map[string]string{
		"acpi": "1", "apic": "true", "pae": "true", "nx": "true", "viridian": "false",
	}
	if spec.SecureBoot {
		platform["secureboot"] = "true"
	}
	if spec.CPU != nil && spec.CPU.CoresPerSocket > 0 {
		platform["cores-per-socket"] = fmt.Sprint(spec.CPU.CoresPerSocket)
	}
	affinity := nullRef
	if spec.HostID != "" {
		affinity = spec.HostID
	}
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"name_label":             xmlrpcString(spec.Name),
		"name_description":       xmlrpcString(""),
		"user_version":           xmlrpcInt64(1),
		"is_a_template":          xmlrpcBool(spec.IsTemplate),
		"affinity":               xmlrpcString(affinity),
		"memory_static_min":      mem,
		"memory_dynamic_min":     mem,
		"memory_dynamic_max":     mem,
		"memory_static_max":      mem,
		"VCPUs_params":           xmlrpcStringMap(nil),
		"VCPUs_max":              xmlrpcInt64(int64(spec.VCPUs)),
		"VCPUs_at_startup":       xmlrpcInt64(int64(spec.VCPUs)),
		"actions_after_shutdown": xmlrpcString("destroy"),
		"actions_after_reboot":   xmlrpcString("restart"),
		"actions_after_crash":    xmlrpcString("restart"),
		"PV_bootloader":          xmlrpcString(""),
		"PV_kernel":              xmlrpcString(""),
		"PV_ramdisk":             xmlrpcString(""),
		"PV_args":                xmlrpcString(""),
		"PV_bootloader_args":     xmlrpcString(""),
		"PV_legacy_args":         xmlrpcString(""),
		"HVM_boot_policy":        xmlrpcString("BIOS order"),
		"HVM_boot_params":        xmlrpcStringMap(bootParams),
		"HVM_shadow_multiplier":  xmlrpcDouble(1),
		"platform":               xmlrpcStringMap(platform),
		"PCI_bus":                xmlrpcString(""),
		"other_config":           xmlrpcStringMap(spec.Labels),
		"recommendations":        xmlrpcString(""),
	})
	vm, err := b.refCall(ctx, "VM.create", rec)
	if err != nil {
		return "", err
	}

	var createdVDIs []string
	fail := func(cause error) (string, error) {
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		if derr := b.void(cctx, "VM.destroy", xmlrpcString(vm)); derr != nil {
			cause = fmt.Errorf("%w (rollback VM.destroy: %v)", cause, derr)
		}
		for _, vdi := range createdVDIs {
			if derr := b.void(cctx, "VDI.destroy", xmlrpcString(vdi)); derr != nil {
				cause = fmt.Errorf("%w (rollback VDI.destroy: %v)", cause, derr)
			}
		}
		return "", cause
	}
	for i, pl := range plans {
		vdi := pl.existingVDI
		if vdi == "" {
			if vdi, err = b.createVDI(ctx, pl.sr, fmt.Sprintf("%s-disk%d", spec.Name, i), pl.sizeB); err != nil {
				return fail(err)
			}
			createdVDIs = append(createdVDIs, vdi)
		}
		if _, err = b.createVBD(ctx, vm, vdi, false, i == 0); err != nil {
			return fail(err)
		}
	}
	if iso != "" {
		if _, err = b.createVBD(ctx, vm, iso, true, len(plans) == 0); err != nil {
			return fail(err)
		}
	}
	for i, n := range spec.NICs {
		if _, err = b.addNIC(ctx, vm, n, mtus[i], false); err != nil {
			return fail(err)
		}
	}
	return vm, nil
}

// powerState returns the VM's current XAPI power_state. Unknown VM -> ErrNotFound.
func (b *liveBackend) powerState(ctx context.Context, vm string) (xapiPowerState, error) {
	val, err := b.callSession(ctx, "VM.get_power_state", xmlrpcString(vm))
	if err != nil {
		return "", err
	}
	return xapiPowerState(val.text()), nil
}

// power performs a contract power operation with the matching XAPI message:
//
//	start   Halted -> VM.start ; Suspended -> VM.resume ; Paused -> VM.unpause
//	stop    Running -> VM.clean_shutdown, falling back to VM.hard_shutdown ONLY when
//	        the guest cannot do a clean shutdown (no PV drivers / feature missing);
//	        Paused / Suspended -> VM.hard_shutdown
//	reset   VM.hard_reboot (the contract's reset is a hard reset)
//	suspend VM.suspend
//	resume  Suspended -> VM.resume ; Paused -> VM.unpause
//
// Any other combination is sent to XAPI as-is so its VM_BAD_POWER_STATE surfaces as
// ErrConflict.
func (b *liveBackend) power(ctx context.Context, vm string, op vp.PowerOp) error {
	state, err := b.powerState(ctx, vm)
	if err != nil {
		return err
	}
	ref := xmlrpcString(vm)
	no := xmlrpcBool(false)
	switch op {
	case vp.PowerStart:
		switch state {
		case psSuspended:
			return b.void(ctx, "VM.resume", ref, no, no)
		case psPaused:
			return b.void(ctx, "VM.unpause", ref)
		}
		return b.void(ctx, "VM.start", ref, no, no)
	case vp.PowerStop:
		if state != psRunning {
			return b.void(ctx, "VM.hard_shutdown", ref)
		}
		err := b.void(ctx, "VM.clean_shutdown", ref)
		switch faultCode(err) {
		case "VM_LACKS_FEATURE", "VM_LACKS_FEATURE_SHUTDOWN", "VM_MISSING_PV_DRIVERS":
			return b.void(ctx, "VM.hard_shutdown", ref)
		}
		return err
	case vp.PowerOff:
		// Hard power-off, whatever the guest can or cannot do. XAPI refuses it on a
		// halted VM (VM_BAD_POWER_STATE -> conflict).
		return b.void(ctx, "VM.hard_shutdown", ref)
	case vp.PowerReset:
		return b.void(ctx, "VM.hard_reboot", ref)
	case vp.PowerSuspend:
		return b.void(ctx, "VM.suspend", ref)
	case vp.PowerResume:
		if state == psPaused {
			return b.void(ctx, "VM.unpause", ref)
		}
		return b.void(ctx, "VM.resume", ref, no, no)
	}
	return vp.ErrInvalidSpec
}

// vmDiskVDIs returns the VDIs behind a VM's (or snapshot's) DISK VBDs (CD media are
// never included: an ISO is not owned by the VM).
func (b *liveBackend) vmDiskVDIs(ctx context.Context, rec *xmlrpcValue) ([]string, error) {
	var out []string
	for _, vbd := range refArray(rec.field("VBDs")) {
		vr, err := b.record(ctx, "VBD", vbd)
		if err != nil {
			return nil, err
		}
		if vr.field("type").text() != "Disk" {
			continue
		}
		if vdi := nonNullRef(vr.field("VDI").text()); vdi != "" {
			out = append(out, vdi)
		}
	}
	return out, nil
}

// destroyVM deletes a VM. A non-halted VM is refused unless force (then it is
// hard-shut-down first). With deleteDisks its disk VDIs are destroyed too.
func (b *liveBackend) destroyVM(ctx context.Context, vm string, force, deleteDisks bool) error {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return err
	}
	if xapiBool(rec.field("is_control_domain").text()) {
		return conflict("the control domain cannot be deleted")
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return vp.ErrNotFound
	}
	if state := xapiPowerState(rec.field("power_state").text()); state != psHalted {
		if !force {
			return conflict("VM is %s; stop it first or force the deletion", state)
		}
		if err := b.void(ctx, "VM.hard_shutdown", xmlrpcString(vm)); err != nil {
			return err
		}
	}
	var vdis []string
	if deleteDisks {
		if vdis, err = b.vmDiskVDIs(ctx, rec); err != nil {
			return err
		}
	}
	if err := b.void(ctx, "VM.destroy", xmlrpcString(vm)); err != nil {
		return err
	}
	return b.destroyVDIs(ctx, vdis, "VM deleted")
}

func (b *liveBackend) destroyVDIs(ctx context.Context, vdis []string, done string) error {
	var errs []error
	for _, vdi := range vdis {
		if err := b.void(ctx, "VDI.destroy", xmlrpcString(vdi)); err != nil {
			errs = append(errs, fmt.Errorf("%s but disk %s was NOT deleted: %w", done, vdi, err))
		}
	}
	return errors.Join(errs...)
}

// reconfigure applies a partial reconfigure with real XAPI calls. The whole spec is
// validated before the first mutation.
func (b *liveBackend) reconfigure(ctx context.Context, vm string, spec vp.VMReconfigureSpec) error {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return err
	}
	if spec.VCPUs != nil && *spec.VCPUs <= 0 {
		return invalidSpec("vcpus must be > 0")
	}
	if spec.MemoryMB != nil && *spec.MemoryMB <= 0 {
		return invalidSpec("memoryMb must be > 0")
	}
	var resPlan resourcePlan
	if spec.Resources != nil {
		staticB := int64(0)
		if spec.MemoryMB != nil {
			staticB = *spec.MemoryMB * (1 << 20)
		}
		if resPlan, err = b.planResources(ctx, rec, *spec.Resources, staticB); err != nil {
			return err
		}
	}
	plans := make([]diskPlan, 0, len(spec.AddDisks))
	for _, d := range spec.AddDisks {
		pl, err := b.planDisk(ctx, d)
		if err != nil {
			return err
		}
		plans = append(plans, pl)
	}
	mtus := make([]string, 0, len(spec.AddNICs))
	for _, n := range spec.AddNICs {
		mtu, err := b.planNIC(ctx, n)
		if err != nil {
			return err
		}
		mtus = append(mtus, mtu)
	}
	running := xapiPowerState(rec.field("power_state").text()) == psRunning
	ref := xmlrpcString(vm)

	if spec.VCPUs != nil {
		n := int64(*spec.VCPUs)
		curMax := atoi64Safe(rec.field("VCPUs_max").text())
		// XAPI enforces VCPUs_at_startup <= VCPUs_max at every step: raise the max
		// first when growing, lower the startup count first when shrinking.
		first, second := "VM.set_VCPUs_max", "VM.set_VCPUs_at_startup"
		if n < curMax {
			first, second = second, first
		}
		if err := b.void(ctx, first, ref, xmlrpcInt64(n)); err != nil {
			return err
		}
		if err := b.void(ctx, second, ref, xmlrpcInt64(n)); err != nil {
			return err
		}
	}
	if spec.MemoryMB != nil {
		m := xmlrpcInt64(*spec.MemoryMB * (1 << 20))
		// set_memory_limits(vm, static_min, static_max, dynamic_min, dynamic_max)
		if err := b.void(ctx, "VM.set_memory_limits", ref, m, m, m, m); err != nil {
			return err
		}
	}
	name := rec.field("name_label").text()
	for i, pl := range plans {
		if _, err := b.addDisk(ctx, vm, fmt.Sprintf("%s-disk-add%d", name, i), pl, false, running); err != nil {
			return err
		}
	}
	for i, n := range spec.AddNICs {
		if _, err := b.addNIC(ctx, vm, n, mtus[i], running); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(spec.Labels))
	for k := range spec.Labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// add_to_other_config faults on an existing key: remove first (a no-op when
		// the key is absent).
		if err := b.void(ctx, "VM.remove_from_other_config", ref, xmlrpcString(k)); err != nil {
			return err
		}
		if err := b.void(ctx, "VM.add_to_other_config", ref, xmlrpcString(k), xmlrpcString(spec.Labels[k])); err != nil {
			return err
		}
	}
	if spec.Resources != nil {
		return b.applyResources(ctx, vm, resPlan)
	}
	return nil
}

// --- snapshots ---

// snapshotOf returns the record of snapshot snap, verifying it IS a snapshot of vm.
func (b *liveBackend) snapshotOf(ctx context.Context, vm, snap string) (*xmlrpcValue, error) {
	rec, err := b.record(ctx, "VM", snap)
	if err != nil {
		return nil, err
	}
	if !xapiBool(rec.field("is_a_snapshot").text()) || rec.field("snapshot_of").text() != vm {
		return nil, fmt.Errorf("%w: %s is not a snapshot of %s", vp.ErrNotFound, snap, vm)
	}
	return rec, nil
}

// listSnapshots returns the VM's snapshot TREE. XAPI snapshots are VM objects: the
// VM record lists them in "snapshots"; each snapshot's "parent" is the snapshot the
// VM was based on when it was taken, and the VM's own "parent" is the snapshot it is
// currently based on (updated by VM.snapshot and VM.revert).
func (b *liveBackend) listSnapshots(ctx context.Context, vm string) ([]vp.Snapshot, error) {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return nil, err
	}
	refs := refArray(rec.field("snapshots"))
	mine := make(map[string]bool, len(refs))
	for _, r := range refs {
		mine[r] = true
	}
	current := nonNullRef(rec.field("parent").text())
	out := make([]vp.Snapshot, 0, len(refs))
	for _, sref := range refs {
		srec, err := b.record(ctx, "VM", sref)
		if err != nil {
			if errors.Is(err, vp.ErrNotFound) {
				continue // deleted between the two reads
			}
			return nil, err
		}
		s := vp.Snapshot{
			ID:          sref,
			VMID:        vm,
			Name:        srec.field("name_label").text(),
			Description: srec.field("name_description").text(),
			// A checkpoint (VM.checkpoint) keeps the memory image: its record is Suspended.
			HasMemory: xapiPowerState(srec.field("power_state").text()) == psSuspended,
			IsCurrent: sref == current,
			CreatedAt: parseXapiTime(srec.field("snapshot_time").text()),
		}
		if p := nonNullRef(srec.field("parent").text()); mine[p] {
			s.ParentID = p
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// createSnapshot takes a disk snapshot (VM.snapshot), a quiesced snapshot
// (VM.snapshot_with_quiesce) or a disk+memory checkpoint (VM.checkpoint).
func (b *liveBackend) createSnapshot(ctx context.Context, vm string, opts vp.SnapshotOptions) (string, error) {
	if strings.TrimSpace(opts.Name) == "" {
		return "", invalidSpec("snapshot name is required")
	}
	method := "VM.snapshot"
	switch {
	case opts.Memory && opts.Quiesce:
		return "", invalidSpec("XAPI cannot combine a memory checkpoint with a quiesced snapshot")
	case opts.Memory:
		method = "VM.checkpoint"
	case opts.Quiesce:
		method = "VM.snapshot_with_quiesce"
	}
	snap, err := b.refCall(ctx, method, xmlrpcString(vm), xmlrpcString(opts.Name))
	if err != nil {
		return "", err
	}
	if opts.Description != "" {
		if err := b.void(ctx, "VM.set_name_description", xmlrpcString(snap), xmlrpcString(opts.Description)); err != nil {
			return "", fmt.Errorf("snapshot %s was taken but its description could not be set: %w", snap, err)
		}
	}
	return snap, nil
}

func (b *liveBackend) revertSnapshot(ctx context.Context, vm, snap string) error {
	if _, err := b.snapshotOf(ctx, vm, snap); err != nil {
		return err
	}
	return b.void(ctx, "VM.revert", xmlrpcString(snap))
}

// deleteSnapshot removes ONE snapshot: the snapshot VM object, its disk VDIs and,
// for a checkpoint, its suspend image (what `xe snapshot-uninstall` does).
func (b *liveBackend) deleteSnapshot(ctx context.Context, vm, snap string) error {
	rec, err := b.snapshotOf(ctx, vm, snap)
	if err != nil {
		return err
	}
	vdis, err := b.vmDiskVDIs(ctx, rec)
	if err != nil {
		return err
	}
	if s := nonNullRef(rec.field("suspend_VDI").text()); s != "" {
		vdis = append(vdis, s)
	}
	if err := b.void(ctx, "VM.destroy", xmlrpcString(snap)); err != nil {
		return err
	}
	return b.destroyVDIs(ctx, vdis, "snapshot deleted")
}

// --- clone / migrate ---

// clone duplicates a VM: a linked clone is VM.clone (copy-on-write, same SR), a
// full clone is VM.copy (optionally onto another SR). XAPI requires the source to
// be halted; its VM_BAD_POWER_STATE surfaces as ErrConflict.
func (b *liveBackend) clone(ctx context.Context, vm string, spec vp.CloneSpec) (string, error) {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return "", err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return "", vp.ErrNotFound
	}
	if spec.Linked && spec.StorageID != "" {
		return "", invalidSpec("a linked clone stays on the source SR; use a full clone to change storage")
	}
	if spec.StorageID != "" {
		if _, err := b.record(ctx, "SR", spec.StorageID); err != nil {
			return "", asInvalidSpec(err, "storage (SR)", spec.StorageID)
		}
	}
	if spec.HostID != "" {
		if _, err := b.record(ctx, "host", spec.HostID); err != nil {
			return "", asInvalidSpec(err, "host", spec.HostID)
		}
	}
	var newVM string
	if spec.Linked {
		newVM, err = b.refCall(ctx, "VM.clone", xmlrpcString(vm), xmlrpcString(spec.Name))
	} else {
		sr := nullRef // "an invalid reference => keep the source SRs" (XenAPI VM.copy)
		if spec.StorageID != "" {
			sr = spec.StorageID
		}
		newVM, err = b.refCall(ctx, "VM.copy", xmlrpcString(vm), xmlrpcString(spec.Name), xmlrpcString(sr))
	}
	if err != nil {
		return "", err
	}
	after := func(step string, err error) (string, error) {
		return newVM, fmt.Errorf("clone %s was created but %s failed: %w", newVM, step, err)
	}
	ref := xmlrpcString(newVM)
	if xapiBool(rec.field("is_a_template").text()) {
		// Clone-from-template yields a real VM: instantiate it and clear the flag.
		if err := b.void(ctx, "VM.provision", ref); err != nil {
			return after("VM.provision", err)
		}
		if xapiBool(b.fieldText(ctx, "VM", newVM, "is_a_template")) {
			if err := b.void(ctx, "VM.set_is_a_template", ref, xmlrpcBool(false)); err != nil {
				return after("clearing the template flag", err)
			}
		}
	}
	if spec.HostID != "" {
		if err := b.void(ctx, "VM.set_affinity", ref, xmlrpcString(spec.HostID)); err != nil {
			return after("setting the host affinity", err)
		}
	}
	if spec.PowerOn {
		if spec.HostID != "" {
			err = b.void(ctx, "VM.start_on", ref, xmlrpcString(spec.HostID), xmlrpcBool(false), xmlrpcBool(false))
		} else {
			err = b.void(ctx, "VM.start", ref, xmlrpcBool(false), xmlrpcBool(false))
		}
		if err != nil {
			return after("power-on", err)
		}
	}
	return newVM, nil
}

// fieldText reads one field of a record ("" on any error).
func (b *liveBackend) fieldText(ctx context.Context, class, ref, field string) string {
	rec, err := b.record(ctx, class, ref)
	if err != nil {
		return ""
	}
	return rec.field(field).text()
}

// migrate performs a XenMotion via VM.pool_migrate(vm, host, options) inside the pool.
func (b *liveBackend) migrate(ctx context.Context, vm, targetHost string, opts vp.MigrateOptions) error {
	if opts.TargetStorage != "" {
		return unsupported("storage migration (VM.migrate_send) is not implemented for XAPI")
	}
	if _, err := b.record(ctx, "host", targetHost); err != nil {
		return asInvalidSpec(err, "target host", targetHost)
	}
	options := xmlrpcStringMap(map[string]string{"live": "true"})
	return b.void(ctx, "VM.pool_migrate", xmlrpcString(vm), xmlrpcString(targetHost), options)
}

// --- host maintenance ---

// enterMaintenance disables the host (no new VM placement) and, when evacuate is
// set, live-migrates its VMs away with host.evacuate. If the evacuation fails the
// host is re-enabled so it is not left half-drained, and the error is returned.
func (b *liveBackend) enterMaintenance(ctx context.Context, host string, evacuate bool) error {
	if _, err := b.record(ctx, "host", host); err != nil {
		return err
	}
	if err := b.void(ctx, "host.disable", xmlrpcString(host)); err != nil {
		return err
	}
	if !evacuate {
		return nil
	}
	if err := b.void(ctx, "host.evacuate", xmlrpcString(host)); err != nil {
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		if eerr := b.void(cctx, "host.enable", xmlrpcString(host)); eerr != nil {
			return fmt.Errorf("%w (and the host could not be re-enabled: %v)", err, eerr)
		}
		return fmt.Errorf("evacuation failed, host re-enabled: %w", err)
	}
	return nil
}

func (b *liveBackend) exitMaintenance(ctx context.Context, host string) error {
	if _, err := b.record(ctx, "host", host); err != nil {
		return err
	}
	return b.void(ctx, "host.enable", xmlrpcString(host))
}

// --- disk resize / templates ---

// vmVBD returns the record of VBD vbd, verifying it belongs to vm.
func (b *liveBackend) vmVBD(ctx context.Context, vm, vbd string) (*xmlrpcValue, error) {
	rec, err := b.record(ctx, "VBD", vbd)
	if err != nil {
		return nil, err
	}
	if rec.field("VM").text() != vm {
		return nil, fmt.Errorf("%w: disk %s does not belong to VM %s", vp.ErrNotFound, vbd, vm)
	}
	return rec, nil
}

// resizeDisk grows the VDI behind a VM disk with VDI.resize. Shrinking is refused.
func (b *liveBackend) resizeDisk(ctx context.Context, vm, vbd string, newGB float64) error {
	if _, err := b.record(ctx, "VM", vm); err != nil {
		return err
	}
	rec, err := b.vmVBD(ctx, vm, vbd)
	if err != nil {
		return err
	}
	vdi := nonNullRef(rec.field("VDI").text())
	if rec.field("type").text() != "Disk" || vdi == "" {
		return invalidSpec("%s is not a virtual disk", vbd)
	}
	vrec, err := b.record(ctx, "VDI", vdi)
	if err != nil {
		return err
	}
	cur := atoi64Safe(vrec.field("virtual_size").text())
	want := int64(newGB * bytesPerGB)
	if newGB <= 0 || want < cur {
		return invalidSpec("a disk can only grow (current %d bytes, requested %d)", cur, want)
	}
	if want == cur {
		return nil
	}
	return b.void(ctx, "VDI.resize", xmlrpcString(vdi), xmlrpcInt64(want))
}

// markTemplate toggles is_a_template. The VM must be halted.
func (b *liveBackend) markTemplate(ctx context.Context, vm string, isTemplate bool) error {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return vp.ErrNotFound
	}
	if xapiBool(rec.field("is_control_domain").text()) {
		return conflict("the control domain cannot be a template")
	}
	if state := xapiPowerState(rec.field("power_state").text()); state != psHalted {
		return conflict("VM is %s; it must be shut off to change its template status", state)
	}
	return b.void(ctx, "VM.set_is_a_template", xmlrpcString(vm), xmlrpcBool(isTemplate))
}

// --- hot-plug devices ---

func (b *liveBackend) vmRunning(ctx context.Context, vm string) (name string, running bool, err error) {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return "", false, err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return "", false, vp.ErrNotFound
	}
	return rec.field("name_label").text(), xapiPowerState(rec.field("power_state").text()) == psRunning, nil
}

// attachDisk adds a disk to a VM and hot-plugs it when the VM is running.
func (b *liveBackend) attachDisk(ctx context.Context, vm string, spec vp.DiskSpec) (string, error) {
	name, running, err := b.vmRunning(ctx, vm)
	if err != nil {
		return "", err
	}
	plan, err := b.planDisk(ctx, spec)
	if err != nil {
		return "", err
	}
	return b.addDisk(ctx, vm, name+"-disk-hot", plan, false, running)
}

// detachDisk hot-unplugs (when attached) and removes a disk's VBD. The VDI is kept:
// detaching a disk does not delete its data.
func (b *liveBackend) detachDisk(ctx context.Context, vm, vbd string) error {
	if _, _, err := b.vmRunning(ctx, vm); err != nil {
		return err
	}
	rec, err := b.vmVBD(ctx, vm, vbd)
	if err != nil {
		return err
	}
	if xapiBool(rec.field("currently_attached").text()) {
		if err := b.void(ctx, "VBD.unplug", xmlrpcString(vbd)); err != nil {
			return err
		}
	}
	return b.void(ctx, "VBD.destroy", xmlrpcString(vbd))
}

func (b *liveBackend) attachNIC(ctx context.Context, vm string, spec vp.NICSpec) (string, error) {
	_, running, err := b.vmRunning(ctx, vm)
	if err != nil {
		return "", err
	}
	mtu, err := b.planNIC(ctx, spec)
	if err != nil {
		return "", err
	}
	return b.addNIC(ctx, vm, spec, mtu, running)
}

func (b *liveBackend) detachNIC(ctx context.Context, vm, vif string) error {
	if _, _, err := b.vmRunning(ctx, vm); err != nil {
		return err
	}
	rec, err := b.record(ctx, "VIF", vif)
	if err != nil {
		return err
	}
	if rec.field("VM").text() != vm {
		return fmt.Errorf("%w: NIC %s does not belong to VM %s", vp.ErrNotFound, vif, vm)
	}
	if xapiBool(rec.field("currently_attached").text()) {
		if err := b.void(ctx, "VIF.unplug", xmlrpcString(vif)); err != nil {
			return err
		}
	}
	return b.void(ctx, "VIF.destroy", xmlrpcString(vif))
}

// cdDrive returns the VM's CD VBD ("" when it has none) and whether it is empty.
func (b *liveBackend) cdDrive(ctx context.Context, vm string) (vbd string, empty bool, err error) {
	rec, err := b.record(ctx, "VM", vm)
	if err != nil {
		return "", false, err
	}
	if xapiBool(rec.field("is_a_snapshot").text()) {
		return "", false, vp.ErrNotFound
	}
	for _, ref := range refArray(rec.field("VBDs")) {
		vr, err := b.record(ctx, "VBD", ref)
		if err != nil {
			return "", false, err
		}
		if vr.field("type").text() == "CD" {
			return ref, xapiBool(vr.field("empty").text()), nil
		}
	}
	return "", false, nil
}

// mountISO inserts an ISO VDI (ref, uuid or unique name) into the VM's CD drive,
// creating the drive when the VM has none and replacing any media already in it.
func (b *liveBackend) mountISO(ctx context.Context, vm, iso string) error {
	vbd, empty, err := b.cdDrive(ctx, vm)
	if err != nil {
		return err
	}
	state, err := b.powerState(ctx, vm)
	if err != nil {
		return err
	}
	running := state == psRunning
	vdi, err := b.resolveVDI(ctx, iso)
	if err != nil {
		return asInvalidSpec(err, "ISO (VDI)", iso)
	}
	if vbd == "" {
		if vbd, err = b.createVBD(ctx, vm, "", true, false); err != nil {
			return err
		}
		empty = true
		if running {
			// A drive added to a running VM only exists for the guest once it is
			// plugged. If XAPI cannot hot-plug it (an HVM guest without PV drivers), the
			// drive is removed again: the ISO would otherwise look mounted while the
			// guest sees nothing until its next boot.
			if perr := b.void(ctx, "VBD.plug", xmlrpcString(vbd)); perr != nil {
				cctx, cancel := cleanupCtx(ctx)
				defer cancel()
				if derr := b.void(cctx, "VBD.destroy", xmlrpcString(vbd)); derr != nil {
					perr = fmt.Errorf("%w (rollback: %v)", perr, derr)
				}
				return fmt.Errorf("the running VM has no CD drive and one could not be hot-added (stop the VM to add it): %w", perr)
			}
		}
	}
	if !empty {
		if err := b.void(ctx, "VBD.eject", xmlrpcString(vbd)); err != nil {
			return err
		}
	}
	return b.void(ctx, "VBD.insert", xmlrpcString(vbd), xmlrpcString(vdi))
}

// unmountISO ejects the media from the VM's CD drive. No drive, or an already empty
// drive, is a conflict (there is nothing to eject), never a silent success.
func (b *liveBackend) unmountISO(ctx context.Context, vm string) error {
	vbd, empty, err := b.cdDrive(ctx, vm)
	if err != nil {
		return err
	}
	if vbd == "" {
		return conflict("the VM has no CD drive")
	}
	if empty {
		return conflict("the CD drive is already empty")
	}
	return b.void(ctx, "VBD.eject", xmlrpcString(vbd))
}
