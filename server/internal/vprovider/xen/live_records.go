// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_records.go reads the XAPI inventory (*.get_all_records) and translates the
// decoded records into the xapi* model structs the pure-Go normalization core
// (xapi.go) turns into the vprovider contract. Every fetch returns an error when
// any underlying XAPI call fails: an inventory that could not be read is NEVER
// reported as an empty inventory.
package xen

import (
	"context"
	"sort"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// templateLabel marks a user template in VM.Labels (same token as the KVM provider).
const templateLabel = "unihv.template"

// records fetches <class>.get_all_records as ref -> record.
func (b *liveBackend) records(ctx context.Context, class string) (map[string]*xmlrpcValue, error) {
	val, err := b.callSession(ctx, class+".get_all_records")
	if err != nil {
		return nil, err
	}
	return val.structMap(), nil
}

// record fetches <class>.get_record(ref). An unknown ref is ErrNotFound.
func (b *liveBackend) record(ctx context.Context, class, ref string) (*xmlrpcValue, error) {
	if ref == "" || ref == nullRef {
		return nil, vp.ErrNotFound
	}
	return b.callSession(ctx, class+".get_record", xmlrpcString(ref))
}

// parseVMRecord maps a XAPI VM record -> xapiVM. Returns nil for snapshot VM objects
// and for the built-in (default) templates, which the contract does not surface as
// VMs. USER templates (is_a_template without is_default_template) are surfaced and
// labelled unihv.template=true; the control domain is surfaced as Protected.
func parseVMRecord(ref string, rec *xmlrpcValue) *xapiVM {
	get := func(k string) string { return rec.field(k).text() }

	if xapiBool(get("is_a_snapshot")) {
		return nil
	}
	isTemplate := xapiBool(get("is_a_template"))
	oc := rec.field("other_config").stringMap()
	if isTemplate && (xapiBool(get("is_default_template")) || xapiBool(oc["default_template"])) {
		return nil
	}

	v := &xapiVM{
		Ref:          ref,
		UUID:         get("uuid"),
		NameLabel:    get("name_label"),
		PowerState:   xapiPowerState(get("power_state")),
		ResidentOn:   nonNullRef(get("resident_on")),
		Affinity:     nonNullRef(get("affinity")),
		VCPUsMax:     atoiSafe(get("VCPUs_max")),
		MemoryB:      atoi64Safe(get("memory_static_max")),
		HVM:          get("HVM_boot_policy") != "" || strings.EqualFold(get("domain_type"), "hvm"),
		IsControl:    xapiBool(get("is_control_domain")),
		IsTemplate:   isTemplate,
		Parent:       nonNullRef(get("parent")),
		GuestMetrics: nonNullRef(get("guest_metrics")),
		Snapshots:    refArray(rec.field("snapshots")),
	}
	sched := rec.field("VCPUs_params").stringMap()
	v.CPUWeight = atoi64Safe(sched["weight"])
	v.CPUCap = atoi64Safe(sched["cap"])
	v.DynMinB = atoi64Safe(get("memory_dynamic_min"))
	v.DynMaxB = atoi64Safe(get("memory_dynamic_max"))

	// firmware=uefi lives in HVM_boot_params (XCP-ng / XenServer >= 7.5); some tools
	// also mirror it in platform.
	if strings.EqualFold(rec.field("HVM_boot_params").field("firmware").text(), "uefi") ||
		strings.EqualFold(rec.field("platform").field("firmware").text(), "uefi") {
		v.UEFI = true
	}

	// other_config map -> labels.
	for k, val := range oc {
		if v.Labels == nil {
			v.Labels = map[string]string{}
		}
		v.Labels[k] = val
	}
	if isTemplate {
		if v.Labels == nil {
			v.Labels = map[string]string{}
		}
		v.Labels[templateLabel] = "true"
	}

	// VBDs / VIFs are reference arrays in the VM record; fetchVMs resolves them to
	// full device records.
	for _, vb := range refArray(rec.field("VBDs")) {
		v.VBDs = append(v.VBDs, xapiVBD{Ref: vb})
	}
	for _, vi := range refArray(rec.field("VIFs")) {
		v.VIFs = append(v.VIFs, xapiVIF{Ref: vi})
	}
	return v
}

// fetchVMs returns every VM (control domain and user templates included, snapshots
// and built-in templates excluded) with its disks, NICs and guest-reported IPs
// resolved from the VBD / VDI / VIF / VM_guest_metrics records.
func (b *liveBackend) fetchVMs(ctx context.Context) ([]*xapiVM, error) {
	vmRecs, err := b.records(ctx, "VM")
	if err != nil {
		return nil, err
	}
	vbds, err := b.records(ctx, "VBD")
	if err != nil {
		return nil, err
	}
	vdis, err := b.records(ctx, "VDI")
	if err != nil {
		return nil, err
	}
	vifs, err := b.records(ctx, "VIF")
	if err != nil {
		return nil, err
	}
	gms, err := b.records(ctx, "VM_guest_metrics")
	if err != nil {
		return nil, err
	}
	out := make([]*xapiVM, 0, len(vmRecs))
	for ref, rec := range vmRecs {
		v := parseVMRecord(ref, rec)
		if v == nil {
			continue
		}
		v.VBDs = resolveVBDs(v.VBDs, vbds, vdis)
		v.VIFs = resolveVIFs(v.VIFs, vifs)
		if gm := gms[v.GuestMetrics]; gm != nil {
			v.IPs = guestIPs(gm)
			if name := gm.field("os_version").field("name").text(); name != "" {
				v.OSDistro = name
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// fetchVM returns one VM with its devices resolved. Unknown ref (or a ref naming a
// snapshot / built-in template) is ErrNotFound.
func (b *liveBackend) fetchVM(ctx context.Context, ref string) (*xapiVM, error) {
	rec, err := b.record(ctx, "VM", ref)
	if err != nil {
		return nil, err
	}
	v := parseVMRecord(ref, rec)
	if v == nil {
		return nil, vp.ErrNotFound
	}
	vbds := map[string]*xmlrpcValue{}
	vdis := map[string]*xmlrpcValue{}
	for _, d := range v.VBDs {
		vr, err := b.record(ctx, "VBD", d.Ref)
		if err != nil {
			return nil, err
		}
		vbds[d.Ref] = vr
		if vdi := nonNullRef(vr.field("VDI").text()); vdi != "" {
			dr, err := b.record(ctx, "VDI", vdi)
			if err != nil {
				return nil, err
			}
			vdis[vdi] = dr
		}
	}
	vifs := map[string]*xmlrpcValue{}
	for _, n := range v.VIFs {
		nr, err := b.record(ctx, "VIF", n.Ref)
		if err != nil {
			return nil, err
		}
		vifs[n.Ref] = nr
	}
	v.VBDs = resolveVBDs(v.VBDs, vbds, vdis)
	v.VIFs = resolveVIFs(v.VIFs, vifs)
	if v.GuestMetrics != "" {
		gm, err := b.record(ctx, "VM_guest_metrics", v.GuestMetrics)
		if err != nil {
			return nil, err
		}
		v.IPs = guestIPs(gm)
		if name := gm.field("os_version").field("name").text(); name != "" {
			v.OSDistro = name
		}
	}
	return v, nil
}

func resolveVBDs(refs []xapiVBD, vbds, vdis map[string]*xmlrpcValue) []xapiVBD {
	out := make([]xapiVBD, 0, len(refs))
	for _, d := range refs {
		rec := vbds[d.Ref]
		if rec == nil {
			continue // destroyed between the two reads
		}
		d.Device = rec.field("userdevice").text()
		d.Type = rec.field("type").text()
		d.Attached = xapiBool(rec.field("currently_attached").text())
		d.Empty = xapiBool(rec.field("empty").text())
		d.VDIRef = nonNullRef(rec.field("VDI").text())
		if vdi := vdis[d.VDIRef]; vdi != nil {
			d.SRRef = nonNullRef(vdi.field("SR").text())
			d.VirtualB = atoi64Safe(vdi.field("virtual_size").text())
			d.VDIUUID = vdi.field("uuid").text()
			// Path carries the VDI uuid: it is the stable identifier DiskSpec.SourcePath,
			// MountISO and the export handler accept.
			d.Path = d.VDIUUID
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return deviceLess(out[i].Device, out[j].Device) })
	return out
}

func resolveVIFs(refs []xapiVIF, vifs map[string]*xmlrpcValue) []xapiVIF {
	type keyed struct {
		dev string
		vif xapiVIF
	}
	tmp := make([]keyed, 0, len(refs))
	for _, n := range refs {
		rec := vifs[n.Ref]
		if rec == nil {
			continue
		}
		n.MAC = rec.field("MAC").text()
		n.NetworkRef = nonNullRef(rec.field("network").text())
		n.Attached = xapiBool(rec.field("currently_attached").text())
		tmp = append(tmp, keyed{rec.field("device").text(), n})
	}
	sort.Slice(tmp, func(i, j int) bool { return deviceLess(tmp[i].dev, tmp[j].dev) })
	out := make([]xapiVIF, 0, len(tmp))
	for _, k := range tmp {
		out = append(out, k.vif)
	}
	return out
}

// deviceLess orders XAPI userdevice / device numbers numerically.
func deviceLess(a, b string) bool {
	ai, bi := atoiSafe(a), atoiSafe(b)
	if ai != bi {
		return ai < bi
	}
	return a < b
}

// guestIPs extracts the guest-agent reported addresses from a VM_guest_metrics
// record: its "networks" map has keys like "0/ip" and "0/ipv6/0".
func guestIPs(gm *xmlrpcValue) []string {
	nets := gm.field("networks").stringMap()
	keys := make([]string, 0, len(nets))
	for k := range nets {
		if strings.Contains(k, "/ip") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		if ip := strings.TrimSpace(nets[k]); ip != "" {
			out = append(out, ip)
		}
	}
	return out
}

// parseHostRecord maps a XAPI host record -> xapiHost. Liveness and memory come from
// the host_metrics record (fetchHosts).
func parseHostRecord(ref string, rec *xmlrpcValue) *xapiHost {
	get := func(k string) string { return rec.field(k).text() }
	h := &xapiHost{
		Ref:       ref,
		UUID:      get("uuid"),
		NameLabel: get("name_label"),
		Enabled:   xapiBool(get("enabled")),
		Metrics:   nonNullRef(get("metrics")),
		Address:   get("address"),
	}
	// software_version map -> product version text.
	if sv := rec.field("software_version"); sv != nil {
		if pv := sv.field("product_version_text"); pv != nil && pv.text() != "" {
			h.Version = pv.text()
		} else if pb := sv.field("product_brand"); pb != nil {
			h.Version = strings.TrimSpace(pb.text() + " " + sv.field("product_version").text())
		}
	}
	// cpu_info map -> core count + speed.
	if ci := rec.field("cpu_info"); ci != nil {
		h.CPUCount = atoiSafe(ci.field("cpu_count").text())
		h.CPUMHz = parseMHz(ci.field("speed").text()) // a decimal string, e.g. "2893.212"
	}
	return h
}

// fetchHosts returns every host with liveness + memory from host_metrics.
func (b *liveBackend) fetchHosts(ctx context.Context) ([]*xapiHost, error) {
	recs, err := b.records(ctx, "host")
	if err != nil {
		return nil, err
	}
	metrics, err := b.records(ctx, "host_metrics")
	if err != nil {
		return nil, err
	}
	out := make([]*xapiHost, 0, len(recs))
	for ref, rec := range recs {
		h := parseHostRecord(ref, rec)
		// A host whose metrics record is missing is reported DOWN (unknown liveness is
		// not "up").
		if m := metrics[h.Metrics]; m != nil {
			h.Live = xapiBool(m.field("live").text())
			h.MemoryTotB = atoi64Safe(m.field("memory_total").text())
			h.MemoryFreB = atoi64Safe(m.field("memory_free").text())
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// residentCounts returns host ref -> number of non-control VMs resident on it.
func (b *liveBackend) residentCounts(ctx context.Context) (map[string]int, error) {
	recs, err := b.records(ctx, "VM")
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, rec := range recs {
		if xapiBool(rec.field("is_control_domain").text()) || xapiBool(rec.field("is_a_snapshot").text()) ||
			xapiBool(rec.field("is_a_template").text()) {
			continue
		}
		if h := nonNullRef(rec.field("resident_on").text()); h != "" {
			out[h]++
		}
	}
	return out, nil
}

// fetchPool returns the pool record (a XAPI endpoint has exactly one pool) with its
// member host refs. nil when XAPI reports no pool.
func (b *liveBackend) fetchPool(ctx context.Context) (*xapiPool, error) {
	recs, err := b.records(ctx, "pool")
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(recs))
	for ref := range recs {
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return nil, nil
	}
	sort.Strings(refs)
	rec := recs[refs[0]]
	pl := &xapiPool{
		Ref:       refs[0],
		UUID:      rec.field("uuid").text(),
		NameLabel: rec.field("name_label").text(),
		MasterRef: nonNullRef(rec.field("master").text()),
		HAEnabled: xapiBool(rec.field("ha_enabled").text()),
	}
	hosts, err := b.callSession(ctx, "host.get_all")
	if err != nil {
		return nil, err
	}
	pl.HostRefs = refArray(hosts)
	sort.Strings(pl.HostRefs)
	return pl, nil
}

// defaultSR returns the pool's default SR ("" when none is configured).
func (b *liveBackend) defaultSR(ctx context.Context) (string, error) {
	recs, err := b.records(ctx, "pool")
	if err != nil {
		return "", err
	}
	for _, rec := range recs {
		return nonNullRef(rec.field("default_SR").text()), nil
	}
	return "", nil
}

// fetchSRs returns every SR; HostRefs / Accessible come from the PBD records.
func (b *liveBackend) fetchSRs(ctx context.Context) ([]*xapiSR, error) {
	recs, err := b.records(ctx, "SR")
	if err != nil {
		return nil, err
	}
	pbds, err := b.records(ctx, "PBD")
	if err != nil {
		return nil, err
	}
	out := make([]*xapiSR, 0, len(recs))
	for ref, rec := range recs {
		get := func(k string) string { return rec.field(k).text() }
		sr := &xapiSR{
			Ref:       ref,
			UUID:      get("uuid"),
			NameLabel: get("name_label"),
			Type:      get("type"),
			PhysSizeB: atoi64Safe(get("physical_size")),
			PhysUtilB: atoi64Safe(get("physical_utilisation")),
			Shared:    xapiBool(get("shared")),
		}
		for _, pref := range refArray(rec.field("PBDs")) {
			pbd := pbds[pref]
			if pbd == nil || !xapiBool(pbd.field("currently_attached").text()) {
				continue
			}
			if h := nonNullRef(pbd.field("host").text()); h != "" {
				sr.HostRefs = append(sr.HostRefs, h)
			}
		}
		sort.Strings(sr.HostRefs)
		sr.Accessible = len(sr.HostRefs) > 0
		out = append(out, sr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// fetchNetworks returns every network; the VLAN tag comes from its PIF records.
func (b *liveBackend) fetchNetworks(ctx context.Context) ([]*xapiNetwork, error) {
	recs, err := b.records(ctx, "network")
	if err != nil {
		return nil, err
	}
	pifs, err := b.records(ctx, "PIF")
	if err != nil {
		return nil, err
	}
	out := make([]*xapiNetwork, 0, len(recs))
	for ref, rec := range recs {
		n := &xapiNetwork{
			Ref:       ref,
			UUID:      rec.field("uuid").text(),
			NameLabel: rec.field("name_label").text(),
			Bridge:    rec.field("bridge").text(),
		}
		for _, pref := range refArray(rec.field("PIFs")) {
			if pif := pifs[pref]; pif != nil {
				if tag := atoiSafe(pif.field("VLAN").text()); tag > 0 {
					n.VLAN = tag
				}
			}
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// refArray extracts an array of opaque refs (string values), dropping NULL refs.
func refArray(v *xmlrpcValue) []string {
	var out []string
	for _, item := range v.arrayValues() {
		r := item.text()
		if r != "" && r != nullRef {
			out = append(out, r)
		}
	}
	return out
}

// nonNullRef normalizes XAPI's "OpaqueRef:NULL" sentinel to "".
func nonNullRef(ref string) string {
	if ref == nullRef {
		return ""
	}
	return ref
}
