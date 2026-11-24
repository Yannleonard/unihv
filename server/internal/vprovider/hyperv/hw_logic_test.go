package hyperv

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func TestNotesRoundTrip(t *testing.T) {
	meta := vmMeta{Labels: map[string]string{"env": "prod", "owner": `a "b" \ c`}, Template: true}
	for _, text := range []string{"", "one line", "two\nlines", "windows\r\nlines"} {
		enc, err := encodeNotes(text, meta)
		if err != nil {
			t.Fatalf("encode(%q): %v", text, err)
		}
		gotText, gotMeta := decodeNotes(enc)
		want := strings.ReplaceAll(text, "\r\n", "\n")
		if gotText != want || !reflect.DeepEqual(gotMeta, meta) {
			t.Errorf("round trip of %q: text=%q meta=%+v (encoded %q)", text, gotText, gotMeta, enc)
		}
		if !strings.Contains(enc, notesMetaPrefix) {
			t.Errorf("no metadata line in %q", enc)
		}
	}
	// Without metadata the notes are exactly the administrator's text.
	if enc, _ := encodeNotes("just text", vmMeta{}); enc != "just text" {
		t.Errorf("notes without metadata = %q", enc)
	}
	// Notes that were never ours are returned untouched, with no metadata.
	for _, n := range []string{"plain", "unihv-meta:not json", ""} {
		if text, m := decodeNotes(n); text != n || !m.empty() {
			t.Errorf("decode(%q) = %q, %+v", n, text, m)
		}
	}
	// The administrator's text cannot smuggle a metadata line.
	if _, err := encodeNotes("x\nunihv-meta:{\"template\":true}", vmMeta{}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("notes containing a metadata line: %v, want ErrInvalidSpec", err)
	}
	// Encoding is deterministic (labels are sorted).
	a, _ := encodeNotes("", meta)
	b, _ := encodeNotes("", vmMeta{Labels: map[string]string{"owner": `a "b" \ c`, "env": "prod"}, Template: true})
	if a != b {
		t.Errorf("non-deterministic encoding:\n%s\n%s", a, b)
	}
}

func TestMergeLabels(t *testing.T) {
	cur := map[string]string{"a": "1", "b": "2", "c": "3"}
	got, err := mergeLabels(cur, map[string]string{"a": "9", "b": "", "d": "4"}, []string{"c", "zz"})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"a": "9", "d": "4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("merge = %v, want %v", got, want)
	}
	if cur["a"] != "1" || len(cur) != 3 {
		t.Errorf("the current map was modified: %v", cur)
	}
	for _, bad := range []map[string]string{
		{"": "x"}, {" k": "x"}, {"k": "a\nb"}, {labelTemplate: "true"}, {strings.Repeat("k", 200): "x"},
	} {
		if _, err := mergeLabels(nil, bad, nil); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("mergeLabels(%v) = %v, want ErrInvalidSpec", bad, err)
		}
	}
}

func TestSplitLabelsAndOptionRoundTrip(t *testing.T) {
	in := map[string]string{
		"env": "prod", "team": "infra",
		optNotes: "golden image", optSecureBoot: "true", optSecureBootTmpl: "MicrosoftUEFICertificateAuthority",
		optMemDynamic: "true", optMemMin: "256", optMemMax: "2048", optMemBuffer: "25", optMemPriority: "80",
		optCPUReserve: "10", optCPULimit: "75", optCPUWeight: "200", optNested: "true",
		optNumaProcs: "4", optNumaNodes: "1", optNumaMem: "4096",
		optAutoStart: "start", optAutoStartDelay: "30", optAutoStop: "shutdown", optCheckpointType: "productionOnly",
		optBootOrder:        "cdrom, hd,network",
		"hyperv.nic.0.vlan": "42", "hyperv.nic.0.macSpoofing": "true", "hyperv.nic.1.dhcpGuard": "true",
		"hyperv.nic.1.routerGuard": "false", "hyperv.nic.1.bandwidthMaxMbps": "100",
	}
	o, user, err := splitLabels(in)
	if err != nil {
		t.Fatalf("splitLabels: %v", err)
	}
	if !reflect.DeepEqual(user, map[string]string{"env": "prod", "team": "infra"}) {
		t.Errorf("plain labels = %v", user)
	}
	if *o.MemMaxMB != 2048 || !*o.NestedVirt || *o.NICs[0].VLAN != 42 || *o.NICs[1].BandwidthMaxMbps != 100 ||
		!reflect.DeepEqual(o.BootOrder, []string{"dvd", "disk", "network"}) {
		t.Errorf("options parsed as %+v", o)
	}
	// Rendering and re-parsing gives the same options.
	back, user2, err := splitLabels(o.labels())
	if err != nil || len(user2) != 0 {
		t.Fatalf("re-parse: %v (plain %v)", err, user2)
	}
	if !reflect.DeepEqual(back, o) {
		t.Errorf("options do not round-trip:\n first: %+v\n again: %+v", o, back)
	}
	if err := verifyOptions(o, back); err != nil {
		t.Errorf("verifyOptions on identical options: %v", err)
	}
	if o.empty() || !(hwOptions{}).empty() {
		t.Error("empty() is wrong")
	}
}

func TestSplitLabelsRejectsBadOptions(t *testing.T) {
	bad := map[string]string{
		"hyperv.unknown":                "1",
		optSecureBoot:                   "maybe",
		optSecureBootTmpl:               "NotATemplate",
		optMemMin:                       "-5",
		optMemBuffer:                    "5000",
		optCPULimit:                     "101",
		optCPUWeight:                    "x",
		optAutoStart:                    "sometimes",
		optAutoStop:                     "explode",
		optCheckpointType:               "magic",
		optBootOrder:                    "usb",
		optGeneration:                   "1",
		"hyperv.nic.x.vlan":             "1",
		"hyperv.nic.0.vlan":             "4095",
		"hyperv.nic.0.nope":             "1",
		"hyperv.nic.0.staticMac":        "true",
		"hyperv.nic.":                   "1",
		optNotes:                        "a\nunihv-meta:{}",
		"hyperv.nic.0.bandwidthMaxMbps": "-1",
	}
	for k, v := range bad {
		if _, _, err := splitLabels(map[string]string{k: v}); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("option %s=%q: err=%v, want ErrInvalidSpec", k, v, err)
		}
	}
}

func TestVerifyOptions(t *testing.T) {
	tr, fa := true, false
	n42, n0 := 42, 0
	want := hwOptions{NestedVirt: &tr, NICs: map[int]*nicOptions{0: {VLAN: &n42}}, BootOrder: []string{"dvd"}}
	got := hwOptions{NestedVirt: &tr, NICs: map[int]*nicOptions{0: {VLAN: &n42}}, BootOrder: []string{"dvd", "disk", "network"}}
	if err := verifyOptions(want, got); err != nil {
		t.Errorf("matching read-back refused: %v", err)
	}
	got.NestedVirt = &fa
	if err := verifyOptions(want, got); err == nil || !strings.Contains(err.Error(), optNested) {
		t.Errorf("a value Hyper-V did not take must be reported: %v", err)
	}
	got.NestedVirt = &tr
	got.NICs[0].VLAN = &n0
	if err := verifyOptions(want, got); err == nil {
		t.Error("a VLAN that did not stick must be reported")
	}
	got.NICs[0].VLAN = &n42
	got.BootOrder = []string{"disk", "dvd"}
	if err := verifyOptions(want, got); err == nil {
		t.Error("a boot order that did not stick must be reported")
	}
	// Template names and ids are the same thing.
	name, id := secureBootUEFICA, strings.ToLower(secureBootUEFICAID)
	if err := verifyOptions(hwOptions{SecureBootTemplate: &id}, hwOptions{SecureBootTemplate: &name}); err != nil {
		t.Errorf("template id vs name: %v", err)
	}
	// Asking for nothing never fails.
	if err := verifyOptions(hwOptions{}, got); err != nil {
		t.Errorf("no request: %v", err)
	}
}

func TestSecureBootTemplates(t *testing.T) {
	for name, id := range map[string]string{secureBootWindows: secureBootWindowsID, secureBootUEFICA: secureBootUEFICAID} {
		got, ok := secureBootTemplateID(strings.ToLower(name))
		if !ok || got != id {
			t.Errorf("secureBootTemplateID(%s) = %s, %v", name, got, ok)
		}
		if secureBootTemplateName("{"+strings.ToLower(id)+"}") != name {
			t.Errorf("secureBootTemplateName(%s) = %s", id, secureBootTemplateName(id))
		}
	}
	if _, ok := secureBootTemplateID("nope"); ok {
		t.Error("unknown template accepted")
	}
	if secureBootTemplateName("00000000-0000-0000-0000-000000000000") != "" || secureBootTemplateName("") != "" {
		t.Error("the null template must have no name")
	}
}

func TestEnumsAndIntervals(t *testing.T) {
	for _, n := range []string{"nothing", "startIfRunning", "start"} {
		c, ok := autoStartCode(n)
		if !ok || autoStartName(c) != n {
			t.Errorf("auto start %s <-> %d", n, c)
		}
	}
	for _, n := range []string{"turnOff", "save", "shutdown"} {
		c, ok := autoStopCode(n)
		if !ok || autoStopName(c) != n {
			t.Errorf("auto stop %s <-> %d", n, c)
		}
	}
	for _, n := range []string{"disabled", "production", "productionOnly", "standard"} {
		c, ok := checkpointTypeCode(n)
		if !ok || checkpointTypeName(c) != n {
			t.Errorf("checkpoint type %s <-> %d", n, c)
		}
	}
	if c, _ := checkpointTypeCode("standard"); c != userSnapStandard {
		t.Errorf("standard = %d", c)
	}
	if _, ok := autoStartCode("x"); ok || autoStartName(99) != "" {
		t.Error("unknown values must not map")
	}
	for _, sec := range []int{0, 30, 3600, 90061} {
		enc := cimInterval(sec)
		if len(enc) != 25 {
			t.Errorf("cimInterval(%d) = %q", sec, enc)
		}
		if got, ok := parseCIMInterval(enc); !ok || got != sec {
			t.Errorf("interval %d -> %q -> %d, %v", sec, enc, got, ok)
		}
	}
	if cimInterval(30) != "00000000000030.000000:000" {
		t.Errorf("cimInterval(30) = %q", cimInterval(30))
	}
	if _, ok := parseCIMInterval("garbage"); ok {
		t.Error("garbage parsed as an interval")
	}
}

func TestPlanMemory(t *testing.T) {
	i64 := func(n int64) *int64 { return &n }
	b := func(v bool) *bool { return &v }
	in := func(n int) *int { return &n }
	static := memConfig{StartupMB: 1024, MinMB: 1024, MaxMB: 1024, Buffer: 20, Weight: 5000}

	// Static resize keeps min = max = startup.
	got, changed, err := planMemory(static, i64(2047), hwOptions{})
	if err != nil || !changed || got.StartupMB != 2048 || got.MinMB != 2048 || got.MaxMB != 2048 || got.Dynamic {
		t.Errorf("static resize = %+v, %v, %v", got, changed, err)
	}
	// Nothing asked: nothing changes.
	if _, changed, err := planMemory(static, nil, hwOptions{}); err != nil || changed {
		t.Errorf("no-op: changed=%v err=%v", changed, err)
	}
	// Enabling dynamic memory with explicit bounds.
	got, changed, err = planMemory(static, nil, hwOptions{DynamicMemory: b(true), MemMinMB: i64(512), MemMaxMB: i64(4096), MemBufferPercent: in(30), MemPriority: in(80)})
	if err != nil || !changed || !got.Dynamic || got.MinMB != 512 || got.MaxMB != 4096 || got.Buffer != 30 || got.Weight != 8000 || got.StartupMB != 1024 {
		t.Errorf("enable dynamic = %+v, %v, %v", got, changed, err)
	}
	// Enabling it without bounds keeps min <= startup <= max.
	got, _, err = planMemory(static, i64(512), hwOptions{DynamicMemory: b(true)})
	if err != nil || got.MinMB != 512 || got.MaxMB != 1024 || got.StartupMB != 512 {
		t.Errorf("enable dynamic, no bounds = %+v, %v", got, err)
	}
	// Back to static.
	dyn := memConfig{Dynamic: true, StartupMB: 1024, MinMB: 512, MaxMB: 4096, Buffer: 20, Weight: 5000}
	got, _, err = planMemory(dyn, nil, hwOptions{DynamicMemory: b(false)})
	if err != nil || got.Dynamic || got.MinMB != 1024 || got.MaxMB != 1024 {
		t.Errorf("disable dynamic = %+v, %v", got, err)
	}
	// Refusals.
	for name, o := range map[string]hwOptions{
		"min on static":    {MemMinMB: i64(256)},
		"max on static":    {MemMaxMB: i64(4096)},
		"buffer on static": {MemBufferPercent: in(10)},
	} {
		if _, _, err := planMemory(static, nil, o); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%s: %v, want ErrInvalidSpec", name, err)
		}
	}
	if _, _, err := planMemory(dyn, nil, hwOptions{MemMinMB: i64(2048)}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("minimum above startup: %v", err)
	}
	if _, _, err := planMemory(dyn, nil, hwOptions{MemMaxMB: i64(512)}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("maximum below startup: %v", err)
	}
	// Properties carry 64-bit values as strings and the buffer only when dynamic.
	props := map[string]any{}
	for _, p := range dyn.props() {
		props[p.Name] = p.Value
	}
	if props["VirtualQuantity"] != "1024" || props["Reservation"] != "512" || props["Limit"] != "4096" ||
		props["DynamicMemoryEnabled"] != true || props["TargetMemoryBuffer"] != 20 || props["Weight"] != 5000 {
		t.Errorf("dynamic props = %v", props)
	}
	for _, p := range static.props() {
		if p.Name == "TargetMemoryBuffer" {
			t.Error("static memory must not set the buffer")
		}
	}
}

func TestProcPropsAndResourceOptions(t *testing.T) {
	in := func(n int) *int { return &n }
	tr := true
	props := map[string]any{}
	for _, p := range procProps(hwOptions{CPUReservePercent: in(10), CPULimitPercent: in(75), CPUWeight: in(200), NestedVirt: &tr, NumaMaxProcs: in(4), NumaMaxNodesPerSocket: in(1)}) {
		props[p.Name] = p.Value
	}
	want := map[string]any{"Reservation": "10000", "Limit": "75000", "Weight": 200, "ExposeVirtualizationExtensions": true,
		"MaxProcessorsPerNumaNode": "4", "MaxNumaNodesPerSocket": "1"}
	if !reflect.DeepEqual(props, want) {
		t.Errorf("procProps = %v, want %v", props, want)
	}
	if len(procProps(hwOptions{})) != 0 {
		t.Error("no option must give no property")
	}

	// 2 vCPU on a 3000 MHz host = 6000 MHz of capacity.
	o, err := resourceOptions(vp.ResourceSpec{CPUShares: 500, CPUReservationMHz: 1500, CPULimitMHz: 3000,
		MemoryShares: 8000, MemoryReservationMB: 512, MemoryLimitMB: 4096}, 2, 3000, true)
	if err != nil {
		t.Fatal(err)
	}
	if *o.CPUWeight != 500 || *o.CPUReservePercent != 25 || *o.CPULimitPercent != 50 || *o.MemPriority != 80 ||
		*o.MemMinMB != 512 || *o.MemMaxMB != 4096 {
		t.Errorf("resourceOptions = %+v", o.labels())
	}
	// Zero fields are left alone.
	if o, err := resourceOptions(vp.ResourceSpec{CPUShares: 100}, 2, 3000, false); err != nil || o.CPUReservePercent != nil || o.MemMinMB != nil {
		t.Errorf("only shares: %+v, %v", o.labels(), err)
	}
	cases := []struct {
		name string
		spec vp.ResourceSpec
		dyn  bool
		mhz  int
		want error
	}{
		{"reservation above capacity", vp.ResourceSpec{CPUReservationMHz: 7000}, true, 3000, vp.ErrInvalidSpec},
		{"reservation above limit", vp.ResourceSpec{CPUReservationMHz: 3000, CPULimitMHz: 1500}, true, 3000, vp.ErrInvalidSpec},
		{"shares out of range", vp.ResourceSpec{CPUShares: 20000}, true, 3000, vp.ErrInvalidSpec},
		{"negative", vp.ResourceSpec{CPUShares: -1}, true, 3000, vp.ErrInvalidSpec},
		{"memory limit on static memory", vp.ResourceSpec{MemoryLimitMB: 4096}, false, 3000, vp.ErrInvalidSpec},
		{"unknown host clock", vp.ResourceSpec{CPULimitMHz: 1000}, true, 0, vp.ErrUnsupported},
	}
	for _, c := range cases {
		if _, err := resourceOptions(c.spec, 2, c.mhz, c.dyn); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

func TestBootOrder(t *testing.T) {
	if got, err := parseBootOrder(" HD ,cdrom,net,hd"); err != nil || !reflect.DeepEqual(got, []string{"disk", "dvd", "network"}) {
		t.Errorf("parseBootOrder = %v, %v", got, err)
	}
	if _, err := parseBootOrder("disk,usb"); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("unknown device: %v", err)
	}
	// Boot source ids as a real host reports them.
	ids := map[string][2]string{
		`Microsoft:3C39\B7FA\0\0\D\B`:   {"drive", `Microsoft:3C39\B7FA\0\0\D`},
		`Microsoft:3C39\3E49DB27\B`:     {"network", `Microsoft:3C39\3E49DB27`},
		`Microsoft:3C39\61AD\BOOT0002`:  {"file", ""},
		`Microsoft:3C39\something\else`: {"", ""},
	}
	for id, want := range ids {
		class, dev := bootEntryDevice(id)
		if class != want[0] || dev != want[1] {
			t.Errorf("bootEntryDevice(%s) = %q, %q; want %v", id, class, dev, want)
		}
	}
	entries := []bootEntry{{"file1", "file"}, {"net1", "network"}, {"disk1", "disk"}, {"dvd1", "dvd"}, {"disk2", "disk"}}
	got, err := orderBootEntries(entries, []string{"dvd", "disk"})
	if err != nil || !reflect.DeepEqual(got, []string{"dvd1", "disk1", "disk2", "file1", "net1"}) {
		t.Errorf("orderBootEntries = %v, %v", got, err)
	}
	if len(got) != len(entries) {
		t.Error("an entry was lost")
	}
	if _, err := orderBootEntries(entries[:3], []string{"dvd"}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("booting from a device the VM lacks: %v", err)
	}
	if got := bootKindOrder(entries); !reflect.DeepEqual(got, []string{"file", "network", "disk", "dvd"}) {
		t.Errorf("bootKindOrder = %v", got)
	}
	// Generation 1.
	codes, err := gen1BootOrder([]int{1, 2, 3, 0}, []string{"network", "disk"})
	if err != nil || !reflect.DeepEqual(codes, []int{3, 2, 1, 0}) {
		t.Errorf("gen1BootOrder = %v, %v", codes, err)
	}
	if _, err := gen1BootOrder(nil, []string{"file"}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("gen1 cannot boot from a file entry: %v", err)
	}
	if got := gen1BootKinds([]int{3, 2, 1, 0}); !reflect.DeepEqual(got, []string{"network", "disk", "dvd", "floppy"}) {
		t.Errorf("gen1BootKinds = %v", got)
	}
}

func TestCIMXMLSetArray(t *testing.T) {
	base := `<INSTANCE CLASSNAME="X"><PROPERTY NAME="A" TYPE="string"><VALUE>a</VALUE></PROPERTY>%s</INSTANCE>`
	want := `<PROPERTY.ARRAY NAME="BootOrder" TYPE="uint16"><VALUE.ARRAY><VALUE>3</VALUE><VALUE>2</VALUE></VALUE.ARRAY></PROPERTY.ARRAY>`
	for name, existing := range map[string]string{
		"absent":      "",
		"with values": `<PROPERTY.ARRAY NAME="BootOrder" TYPE="uint16"><VALUE.ARRAY><VALUE>1</VALUE></VALUE.ARRAY></PROPERTY.ARRAY>`,
		"empty":       `<PROPERTY.ARRAY NAME="BootOrder" TYPE="uint16"></PROPERTY.ARRAY>`,
		"self-closed": `<PROPERTY.ARRAY NAME="BootOrder" TYPE="uint16"/>`,
	} {
		in := strings.Replace(base, "%s", existing, 1)
		got, err := cimXMLSetArray(in, "BootOrder", "uint16", []string{"3", "2"})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != strings.Replace(base, "%s", want, 1) {
			t.Errorf("%s:\n got  %s", name, got)
		}
	}
	if _, err := cimXMLSetArray("not xml", "BootOrder", "uint16", nil); err == nil {
		t.Error("text that is not an instance must be refused")
	}
	if cimXMLEscape(`a<b&"c"`) != "a&lt;b&amp;&quot;c&quot;" {
		t.Errorf("cimXMLEscape = %s", cimXMLEscape(`a<b&"c"`))
	}
}

func TestDeviceIndexAndResize(t *testing.T) {
	const vm = "5FD3F32E-0000-4000-8000-000000000001"
	for id, want := range map[string]int{vm + "-disk-0": 0, strings.ToLower(vm) + "-disk-2": 2, "1": 1} {
		if got, err := deviceIndex(vm, id, "disk", 3); err != nil || got != want {
			t.Errorf("deviceIndex(%s) = %d, %v", id, got, err)
		}
	}
	for _, id := range []string{vm + "-disk-3", vm + "-nic-0", "other-disk-0", "-1", "x"} {
		if _, err := deviceIndex(vm, id, "disk", 3); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("deviceIndex(%s) = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := deviceIndex(vm, " ", "disk", 3); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("empty id: %v", err)
	}

	const gb = int64(1) << 30
	if target, grow, err := resizeTarget(gb, 2); err != nil || !grow || target != 2*gb {
		t.Errorf("grow = %d, %v, %v", target, grow, err)
	}
	if _, grow, err := resizeTarget(gb, 1); err != nil || grow {
		t.Errorf("same size must be a no-op: grow=%v err=%v", grow, err)
	}
	if _, _, err := resizeTarget(2*gb, 1); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("shrink: %v, want ErrInvalidSpec", err)
	}
	if _, _, err := resizeTarget(gb, 0); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("zero size: %v", err)
	}
	if _, _, err := resizeTarget(0, 5); err == nil {
		t.Error("an unknown current size must refuse the resize")
	}
}

func TestNICBandwidthAndTypedMerge(t *testing.T) {
	if got, err := nicBandwidthMbps(nil); got != nil || err != nil {
		t.Errorf("nil bandwidth = %v, %v", got, err)
	}
	got, err := nicBandwidthMbps(&vp.NICBandwidth{OutboundAverageKBps: 12500}) // 100 Mbit/s
	if err != nil || *got != 100 {
		t.Errorf("12500 KB/s = %v Mbps, %v", got, err)
	}
	if got, _ := nicBandwidthMbps(&vp.NICBandwidth{OutboundAverageKBps: 1}); *got != 1 {
		t.Errorf("a small limit must round up to 1 Mbps, got %d", *got)
	}
	for _, b := range []vp.NICBandwidth{{InboundAverageKBps: 1}, {OutboundPeakKBps: 1}, {OutboundBurstKB: 1}} {
		if _, err := nicBandwidthMbps(&b); !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("%+v: %v, want ErrUnsupported", b, err)
		}
	}

	spec := vp.VMSpec{Name: "x", VCPUs: 1, MemoryMB: 512, IsTemplate: true,
		Labels:   map[string]string{"env": "lab", "hyperv.nic.0.vlan": "7", optNested: "true"},
		NICs:     []vp.NICSpec{{NetworkID: "a", VLAN: 99}, {NetworkID: "b", VLAN: 12, Bandwidth: &vp.NICBandwidth{OutboundAverageKBps: 12500}}},
		Hardware: &vp.HardwareSpec{BootOrder: []string{"cdrom", "hd"}, Autostart: true}}
	o, meta, err := createOptions(spec)
	if err != nil {
		t.Fatal(err)
	}
	if *o.NICs[0].VLAN != 7 { // the explicit option wins over the typed field
		t.Errorf("nic 0 VLAN = %d, want 7", *o.NICs[0].VLAN)
	}
	if *o.NICs[1].VLAN != 12 || *o.NICs[1].BandwidthMaxMbps != 100 {
		t.Errorf("nic 1 = %+v", o.NICs[1])
	}
	if !reflect.DeepEqual(o.BootOrder, []string{"dvd", "disk"}) || *o.AutoStart != "start" || !*o.NestedVirt {
		t.Errorf("typed hardware fields not merged: %v", o.labels())
	}
	if !meta.Template || !reflect.DeepEqual(meta.Labels, map[string]string{"env": "lab"}) {
		t.Errorf("meta = %+v", meta)
	}
	// An option for an adapter the request does not have is refused.
	spec.Labels["hyperv.nic.5.vlan"] = "3"
	if _, _, err := createOptions(spec); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("option for a missing adapter: %v", err)
	}
	delete(spec.Labels, "hyperv.nic.5.vlan")
	spec.Labels[optTPM] = "true"
	if _, _, err := createOptions(spec); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("vTPM: %v, want ErrUnsupported", err)
	}
}

func TestValidateLiveCreateSpecUnprovenGate(t *testing.T) {
	base := func() vp.VMSpec {
		return vp.VMSpec{Name: "web01", VCPUs: 2, MemoryMB: 2048, NICs: []vp.NICSpec{{NetworkID: "sw"}}}
	}
	// What needs WithUnprovenWrites is refused without it and accepted with it.
	gated := map[string]func(*vp.VMSpec){
		"labels":        func(s *vp.VMSpec) { s.Labels = map[string]string{"a": "b"} },
		"options":       func(s *vp.VMSpec) { s.Labels = map[string]string{optNested: "true"} },
		"template":      func(s *vp.VMSpec) { s.IsTemplate = true },
		"nic vlan":      func(s *vp.VMSpec) { s.NICs[0].VLAN = 5 },
		"boot order":    func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{BootOrder: []string{"hd"}} },
		"autostart":     func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{Autostart: true} },
		"nic bandwidth": func(s *vp.VMSpec) { s.NICs[0].Bandwidth = &vp.NICBandwidth{OutboundAverageKBps: 1000} },
	}
	for name, mut := range gated {
		s := base()
		mut(&s)
		if err := validateLiveCreateSpec(s, false); !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("%s without the gate: %v, want ErrUnsupported", name, err)
		}
		if err := validateLiveCreateSpec(s, true); err != nil {
			t.Errorf("%s with the gate: %v", name, err)
		}
	}
	// Refused either way: options Hyper-V does not have, and malformed ones.
	never := map[string]struct {
		mut  func(*vp.VMSpec)
		want error
	}{
		"machine type": {func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{MachineType: "q35"} }, vp.ErrUnsupported},
		"huge pages":   {func(s *vp.VMSpec) { s.Hardware = &vp.HardwareSpec{HugePages: true} }, vp.ErrUnsupported},
		"nic model":    {func(s *vp.VMSpec) { s.NICs[0].Model = "e1000" }, vp.ErrUnsupported},
		"nic filter":   {func(s *vp.VMSpec) { s.NICs[0].FilterRef = "x" }, vp.ErrUnsupported},
		"disk bus":     {func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 1, Bus: "nvme"}} }, vp.ErrUnsupported},
		"provisioning": {func(s *vp.VMSpec) { s.Disks = []vp.DiskSpec{{CapacityGB: 1, Provisioning: "eager"}} }, vp.ErrInvalidSpec},
		"vtpm":         {func(s *vp.VMSpec) { s.TPM = true }, vp.ErrUnsupported},
	}
	for name, c := range never {
		for _, gate := range []bool{false, true} {
			s := base()
			c.mut(&s)
			if err := validateLiveCreateSpec(s, gate); !errors.Is(err, c.want) {
				t.Errorf("%s (gate %v): %v, want %v", name, gate, err, c.want)
			}
		}
	}
	bad := base()
	bad.Labels = map[string]string{"hyperv.nope": "1"}
	if err := validateLiveCreateSpec(bad, true); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("unknown option with the gate: %v, want ErrInvalidSpec", err)
	}
	ok := base()
	ok.NICs[0].Model = "synthetic"
	if err := validateLiveCreateSpec(ok, false); err != nil {
		t.Errorf("the synthetic adapter model must be accepted: %v", err)
	}
}

func TestNonZeroFieldsExcept(t *testing.T) {
	type inner struct{ X int }
	type spec struct {
		A string
		B int
		C *inner
		D []string
		e int
	}
	s := spec{A: "a", B: 1, C: &inner{}, D: []string{"x"}, e: 5}
	if got := nonZeroFieldsExcept(s, "A"); !reflect.DeepEqual(got, []string{"B", "C", "D"}) {
		t.Errorf("nonZeroFieldsExcept = %v", got)
	}
	if got := nonZeroFieldsExcept(&s, "A", "B", "C", "D"); got != nil {
		t.Errorf("all supported: %v", got)
	}
	if got := nonZeroFieldsExcept(spec{}); got != nil {
		t.Errorf("zero value: %v", got)
	}
	if err := refuseUnsupportedFields("thing", s, "A", "B"); !errors.Is(err, vp.ErrUnsupported) || !strings.Contains(err.Error(), "C, D") {
		t.Errorf("refuseUnsupportedFields = %v", err)
	}
}

func TestSurfacedAndCloneLabels(t *testing.T) {
	tr, fa := true, false
	n0, n42, n100, n75 := 0, 42, 100, 75
	zero64 := int64(0)
	notes := ""
	start := "startIfRunning"
	vm := &hypervVM{Generation: 2,
		Meta: vmMeta{Labels: map[string]string{"env": "prod"}, Template: true},
		Mem:  memConfig{StartupMB: 1024},
		NICs: []hypervNIC{{Index: 0, SwitchID: "sw", StaticMAC: true}, {Index: 1}},
		Opts: hwOptions{Notes: &notes, SecureBoot: &tr, TPM: &fa, DynamicMemory: &fa, NestedVirt: &fa, CPUWeight: &n100, CPULimitPercent: &n75,
			CPUReservePercent: &n0, AutoStart: &start, BootOrder: []string{"disk", "network"},
			NICs: map[int]*nicOptions{
				0: {VLAN: &n42, MacSpoofing: &fa, DHCPGuard: &fa, RouterGuard: &fa, BandwidthMaxMbps: &zero64},
				1: {VLAN: &n42, MacSpoofing: &tr, DHCPGuard: &fa, RouterGuard: &fa, BandwidthMaxMbps: &zero64}}},
	}
	got := surfacedLabels(vm)
	want := map[string]string{"env": "prod", labelTemplate: "true", optGeneration: "2", optSecureBoot: "true",
		optCPULimit: "75", optAutoStart: "startIfRunning", optBootOrder: "disk,network",
		"hyperv.nic.0.vlan": "42", "hyperv.nic.0.staticMac": "true", "hyperv.nic.1.vlan": "42", "hyperv.nic.1.macSpoofing": "true"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("surfacedLabels:\n got  %v\n want %v", got, want)
	}

	// A clone request copies the labels and options, not the template marker, the
	// boot order, or the options of an adapter without a switch port.
	cl := cloneRequestLabels(vm)
	for _, k := range []string{labelTemplate, optBootOrder, optGeneration, "hyperv.nic.1.vlan", optTPM, optMemDynamic} {
		if _, ok := cl[k]; ok {
			t.Errorf("clone labels carry %s", k)
		}
	}
	if cl["env"] != "prod" || cl["hyperv.nic.0.vlan"] != "42" || cl[optCPULimit] != "75" || cl[optSecureBoot] != "true" {
		t.Errorf("clone labels = %v", cl)
	}
	// And they are a valid create request.
	spec := vp.VMSpec{Name: "c", VCPUs: 1, MemoryMB: 1024, SecureBoot: true, Labels: cl, NICs: []vp.NICSpec{{NetworkID: "sw"}, {}}}
	if err := validateLiveCreateSpec(spec, true); err != nil {
		t.Errorf("the clone request is refused by the create validation: %v", err)
	}
	_ = time.Now
}
