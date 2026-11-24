//go:build windows

package hyperv

// Hardware options of the live backend: reading them back from a VM's settings and
// applying them (ModifySystemSettings / ModifyResourceSettings / *FeatureSettings).
// The decisions (parsing, validation, unit conversion, ordering) are in hw_logic.go.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	ole "github.com/go-ole/go-ole"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// securitySettingID is the fixed second part of a VM's Msvm_SecuritySettingData
// InstanceID ("Microsoft:<vm id>\<this>").
const securitySettingID = "EA6302BF-467C-41BE-82BD-A612B7B88E7C"

const (
	classVlanSD      = "Msvm_EthernetSwitchPortVlanSettingData"
	classSecuritySD  = "Msvm_EthernetSwitchPortSecuritySettingData"
	classBandwidthSD = "Msvm_EthernetSwitchPortBandwidthSettingData"
)

// --- read back (COM thread) ------------------------------------------------------------

func propInts(obj *ole.IDispatch, name string) []int {
	var out []int
	for _, s := range propStrings(obj, name) {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// readSystemOptions reads the options held by the VM's system settings. It also
// returns the raw boot order (generation 2: boot source paths; generation 1: device
// codes) for the caller to classify.
func readSystemOptions(vssd *ole.IDispatch, generation int) (o hwOptions, bootPaths []string, bootCodes []int) {
	if generation == 2 {
		sb := propBool(vssd, "SecureBootEnabled")
		o.SecureBoot = &sb
		if name := secureBootTemplateName(prop(vssd, "SecureBootTemplateId")); name != "" {
			o.SecureBootTemplate = &name
		}
		bootPaths = propStrings(vssd, "BootSourceOrder")
	} else {
		bootCodes = propInts(vssd, "BootOrder")
	}
	if n, ok := propIntOK(vssd, "AutomaticStartupAction"); ok {
		if s := autoStartName(int(n)); s != "" {
			o.AutoStart = &s
		}
	}
	if sec, ok := parseCIMInterval(prop(vssd, "AutomaticStartupActionDelay")); ok {
		o.AutoStartDelaySec = &sec
	}
	if n, ok := propIntOK(vssd, "AutomaticShutdownAction"); ok {
		if s := autoStopName(int(n)); s != "" {
			o.AutoStop = &s
		}
	}
	if n, ok := propIntOK(vssd, "UserSnapshotType"); ok {
		if s := checkpointTypeName(int(n)); s != "" {
			o.CheckpointType = &s
		}
	}
	return o, bootPaths, bootCodes
}

func readProcessorOptions(p *ole.IDispatch, o *hwOptions) {
	if n, ok := propIntOK(p, "Reservation"); ok {
		v := int(n / 1000)
		o.CPUReservePercent = &v
	}
	if n, ok := propIntOK(p, "Limit"); ok {
		v := int(n / 1000)
		o.CPULimitPercent = &v
	}
	if n, ok := propIntOK(p, "Weight"); ok {
		v := int(n)
		o.CPUWeight = &v
	}
	nested := propBool(p, "ExposeVirtualizationExtensions")
	o.NestedVirt = &nested
	if n, ok := propIntOK(p, "MaxProcessorsPerNumaNode"); ok {
		v := int(n)
		o.NumaMaxProcs = &v
	}
	if n, ok := propIntOK(p, "MaxNumaNodesPerSocket"); ok {
		v := int(n)
		o.NumaMaxNodesPerSocket = &v
	}
}

func readMemoryOptions(m *ole.IDispatch, o *hwOptions) memConfig {
	cfg := memConfig{
		Dynamic:   propBool(m, "DynamicMemoryEnabled"),
		StartupMB: propInt(m, "VirtualQuantity"),
		MinMB:     propInt(m, "Reservation"),
		MaxMB:     propInt(m, "Limit"),
		Buffer:    int(propInt(m, "TargetMemoryBuffer")),
		Weight:    int(propInt(m, "Weight")),
	}
	dyn := cfg.Dynamic
	o.DynamicMemory = &dyn
	prio := cfg.Weight / 100
	o.MemPriority = &prio
	if cfg.Dynamic {
		minMB, maxMB, buf := cfg.MinMB, cfg.MaxMB, cfg.Buffer
		o.MemMinMB, o.MemMaxMB, o.MemBufferPercent = &minMB, &maxMB, &buf
	}
	if n, ok := propIntOK(m, "MaxMemoryBlocksPerNumaNode"); ok {
		o.NumaMaxMemMB = &n
	}
	return cfg
}

// readNICOptions reads the per-adapter features of a VM's adapters (VLAN, security,
// bandwidth) and records them in o and on the adapters.
func (c *wmiConn) readNICOptions(vm *hypervVM, o *hwOptions) error {
	o.NICs = map[int]*nicOptions{}
	for i := range vm.NICs {
		zero, off1, off2, off3, unlimited := 0, false, false, false, int64(0)
		o.NICs[i] = &nicOptions{VLAN: &zero, MacSpoofing: &off1, DHCPGuard: &off2, RouterGuard: &off3, BandwidthMaxMbps: &unlimited}
	}
	nicOf := func(instanceID string) *nicOptions {
		id := strings.ToLower(instanceID)
		for i, n := range vm.NICs {
			if n.GUID != "" && strings.Contains(id, `\`+strings.ToLower(n.GUID)+`\`) {
				return o.NICs[i]
			}
		}
		return nil
	}
	each := func(class string, fn func(f *ole.IDispatch, n *nicOptions)) error {
		objs, err := c.query(fmt.Sprintf("SELECT * FROM %s WHERE InstanceID LIKE '%s%%'", class,
			wqlEscape("Microsoft:"+vm.VMID+`\`)))
		if err != nil {
			return err
		}
		defer releaseAll(objs)
		for _, f := range objs {
			if n := nicOf(prop(f, "InstanceID")); n != nil {
				fn(f, n)
			}
		}
		return nil
	}
	if err := each(classVlanSD, func(f *ole.IDispatch, n *nicOptions) {
		if propInt(f, "OperationMode") == 1 { // access mode
			v := int(propInt(f, "AccessVlanId"))
			n.VLAN = &v
		}
	}); err != nil {
		return err
	}
	if err := each(classSecuritySD, func(f *ole.IDispatch, n *nicOptions) {
		a, b, r := propBool(f, "AllowMacSpoofing"), propBool(f, "EnableDhcpGuard"), propBool(f, "EnableRouterGuard")
		n.MacSpoofing, n.DHCPGuard, n.RouterGuard = &a, &b, &r
	}); err != nil {
		return err
	}
	if err := each(classBandwidthSD, func(f *ole.IDispatch, n *nicOptions) {
		v := propInt(f, "Limit") / 1000000
		n.BandwidthMaxMbps = &v
	}); err != nil {
		return err
	}
	for i := range vm.NICs {
		if v := o.NICs[i].VLAN; v != nil {
			vm.NICs[i].VLAN = *v
		}
	}
	return nil
}

// --- apply ---------------------------------------------------------------------------------

// modifySystem submits a change of the VM's system settings. build edits the settings
// object in memory and may return an edit of its serialized text (for the values that
// cannot be set through the scripting API).
func (l *liveBackend) modifySystem(ctx context.Context, what, vmID string,
	build func(c *wmiConn, vssd *ole.IDispatch) (func(string) (string, error), error)) error {
	_, err := l.serviceCall(ctx, what, classVSMS, "ModifySystemSettings", func(c *wmiConn) ([]wmiProp, error) {
		o, err := c.vmSettings(vmID)
		if err != nil {
			return nil, err
		}
		defer o.Release()
		edit, err := build(c, o)
		if err != nil {
			return nil, err
		}
		text, err := objText(o)
		if err != nil {
			return nil, err
		}
		if edit != nil {
			if text, err = edit(text); err != nil {
				return nil, err
			}
		}
		return []wmiProp{{"SystemSettings", text}}, nil
	})
	return err
}

// systemChange reports whether o (or a metadata change) touches the system settings.
func systemChange(o hwOptions, meta *vmMeta) bool {
	return meta != nil || o.Notes != nil || o.SecureBoot != nil || o.SecureBootTemplate != nil || o.AutoStart != nil ||
		o.AutoStartDelaySec != nil || o.AutoStop != nil || o.CheckpointType != nil || len(o.BootOrder) > 0
}

// applySystemOptions writes the options that live in the VM's system settings, and
// the labels / template marker (meta, when not nil) into its Notes — in one
// ModifySystemSettings call.
func (l *liveBackend) applySystemOptions(ctx context.Context, vm *hypervVM, o hwOptions, meta *vmMeta) error {
	if !systemChange(o, meta) {
		return nil
	}
	if vm.Generation != 2 && (o.SecureBoot != nil && *o.SecureBoot || o.SecureBootTemplate != nil) {
		return fmt.Errorf("%w: Secure Boot needs a generation-2 (UEFI) VM", vp.ErrInvalidSpec)
	}
	return l.modifySystem(ctx, "change the settings of VM "+vm.VMID, vm.VMID,
		func(c *wmiConn, vssd *ole.IDispatch) (func(string) (string, error), error) {
			if o.Notes != nil || meta != nil {
				text, cur := decodeNotes(strings.Join(propStrings(vssd, "Notes"), "\n"))
				if o.Notes != nil {
					text = *o.Notes
				}
				if meta != nil {
					cur = *meta
				}
				enc, err := encodeNotes(text, cur)
				if err != nil {
					return nil, err
				}
				if err := putProp(vssd, "Notes", []string{enc}); err != nil {
					return nil, err
				}
			}
			var props []wmiProp
			if o.SecureBoot != nil && vm.Generation == 2 {
				props = append(props, wmiProp{"SecureBootEnabled", *o.SecureBoot})
			}
			if o.SecureBootTemplate != nil {
				id, _ := secureBootTemplateID(*o.SecureBootTemplate)
				props = append(props, wmiProp{"SecureBootTemplateId", id})
			}
			if o.AutoStart != nil {
				code, _ := autoStartCode(*o.AutoStart)
				props = append(props, wmiProp{"AutomaticStartupAction", code})
			}
			if o.AutoStartDelaySec != nil {
				props = append(props, wmiProp{"AutomaticStartupActionDelay", cimInterval(*o.AutoStartDelaySec)})
			}
			if o.AutoStop != nil {
				code, _ := autoStopCode(*o.AutoStop)
				props = append(props, wmiProp{"AutomaticShutdownAction", code})
			}
			if o.CheckpointType != nil {
				code, _ := checkpointTypeCode(*o.CheckpointType)
				props = append(props, wmiProp{"UserSnapshotType", code})
			}
			for _, p := range props {
				if err := putProp(vssd, p.Name, p.Value); err != nil {
					return nil, err
				}
			}
			if len(o.BootOrder) == 0 {
				return nil, nil
			}
			if vm.Generation != 2 {
				codes, err := gen1BootOrder(propInts(vssd, "BootOrder"), o.BootOrder)
				if err != nil {
					return nil, err
				}
				vals := make([]string, len(codes))
				for i, n := range codes {
					vals[i] = strconv.Itoa(n)
				}
				return func(text string) (string, error) { return cimXMLSetArray(text, "BootOrder", "uint16", vals) }, nil
			}
			entries, err := c.bootEntries(vssd)
			if err != nil {
				return nil, err
			}
			order, err := orderBootEntries(entries, o.BootOrder)
			if err != nil {
				return nil, err
			}
			return nil, putProp(vssd, "BootSourceOrder", order)
		})
}

// bootEntries classifies the boot sources of a generation-2 VM.
func (c *wmiConn) bootEntries(vssd *ole.IDispatch) ([]bootEntry, error) {
	subTypes := map[string]string{}
	rasds, err := c.children(objPath(vssd), classRASD)
	if err != nil {
		return nil, err
	}
	for _, r := range rasds {
		subTypes[strings.ToLower(prop(r, "InstanceID"))] = prop(r, "ResourceSubType")
	}
	releaseAll(rasds)
	var entries []bootEntry
	for _, p := range propStrings(vssd, "BootSourceOrder") {
		class, dev := bootEntryDevice(wmiPathKey(p, "InstanceID"))
		e := bootEntry{Path: p, Kind: class}
		if class == "drive" {
			e.Kind = "disk"
			if subTypes[strings.ToLower(dev)] == subTypeDVDDrive {
				e.Kind = "dvd"
			}
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// applyMemory changes the memory configuration (startup size and memory options).
func (l *liveBackend) applyMemory(ctx context.Context, vm *hypervVM, startupMB *int64, o hwOptions) error {
	next, changed, err := planMemory(vm.Mem, startupMB, o)
	if err != nil {
		return err
	}
	props := []wmiProp{}
	if changed {
		props = next.props()
	}
	if o.NumaMaxMemMB != nil {
		props = append(props, wmiProp{"MaxMemoryBlocksPerNumaNode", strconv.FormatInt(*o.NumaMaxMemMB, 10)})
	}
	if len(props) == 0 {
		return nil
	}
	return l.modifyObject(ctx, "configure the memory of VM "+vm.VMID, true, vmChild(vm.VMID, "Msvm_MemorySettingData"), props)
}

// setFeature adds, changes or removes one feature setting of an adapter's switch
// connection.
func (l *liveBackend) setFeature(ctx context.Context, what, connPath, class string, props []wmiProp, remove bool) error {
	var existing string
	if err := l.run(func(c *wmiConn) error {
		objs, err := c.query(fmt.Sprintf(
			"ASSOCIATORS OF {%s} WHERE AssocClass=Msvm_EthernetPortSettingDataComponent ResultClass=%s", connPath, class))
		if err != nil {
			return err
		}
		defer releaseAll(objs)
		if len(objs) > 0 {
			existing = objPath(objs[0])
		}
		return nil
	}); err != nil {
		return fmt.Errorf("hyperv: %s: %w", what, err)
	}
	switch {
	case remove && existing == "":
		return nil
	case remove:
		_, err := l.serviceCall(ctx, what, classVSMS, "RemoveFeatureSettings", func(*wmiConn) ([]wmiProp, error) {
			return []wmiProp{{"FeatureSettings", []string{existing}}}, nil
		})
		return err
	case existing != "":
		_, err := l.serviceCall(ctx, what, classVSMS, "ModifyFeatureSettings", func(c *wmiConn) ([]wmiProp, error) {
			o, err := c.get(existing)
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
			return []wmiProp{{"FeatureSettings", []string{text}}}, nil
		})
		return err
	}
	_, err := l.serviceCall(ctx, what, classVSMS, "AddFeatureSettings", func(c *wmiConn) ([]wmiProp, error) {
		text, err := c.instanceText(wmiInstance{Class: class, FromDefault: true, Props: props})
		if err != nil {
			return nil, err
		}
		return []wmiProp{{"AffectedConfiguration", connPath}, {"FeatureSettings", []string{text}}}, nil
	})
	return err
}

// applyNICOptions applies the per-adapter options to adapter idx of the VM.
func (l *liveBackend) applyNICOptions(ctx context.Context, vm *hypervVM, idx int, n nicOptions) error {
	if n.empty() {
		return nil
	}
	if idx < 0 || idx >= len(vm.NICs) {
		return fmt.Errorf("%w: the VM has no network adapter %d", vp.ErrInvalidSpec, idx)
	}
	conn := vm.NICs[idx].ConnPath
	if conn == "" {
		return fmt.Errorf("%w: network adapter %d is not connected to a virtual switch; VLAN, security and bandwidth settings belong to the switch port", vp.ErrInvalidSpec, idx)
	}
	what := fmt.Sprintf("configure network adapter %d of VM %s", idx, vm.VMID)
	if n.VLAN != nil {
		props := []wmiProp{{"OperationMode", 1}, {"AccessVlanId", *n.VLAN}}
		if err := l.setFeature(ctx, what+" (VLAN)", conn, classVlanSD, props, *n.VLAN == 0); err != nil {
			return err
		}
	}
	var sec []wmiProp
	if n.MacSpoofing != nil {
		sec = append(sec, wmiProp{"AllowMacSpoofing", *n.MacSpoofing})
	}
	if n.DHCPGuard != nil {
		sec = append(sec, wmiProp{"EnableDhcpGuard", *n.DHCPGuard})
	}
	if n.RouterGuard != nil {
		sec = append(sec, wmiProp{"EnableRouterGuard", *n.RouterGuard})
	}
	if len(sec) > 0 {
		if err := l.setFeature(ctx, what+" (security)", conn, classSecuritySD, sec, false); err != nil {
			return err
		}
	}
	if n.BandwidthMaxMbps != nil {
		props := []wmiProp{{"Limit", strconv.FormatInt(*n.BandwidthMaxMbps*1000000, 10)}}
		if err := l.setFeature(ctx, what+" (bandwidth)", conn, classBandwidthSD, props, *n.BandwidthMaxMbps == 0); err != nil {
			return err
		}
	}
	return nil
}

// precheckOptions validates a set of options against a VM as it is now, without
// changing anything: memory bounds, vTPM, Secure Boot on a generation-1 VM, adapters
// that exist and have a switch port, and boot devices the VM really has. newNICs are
// the adapters the same request is about to add (their options are keyed after the
// existing adapters).
func (l *liveBackend) precheckOptions(vm *hypervVM, startupMB *int64, o hwOptions, newNICs []vp.NICSpec) error {
	if o.empty() && startupMB == nil {
		return nil
	}
	if o.TPM != nil && (vm.Opts.TPM == nil || *o.TPM != *vm.Opts.TPM) {
		return fmt.Errorf("%w: enabling or disabling a virtual TPM (key protector) is not implemented for Hyper-V VMs", vp.ErrUnsupported)
	}
	if vm.Generation != 2 && (o.SecureBoot != nil && *o.SecureBoot || o.SecureBootTemplate != nil) {
		return fmt.Errorf("%w: Secure Boot needs a generation-2 (UEFI) VM", vp.ErrInvalidSpec)
	}
	if o.memoryOptions() || startupMB != nil {
		if _, _, err := planMemory(vm.Mem, startupMB, o); err != nil {
			return err
		}
	}
	for idx, n := range o.NICs {
		if n == nil || n.empty() {
			continue
		}
		switch {
		case idx < 0 || idx >= len(vm.NICs)+len(newNICs):
			return fmt.Errorf("%w: the VM has no network adapter %d", vp.ErrInvalidSpec, idx)
		case idx < len(vm.NICs) && vm.NICs[idx].ConnPath == "",
			idx >= len(vm.NICs) && strings.TrimSpace(newNICs[idx-len(vm.NICs)].NetworkID) == "":
			return fmt.Errorf("%w: network adapter %d is not connected to a virtual switch; VLAN, security and bandwidth settings belong to the switch port", vp.ErrInvalidSpec, idx)
		}
	}
	if len(o.BootOrder) > 0 {
		if vm.Generation != 2 {
			_, err := gen1BootOrder(nil, o.BootOrder)
			return err
		}
		return l.run(func(c *wmiConn) error {
			vssd, err := c.vmSettings(vm.VMID)
			if err != nil {
				return err
			}
			defer vssd.Release()
			entries, err := c.bootEntries(vssd)
			if err != nil {
				return err
			}
			_, err = orderBootEntries(entries, o.BootOrder)
			return err
		})
	}
	return nil
}

// applyOptions applies a set of hardware options (and, when meta is not nil, the
// labels / template marker) to a VM, then reads the VM back and checks that every
// option asked for is really in effect. Hyper-V itself refuses what the VM's state
// does not allow (most options need the VM to be off); that refusal is returned.
func (l *liveBackend) applyOptions(ctx context.Context, vmID string, startupMB *int64, o hwOptions, meta *vmMeta) error {
	if o.empty() && meta == nil && startupMB == nil {
		return nil
	}
	vm, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	if err := l.precheckOptions(vm, startupMB, o, nil); err != nil {
		return err
	}
	if err := l.applySystemOptions(ctx, vm, o, meta); err != nil {
		return err
	}
	if p := procProps(o); len(p) > 0 {
		if err := l.modifyObject(ctx, "configure the processor of VM "+vmID, true,
			vmChild(vmID, "Msvm_ProcessorSettingData"), p); err != nil {
			return err
		}
	}
	if err := l.applyMemory(ctx, vm, startupMB, o); err != nil {
		return err
	}
	for idx, n := range o.NICs {
		if n == nil {
			continue
		}
		if err := l.applyNICOptions(ctx, vm, idx, *n); err != nil {
			return err
		}
	}
	got, err := l.getVM(vmID)
	if err != nil {
		return err
	}
	if err := verifyOptions(o, got.Opts); err != nil {
		return err
	}
	if meta != nil {
		if got.Meta.Template != meta.Template || len(got.Meta.Labels) != len(meta.Labels) {
			return fmt.Errorf("hyperv: the labels of VM %s do not read back as written", vmID)
		}
		for k, v := range meta.Labels {
			if got.Meta.Labels[k] != v {
				return fmt.Errorf("hyperv: label %q of VM %s does not read back as written", k, vmID)
			}
		}
	}
	return nil
}
