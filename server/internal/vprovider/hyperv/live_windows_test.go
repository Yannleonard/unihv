//go:build windows

package hyperv

// LIVE tests against a real Hyper-V host. All opt-in:
//
//	TestHyperVLiveRO_*     READ-ONLY. Gated on UNIHV_HYPERV_LIVE=1. They only list and
//	                       read (hosts, VMs, switches, storage, checkpoints, health) and
//	                       build setting-data text in memory. They never call a
//	                       mutating provider method or WMI method.
//	TestHyperVLiveWRITE_*  MUTATING. Gated on the SEPARATE UNIHV_HYPERV_LIVE_WRITE=1.
//	                       They create a VM / switch / files named
//	                       "unihv-proof-<unix-timestamp>..." and only ever touch those:
//	                       before every destructive call the target is re-read and the
//	                       test aborts unless its name carries the test's own prefix.
//
// Run the read-only group only:
//
//	$env:UNIHV_HYPERV_LIVE='1'; Remove-Item Env:UNIHV_HYPERV_LIVE_WRITE -ErrorAction SilentlyContinue
//	& .\hyperv.test.exe '-test.v' '-test.run' '^TestHyperVLiveRO_'
//
// TestLiveRemote_* need no host at all (they never reach COM).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const (
	envLive      = "UNIHV_HYPERV_LIVE"
	envLiveWrite = "UNIHV_HYPERV_LIVE_WRITE"
	// envExpectVMs: optional comma-separated VM names (e.g. from Get-VM); when set the
	// read-only test requires the provider to return exactly that set.
	envExpectVMs = "UNIHV_HYPERV_EXPECT_VMS"
)

func liveReadOnly(t *testing.T, opts ...Option) *Provider {
	t.Helper()
	if os.Getenv(envLive) != "1" {
		t.Skipf("set %s=1 to run the read-only live Hyper-V tests", envLive)
	}
	return liveConnect(t, opts...)
}

func liveConnect(t *testing.T, opts ...Option) *Provider {
	t.Helper()
	p, err := NewLive("hyperv-live-test", "", opts...)
	if err != nil {
		t.Fatalf("NewLive: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// --- no host needed -------------------------------------------------------------------

// TestLiveRemote_RefusesLocalFileOps: on a provider built for a REMOTE host, every
// operation that goes through the local filesystem is refused with ErrUnsupported
// before anything is read or written. The backend below has no COM connection at
// all, so reaching WMI or the filesystem would crash the test rather than pass it.
func TestLiveRemote_RefusesLocalFileOps(t *testing.T) {
	be := &liveBackend{remote: true, computerName: "hv-remote-01"}
	p := New("hv-remote", WithCaps(liveFullCaps), WithBackend(be))
	ctx := context.Background()

	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, vp.ErrUnsupported) {
			t.Errorf("%s on a remote connection: err=%v, want ErrUnsupported", name, err)
		} else if !strings.Contains(err.Error(), "hv-remote-01") {
			t.Errorf("%s: error %q should name the remote host", name, err)
		}
	}
	_, err := p.UploadISO(ctx, `C:\some\storage`, "x.iso", 3, strings.NewReader("abc"))
	check("UploadISO", err)
	_, err = p.DeleteVolume(ctx, `C:\some\storage`, "x.vhdx")
	check("DeleteVolume", err)
	_, err = p.ListVolumes(ctx, `C:\some\storage`)
	check("ListVolumes", err)
	_, _, err = liveExportVM(ctx, p, &hypervVM{VMID: "5FD3F32E-0000-4000-8000-000000000001"}, vp.DiskVHDX)
	check("ExportVM", err)
	check("DeleteVM with DeleteDisks", be.destroyVM(ctx, "5FD3F32E-0000-4000-8000-000000000001", vp.DeleteOptions{DeleteDisks: true}))
}

// --- READ-ONLY group ------------------------------------------------------------------

func TestHyperVLiveRO_HealthAndHosts(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	h, err := p.HealthCheck(ctx)
	if err != nil || !h.Healthy || h.Version == "" {
		t.Fatalf("HealthCheck = %+v, %v; want healthy with a version", h, err)
	}
	t.Logf("health: %s", h.Version)
	if !p.Capabilities().Has(vp.CapCreateVM|vp.CapMetrics) ||
		p.Capabilities().Has(vp.CapClone) || p.Capabilities().Has(vp.CapMigrate) {
		t.Errorf("live caps = %b: want create and metrics, without clone/migrate", p.Capabilities())
	}
	hosts, err := p.ListHosts(ctx)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("ListHosts = %+v, %v; want exactly the connected host", hosts, err)
	}
	host := hosts[0]
	t.Logf("host: id=%q name=%q state=%s cores=%d mhz=%d memMB=%d usedMB=%d vms=%d",
		host.ID, host.Name, host.State, host.CPUCores, host.CPUMHz, host.MemoryMB, host.MemUsedMB, host.VMCount)
	if host.ID == "" || host.Name == "" || host.State != vp.NodeUp {
		t.Errorf("host identity/state not read: %+v", host)
	}
	if name, _ := os.Hostname(); !strings.EqualFold(name, host.Name) {
		t.Errorf("host name %q is not this machine (%q)", host.Name, name)
	}
	if host.CPUCores <= 0 || host.MemoryMB <= 0 {
		t.Errorf("host CPU / memory not read: cores=%d memMB=%d", host.CPUCores, host.MemoryMB)
	}
	if host.MemUsedMB <= 0 || host.MemUsedMB > host.MemoryMB {
		t.Errorf("host used memory implausible: %d of %d MB", host.MemUsedMB, host.MemoryMB)
	}
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if host.VMCount != len(vms) {
		t.Errorf("host.VMCount=%d but ListVMs returned %d", host.VMCount, len(vms))
	}
	if ns, err := p.NodeState(ctx, host.ID); err != nil || ns.State != vp.NodeUp {
		t.Errorf("NodeState = %+v, %v", ns, err)
	}
	if cls, err := p.ListClusters(ctx); err != nil || len(cls) != 0 {
		t.Logf("clusters: %+v, %v", cls, err)
	}
}

func TestHyperVLiveRO_ListAndGetVMs(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(vms) == 0 {
		t.Fatal("ListVMs returned no VM on a host that is expected to have some")
	}
	var names []string
	seen := map[string]bool{}
	for _, v := range vms {
		names = append(names, v.Name)
		t.Logf("vm: name=%q id=%s state=%s raw=%s vcpu=%d memMB=%d fw=%s disks=%d nics=%d snaps=%d",
			v.Name, v.ID, v.State, v.StateRaw, v.VCPUs, v.MemoryMB, v.Firmware, len(v.Disks), len(v.NICs), v.SnapshotCount)
		if !isGUID(v.ID) || v.Name == "" {
			t.Errorf("VM without a GUID id / name: %+v", v)
		}
		if seen[v.ID] {
			t.Errorf("VM id %s returned twice", v.ID)
		}
		seen[v.ID] = true
		if v.State == vp.StateUnknown {
			t.Errorf("VM %q: EnabledState %s was not mapped", v.Name, v.StateRaw)
		}
		if v.VCPUs <= 0 || v.MemoryMB <= 0 {
			t.Errorf("VM %q: vCPU / memory not read (%d, %d)", v.Name, v.VCPUs, v.MemoryMB)
		}
		if v.Kind != vp.KindHyperV || v.HostID == "" {
			t.Errorf("VM %q: kind=%q host=%q", v.Name, v.Kind, v.HostID)
		}
		for _, d := range v.Disks {
			t.Logf("    disk %s: %s format=%s capGB=%.1f", d.ID, d.Path, d.Format, d.CapacityGB)
			if !winIsAbs(d.Path) || !diskExtensions[winExt(d.Path)] {
				t.Errorf("VM %q: disk path %q is not an absolute virtual-disk path", v.Name, d.Path)
			}
			if _, serr := os.Stat(d.Path); serr != nil {
				t.Errorf("VM %q: disk file %q does not exist on this host: %v", v.Name, d.Path, serr)
			} else if d.CapacityGB <= 0 {
				t.Errorf("VM %q: disk %q exists but its virtual size was not read", v.Name, d.Path)
			}
		}
		for _, n := range v.NICs {
			t.Logf("    nic %s: mac=%s network=%s connected=%v", n.ID, n.MAC, n.NetworkID, n.Connected)
		}

		// Every VM returned by the list must exist: read it back by id.
		d, err := p.GetVM(ctx, v.ID)
		if err != nil {
			t.Errorf("GetVM(%s) for listed VM %q: %v", v.ID, v.Name, err)
			continue
		}
		if d.ID != v.ID || d.Name != v.Name || d.VCPUs != v.VCPUs || d.MemoryMB != v.MemoryMB ||
			len(d.Disks) != len(v.Disks) || len(d.NICs) != len(v.NICs) {
			t.Errorf("GetVM(%s) differs from the list entry:\n list: %+v\n get:  %+v", v.ID, v, d.VM)
		}
		if len(d.Raw) == 0 {
			t.Errorf("GetVM(%s): no raw detail", v.ID)
		}
	}
	sort.Strings(names)
	t.Logf("VM names returned: %s", strings.Join(names, ", "))
	if want := os.Getenv(envExpectVMs); want != "" {
		exp := strings.Split(want, ",")
		for i := range exp {
			exp[i] = strings.TrimSpace(exp[i])
		}
		sort.Strings(exp)
		if strings.Join(exp, "|") != strings.Join(names, "|") {
			t.Errorf("VM names differ from %s:\n got:  %v\n want: %v", envExpectVMs, names, exp)
		}
	}

	// State filter is applied on real data.
	running, err := p.ListVMs(ctx, vp.ListOptions{State: vp.StateRunning})
	if err != nil {
		t.Fatalf("ListVMs(running): %v", err)
	}
	for _, v := range running {
		if v.State != vp.StateRunning {
			t.Errorf("state filter returned %q in state %s", v.Name, v.State)
		}
	}

	// Unknown / hostile ids are "not found", never another VM and never the host.
	hostName, _ := os.Hostname()
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "", "nope", hostName, `x' OR Name LIKE '%`} {
		if d, err := p.GetVM(ctx, id); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("GetVM(%q) = %+v, %v; want ErrNotFound", id, d, err)
		}
	}
}

func TestHyperVLiveRO_ListNetworks(t *testing.T) {
	p := liveReadOnly(t)
	nets, err := p.ListNetworks(t.Context())
	if err != nil {
		t.Fatalf("ListNetworks: %v", err)
	}
	ids := map[string]bool{}
	for _, n := range nets {
		t.Logf("switch: name=%q id=%s type=%s", n.Name, n.ID, n.Type)
		if !isGUID(n.ID) || n.Name == "" {
			t.Errorf("switch without GUID id / name: %+v", n)
		}
		if n.Type != "external" && n.Type != "internal" && n.Type != "private" {
			t.Errorf("switch %q: type %q", n.Name, n.Type)
		}
		ids[strings.ToLower(n.ID)] = true
	}
	// Every network a VM NIC points at must be one of the listed switches.
	vms, err := p.ListVMs(t.Context(), vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	connected := 0
	for _, v := range vms {
		for _, n := range v.NICs {
			if n.NetworkID == "" {
				continue
			}
			connected++
			if !ids[strings.ToLower(n.NetworkID)] {
				t.Errorf("VM %q NIC %s points at network %q which ListNetworks does not return", v.Name, n.ID, n.NetworkID)
			}
		}
	}
	t.Logf("%d switches, %d connected VM NICs", len(nets), connected)
}

func TestHyperVLiveRO_ListStorageAndVolumes(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	pools, err := p.ListStorage(ctx)
	if err != nil {
		t.Fatalf("ListStorage: %v", err)
	}
	if len(pools) == 0 {
		t.Fatal("ListStorage returned no pool: the host's default virtual hard disk path was not read")
	}
	be, _ := p.live()
	roots, err := be.storageRoots()
	if err != nil {
		t.Fatalf("storageRoots: %v", err)
	}
	for i, s := range pools {
		t.Logf("storage: id=%s name=%q capGB=%.1f freeGB=%.1f accessible=%v", s.ID, s.Name, s.CapacityGB, s.FreeGB, s.Accessible)
		if s.ID == "" || !s.Accessible || s.Type != "local" {
			t.Errorf("pool %+v", s)
		}
		if s.CapacityGB <= 0 || s.FreeGB <= 0 || s.FreeGB > s.CapacityGB {
			t.Errorf("pool %s: capacity / free space not read (%.1f / %.1f)", s.ID, s.CapacityGB, s.FreeGB)
		}
		if _, serr := os.Stat(roots[i].Path); serr != nil {
			t.Logf("storage %s: directory %s is not present (%v); skipping its volume listing", s.ID, roots[i].Path, serr)
			continue
		}
		vols, err := p.ListVolumes(ctx, s.ID)
		if err != nil {
			t.Errorf("ListVolumes(%s): %v", s.ID, err)
			continue
		}
		for _, v := range vols {
			t.Logf("    volume %s capGB=%.1f allocGB=%.3f iso=%v", v.Path, v.CapacityGB, v.AllocGB, v.IsISO)
			if _, serr := os.Stat(v.Path); serr != nil {
				t.Errorf("listed volume %s does not exist: %v", v.Path, serr)
			}
		}
		// The same directory addressed by path gives the same listing.
		byPath, err := p.ListVolumes(ctx, roots[i].Path)
		if err != nil || len(byPath) != len(vols) {
			t.Errorf("ListVolumes(%q) = %d volumes, %v; want %d", roots[i].Path, len(byPath), err, len(vols))
		}
	}
	// Listing is confined to the storage locations.
	for _, id := range []string{`C:\Windows`, `C:\`, roots[0].Path + `\..`, "nope", ""} {
		if vols, err := p.ListVolumes(ctx, id); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("ListVolumes(%q) = %d volumes, %v; want ErrInvalidSpec", id, len(vols), err)
		}
	}
}

func TestHyperVLiveRO_ListSnapshots(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range vms {
		snaps, err := p.ListSnapshots(ctx, v.ID)
		if err != nil {
			t.Errorf("ListSnapshots(%q): %v", v.Name, err)
			continue
		}
		if len(snaps) != v.SnapshotCount {
			t.Errorf("VM %q: %d checkpoints listed but SnapshotCount=%d", v.Name, len(snaps), v.SnapshotCount)
		}
		ids := map[string]bool{}
		for _, s := range snaps {
			ids[strings.ToLower(s.ID)] = true
		}
		current := 0
		for _, s := range snaps {
			t.Logf("vm %q checkpoint: name=%q id=%s parent=%q current=%v memory=%v created=%s",
				v.Name, s.Name, s.ID, s.ParentID, s.IsCurrent, s.HasMemory, s.CreatedAt.Format(time.RFC3339))
			if !isGUID(s.ID) || s.Name == "" || s.VMID != v.ID || s.CreatedAt.Year() < 2008 {
				t.Errorf("VM %q: malformed checkpoint %+v", v.Name, s)
			}
			if s.ParentID != "" && !ids[strings.ToLower(s.ParentID)] {
				t.Errorf("VM %q: checkpoint %q has parent %q which is not one of its checkpoints", v.Name, s.Name, s.ParentID)
			}
			if s.IsCurrent {
				current++
			}
		}
		if len(snaps) > 0 && current != 1 {
			t.Errorf("VM %q: %d checkpoints are marked current, want 1", v.Name, current)
		}
	}
	if _, err := p.ListSnapshots(ctx, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ListSnapshots(unknown) = %v, want ErrNotFound", err)
	}
}

// TestHyperVLiveRO_SettingsSerialization builds, IN MEMORY ONLY, the embedded
// instances and method input objects the write paths send, and checks that the
// values survive the COM round trip. Nothing is submitted: no ExecMethod_, no Put_.
func TestHyperVLiveRO_SettingsSerialization(t *testing.T) {
	p := liveReadOnly(t)
	be, _ := p.live()
	guid, err := newGUID()
	if err != nil {
		t.Fatal(err)
	}
	nic, err := nicSpec("Network Adapter", "00:15:5d:aa:bb:cc", guid)
	if err != nil {
		t.Fatal(err)
	}
	vhd, err := vhdSpec(`C:\does\not\matter\unihv-proof.vhdx`, 3<<30, vp.DiskVHDX, false)
	if err != nil {
		t.Fatal(err)
	}
	parent := `\\H\root\virtualization\v2:Msvm_ResourceAllocationSettingData.InstanceID="Microsoft:AAAA\\BBBB\\0"`
	cases := []struct {
		name string
		spec wmiInstance
		want []string
	}{
		{"system settings gen2", systemSettingsSpec("unihv-proof-serialization", 2, false),
			[]string{"Msvm_VirtualSystemSettingData", "unihv-proof-serialization", "Microsoft:Hyper-V:SubType:2"}},
		{"scsi controller", scsiControllerSpec(guid), []string{subTypeSCSIController, "{" + guid + "}"}},
		{"disk drive", driveSpec(parent, 5, false), []string{subTypeDiskDrive, "Microsoft:AAAA", "<VALUE>5</VALUE>"}},
		{"dvd drive", driveSpec(parent, 1, true), []string{subTypeDVDDrive}},
		{"disk image", mediaSpec(parent, `C:\x\unihv-proof_disk0.vhdx`, false), []string{subTypeVHD, `C:\x\unihv-proof_disk0.vhdx`}},
		{"iso image", mediaSpec(parent, `C:\x\unihv-proof.iso`, true), []string{subTypeISO, `C:\x\unihv-proof.iso`}},
		{"network adapter", nic, []string{subTypeSyntheticNIC, "00155DAABBCC", "{" + guid + "}"}},
		{"switch connection", nicConnectionSpec(parent, `\\H\root\virtualization\v2:Msvm_VirtualEthernetSwitch.CreationClassName="Msvm_VirtualEthernetSwitch",Name="SW"`),
			[]string{subTypeEthernetConn, "Msvm_VirtualEthernetSwitch"}},
		{"virtual hard disk", vhd, []string{"Msvm_VirtualHardDiskSettingData", "3221225472", `unihv-proof.vhdx`}},
	}
	for _, c := range cases {
		var text string
		var fromDefault bool
		err := be.run(func(conn *wmiConn) error {
			if c.spec.SubType != "" {
				d, derr := conn.first(fmt.Sprintf(
					"SELECT * FROM %s WHERE ResourceSubType='%s' AND InstanceID LIKE '%%Default'",
					c.spec.Class, wqlEscape(c.spec.SubType)))
				if derr != nil {
					return derr
				}
				if d != nil {
					fromDefault = true
					d.Release()
				}
			}
			var terr error
			text, terr = conn.instanceText(c.spec)
			return terr
		})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		t.Logf("%s: %d bytes of embedded instance, host default instance found=%v", c.name, len(text), fromDefault)
		if c.spec.SubType != "" && !fromDefault {
			t.Errorf("%s: no default instance for sub-type %q on this host (the blank-instance fallback was used)", c.name, c.spec.SubType)
		}
		if !strings.HasPrefix(text, "<INSTANCE") {
			t.Errorf("%s: not a CIM-XML instance: %.80q", c.name, text)
		}
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("%s: embedded instance lacks %q", c.name, w)
			}
		}
	}

	// Method input objects: string / REF, string[] and integer parameters must be
	// accepted by the in-parameter instances and read back unchanged.
	err = be.run(func(conn *wmiConn) error {
		check := func(class, method string, props []wmiProp) error {
			svc, err := conn.service(class)
			if err != nil {
				return err
			}
			defer svc.Release()
			in, err := spawnInParams(svc, method)
			if err != nil {
				return fmt.Errorf("%s.%s: %w", class, method, err)
			}
			defer in.Release()
			for _, pr := range props {
				if err := putProp(in, pr.Name, pr.Value); err != nil {
					return fmt.Errorf("%s.%s: %w", class, method, err)
				}
				var got, want string
				switch v := pr.Value.(type) {
				case []string:
					got, want = strings.Join(propStrings(in, pr.Name), "|"), strings.Join(v, "|")
				default:
					got, want = prop(in, pr.Name), fmt.Sprintf("%v", v)
				}
				if got != want {
					return fmt.Errorf("%s.%s: parameter %s read back as %q, want %q", class, method, pr.Name, got, want)
				}
			}
			return nil
		}
		if err := check(classVSMS, "AddResourceSettings", []wmiProp{
			{"AffectedConfiguration", `\\H\root\virtualization\v2:Msvm_VirtualSystemSettingData.InstanceID="Microsoft:AAAA"`},
			{"ResourceSettings", []string{"<INSTANCE one/>", "<INSTANCE two/>"}}}); err != nil {
			return err
		}
		if err := check(classVSMS, "DefineSystem", []wmiProp{{"SystemSettings", "<INSTANCE/>"}}); err != nil {
			return err
		}
		if err := check(classVSMS, "ModifyResourceSettings", []wmiProp{{"ResourceSettings", []string{"<INSTANCE/>"}}}); err != nil {
			return err
		}
		if err := check(classVSMS, "DestroySystem", []wmiProp{{"AffectedSystem", `\\H\root\virtualization\v2:Msvm_ComputerSystem.CreationClassName="Msvm_ComputerSystem",Name="AAAA"`}}); err != nil {
			return err
		}
		if err := check(classVSSS, "CreateSnapshot", []wmiProp{{"SnapshotSettings", ""}, {"SnapshotType", 2}}); err != nil {
			return err
		}
		if err := check(classIMS, "CreateVirtualHardDisk", []wmiProp{{"VirtualDiskSettingData", "<INSTANCE/>"}}); err != nil {
			return err
		}
		// RequestStateChange / InitiateShutdown inputs, on the class definitions (no VM
		// object is touched).
		for _, m := range []struct {
			class, method string
			props         []wmiProp
		}{
			{"Msvm_ComputerSystem", "RequestStateChange", []wmiProp{{"RequestedState", 11}}},
			{"Msvm_ShutdownComponent", "InitiateShutdown", []wmiProp{{"Force", true}, {"Reason", "why"}}},
		} {
			cls, err := conn.get(m.class)
			if err != nil {
				return err
			}
			in, err := spawnInParams(cls, m.method)
			cls.Release()
			if err != nil {
				return fmt.Errorf("%s.%s: %w", m.class, m.method, err)
			}
			for _, pr := range m.props {
				if err := putProp(in, pr.Name, pr.Value); err != nil {
					in.Release()
					return fmt.Errorf("%s.%s: %w", m.class, m.method, err)
				}
			}
			if m.method == "RequestStateChange" && prop(in, "RequestedState") != "11" {
				in.Release()
				return fmt.Errorf("RequestedState read back as %q", prop(in, "RequestedState"))
			}
			if m.method == "InitiateShutdown" && (!propBool(in, "Force") || prop(in, "Reason") != "why") {
				in.Release()
				return fmt.Errorf("InitiateShutdown inputs read back as Force=%q Reason=%q", prop(in, "Force"), prop(in, "Reason"))
			}
			in.Release()
		}
		return nil
	})
	if err != nil {
		t.Errorf("method input objects: %v", err)
	}
}

// spawnInParams creates the in-parameter object of a method WITHOUT invoking it.
func spawnInParams(obj *ole.IDispatch, method string) (*ole.IDispatch, error) {
	methodsV, err := oleutil.GetProperty(obj, "Methods_")
	if err != nil {
		return nil, err
	}
	methods := methodsV.ToIDispatch()
	defer methods.Release()
	mV, err := oleutil.CallMethod(methods, "Item", method)
	if err != nil {
		return nil, err
	}
	m := mV.ToIDispatch()
	defer m.Release()
	inV, err := oleutil.GetProperty(m, "InParameters")
	if err != nil {
		return nil, err
	}
	if inV.VT != ole.VT_DISPATCH || inV.Val == 0 {
		return nil, errors.New("the method has no input parameters")
	}
	def := inV.ToIDispatch()
	defer def.Release()
	spV, err := oleutil.CallMethod(def, "SpawnInstance_")
	if err != nil {
		return nil, err
	}
	return spV.ToIDispatch(), nil
}

// TestHyperVLiveRO_ConcurrentReads: the single COM worker thread serves concurrent
// callers (the backend is used from many HTTP handlers at once).
func TestHyperVLiveRO_ConcurrentReads(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	want, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func(i int) {
			if i%2 == 0 {
				got, err := p.ListVMs(ctx, vp.ListOptions{})
				if err == nil && len(got) != len(want) {
					err = fmt.Errorf("goroutine %d: %d VMs, want %d", i, len(got), len(want))
				}
				errs <- err
				return
			}
			_, err := p.ListNetworks(ctx)
			errs <- err
		}(i)
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	// After Close every call fails cleanly instead of touching a dead COM thread.
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := p.ListVMs(ctx, vp.ListOptions{}); err == nil {
		t.Error("ListVMs after Close returned no error")
	}
	if h, _ := p.HealthCheck(ctx); h.Healthy {
		t.Error("HealthCheck after Close reports healthy")
	}
}

// --- MUTATING group -------------------------------------------------------------------
//
// DO NOT run these against a host you care about without reading them. They are
// gated on UNIHV_HYPERV_LIVE_WRITE=1 and only touch objects they created.

// proof holds everything one mutating test run owns.
type proof struct {
	t      *testing.T
	p      *Provider
	prefix string // unihv-proof-<unix-timestamp>
	dir    string // private storage directory
	before map[string]vp.VM
}

func liveWrite(t *testing.T, opts ...Option) *proof {
	t.Helper()
	if os.Getenv(envLiveWrite) != "1" {
		t.Skipf("set %s=1 to run the MUTATING live Hyper-V tests (they create and delete a VM named unihv-proof-<timestamp>)", envLiveWrite)
	}
	prefix := fmt.Sprintf("unihv-proof-%d", time.Now().Unix())
	// Test storage goes to D:\ when the host has one (the system drive may be short
	// of space), else to the temp directory. The directory is removed afterwards.
	base := ""
	if st, err := os.Stat(`D:\`); err == nil && st.IsDir() {
		base = `D:\`
	}
	dir, err := os.MkdirTemp(base, prefix+"-")
	if err != nil {
		t.Fatalf("temp storage dir: %v", err)
	}
	pr := &proof{t: t, prefix: prefix, dir: dir, before: map[string]vp.VM{}}
	pr.p = liveConnect(t, append([]Option{WithStorageRoots(dir)}, opts...)...)
	vms, err := pr.p.ListVMs(context.Background(), vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range vms {
		if strings.HasPrefix(v.Name, prefix) {
			t.Fatalf("ABORT: a VM named %q already exists; refusing to run", v.Name)
		}
		pr.before[v.ID] = v
	}
	t.Cleanup(func() {
		// Everything that existed before must still be there, in the same state.
		after, err := pr.p.ListVMs(context.Background(), vp.ListOptions{})
		if err != nil {
			t.Errorf("final inventory check: %v", err)
			return
		}
		now := map[string]vp.VM{}
		for _, v := range after {
			now[v.ID] = v
			if strings.HasPrefix(v.Name, prefix) {
				t.Errorf("LEFTOVER: proof VM %q (%s) still exists", v.Name, v.ID)
			}
		}
		for id, b := range pr.before {
			a, ok := now[id]
			if !ok {
				t.Errorf("PRE-EXISTING VM %q (%s) is GONE", b.Name, id)
				continue
			}
			if a.Name != b.Name || a.State != b.State || len(a.Disks) != len(b.Disks) || a.SnapshotCount != b.SnapshotCount {
				t.Errorf("PRE-EXISTING VM %q changed: before %+v, after %+v", b.Name, b, a)
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("temp storage dir %s not removed: %v", dir, err)
		}
	})
	return pr
}

// own re-reads the VM and aborts the test unless it is one this run created: its
// name must start with this run's prefix and it must not have existed before.
func (pr *proof) own(vmID, action string) vp.VM {
	pr.t.Helper()
	if _, existed := pr.before[vmID]; existed {
		pr.t.Fatalf("ABORT before %s: VM %s existed before this test", action, vmID)
	}
	d, err := pr.p.GetVM(context.Background(), vmID)
	if err != nil {
		pr.t.Fatalf("ABORT before %s: cannot re-read VM %s: %v", action, vmID, err)
	}
	if !strings.HasPrefix(d.Name, pr.prefix) {
		pr.t.Fatalf("ABORT before %s: VM %s is named %q, which does not start with %q", action, vmID, d.Name, pr.prefix)
	}
	return d.VM
}

// cleanupVM force-deletes a proof VM with its disks — after the same ownership check,
// without failing the test if the VM is already gone.
func (pr *proof) cleanupVM(vmID string) {
	if _, existed := pr.before[vmID]; existed || !isGUID(vmID) {
		return
	}
	ctx := context.Background()
	d, err := pr.p.GetVM(ctx, vmID)
	if errors.Is(err, vp.ErrNotFound) {
		return
	}
	if err != nil {
		pr.t.Errorf("cleanup: cannot re-read VM %s: %v", vmID, err)
		return
	}
	if !strings.HasPrefix(d.Name, pr.prefix) {
		pr.t.Errorf("cleanup: REFUSING to delete VM %s named %q (no %q prefix)", vmID, d.Name, pr.prefix)
		return
	}
	if _, err := pr.p.DeleteVM(ctx, vmID, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		pr.t.Errorf("cleanup: DeleteVM(%s): %v", vmID, err)
	}
}

// ownSwitch aborts unless the switch is one this run created.
func (pr *proof) ownSwitch(id, action string) vp.Network {
	pr.t.Helper()
	nets, err := pr.p.ListNetworks(context.Background())
	if err != nil {
		pr.t.Fatalf("ABORT before %s: ListNetworks: %v", action, err)
	}
	for _, n := range nets {
		if strings.EqualFold(n.ID, id) {
			if !strings.HasPrefix(n.Name, pr.prefix) {
				pr.t.Fatalf("ABORT before %s: switch %s is named %q, which does not start with %q", action, id, n.Name, pr.prefix)
			}
			return n
		}
	}
	pr.t.Fatalf("ABORT before %s: switch %s not found", action, id)
	return vp.Network{}
}

func (pr *proof) cleanupSwitch(id string) {
	nets, err := pr.p.ListNetworks(context.Background())
	if err != nil {
		pr.t.Errorf("cleanup: ListNetworks: %v", err)
		return
	}
	for _, n := range nets {
		if strings.EqualFold(n.ID, id) && isGUID(id) {
			if !strings.HasPrefix(n.Name, pr.prefix) {
				pr.t.Errorf("cleanup: REFUSING to delete switch %s named %q", id, n.Name)
				return
			}
			if _, err := pr.p.DeleteNetwork(context.Background(), id); err != nil {
				pr.t.Errorf("cleanup: DeleteNetwork(%s): %v", id, err)
			}
		}
	}
}

func (pr *proof) vmNamed(name string) (vp.VM, bool) {
	pr.t.Helper()
	vms, err := pr.p.ListVMs(context.Background(), vp.ListOptions{})
	if err != nil {
		pr.t.Fatalf("ListVMs: %v", err)
	}
	for _, v := range vms {
		if v.Name == name {
			return v, true
		}
	}
	return vp.VM{}, false
}

func (pr *proof) wantState(vmID string, want vp.VMState) vp.VM {
	pr.t.Helper()
	d, err := pr.p.GetVM(context.Background(), vmID)
	if err != nil {
		pr.t.Fatalf("GetVM(%s): %v", vmID, err)
	}
	if d.State != want {
		pr.t.Fatalf("VM %q is %s (raw %s), want %s", d.Name, d.State, d.StateRaw, want)
	}
	return d.VM
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TestHyperVLiveWRITE_Lifecycle: create with disk + NIC, read back, reconfigure,
// checkpoints (create / list / tree / apply / delete), every power operation, the
// storage operations and delete-with-disks — each step asserted by reading the real
// state back.
func TestHyperVLiveWRITE_Lifecycle(t *testing.T) {
	pr := liveWrite(t)
	p, ctx := pr.p, t.Context()
	name := pr.prefix + "-vm"
	swName := pr.prefix + "-sw"

	// --- private switch for the VM's NIC ---
	nt, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: swName, Type: "private"})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	swID := nt.EntityID
	t.Cleanup(func() { pr.cleanupSwitch(swID) })
	if sw := pr.ownSwitch(swID, "using the switch"); sw.Type != "private" || sw.Name != swName {
		t.Fatalf("switch read back as %+v, want private %q", sw, swName)
	}
	if _, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: swName, Type: "private"}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("CreateNetwork(duplicate name) = %v, want ErrConflict", err)
	}
	if _, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: pr.prefix + "-ext", Type: "external"}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("CreateNetwork(external) = %v, want ErrUnsupported", err)
	}

	// --- create ---
	task, err := p.CreateVM(ctx, vp.VMSpec{
		Name: name, VCPUs: 1, MemoryMB: 256, Firmware: vp.FirmwareUEFI,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: pr.dir}},
		NICs:  []vp.NICSpec{{NetworkID: swID, MAC: "00:15:5d:fe:fe:01"}},
	})
	if err != nil {
		if v, ok := pr.vmNamed(name); ok {
			t.Cleanup(func() { pr.cleanupVM(v.ID) })
			t.Errorf("CreateVM failed but left VM %s behind", v.ID)
		}
		t.Fatalf("CreateVM: %v", err)
	}
	vmID := task.EntityID
	t.Cleanup(func() { pr.cleanupVM(vmID) })
	if task.State != vp.TaskSucceeded || !isGUID(vmID) {
		t.Fatalf("CreateVM task = %+v, want succeeded with the VM GUID", task)
	}

	// --- read back ---
	vm := pr.own(vmID, "reading back")
	if vm.Name != name || vm.State != vp.StateStopped || vm.VCPUs != 1 || vm.MemoryMB != 256 || vm.Firmware != vp.FirmwareUEFI {
		t.Fatalf("created VM read back as %+v", vm)
	}
	if len(vm.Disks) != 1 || len(vm.NICs) != 1 {
		t.Fatalf("created VM has %d disks / %d NICs, want 1 / 1", len(vm.Disks), len(vm.NICs))
	}
	disk0 := vm.Disks[0].Path
	cleanDir, _ := winClean(pr.dir)
	cleanDisk, _ := winClean(disk0)
	if !winPathWithin(cleanDir, cleanDisk) || winExt(disk0) != ".vhdx" || !fileExists(disk0) {
		t.Fatalf("disk %q is not a .vhdx file inside the requested storage %q", disk0, pr.dir)
	}
	if vm.Disks[0].CapacityGB < 0.99 || vm.Disks[0].CapacityGB > 1.01 {
		t.Errorf("disk capacity = %.3f GB, want 1", vm.Disks[0].CapacityGB)
	}
	if !strings.EqualFold(vm.NICs[0].NetworkID, swID) || !vm.NICs[0].Connected || vm.NICs[0].MAC != "00:15:5D:FE:FE:01" {
		t.Errorf("NIC read back as %+v, want connected to %s with the requested MAC", vm.NICs[0], swID)
	}
	if listed, ok := pr.vmNamed(name); !ok || listed.ID != vmID {
		t.Fatalf("the created VM is not in ListVMs")
	}
	// A second VM with the same disk file name must not overwrite the first disk:
	// its disk gets another free name.
	// (covered by planDisk picking the next index; asserted via reconfigure below)

	// --- negative: creations that must fail and leave nothing behind ---
	bad := []struct {
		why  string
		spec vp.VMSpec
		want error
	}{
		{"unknown switch", vp.VMSpec{Name: pr.prefix + "-bad1", VCPUs: 1, MemoryMB: 512,
			NICs: []vp.NICSpec{{NetworkID: "00000000-0000-4000-8000-00000000dead"}}}, vp.ErrInvalidSpec},
		{"storage outside the roots", vp.VMSpec{Name: pr.prefix + "-bad2", VCPUs: 1, MemoryMB: 512,
			Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: `C:\Windows\Temp`}}}, vp.ErrInvalidSpec},
		{"labels", vp.VMSpec{Name: pr.prefix + "-bad3", VCPUs: 1, MemoryMB: 512, Labels: map[string]string{"a": "b"}}, vp.ErrUnsupported},
		{"missing boot ISO", vp.VMSpec{Name: pr.prefix + "-bad4", VCPUs: 1, MemoryMB: 512, BootISO: pr.dir + `\nope.iso`}, vp.ErrInvalidSpec},
	}
	for _, b := range bad {
		if _, err := p.CreateVM(ctx, b.spec); !errors.Is(err, b.want) {
			t.Errorf("CreateVM(%s) = %v, want %v", b.why, err, b.want)
		}
		if v, ok := pr.vmNamed(b.spec.Name); ok {
			t.Errorf("CreateVM(%s) failed but VM %q exists", b.why, v.Name)
			t.Cleanup(func() { pr.cleanupVM(v.ID) })
		}
	}
	for _, id := range []string{"00000000-0000-4000-8000-00000000dead", "nope"} {
		if _, err := p.PowerOp(ctx, id, vp.PowerStart); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("PowerOp(%q) = %v, want ErrNotFound", id, err)
		}
		if _, err := p.DeleteVM(ctx, id, vp.DeleteOptions{Force: true}); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("DeleteVM(%q) = %v, want ErrNotFound", id, err)
		}
	}

	// --- reconfigure (VM is off) ---
	pr.own(vmID, "reconfigure")
	cpus, mem := 2, int64(512) // the host has little free memory: keep the proof VM small
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{
		VCPUs: &cpus, MemoryMB: &mem,
		AddDisks: []vp.DiskSpec{{CapacityGB: 1, StorageID: pr.dir}},
		AddNICs:  []vp.NICSpec{{}}, // a second, unconnected adapter
	}); err != nil {
		t.Fatalf("ReconfigureVM: %v", err)
	}
	vm = pr.own(vmID, "reading back the reconfigure")
	if vm.VCPUs != 2 || vm.MemoryMB != 512 || len(vm.Disks) != 2 || len(vm.NICs) != 2 {
		t.Fatalf("after reconfigure: vcpu=%d mem=%d disks=%d nics=%d, want 2/512/2/2", vm.VCPUs, vm.MemoryMB, len(vm.Disks), len(vm.NICs))
	}
	disk1 := vm.Disks[1].Path
	if strings.EqualFold(disk1, disk0) || !fileExists(disk1) {
		t.Fatalf("second disk %q must be a new existing file (first is %q)", disk1, disk0)
	}
	if vm.NICs[1].Connected || vm.NICs[1].NetworkID != "" {
		t.Errorf("the second NIC must be unconnected: %+v", vm.NICs[1])
	}
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{Labels: map[string]string{"a": "b"}}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ReconfigureVM(labels) = %v, want ErrUnsupported", err)
	}
	zero := 0
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{VCPUs: &zero}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("ReconfigureVM(0 vCPU) = %v, want ErrInvalidSpec", err)
	}

	// --- checkpoint A (VM off) ---
	pr.own(vmID, "checkpoint A")
	if _, err := p.Snapshot(ctx, vmID, vp.SnapshotOptions{Name: "proof-a", Description: "first"}); err != nil {
		t.Fatalf("Snapshot(a): %v", err)
	}
	snaps, err := p.ListSnapshots(ctx, vmID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("ListSnapshots after A = %+v, %v; want 1", snaps, err)
	}
	a := snaps[0]
	if a.Name != "proof-a" || a.Description != "first" || !a.IsCurrent || a.ParentID != "" || !isGUID(a.ID) {
		t.Fatalf("checkpoint A read back as %+v", a)
	}

	// --- start ---
	pr.own(vmID, "start")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStart); err != nil {
		t.Fatalf("PowerOp(start): %v", err)
	}
	pr.wantState(vmID, vp.StateRunning)
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStart); err != nil {
		t.Errorf("PowerOp(start) on a running VM must be a no-op, got %v", err)
	}

	// --- negative while running ---
	pr.own(vmID, "delete without force (must be refused)")
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("DeleteVM(running, no force) = %v, want ErrConflict", err)
	}
	pr.wantState(vmID, vp.StateRunning)
	if _, err := p.RevertSnapshot(ctx, vmID, a.ID); err == nil {
		t.Errorf("RevertSnapshot on a running VM returned no error")
	}
	pr.wantState(vmID, vp.StateRunning)
	if _, _, err := p.ExportVM(ctx, vmID, vp.DiskVHDX); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("ExportVM(running) = %v, want ErrConflict", err)
	}

	// --- checkpoint B (running, with memory) ---
	pr.own(vmID, "checkpoint B")
	if _, err := p.Snapshot(ctx, vmID, vp.SnapshotOptions{Name: "proof-b", Memory: true}); err != nil {
		t.Fatalf("Snapshot(b): %v", err)
	}
	snaps, err = p.ListSnapshots(ctx, vmID)
	if err != nil || len(snaps) != 2 {
		t.Fatalf("ListSnapshots after B = %+v, %v; want 2", snaps, err)
	}
	var b vp.Snapshot
	for _, s := range snaps {
		if s.Name == "proof-b" {
			b = s
		}
	}
	if b.ID == "" || !strings.EqualFold(b.ParentID, a.ID) || !b.IsCurrent {
		t.Fatalf("checkpoint B = %+v, want child of A (%s) and current", b, a.ID)
	}
	t.Logf("checkpoint B HasMemory=%v (standard checkpoint of a running VM)", b.HasMemory)
	if got := pr.own(vmID, "checking the checkpoint type was restored"); got.SnapshotCount != 2 {
		t.Errorf("SnapshotCount = %d, want 2", got.SnapshotCount)
	}
	if _, err := p.Snapshot(ctx, vmID, vp.SnapshotOptions{Name: "x", Memory: true, Quiesce: true}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("Snapshot(memory+quiesce) = %v, want ErrInvalidSpec", err)
	}

	// --- reset / suspend / resume ---
	pr.own(vmID, "reset")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerReset); err != nil {
		t.Fatalf("PowerOp(reset): %v", err)
	}
	pr.wantState(vmID, vp.StateRunning)
	pr.own(vmID, "suspend")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerSuspend); err != nil {
		t.Fatalf("PowerOp(suspend): %v", err)
	}
	if s := pr.wantState(vmID, vp.StateSuspended); s.StateRaw != "6" && s.StateRaw != "32769" {
		t.Errorf("saved VM StateRaw = %q, want 6 (or 32769)", s.StateRaw)
	}
	if _, err := p.PowerOp(ctx, vmID, vp.PowerReset); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("PowerOp(reset) on a saved VM = %v, want ErrConflict", err)
	}
	pr.own(vmID, "resume")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerResume); err != nil {
		t.Fatalf("PowerOp(resume): %v", err)
	}
	pr.wantState(vmID, vp.StateRunning)

	// --- stop (no guest OS: falls back to a power-off) ---
	pr.own(vmID, "stop")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStop); err != nil {
		t.Fatalf("PowerOp(stop): %v", err)
	}
	pr.wantState(vmID, vp.StateStopped)
	if _, err := p.PowerOp(ctx, vmID, vp.PowerReset); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("PowerOp(reset) on a stopped VM = %v, want ErrConflict", err)
	}

	// --- apply A, delete B, delete A ---
	pr.own(vmID, "apply checkpoint A")
	if _, err := p.RevertSnapshot(ctx, vmID, a.ID); err != nil {
		t.Fatalf("RevertSnapshot(a): %v", err)
	}
	snaps, err = p.ListSnapshots(ctx, vmID)
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	for _, s := range snaps {
		if s.IsCurrent != strings.EqualFold(s.ID, a.ID) {
			t.Errorf("after applying A: checkpoint %q current=%v", s.Name, s.IsCurrent)
		}
	}
	pr.wantState(vmID, vp.StateStopped)
	// A checkpoint of ANOTHER VM (or an unknown id) is "not found" for this VM.
	for _, id := range []string{"00000000-0000-4000-8000-00000000dead", vmID, ""} {
		if _, err := p.RevertSnapshot(ctx, vmID, id); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("RevertSnapshot(%q) = %v, want ErrNotFound", id, err)
		}
		if _, err := p.DeleteSnapshot(ctx, vmID, id); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("DeleteSnapshot(%q) = %v, want ErrNotFound", id, err)
		}
	}
	pr.own(vmID, "delete checkpoint B")
	if _, err := p.DeleteSnapshot(ctx, vmID, b.ID); err != nil {
		t.Fatalf("DeleteSnapshot(b): %v", err)
	}
	snaps, err = p.ListSnapshots(ctx, vmID)
	if err != nil || len(snaps) != 1 || !strings.EqualFold(snaps[0].ID, a.ID) {
		t.Fatalf("after deleting B: %+v, %v; want only A", snaps, err)
	}
	pr.own(vmID, "delete checkpoint A")
	if _, err := p.DeleteSnapshot(ctx, vmID, a.ID); err != nil {
		t.Fatalf("DeleteSnapshot(a): %v", err)
	}
	if snaps, err = p.ListSnapshots(ctx, vmID); err != nil || len(snaps) != 0 {
		t.Fatalf("after deleting A: %+v, %v; want none", snaps, err)
	}

	// --- storage operations in the private directory ---
	volName := pr.prefix + "-vol.vhdx"
	if _, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: volName, StorageID: pr.dir, CapacityGB: 1}); err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	volPath := pr.dir + `\` + volName
	if !fileExists(volPath) {
		t.Fatalf("CreateVolume succeeded but %s does not exist", volPath)
	}
	if _, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: volName, StorageID: pr.dir, CapacityGB: 1}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("CreateVolume(existing) = %v, want ErrConflict", err)
	}
	payload := []byte("unihv proof iso payload")
	iso, err := p.UploadISO(ctx, pr.dir, pr.prefix+"-img", int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("UploadISO: %v", err)
	}
	if got, rerr := os.ReadFile(iso.Path); rerr != nil || !bytes.Equal(got, payload) || winExt(iso.Path) != ".iso" {
		t.Fatalf("uploaded ISO %q: content %q, %v", iso.Path, got, rerr)
	}
	if _, err := p.UploadISO(ctx, pr.dir, pr.prefix+"-img.iso", int64(len(payload)), bytes.NewReader(payload)); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("UploadISO(existing) = %v, want ErrConflict (never overwrite)", err)
	}
	if _, err := p.UploadISO(ctx, pr.dir, pr.prefix+"-short.iso", 999, bytes.NewReader(payload)); err == nil || fileExists(pr.dir+`\`+pr.prefix+"-short.iso") {
		t.Errorf("UploadISO(truncated) = %v; want an error and no file left", err)
	}
	outside := pr.dir + "-outside.iso" // sibling of the storage directory
	for _, n := range []string{`..\` + winBase(outside), `..\..\evil.iso`, `sub\x.iso`, `C:\Windows\Temp\` + pr.prefix + `.iso`, `x.iso:stream`, ""} {
		if _, err := p.UploadISO(ctx, pr.dir, n, 3, strings.NewReader("abc")); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("UploadISO(name %q) = %v, want ErrInvalidSpec", n, err)
		}
	}
	if fileExists(outside) {
		_ = os.Remove(outside)
		t.Errorf("UploadISO wrote outside the storage directory: %s", outside)
	}
	if _, err := p.UploadISO(ctx, `C:\Windows\Temp`, pr.prefix+".iso", 3, strings.NewReader("abc")); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("UploadISO(storage outside the roots) = %v, want ErrInvalidSpec", err)
	}
	vols, err := p.ListVolumes(ctx, pr.dir)
	if err != nil {
		t.Fatalf("ListVolumes: %v", err)
	}
	found := map[string]vp.Volume{}
	for _, v := range vols {
		found[strings.ToLower(v.Name)] = v
	}
	if v, ok := found[strings.ToLower(volName)]; !ok || v.CapacityGB < 0.99 || v.CapacityGB > 1.01 || v.IsISO {
		t.Errorf("created volume listed as %+v (present=%v)", v, ok)
	}
	if v, ok := found[strings.ToLower(winBase(iso.Path))]; !ok || !v.IsISO {
		t.Errorf("uploaded ISO listed as %+v (present=%v)", v, ok)
	}
	// DeleteVolume refusals: a decoy file outside the storage, a non-disk file inside
	// it, and a disk attached to the (stopped) proof VM.
	decoy := outside[:len(outside)-len(".iso")] + ".vhdx"
	if err := os.WriteFile(decoy, []byte("decoy"), 0o644); err != nil {
		t.Fatalf("decoy: %v", err)
	}
	defer os.Remove(decoy)
	notes := pr.dir + `\notes.txt`
	if err := os.WriteFile(notes, []byte("keep"), 0o644); err != nil {
		t.Fatalf("notes: %v", err)
	}
	for _, v := range []string{decoy, `..\` + winBase(decoy), notes, "notes.txt", pr.dir, `C:\Windows\System32\drivers\etc\hosts`} {
		if _, err := p.DeleteVolume(ctx, pr.dir, v); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("DeleteVolume(%q) = %v, want ErrInvalidSpec", v, err)
		}
	}
	if !fileExists(decoy) || !fileExists(notes) {
		t.Fatalf("DeleteVolume removed a file it had to refuse (decoy=%v notes=%v)", fileExists(decoy), fileExists(notes))
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, disk0); !errors.Is(err, vp.ErrConflict) || !fileExists(disk0) {
		t.Fatalf("DeleteVolume(attached disk) = %v (file present=%v), want ErrConflict and the file kept", err, fileExists(disk0))
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, "missing.vhdx"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DeleteVolume(missing) = %v, want ErrNotFound", err)
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, volPath); err != nil || fileExists(volPath) {
		t.Errorf("DeleteVolume(%s) = %v (still present=%v)", volPath, err, fileExists(volPath))
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, winBase(iso.Path)); err != nil || fileExists(iso.Path) {
		t.Errorf("DeleteVolume(%s) = %v (still present=%v)", iso.Path, err, fileExists(iso.Path))
	}

	// --- export of the stopped VM streams the real disk ---
	// Right after the checkpoints were deleted the attached image can still be the
	// differencing disk being merged; an export is refused until it is one file again.
	for i := 0; i < 120 && winExt(pr.own(vmID, "waiting for the merge").Disks[0].Path) == ".avhdx"; i++ {
		time.Sleep(500 * time.Millisecond)
	}
	rc, info, err := p.ExportVM(ctx, vmID, vp.DiskVHDX)
	if err != nil {
		t.Errorf("ExportVM(stopped): %v", err)
	} else {
		head := make([]byte, 8)
		_, rerr := rc.Read(head)
		_ = rc.Close()
		// The attached image is re-read: right after the checkpoints were deleted it
		// can still be the differencing disk being merged.
		cur := pr.own(vmID, "checking the export")
		st, serr := os.Stat(cur.Disks[0].Path)
		if rerr != nil || serr != nil || string(head) != "vhdxfile" || info.SizeBytes != st.Size() || info.Format != vp.DiskVHDX || info.DiskCount != 2 {
			t.Errorf("ExportVM: head=%q info=%+v err=%v stat=%v; want the real VHDX %s", head, info, rerr, serr, cur.Disks[0].Path)
		}
	}

	// --- delete with disks ---
	vm = pr.own(vmID, "delete with disks")
	defer func() {
		for _, f := range []string{disk0, disk1} {
			if fileExists(f) {
				t.Errorf("disk %s still exists after DeleteVM with DeleteDisks", f)
			}
		}
	}()
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	if _, err := p.GetVM(ctx, vmID); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("GetVM after delete = %v, want ErrNotFound", err)
	}
	if _, ok := pr.vmNamed(name); ok {
		t.Fatalf("the deleted VM is still listed")
	}
	for _, d := range vm.Disks {
		if fileExists(d.Path) {
			t.Errorf("disk %s still exists after DeleteVM with DeleteDisks", d.Path)
		}
	}
	if !fileExists(notes) {
		t.Errorf("DeleteVM removed an unrelated file of the storage directory")
	}

	// --- delete the switch ---
	pr.ownSwitch(swID, "delete the switch")
	if _, err := p.DeleteNetwork(ctx, swID); err != nil {
		t.Fatalf("DeleteNetwork: %v", err)
	}
	nets, err := p.ListNetworks(ctx)
	if err != nil {
		t.Fatalf("ListNetworks: %v", err)
	}
	for _, n := range nets {
		if strings.EqualFold(n.ID, swID) {
			t.Fatalf("the deleted switch is still listed")
		}
	}
	if _, err := p.DeleteNetwork(ctx, swID); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DeleteNetwork(gone) = %v, want ErrNotFound", err)
	}
}

// TestHyperVLiveWRITE_ForceDeleteRunningAndInternalSwitch: force-delete powers a
// running VM off first; a generation-1 VM boots from IDE; an internal switch is
// really internal.
func TestHyperVLiveWRITE_ForceDeleteRunningAndInternalSwitch(t *testing.T) {
	pr := liveWrite(t)
	p, ctx := pr.p, t.Context()

	nt, err := p.CreateNetwork(ctx, vp.NetworkSpec{Name: pr.prefix + "-int", Type: "internal"})
	if err != nil {
		t.Fatalf("CreateNetwork(internal): %v", err)
	}
	swID := nt.EntityID
	t.Cleanup(func() { pr.cleanupSwitch(swID) })
	if sw := pr.ownSwitch(swID, "checking the switch kind"); sw.Type != "internal" {
		t.Errorf("internal switch read back as %q", sw.Type)
	}

	name := pr.prefix + "-gen1"
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: name, VCPUs: 1, MemoryMB: 512, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, StorageID: pr.dir}, {CapacityGB: 1, StorageID: pr.dir, Format: vp.DiskVHD}},
		NICs:  []vp.NICSpec{{NetworkID: swID}}})
	if err != nil {
		if v, ok := pr.vmNamed(name); ok {
			t.Cleanup(func() { pr.cleanupVM(v.ID) })
		}
		t.Fatalf("CreateVM(gen1): %v", err)
	}
	vmID := task.EntityID
	t.Cleanup(func() { pr.cleanupVM(vmID) })
	vm := pr.own(vmID, "reading back")
	if vm.Firmware != vp.FirmwareBIOS || len(vm.Disks) != 2 || len(vm.NICs) != 1 || vm.MemoryMB != 512 {
		t.Fatalf("gen1 VM read back as %+v", vm)
	}
	if vm.Disks[1].Format != vp.DiskVHD || winExt(vm.Disks[1].Path) != ".vhd" {
		t.Errorf("second disk must be a VHD: %+v", vm.Disks[1])
	}
	if vm.NICs[0].MAC != "" && len(vm.NICs[0].MAC) != 17 {
		t.Errorf("dynamic MAC read back as %q", vm.NICs[0].MAC)
	}

	pr.own(vmID, "start")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStart); err != nil {
		t.Fatalf("PowerOp(start): %v", err)
	}
	pr.wantState(vmID, vp.StateRunning)

	vm = pr.own(vmID, "force delete")
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM(force): %v", err)
	}
	if _, err := p.GetVM(ctx, vmID); !errors.Is(err, vp.ErrNotFound) {
		t.Fatalf("GetVM after force delete = %v, want ErrNotFound", err)
	}
	for _, d := range vm.Disks {
		if fileExists(d.Path) {
			t.Errorf("disk %s still exists after the force delete", d.Path)
		}
	}
	pr.ownSwitch(swID, "delete the switch")
	if _, err := p.DeleteNetwork(ctx, swID); err != nil {
		t.Fatalf("DeleteNetwork: %v", err)
	}
}
