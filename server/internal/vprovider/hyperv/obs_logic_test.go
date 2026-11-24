package hyperv

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func TestMemDemandAndVMSample(t *testing.T) {
	// Figures read on a real host: 1422 MB assigned, 17 % available -> 1180 MB demand.
	if d, ok := memDemandMB(1422, 17, true); !ok || d != 1180 {
		t.Errorf("memDemandMB(1422, 17) = %d, %v; want 1180", d, ok)
	}
	for name, c := range map[string]struct {
		assigned, avail int64
		known           bool
	}{
		"not reported": {1024, 0, false}, "unknown marker": {1024, summaryUnknown, true}, "nothing assigned": {0, 20, true},
	} {
		if _, ok := memDemandMB(c.assigned, c.avail, c.known); ok {
			t.Errorf("%s: a demand was computed", name)
		}
	}
	// A guest under pressure (negative availability) wants more than it has.
	if d, ok := memDemandMB(1000, -20, true); !ok || d != 1200 {
		t.Errorf("pressure: %d, %v", d, ok)
	}

	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	// A VM that is not running has NO sample.
	if s, ok := vmSample(now, vmCounters{Running: false, CPUPercent: 50, CPUKnown: true, AssignedMB: 1024}); ok {
		t.Errorf("a stopped VM produced a sample: %+v", s)
	}
	s, ok := vmSample(now, vmCounters{Running: true, CPUKnown: true, CPUPercent: 13, AssignedMB: 1592, MemAvailablePct: 18,
		MemAvailKnown: true, LimitMB: 8192, NetRx: 11, NetTx: 22, DiskRead: 33, DiskWrite: 44})
	if !ok {
		t.Fatal("a running VM produced no sample")
	}
	want := vp.MetricSample{Timestamp: now.UTC(), CPUPercent: 13, MemUsageBytes: 1305 << 20, MemLimitBytes: 8192 << 20,
		NetRxBytes: 11, NetTxBytes: 22, DiskReadBytes: 33, DiskWriteBytes: 44}
	if s != want {
		t.Errorf("sample = %+v\n   want %+v", s, want)
	}
	// Guest not reporting: usage is the memory assigned; the limit is never below it.
	s, _ = vmSample(now, vmCounters{Running: true, AssignedMB: 512, MemAvailablePct: summaryUnknown, MemAvailKnown: true, LimitMB: 256})
	if s.MemUsageBytes != 512<<20 || s.MemLimitBytes != 512<<20 || s.CPUPercent != 0 {
		t.Errorf("no guest report: %+v", s)
	}
	if s, _ := vmSample(now, vmCounters{Running: true, CPUKnown: true, CPUPercent: 250}); s.CPUPercent != 100 {
		t.Errorf("CPU must be capped at 100, got %v", s.CPUPercent)
	}
}

func TestPerfInstanceNames(t *testing.T) {
	// Names exactly as the counters of a real host report them.
	if got := perfDiskInstance(`C:\Lab\SRV-DE\SRV-DE.vhdx`); got != "c:-lab-srv-de-srv-de.vhdx" {
		t.Errorf("perfDiskInstance = %q", got)
	}
	const vm = "A24CA385-0157-4A32-972E-6AA102190C64"
	if !perfNICOfVM("w11_Carte réseau_A24CA385-0157-4A32-972E-6AA102190C64--C21C3C2B-379A-4504-BA82-93FF4666C596", vm) {
		t.Error("the VM's own adapter was not matched")
	}
	for _, other := range []string{
		"SRV-DE_Carte réseau_3C3986E0-F82A-4CE8-893D-891BB94D09C2--3E49DB27-78E2-4F18-8A93-BF240E555ADC",
		"733EC7A7-D7E6-4F0D-BC03-F493A945E620__733EC7A7-D7E6-4F0D-BC03-F493A945E620--F4720EE3-0A5B-4335-BB90-DAA99955AC9B",
		"", "x_" + vm, // the id without the "--<adapter>" part is not an adapter of the VM
	} {
		if perfNICOfVM(other, vm) {
			t.Errorf("%q matched VM %s", other, vm)
		}
	}
	if perfNICOfVM("anything", "") {
		t.Error("an empty VM id must match nothing")
	}
	for name, want := range map[string]bool{
		"Realtek PCIe GbE Family Controller": true, "Intel[R] Ethernet Controller I225-V": true,
		"Hyper-V Virtual Ethernet Adapter": false, "Hyper-V Virtual Ethernet Adapter _2": false,
		"Loopback Pseudo-Interface 1": false, "isatap.lan": false, "Teredo Tunneling Pseudo-Interface": false, "": false,
	} {
		if hostPhysicalNIC(name) != want {
			t.Errorf("hostPhysicalNIC(%q) = %v, want %v", name, !want, want)
		}
	}
}

func kvpXML(name, data string) string {
	return `<INSTANCE CLASSNAME="Msvm_KvpExchangeDataItem"><PROPERTY NAME="Caption" TYPE="string"></PROPERTY><PROPERTY NAME="Data" TYPE="string"><VALUE>` +
		data + `</VALUE></PROPERTY><PROPERTY NAME="Name" TYPE="string"><VALUE>` + name + `</VALUE></PROPERTY><PROPERTY NAME="Source" TYPE="uint16"><VALUE>2</VALUE></PROPERTY></INSTANCE>`
}

func TestKVPAndGuestInfo(t *testing.T) {
	items := []string{
		kvpXML("FullyQualifiedDomainName", "w11.b.lab"), kvpXML("OSName", "Windows 10 Pro"), kvpXML("CSDVersion", ""),
		kvpXML("NetworkAddressIPv4", "192.168.1.40;127.0.0.1"), kvpXML("NetworkAddressIPv6", "fe80::1;::1"),
		kvpXML("IntegrationServicesVersion", "10.0.26100"), "garbage",
	}
	kvp := kvpItems(items)
	if kvp["FullyQualifiedDomainName"] != "w11.b.lab" || kvp["OSName"] != "Windows 10 Pro" || len(kvp) != 6 {
		t.Fatalf("kvpItems = %v", kvp)
	}
	if v, ok := kvp["CSDVersion"]; !ok || v != "" {
		t.Errorf("an empty item must be kept as empty: %q, %v", v, ok)
	}
	okState := integrationState{Name: "KVP", Present: true, Enabled: 2, Status: []int{2}}
	services := []integrationState{okState,
		{Name: "Heartbeat", Present: true, Enabled: 2, Status: []int{2}},
		{Name: "VSS", Present: true, Enabled: 3},
		{Name: "Shutdown", Present: true, Enabled: 2, Status: []int{12}},
		{Name: "GuestService"}}

	// The KVP address items hold a deprecation notice on current hosts: never addresses.
	kvp["NetworkAddressIPv4"] = "Les clés Msvm_KvpExchangeDataItem.Name suivantes sont déconseillées"
	gi := buildGuestInfo(true, okState, kvp, []string{"192.168.1.40", "2a01::40", "192.168.1.40", "127.0.0.1", "::1", "fe80::1%4", "not an address", ""}, services)
	if !gi.AgentConnected || gi.Hostname != "w11.b.lab" || gi.OS != "Windows 10 Pro" {
		t.Errorf("guest info = %+v", gi)
	}
	if !reflect.DeepEqual(gi.IPAddresses, []string{"192.168.1.40", "2a01::40", "fe80::1%4"}) {
		t.Errorf("addresses = %v (only real, distinct, non-loopback addresses of the adapters)", gi.IPAddresses)
	}
	for _, w := range []string{"KVP=ok", "Heartbeat=ok", "VSS=disabled", "Shutdown=no contact", "GuestService=absent", "version 10.0.26100"} {
		if !strings.Contains(gi.Note, w) {
			t.Errorf("note %q lacks %q", gi.Note, w)
		}
	}

	// Nothing is invented when the guest does not report.
	for name, c := range map[string]struct {
		running bool
		st      integrationState
		kvp     map[string]string
	}{
		"VM off":           {false, okState, kvp},
		"KVP absent":       {true, integrationState{Name: "KVP"}, nil},
		"KVP no contact":   {true, integrationState{Name: "KVP", Present: true, Enabled: 2, Status: []int{12}}, kvp},
		"KVP disabled":     {true, integrationState{Name: "KVP", Present: true, Enabled: 3, Status: []int{2}}, kvp},
		"KVP ok but empty": {true, okState, map[string]string{}},
	} {
		gi := buildGuestInfo(c.running, c.st, c.kvp, nil, nil)
		if gi.AgentConnected || gi.Hostname != "" || gi.OS != "" || len(gi.IPAddresses) != 0 || gi.Note == "" {
			t.Errorf("%s: %+v; want a disconnected, empty result with an explanation", name, gi)
		}
	}
	// Addresses the adapters report are real even without KVP.
	gi = buildGuestInfo(true, integrationState{Name: "KVP"}, nil, []string{"10.0.0.5"}, nil)
	if gi.AgentConnected || !reflect.DeepEqual(gi.IPAddresses, []string{"10.0.0.5"}) {
		t.Errorf("adapter addresses without KVP: %+v", gi)
	}

	for st, want := range map[*integrationState]string{
		{}:                          "absent",
		{Present: true, Enabled: 3}: "disabled",
		{Present: true, Enabled: 2}: "unknown",
		{Present: true, Enabled: 2, Status: []int{2}}:        "ok",
		{Present: true, Enabled: 2, Status: []int{2, 32775}}: "ok (guest update needed)",
		{Present: true, Enabled: 2, Status: []int{13}}:       "lost communication",
		{Present: true, Enabled: 2, Status: []int{99}}:       "status 99",
	} {
		if st.text() != want {
			t.Errorf("%+v: %q, want %q", *st, st.text(), want)
		}
	}
}

func TestVMEvent(t *testing.T) {
	const id = "5FD3F32E-0000-4000-8000-000000000001"
	now := time.Now()
	ev, ok := vmEvent("p1", "__InstanceCreationEvent", id, "web01", 0, 3, false, now)
	if !ok || ev.Kind != vp.EventVMCreated || ev.EntityID != id || ev.ProviderID != "p1" || !strings.Contains(ev.Message, "web01") {
		t.Errorf("creation = %+v, %v", ev, ok)
	}
	ev, ok = vmEvent("p1", "__InstanceDeletionEvent", id, "web01", 0, 3, false, now)
	if !ok || ev.Kind != vp.EventVMDeleted {
		t.Errorf("deletion = %+v, %v", ev, ok)
	}
	ev, ok = vmEvent("p1", "__InstanceModificationEvent", id, "web01", 3, 2, true, now)
	if !ok || ev.Kind != vp.EventVMStateChanged || ev.Message != "web01 is running" || !strings.Contains(string(ev.Data), `"enabledState":2`) {
		t.Errorf("state change = %+v (%s), %v", ev, ev.Data, ok)
	}
	if ev, _ := vmEvent("p1", "__InstanceModificationEvent", id, "web01", 2, 6, true, now); ev.Message != "web01 is suspended" {
		t.Errorf("saved state = %q", ev.Message)
	}
	// Not reported: a modification that left the state alone, the host's own object,
	// an unknown event class.
	if _, ok := vmEvent("p1", "__InstanceModificationEvent", id, "web01", 2, 2, true, now); ok {
		t.Error("a modification without a state change was reported")
	}
	if _, ok := vmEvent("p1", "__InstanceModificationEvent", "RYZEN-HOST", "RYZEN-HOST", 2, 3, true, now); ok {
		t.Error("an event about the host object was reported as a VM event")
	}
	if _, ok := vmEvent("p1", "__SomethingElse", id, "web01", 2, 3, true, now); ok {
		t.Error("an unknown event class was reported")
	}
}

// TestProvider_LiveSeams: on a live backend, metrics, clone and events are served by
// the backend's real implementation — never by the simulator's model — and their
// errors are returned as errors.
func TestProvider_LiveSeams(t *testing.T) {
	sim := newSimBackend()
	id := firstVMID(t, sim)
	boom := errors.New("WMI says no")
	be := &seamBackend{liveLikeBackend: liveLikeBackend{sim}, err: boom}
	p := New("hv-seams", WithBackend(be))
	defer p.Close()
	ctx := t.Context()

	if _, err := p.GetMetrics(ctx, id, vp.MetricWindow{}); !errors.Is(err, boom) {
		t.Errorf("GetMetrics = %v, want the backend error", err)
	}
	if _, err := p.Clone(ctx, id, vp.CloneSpec{Name: "copy"}); !errors.Is(err, boom) {
		t.Errorf("Clone = %v, want the backend error", err)
	}
	if ch, err := p.StreamEvents(ctx); !errors.Is(err, boom) || ch != nil {
		t.Errorf("StreamEvents = %v, %v; want the subscription error and no channel", ch, err)
	}
	before, _ := sim.listVMs()

	be.err = nil
	series, err := p.GetMetrics(ctx, id, vp.MetricWindow{})
	if err != nil || series.EntityID != id || len(series.Samples) != 0 {
		t.Errorf("GetMetrics = %+v, %v; want the backend's (empty) series, not the simulator ramp", series, err)
	}
	task, err := p.Clone(ctx, id, vp.CloneSpec{Name: "copy"})
	if err != nil || task.EntityID != "CLONE-ID" || task.State != vp.TaskSucceeded {
		t.Errorf("Clone task = %+v, %v; want the id the backend returned", task, err)
	}
	if after, _ := sim.listVMs(); len(after) != len(before) {
		t.Errorf("the simulator model was used for a live clone (%d -> %d VMs)", len(before), len(after))
	}
	if _, err := p.Clone(ctx, id, vp.CloneSpec{}); !errors.Is(err, vp.ErrInvalidSpec) || be.clones != 2 {
		t.Errorf("Clone without a name = %v (backend calls %d), want ErrInvalidSpec before the backend", err, be.clones)
	}
	ch, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	ev, open := <-ch
	if !open || ev.Kind != vp.EventVMDeleted || ev.EntityID != "X" {
		t.Errorf("event = %+v (open %v), want the backend's event", ev, open)
	}
	if _, open := <-ch; open {
		t.Error("the channel must be closed by the backend")
	}
	// Capability gating still comes first.
	ro := New("hv-ro", WithBackend(be), WithCaps(vp.CapListVMs))
	if _, err := ro.GetMetrics(ctx, id, vp.MetricWindow{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("GetMetrics without the capability = %v", err)
	}
	if _, err := ro.Clone(ctx, id, vp.CloneSpec{Name: "x"}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("Clone without the capability = %v", err)
	}
}

// seamBackend is a live-like backend that implements the optional real-data seams.
type seamBackend struct {
	liveLikeBackend
	err    error
	clones int
}

func (s *seamBackend) metrics(_ context.Context, id string, _ vp.MetricWindow) (*vp.MetricSeries, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &vp.MetricSeries{EntityID: id, Samples: []vp.MetricSample{}}, nil
}

func (s *seamBackend) cloneVM(context.Context, *hypervVM, vp.CloneSpec) (string, error) {
	s.clones++
	if s.err != nil {
		return "", s.err
	}
	return "CLONE-ID", nil
}

func (s *seamBackend) streamEvents(_ context.Context, _ string, ch chan<- vp.Event) error {
	if s.err != nil {
		return s.err
	}
	go func() {
		ch <- vp.Event{Kind: vp.EventVMDeleted, EntityID: "X"}
		close(ch)
	}()
	return nil
}
