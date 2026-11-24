//go:build windows

package hyperv

// MUTATING on-host tests of the extended write operations (clone, hot-plug, disk
// resize, templates, resource control, storage migration, disk import / export) and
// of labels / hardware options at create and reconfigure.
//
// STATUS: all six passed on a real host (Windows 11 build 26200, 2026-11-24); their
// capabilities are in liveFullCaps. To run them:
//
//	$env:UNIHV_HYPERV_LIVE='1'; $env:UNIHV_HYPERV_LIVE_WRITE='1'
//	& .\hyperv.test.exe '-test.v' '-test.timeout' '30m' '-test.run' '^TestHyperVLiveWRITE_(Options|Clone|HotPlug|ImportExport|MigrateStorage|Events)'
//
// Like the other TestHyperVLiveWRITE_* tests they only touch objects they create,
// named "unihv-proof-<unix-timestamp>...", re-check that prefix before every
// destructive call, use private switches only, and keep to small VMs (512 MB, 1 vCPU,
// 1 GB dynamic disks, at most two VMs at a time). Each effect is asserted by reading
// it back through the provider and through a read-only Hyper-V PowerShell cmdlet.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func liveWriteUnproven(t *testing.T) *proof {
	t.Helper()
	return liveWrite(t)
}

// proofSwitch creates a PRIVATE switch owned by the test.
func (pr *proof) proofSwitch(suffix string) string {
	pr.t.Helper()
	task, err := pr.p.CreateNetwork(context.Background(), vp.NetworkSpec{Name: pr.prefix + suffix, Type: "private"})
	if err != nil {
		pr.t.Fatalf("CreateNetwork: %v", err)
	}
	id := task.EntityID
	pr.t.Cleanup(func() { pr.cleanupSwitch(id) })
	if sw := pr.ownSwitch(id, "using the switch"); sw.Type != "private" {
		pr.t.Fatalf("switch read back as %+v, want private", sw)
	}
	return id
}

// proofVM creates a small VM owned by the test (1 vCPU, 512 MB unless the spec says
// less, generation 2 unless the spec says BIOS) and registers its cleanup.
func (pr *proof) proofVM(spec vp.VMSpec) string {
	pr.t.Helper()
	if !strings.HasPrefix(spec.Name, pr.prefix) {
		pr.t.Fatalf("test bug: VM name %q lacks the proof prefix", spec.Name)
	}
	spec.VCPUs = 1
	if spec.MemoryMB == 0 || spec.MemoryMB > 512 {
		spec.MemoryMB = 512
	}
	for i := range spec.Disks {
		if spec.Disks[i].SourcePath == "" {
			if spec.Disks[i].CapacityGB == 0 || spec.Disks[i].CapacityGB > 1 {
				spec.Disks[i].CapacityGB = 1
			}
			spec.Disks[i].StorageID = pr.dir
		}
	}
	task, err := pr.p.CreateVM(context.Background(), spec)
	if err != nil {
		if v, ok := pr.vmNamed(spec.Name); ok {
			pr.t.Cleanup(func() { pr.cleanupVM(v.ID) })
			pr.t.Errorf("CreateVM failed but left VM %s behind", v.ID)
		}
		pr.t.Fatalf("CreateVM(%s): %v", spec.Name, err)
	}
	id := task.EntityID
	pr.t.Cleanup(func() { pr.cleanupVM(id) })
	pr.own(id, "reading back")
	return id
}

// startOrSkip starts a proof VM; when the host cannot give it memory the test is
// skipped rather than making room by touching other VMs.
func (pr *proof) startOrSkip(vmID string) {
	pr.t.Helper()
	pr.own(vmID, "start")
	if _, err := pr.p.PowerOp(context.Background(), vmID, vp.PowerStart); err != nil {
		pr.t.Skipf("the proof VM could not be started (not enough free memory on the host?): %v", err)
	}
	pr.wantState(vmID, vp.StateRunning)
}

func (pr *proof) powerOff(vmID string) {
	pr.t.Helper()
	pr.own(vmID, "stop")
	if _, err := pr.p.PowerOp(context.Background(), vmID, vp.PowerStop); err != nil {
		pr.t.Fatalf("PowerOp(stop): %v", err)
	}
	pr.wantState(vmID, vp.StateStopped)
}

func (pr *proof) labels(vmID string) map[string]string {
	pr.t.Helper()
	return pr.own(vmID, "reading the labels").Labels
}

// psVM is what the read-only cmdlets say about one VM.
type psVM struct {
	Dynamic                         bool
	MinMB, MaxMB, StartupMB         int64
	Buffer, Priority                int
	AutoStart, AutoStop, Checkpoint string
	Notes                           string
	Nested                          bool
	Reserve, Maximum, Weight        int
	SecureBoot, SecureBootTemplate  string
	BootOrder                       []string
	NICs                            []struct {
		Spoof, Dhcp, Router, VlanMode string
		Vlan                          int
		MaxBandwidth                  int64
	}
	Disks []string
	Dvd   []string
}

func psReadVM(t *testing.T, name string) psVM {
	t.Helper()
	if !strings.HasPrefix(name, "unihv-proof-") || strings.ContainsAny(name, "'`$\"") {
		t.Fatalf("test bug: %q is not a proof VM name", name)
	}
	var out psVM
	psJSON(t, `$vm=Get-VM -Name '`+name+`'; $cpu=Get-VMProcessor -VM $vm; $mem=Get-VMMemory -VM $vm
$fw=$null; $boot=@(); if ($vm.Generation -eq 2) { $fw=Get-VMFirmware -VM $vm; $boot=@($fw.BootOrder | ForEach-Object { "$($_.BootType)" }) }
ConvertTo-Json -Compress -Depth 5 @{ Dynamic=$vm.DynamicMemoryEnabled
  MinMB=[int64]($vm.MemoryMinimum/1MB); MaxMB=[int64]($vm.MemoryMaximum/1MB); StartupMB=[int64]($vm.MemoryStartup/1MB)
  Buffer=$mem.Buffer; Priority=$mem.Priority
  AutoStart="$($vm.AutomaticStartAction)"; AutoStop="$($vm.AutomaticStopAction)"; Checkpoint="$($vm.CheckpointType)"; Notes="$($vm.Notes)"
  Nested=$cpu.ExposeVirtualizationExtensions; Reserve=$cpu.Reserve; Maximum=$cpu.Maximum; Weight=$cpu.RelativeWeight
  SecureBoot="$($fw.SecureBoot)"; SecureBootTemplate="$($fw.SecureBootTemplate)"; BootOrder=$boot
  NICs=@(Get-VMNetworkAdapter -VM $vm | ForEach-Object { $v=Get-VMNetworkAdapterVlan -VMNetworkAdapter $_
     @{ Spoof="$($_.MacAddressSpoofing)"; Dhcp="$($_.DhcpGuard)"; Router="$($_.RouterGuard)"; VlanMode="$($v.OperationMode)"; Vlan=$v.AccessVlanId; MaxBandwidth=[int64]$_.BandwidthSetting.MaximumBandwidth } })
  Disks=@(Get-VMHardDiskDrive -VM $vm | ForEach-Object { $_.Path })
  Dvd=@(Get-VMDvdDrive -VM $vm | ForEach-Object { "$($_.Path)" }) }`, &out)
	return out
}

// psVHD is what Get-VHD says about an image file.
type psVHD struct {
	VhdType    string
	ParentPath string
	Size       int64
}

func psReadVHD(t *testing.T, path string) psVHD {
	t.Helper()
	if !strings.Contains(path, "unihv-proof-") || strings.ContainsAny(path, "'`$\"") {
		t.Fatalf("test bug: %q is not a proof file", path)
	}
	var out psVHD
	psJSON(t, `$d=Get-VHD -Path '`+path+`'; ConvertTo-Json -Compress @{ VhdType="$($d.VhdType)"; ParentPath="$($d.ParentPath)"; Size=[int64]$d.Size }`, &out)
	return out
}

// TestHyperVLiveWRITE_OptionsLabelsTemplate: hardware options and labels at create
// and reconfigure, resource control, and the template marker.
func TestHyperVLiveWRITE_OptionsLabelsTemplate(t *testing.T) {
	pr := liveWriteUnproven(t)
	p, ctx := pr.p, t.Context()
	swID := pr.proofSwitch("-sw")
	name := pr.prefix + "-opt"
	vmID := pr.proofVM(vp.VMSpec{Name: name, Firmware: vp.FirmwareUEFI, SecureBoot: true,
		Disks: []vp.DiskSpec{{CapacityGB: 1}},
		NICs:  []vp.NICSpec{{NetworkID: swID, VLAN: 42}, {}},
		Labels: map[string]string{
			"env": "proof", "owner": `team "a" \ b`,
			optNotes: "created by the UniHV proof test", optSecureBootTmpl: secureBootUEFICA,
			optMemDynamic: "true", optMemMin: "256", optMemMax: "512", optMemBuffer: "30", optMemPriority: "80",
			optCPUReserve: "10", optCPULimit: "50", optCPUWeight: "200", optNested: "true",
			optAutoStart: "nothing", optAutoStop: "turnOff", optCheckpointType: "standard",
			"hyperv.nic.0.macSpoofing": "true", "hyperv.nic.0.dhcpGuard": "true", "hyperv.nic.0.bandwidthMaxMbps": "10",
		}})

	// --- read back through the provider ---
	got := pr.labels(vmID)
	want := map[string]string{
		"env": "proof", "owner": `team "a" \ b`, optGeneration: "2",
		optNotes: "created by the UniHV proof test", optSecureBoot: "true", optSecureBootTmpl: secureBootUEFICA,
		optMemDynamic: "true", optMemMin: "256", optMemMax: "512", optMemBuffer: "30", optMemPriority: "80",
		optCPUReserve: "10", optCPULimit: "50", optCPUWeight: "200", optNested: "true",
		optAutoStart: "nothing", optAutoStop: "turnOff", optCheckpointType: "standard",
		"hyperv.nic.0.vlan": "42", "hyperv.nic.0.macSpoofing": "true", "hyperv.nic.0.dhcpGuard": "true", "hyperv.nic.0.bandwidthMaxMbps": "10",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("label %s = %q after creation, want %q", k, got[k], v)
		}
	}
	if _, ok := got[labelTemplate]; ok {
		t.Errorf("a plain VM carries the template label: %v", got)
	}
	if vm := pr.own(vmID, "checking the NICs"); len(vm.NICs) != 2 || vm.NICs[0].VLAN != 42 || vm.NICs[1].VLAN != 0 {
		t.Errorf("NIC VLANs read back as %+v", vm.NICs)
	}
	// --- and through the Hyper-V cmdlets ---
	w := psReadVM(t, name)
	if !w.Dynamic || w.MinMB != 256 || w.MaxMB != 512 || w.StartupMB != 512 || w.Buffer != 30 || w.Priority != 80 {
		t.Errorf("Get-VM / Get-VMMemory: %+v", w)
	}
	if !w.Nested || w.Reserve != 10 || w.Maximum != 50 || w.Weight != 200 {
		t.Errorf("Get-VMProcessor: nested=%v reserve=%d maximum=%d weight=%d", w.Nested, w.Reserve, w.Maximum, w.Weight)
	}
	if w.AutoStart != "Nothing" || w.AutoStop != "TurnOff" || w.Checkpoint != "Standard" {
		t.Errorf("Get-VM: start=%s stop=%s checkpoint=%s", w.AutoStart, w.AutoStop, w.Checkpoint)
	}
	if w.SecureBoot != "On" || w.SecureBootTemplate != secureBootUEFICA {
		t.Errorf("Get-VMFirmware: %s / %s", w.SecureBoot, w.SecureBootTemplate)
	}
	if !strings.HasPrefix(w.Notes, "created by the UniHV proof test") || !strings.Contains(w.Notes, notesMetaPrefix) {
		t.Errorf("Get-VM Notes = %q; want the text followed by the metadata line", w.Notes)
	}
	if len(w.NICs) != 2 {
		t.Fatalf("Get-VMNetworkAdapter: %d adapters", len(w.NICs))
	}
	var tagged int
	for _, n := range w.NICs {
		if n.VlanMode == "Access" && n.Vlan == 42 {
			tagged++
			if n.Spoof != "On" || n.Dhcp != "On" || n.Router != "Off" || n.MaxBandwidth != 10000000 {
				t.Errorf("Get-VMNetworkAdapter of the tagged adapter: %+v", n)
			}
		}
	}
	if tagged != 1 {
		t.Errorf("Get-VMNetworkAdapterVlan: %d adapters in access VLAN 42, want 1 (%+v)", tagged, w.NICs)
	}
	// The label filter of ListVMs works on stored labels.
	if vms, err := p.ListVMs(ctx, vp.ListOptions{Labels: map[string]string{"env": "proof"}}); err != nil || len(vms) != 1 || vms[0].ID != vmID {
		t.Errorf("ListVMs(env=proof) = %d VMs, %v", len(vms), err)
	}

	// --- refusals: nothing may change ---
	before := pr.labels(vmID)
	refused := []struct {
		why  string
		spec vp.VMReconfigureSpec
		want error
	}{
		{"unknown option", vp.VMReconfigureSpec{Labels: map[string]string{"hyperv.nope": "1", "env": "changed"}}, vp.ErrInvalidSpec},
		{"malformed option", vp.VMReconfigureSpec{Labels: map[string]string{optCPULimit: "150"}}, vp.ErrInvalidSpec},
		{"VLAN on an adapter without a switch", vp.VMReconfigureSpec{Labels: map[string]string{"hyperv.nic.1.vlan": "7"}}, vp.ErrInvalidSpec},
		{"option for a missing adapter", vp.VMReconfigureSpec{Labels: map[string]string{"hyperv.nic.9.vlan": "7"}}, vp.ErrInvalidSpec},
		{"minimum above startup", vp.VMReconfigureSpec{Labels: map[string]string{optMemMin: "1024"}}, vp.ErrInvalidSpec},
		{"vTPM", vp.VMReconfigureSpec{Labels: map[string]string{optTPM: "true"}}, vp.ErrUnsupported},
		{"boot device the VM lacks", vp.VMReconfigureSpec{BootOrder: []string{"cdrom"}}, vp.ErrInvalidSpec},
		{"reserved label", vp.VMReconfigureSpec{Labels: map[string]string{labelTemplate: "true"}}, vp.ErrInvalidSpec},
	}
	for _, r := range refused {
		pr.own(vmID, "a reconfigure that must be refused")
		if _, err := p.ReconfigureVM(ctx, vmID, r.spec); !errors.Is(err, r.want) {
			t.Errorf("ReconfigureVM(%s) = %v, want %v", r.why, err, r.want)
		}
	}
	after := pr.labels(vmID)
	if len(after) != len(before) {
		t.Errorf("refused reconfigures changed the VM: %v -> %v", before, after)
	}
	for k, v := range before {
		if after[k] != v {
			t.Errorf("refused reconfigures changed %s: %q -> %q", k, v, after[k])
		}
	}

	// --- reconfigure: labels, options, boot order, autostart ---
	pr.own(vmID, "reconfigure")
	auto := true
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{
		Labels: map[string]string{"env": "proof2", "tier": "gold", "owner": "", optNested: "false", optCPULimit: "100",
			"hyperv.nic.0.vlan": "0", "hyperv.nic.0.macSpoofing": "false", "hyperv.nic.0.bandwidthMaxMbps": "0",
			optNotes: "", optCheckpointType: "production"},
		BootOrder: []string{"network", "hd"}, Autostart: &auto,
	}); err != nil {
		t.Fatalf("ReconfigureVM: %v", err)
	}
	got = pr.labels(vmID)
	for k, v := range map[string]string{"env": "proof2", "tier": "gold", optCheckpointType: "production", optAutoStart: "start", optCPUReserve: "10"} {
		if got[k] != v {
			t.Errorf("label %s = %q after reconfigure, want %q", k, got[k], v)
		}
	}
	for _, k := range []string{"owner", optNested, optCPULimit, "hyperv.nic.0.vlan", "hyperv.nic.0.macSpoofing", "hyperv.nic.0.bandwidthMaxMbps", optNotes} {
		if v, ok := got[k]; ok {
			t.Errorf("label %s = %q after reconfigure; want it gone (removed, or back to its default)", k, v)
		}
	}
	if !strings.HasPrefix(got[optBootOrder], "network,disk") {
		t.Errorf("boot order = %q, want network,disk first", got[optBootOrder])
	}
	w = psReadVM(t, name)
	if w.Nested || w.Maximum != 100 || w.Reserve != 10 || w.Checkpoint != "Production" || w.AutoStart != "Start" {
		t.Errorf("cmdlets after reconfigure: %+v", w)
	}
	// The VM has two adapters: "network" puts both of them ahead of the disk.
	if len(w.BootOrder) != 3 || w.BootOrder[0] != "Network" || w.BootOrder[1] != "Network" || w.BootOrder[2] != "Drive" {
		t.Errorf("Get-VMFirmware boot order = %v, want both network adapters then the drive", w.BootOrder)
	}
	for _, n := range w.NICs {
		if n.VlanMode == "Access" || n.Spoof == "On" || n.MaxBandwidth != 0 {
			t.Errorf("adapter still tagged / spoofing / limited after the reset: %+v", n)
		}
	}
	if strings.Contains(w.Notes, "created by") || !strings.Contains(w.Notes, `"tier":"gold"`) {
		t.Errorf("Get-VM Notes = %q; want only the metadata line with the new labels", w.Notes)
	}
	if _, err := p.ReconfigureVM(ctx, vmID, vp.VMReconfigureSpec{RemoveLabels: []string{"tier", "not-there"}}); err != nil {
		t.Errorf("ReconfigureVM(RemoveLabels): %v", err)
	}
	if got = pr.labels(vmID); got["tier"] != "" || got["env"] != "proof2" {
		t.Errorf("after RemoveLabels: %v", got)
	}

	// --- resource control ---
	pr.own(vmID, "SetResources")
	if _, err := p.SetResources(ctx, vmID, vp.ResourceSpec{CPUShares: 300, MemoryShares: 6000, MemoryReservationMB: 384, MemoryLimitMB: 512}); err != nil {
		t.Fatalf("SetResources: %v", err)
	}
	w = psReadVM(t, name)
	if w.Weight != 300 || w.Priority != 60 || w.MinMB != 384 || w.MaxMB != 512 {
		t.Errorf("after SetResources: weight=%d priority=%d min=%d max=%d", w.Weight, w.Priority, w.MinMB, w.MaxMB)
	}
	if _, err := p.SetResources(ctx, vmID, vp.ResourceSpec{}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("SetResources(nothing) = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.SetResources(ctx, vmID, vp.ResourceSpec{CPUReservationMHz: 1 << 40}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("SetResources(reservation above the VM's capacity) = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.SetResources(ctx, "00000000-0000-4000-8000-00000000dead", vp.ResourceSpec{CPUShares: 1}); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("SetResources(unknown VM) = %v, want ErrNotFound", err)
	}

	// --- template marker ---
	pr.own(vmID, "MarkTemplate")
	if _, err := p.MarkTemplate(ctx, vmID, true); err != nil {
		t.Fatalf("MarkTemplate: %v", err)
	}
	if got = pr.labels(vmID); got[labelTemplate] != "true" || got["env"] != "proof2" {
		t.Errorf("after MarkTemplate: %v", got)
	}
	if tpl, err := p.ListVMs(ctx, vp.ListOptions{Labels: map[string]string{labelTemplate: "true"}}); err != nil || len(tpl) != 1 || tpl[0].ID != vmID {
		t.Errorf("ListVMs(templates) = %d, %v; want exactly the proof template", len(tpl), err)
	}
	if !strings.Contains(psReadVM(t, name).Notes, `"template":true`) {
		t.Errorf("the template marker is not stored in the VM's Notes")
	}
	pr.own(vmID, "starting a template (must be refused)")
	if _, err := p.PowerOp(ctx, vmID, vp.PowerStart); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("PowerOp(start) on a template = %v, want ErrConflict", err)
	}
	pr.wantState(vmID, vp.StateStopped)
	if _, err := p.MarkTemplate(ctx, vmID, false); err != nil {
		t.Fatalf("MarkTemplate(false): %v", err)
	}
	if got = pr.labels(vmID); got[labelTemplate] != "" || got["env"] != "proof2" {
		t.Errorf("after unmarking: %v", got)
	}
	if _, err := p.MarkTemplate(ctx, "00000000-0000-4000-8000-00000000dead", true); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("MarkTemplate(unknown) = %v, want ErrNotFound", err)
	}

	// --- a template created as such; an option that cannot be honoured creates nothing ---
	if _, err := p.CreateVM(ctx, vp.VMSpec{Name: pr.prefix + "-bad", VCPUs: 1, MemoryMB: 256,
		Labels: map[string]string{optMemMin: "64"}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("CreateVM(minimum memory without dynamic memory) = %v, want ErrInvalidSpec", err)
	}
	if v, ok := pr.vmNamed(pr.prefix + "-bad"); ok {
		t.Errorf("a refused creation left VM %s behind", v.ID)
		t.Cleanup(func() { pr.cleanupVM(v.ID) })
	}
	pr.own(vmID, "delete")
	if _, err := p.DeleteVM(ctx, vmID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	tplID := pr.proofVM(vp.VMSpec{Name: pr.prefix + "-tpl", MemoryMB: 256, IsTemplate: true})
	if got = pr.labels(tplID); got[labelTemplate] != "true" {
		t.Errorf("a VM created as a template is not one: %v", got)
	}
}

// TestHyperVLiveWRITE_CloneFullAndLinked: a clone has its own disk files and its own
// id; a linked clone is a differencing disk on a protected template disk.
func TestHyperVLiveWRITE_CloneFullAndLinked(t *testing.T) {
	pr := liveWriteUnproven(t)
	p, ctx := pr.p, t.Context()
	swID := pr.proofSwitch("-sw")
	srcName := pr.prefix + "-src"
	srcID := pr.proofVM(vp.VMSpec{Name: srcName, Firmware: vp.FirmwareUEFI, MemoryMB: 256,
		Disks:  []vp.DiskSpec{{CapacityGB: 1}},
		NICs:   []vp.NICSpec{{NetworkID: swID, MAC: "00:15:5d:fe:fe:11", VLAN: 9}},
		Labels: map[string]string{"role": "golden", optCPULimit: "60", optMemDynamic: "true", optMemMin: "128", optMemMax: "256"}})
	src := pr.own(srcID, "reading the source")
	srcDisk := src.Disks[0].Path
	// Whatever happens, the source disk must be deletable again at the end.
	t.Cleanup(func() { _ = os.Chmod(srcDisk, 0o666) })

	if _, err := p.Clone(ctx, srcID, vp.CloneSpec{}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("Clone(no name) = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.Clone(ctx, srcID, vp.CloneSpec{Name: pr.prefix + "-x", StorageID: `C:\Windows\Temp`}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("Clone(storage outside the roots) = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.Clone(ctx, srcID, vp.CloneSpec{Name: pr.prefix + "-x", HostID: "another-host"}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("Clone(other host) = %v, want ErrInvalidSpec", err)
	}
	if _, err := p.Clone(ctx, srcID, vp.CloneSpec{Name: pr.prefix + "-x", StorageID: pr.dir, Linked: true}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("Clone(linked, source not a template) = %v, want ErrConflict", err)
	}
	if _, ok := pr.vmNamed(pr.prefix + "-x"); ok {
		t.Fatalf("a refused clone created a VM")
	}

	// --- full clone ---
	fullName := pr.prefix + "-full"
	task, err := p.Clone(ctx, srcID, vp.CloneSpec{Name: fullName, StorageID: pr.dir})
	if err != nil {
		if v, ok := pr.vmNamed(fullName); ok {
			t.Cleanup(func() { pr.cleanupVM(v.ID) })
		}
		t.Fatalf("Clone(full): %v", err)
	}
	fullID := task.EntityID
	t.Cleanup(func() { pr.cleanupVM(fullID) })
	full := pr.own(fullID, "reading the clone")
	if fullID == srcID || full.Name != fullName || full.State != vp.StateStopped || full.VCPUs != src.VCPUs || full.MemoryMB != src.MemoryMB || full.Firmware != src.Firmware {
		t.Fatalf("clone read back as %+v (source %+v)", full, src)
	}
	if len(full.Disks) != 1 || strings.EqualFold(full.Disks[0].Path, srcDisk) || !fileExists(full.Disks[0].Path) {
		t.Fatalf("the clone must have its own disk file: %+v (source disk %s)", full.Disks, srcDisk)
	}
	if d := psReadVHD(t, full.Disks[0].Path); d.VhdType != "Dynamic" || d.ParentPath != "" || d.Size != 1<<30 {
		t.Errorf("Get-VHD of the full clone's disk: %+v; want a standalone 1 GB dynamic disk", d)
	}
	if len(full.NICs) != 1 || !strings.EqualFold(full.NICs[0].NetworkID, swID) || full.NICs[0].MAC == src.NICs[0].MAC || full.NICs[0].VLAN != 9 {
		t.Errorf("clone NIC = %+v; want the same switch and VLAN with a new MAC (source %+v)", full.NICs, src.NICs)
	}
	for k, v := range map[string]string{"role": "golden", optCPULimit: "60", optMemDynamic: "true", optMemMin: "128", optMemMax: "256"} {
		if full.Labels[k] != v {
			t.Errorf("clone label %s = %q, want %q", k, full.Labels[k], v)
		}
	}
	// The source is untouched.
	if again := pr.own(srcID, "re-reading the source"); again.Disks[0].Path != srcDisk || again.NICs[0].MAC != src.NICs[0].MAC {
		t.Errorf("the source changed: %+v", again)
	}
	pr.own(fullID, "delete the full clone")
	if _, err := p.DeleteVM(ctx, fullID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM(full clone): %v", err)
	}
	if !fileExists(srcDisk) {
		t.Fatalf("deleting the clone removed the SOURCE disk %s", srcDisk)
	}

	// --- linked clone of a template ---
	pr.own(srcID, "MarkTemplate")
	if _, err := p.MarkTemplate(ctx, srcID, true); err != nil {
		t.Fatalf("MarkTemplate: %v", err)
	}
	linkName := pr.prefix + "-link"
	task, err = p.Clone(ctx, srcID, vp.CloneSpec{Name: linkName, StorageID: pr.dir, Linked: true})
	if err != nil {
		if v, ok := pr.vmNamed(linkName); ok {
			t.Cleanup(func() { pr.cleanupVM(v.ID) })
		}
		t.Fatalf("Clone(linked): %v", err)
	}
	linkID := task.EntityID
	t.Cleanup(func() { pr.cleanupVM(linkID) })
	link := pr.own(linkID, "reading the linked clone")
	if len(link.Disks) != 1 || strings.EqualFold(link.Disks[0].Path, srcDisk) {
		t.Fatalf("the linked clone must have its own (differencing) disk file: %+v", link.Disks)
	}
	if d := psReadVHD(t, link.Disks[0].Path); d.VhdType != "Differencing" || !strings.EqualFold(d.ParentPath, srcDisk) {
		t.Errorf("Get-VHD of the linked clone's disk: %+v; want a differencing disk on %s", d, srcDisk)
	}
	if st, err := os.Stat(srcDisk); err != nil || st.Mode().Perm()&0o200 != 0 {
		t.Errorf("the template's disk %s is not read-only (%v, %v)", srcDisk, st.Mode(), err)
	}
	if link.Labels[labelTemplate] != "" {
		t.Errorf("the clone of a template is itself marked as a template")
	}
	// Deleting the linked clone removes its differencing disk, never the parent.
	pr.own(linkID, "delete the linked clone")
	linkDisk := link.Disks[0].Path
	if _, err := p.DeleteVM(ctx, linkID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM(linked clone): %v", err)
	}
	if fileExists(linkDisk) || !fileExists(srcDisk) {
		t.Fatalf("after deleting the linked clone: clone disk present=%v, template disk present=%v", fileExists(linkDisk), fileExists(srcDisk))
	}
	// Make the test's own template disk writable again so the cleanup can remove it.
	if err := os.Chmod(srcDisk, 0o666); err != nil {
		t.Errorf("clearing the read-only attribute of %s: %v", srcDisk, err)
	}
}

// TestHyperVLiveWRITE_HotPlugResizeMetrics: add / remove a disk and an adapter and
// mount / eject an ISO on a RUNNING generation-2 VM, grow a disk online, and the
// metrics / guest information of a VM without a guest OS.
func TestHyperVLiveWRITE_HotPlugResizeMetrics(t *testing.T) {
	pr := liveWriteUnproven(t)
	p, ctx := pr.p, t.Context()
	swID := pr.proofSwitch("-sw")
	name := pr.prefix + "-hot"
	vmID := pr.proofVM(vp.VMSpec{Name: name, Firmware: vp.FirmwareUEFI, Disks: []vp.DiskSpec{{CapacityGB: 1}},
		NICs: []vp.NICSpec{{NetworkID: swID}}})

	// A stopped VM has no metrics and no guest.
	if s, err := p.GetMetrics(ctx, vmID, vp.MetricWindow{}); err != nil || len(s.Samples) != 0 {
		t.Errorf("GetMetrics(stopped) = %+v, %v; want no sample", s, err)
	}
	// A running VM only accepts a real ISO 9660 image (Hyper-V checks the volume
	// descriptors; arbitrary bytes are refused with "failed to add device 'Virtual
	// CD/DVD Disk'"). This is the smallest one: an empty system area, a primary
	// volume descriptor and the set terminator.
	payload := make([]byte, 18*2048)
	copy(payload[16*2048:], "\x01CD001\x01")
	copy(payload[17*2048:], "\xffCD001\x01")
	iso, err := p.UploadISO(ctx, pr.dir, pr.prefix+"-media", int64(len(payload)), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("UploadISO: %v", err)
	}

	pr.startOrSkip(vmID)
	defer func() {
		if d, err := p.GetVM(context.Background(), vmID); err == nil && d.State == vp.StateRunning && strings.HasPrefix(d.Name, pr.prefix) {
			_, _ = p.PowerOp(context.Background(), vmID, vp.PowerStop)
		}
	}()

	// --- metrics / guest info of a running VM without an operating system ---
	s, err := p.GetMetrics(ctx, vmID, vp.MetricWindow{})
	if err != nil || len(s.Samples) != 1 {
		t.Fatalf("GetMetrics(running) = %+v, %v; want one sample", s, err)
	}
	if m := s.Samples[0]; m.MemUsageBytes != 512<<20 || m.MemLimitBytes != 512<<20 || m.CPUPercent < 0 || m.CPUPercent > 100 {
		t.Errorf("sample of a 512 MB static VM without a guest = %+v; want 512 MiB used of 512 MiB", m)
	}
	gi, err := p.GuestInfo(ctx, vmID)
	if err != nil || gi.AgentConnected || gi.Hostname != "" || gi.OS != "" || len(gi.IPAddresses) != 0 || gi.Note == "" {
		t.Errorf("GuestInfo of a VM without a guest OS = %+v, %v; want nothing but an explanation", gi, err)
	}

	// --- hot-add a disk ---
	pr.own(vmID, "AttachDisk")
	if _, err := p.AttachDisk(ctx, vmID, vp.DiskSpec{CapacityGB: 1, StorageID: pr.dir}); err != nil {
		t.Fatalf("AttachDisk on a running VM: %v", err)
	}
	vm := pr.wantState(vmID, vp.StateRunning)
	if len(vm.Disks) != 2 || vm.Disks[1].Bus != "scsi" || !fileExists(vm.Disks[1].Path) {
		t.Fatalf("after AttachDisk: %+v", vm.Disks)
	}
	hot := vm.Disks[1]
	if w := psReadVM(t, name); len(w.Disks) != 2 {
		t.Errorf("Get-VMHardDiskDrive: %v; want 2 disks", w.Disks)
	}
	if _, err := p.AttachDisk(ctx, vmID, vp.DiskSpec{CapacityGB: 1, StorageID: `C:\Windows\Temp`}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("AttachDisk(storage outside the roots) = %v, want ErrInvalidSpec", err)
	}

	// --- grow it online; shrinking is refused ---
	pr.own(vmID, "ResizeDisk")
	if _, err := p.ResizeDisk(ctx, vmID, hot.ID, 2); err != nil {
		t.Fatalf("ResizeDisk(online, 1 -> 2 GB): %v", err)
	}
	if d := psReadVHD(t, hot.Path); d.Size != 2<<30 {
		t.Errorf("Get-VHD size after the resize = %d, want %d", d.Size, int64(2<<30))
	}
	if vm = pr.wantState(vmID, vp.StateRunning); vm.Disks[1].CapacityGB < 1.99 || vm.Disks[1].CapacityGB > 2.01 {
		t.Errorf("disk capacity read back as %.2f GB, want 2", vm.Disks[1].CapacityGB)
	}
	if _, err := p.ResizeDisk(ctx, vmID, hot.ID, 1); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("ResizeDisk(shrink) = %v, want ErrInvalidSpec", err)
	}
	if d := psReadVHD(t, hot.Path); d.Size != 2<<30 {
		t.Errorf("a refused shrink changed the disk: %d bytes", d.Size)
	}
	if _, err := p.ResizeDisk(ctx, vmID, vmID+"-disk-9", 3); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ResizeDisk(unknown disk) = %v, want ErrNotFound", err)
	}

	// --- hot-add / remove a network adapter ---
	pr.own(vmID, "AttachNIC")
	if _, err := p.AttachNIC(ctx, vmID, vp.NICSpec{NetworkID: swID, MAC: "00:15:5d:fe:fe:21", VLAN: 7}); err != nil {
		t.Fatalf("AttachNIC on a running VM: %v", err)
	}
	vm = pr.wantState(vmID, vp.StateRunning)
	if len(vm.NICs) != 2 {
		t.Fatalf("after AttachNIC: %+v", vm.NICs)
	}
	var added vp.NIC
	for _, n := range vm.NICs {
		if n.MAC == "00:15:5D:FE:FE:21" {
			added = n
		}
	}
	if added.ID == "" || !added.Connected || added.VLAN != 7 || !strings.EqualFold(added.NetworkID, swID) {
		t.Fatalf("the added adapter read back as %+v (all: %+v)", added, vm.NICs)
	}
	if w := psReadVM(t, name); len(w.NICs) != 2 {
		t.Errorf("Get-VMNetworkAdapter: %d adapters, want 2", len(w.NICs))
	}
	pr.own(vmID, "DetachNIC")
	if _, err := p.DetachNIC(ctx, vmID, added.ID); err != nil {
		t.Fatalf("DetachNIC: %v", err)
	}
	if vm = pr.wantState(vmID, vp.StateRunning); len(vm.NICs) != 1 || vm.NICs[0].MAC == "00:15:5D:FE:FE:21" {
		t.Errorf("after DetachNIC: %+v", vm.NICs)
	}
	if w := psReadVM(t, name); len(w.NICs) != 1 {
		t.Errorf("Get-VMNetworkAdapter after the removal: %d adapters", len(w.NICs))
	}
	if _, err := p.DetachNIC(ctx, vmID, vmID+"-nic-9"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DetachNIC(unknown) = %v, want ErrNotFound", err)
	}

	// --- mount / eject an ISO ---
	if _, err := p.UnmountISO(ctx, vmID); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("UnmountISO on a VM without a DVD drive = %v, want ErrNotFound", err)
	}
	if _, err := p.MountISO(ctx, vmID, pr.dir+`\missing.iso`); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("MountISO(missing file) = %v, want ErrInvalidSpec", err)
	}
	pr.own(vmID, "MountISO")
	if _, err := p.MountISO(ctx, vmID, iso.Path); err != nil {
		t.Fatalf("MountISO on a running VM: %v", err)
	}
	if w := psReadVM(t, name); len(w.Dvd) != 1 || !strings.EqualFold(w.Dvd[0], iso.Path) {
		t.Errorf("Get-VMDvdDrive after the mount: %v, want %s", w.Dvd, iso.Path)
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, iso.Path); err == nil {
		t.Errorf("DeleteVolume removed an ISO that is mounted in a running VM")
	}
	pr.own(vmID, "UnmountISO")
	if _, err := p.UnmountISO(ctx, vmID); err != nil {
		t.Fatalf("UnmountISO: %v", err)
	}
	if w := psReadVM(t, name); len(w.Dvd) != 1 || w.Dvd[0] != "" {
		t.Errorf("Get-VMDvdDrive after the eject: %v, want one empty drive", w.Dvd)
	}
	if _, err := p.UnmountISO(ctx, vmID); err != nil {
		t.Errorf("UnmountISO on an empty drive must succeed: %v", err)
	}

	// --- hot-remove the disk: the file stays ---
	pr.own(vmID, "DetachDisk")
	if _, err := p.DetachDisk(ctx, vmID, hot.ID); err != nil {
		t.Fatalf("DetachDisk on a running VM: %v", err)
	}
	if vm = pr.wantState(vmID, vp.StateRunning); len(vm.Disks) != 1 || strings.EqualFold(vm.Disks[0].Path, hot.Path) {
		t.Errorf("after DetachDisk: %+v", vm.Disks)
	}
	if w := psReadVM(t, name); len(w.Disks) != 1 {
		t.Errorf("Get-VMHardDiskDrive after the removal: %v", w.Disks)
	}
	if !fileExists(hot.Path) {
		t.Errorf("DetachDisk deleted the image file %s", hot.Path)
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, hot.Path); err != nil {
		t.Errorf("DeleteVolume of the detached disk: %v", err)
	}
	if _, err := p.DetachDisk(ctx, vmID, vmID+"-disk-5"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DetachDisk(unknown) = %v, want ErrNotFound", err)
	}

	pr.powerOff(vmID)
	if s, err := p.GetMetrics(ctx, vmID, vp.MetricWindow{}); err != nil || len(s.Samples) != 0 {
		t.Errorf("GetMetrics after the stop = %+v, %v; want no sample", s, err)
	}
}

// TestHyperVLiveWRITE_ImportExportDisk: a disk exported from one VM and imported as a
// new file is byte-identical; streams of the wrong length or content leave nothing;
// a disk with a checkpoint, and the disk of a running VM, export as complete images.
func TestHyperVLiveWRITE_ImportExportDisk(t *testing.T) {
	pr := liveWriteUnproven(t)
	p, ctx := pr.p, t.Context()
	name := pr.prefix + "-exp"
	vmID := pr.proofVM(vp.VMSpec{Name: name, Firmware: vp.FirmwareUEFI, Disks: []vp.DiskSpec{{CapacityGB: 1}, {CapacityGB: 1}}})
	vm := pr.own(vmID, "reading the disks")
	if len(vm.Disks) != 2 {
		t.Fatalf("the VM has %d disks, want 2", len(vm.Disks))
	}

	// --- per-disk export of a multi-disk VM ---
	export := func(diskID string) ([]byte, *vp.DiskExportInfo) {
		t.Helper()
		rc, info, err := p.ExportDisk(ctx, vmID, diskID, vp.DiskVHDX)
		if err != nil {
			t.Fatalf("ExportDisk(%s): %v", diskID, err)
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("reading the export of %s: %v", diskID, err)
		}
		if int64(len(data)) != info.SizeBytes || !bytes.HasPrefix(data, []byte("vhdxfile")) || info.Format != vp.DiskVHDX || info.VMID != vmID {
			t.Fatalf("ExportDisk(%s): %d bytes, info %+v, head %q", diskID, len(data), info, data[:8])
		}
		return data, info
	}
	d0, i0 := export(vm.Disks[0].ID)
	d1, i1 := export(vm.Disks[1].ID)
	if i0.DiskID != vm.Disks[0].ID || i1.DiskID != vm.Disks[1].ID {
		t.Errorf("export infos name disks %q / %q", i0.DiskID, i1.DiskID)
	}
	for i, d := range [][]byte{d0, d1} {
		onDisk, err := os.ReadFile(vm.Disks[i].Path)
		if err != nil || sha256.Sum256(onDisk) != sha256.Sum256(d) {
			t.Errorf("the export of disk %d is not the content of %s (%v)", i, vm.Disks[i].Path, err)
		}
	}
	if _, _, err := p.ExportDisk(ctx, vmID, vmID+"-disk-7", vp.DiskVHDX); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ExportDisk(unknown disk) = %v, want ErrNotFound", err)
	}

	// --- import ---
	filesBefore, _ := os.ReadDir(pr.dir)
	vol, err := p.ImportDisk(ctx, vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-imported", Format: vp.DiskVHDX, SizeBytes: int64(len(d1))}, bytes.NewReader(d1))
	if err != nil {
		t.Fatalf("ImportDisk: %v", err)
	}
	imported, err := os.ReadFile(vol.Path)
	if err != nil || sha256.Sum256(imported) != sha256.Sum256(d1) {
		t.Fatalf("the imported file %s is not the stream that was sent (%v)", vol.Path, err)
	}
	cleanDir, _ := winClean(pr.dir)
	cleanVol, _ := winClean(vol.Path)
	if !winPathWithin(cleanDir, cleanVol) || winExt(vol.Path) != ".vhdx" || vol.CapacityGB < 0.99 || vol.CapacityGB > 1.01 || vol.Format != vp.DiskVHDX {
		t.Errorf("imported volume = %+v", vol)
	}
	if d := psReadVHD(t, vol.Path); d.Size != 1<<30 || d.VhdType != "Dynamic" {
		t.Errorf("Get-VHD of the imported file: %+v", d)
	}
	// A second import under the same name gets another file; nothing is overwritten.
	vol2, err := p.ImportDisk(ctx, vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-imported", Format: vp.DiskVHDX, SizeBytes: int64(len(d0))}, bytes.NewReader(d0))
	if err != nil || strings.EqualFold(vol2.Path, vol.Path) {
		t.Fatalf("second ImportDisk = %+v, %v; want a new file", vol2, err)
	}
	if again, _ := os.ReadFile(vol.Path); sha256.Sum256(again) != sha256.Sum256(d1) {
		t.Errorf("the second import modified the first imported file")
	}
	// The imported image boots a new VM (it is attached as that VM's disk).
	impID := pr.proofVM(vp.VMSpec{Name: pr.prefix + "-imp", MemoryMB: 256, Disks: []vp.DiskSpec{{SourcePath: vol.Path}}})
	if got := pr.own(impID, "reading the VM on the imported disk"); len(got.Disks) != 1 || !strings.EqualFold(got.Disks[0].Path, vol.Path) {
		t.Errorf("VM on the imported disk: %+v", got.Disks)
	}
	pr.own(impID, "delete")
	if _, err := p.DeleteVM(ctx, impID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, vol2.Path); err != nil {
		t.Errorf("DeleteVolume(%s): %v", vol2.Path, err)
	}

	// --- imports that must fail and leave no file ---
	countFiles := func() int {
		es, _ := os.ReadDir(pr.dir)
		return len(es)
	}
	base := countFiles()
	if base != len(filesBefore) {
		t.Errorf("the storage directory has %d files, %d before the imports", base, len(filesBefore))
	}
	garbage := bytes.Repeat([]byte("not a disk "), 4096)
	bad := []struct {
		why  string
		spec vp.DiskImportSpec
		data []byte
		want error
	}{
		{"short stream", vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-short", Format: vp.DiskVHDX, SizeBytes: int64(len(d1)) + 10}, d1, nil},
		{"long stream", vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-long", Format: vp.DiskVHDX, SizeBytes: int64(len(d1)) - 10}, d1, nil},
		{"not a disk image", vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-garbage", Format: vp.DiskVHDX, SizeBytes: int64(len(garbage))}, garbage, vp.ErrInvalidSpec},
		{"no size", vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-nosize", Format: vp.DiskVHDX}, d1, vp.ErrInvalidSpec},
		{"qcow2", vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-qcow", Format: vp.DiskQcow2, SizeBytes: int64(len(d1))}, d1, vp.ErrInvalidSpec},
		{"storage outside the roots", vp.DiskImportSpec{StorageID: `C:\Windows\Temp`, Name: pr.prefix + "-out", Format: vp.DiskVHDX, SizeBytes: int64(len(d1))}, d1, vp.ErrInvalidSpec},
	}
	for _, b := range bad {
		v, err := p.ImportDisk(ctx, b.spec, bytes.NewReader(b.data))
		if err == nil || v != nil || (b.want != nil && !errors.Is(err, b.want)) {
			t.Errorf("ImportDisk(%s) = %+v, %v; want an error (%v) and no volume", b.why, v, err, b.want)
		}
		if n := countFiles(); n != base {
			t.Errorf("ImportDisk(%s) left a file behind (%d files, %d before)", b.why, n, base)
		}
	}
	if fileExists(`C:\Windows\Temp\` + pr.prefix + `-out.vhdx`) {
		t.Errorf("ImportDisk wrote outside the storage directories")
		_ = os.Remove(`C:\Windows\Temp\` + pr.prefix + `-out.vhdx`)
	}

	// --- a disk with a checkpoint exports as ONE complete image ---
	pr.own(vmID, "checkpoint")
	if _, err := p.Snapshot(ctx, vmID, vp.SnapshotOptions{Name: "proof-export"}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	chained := pr.own(vmID, "reading the disks after the checkpoint")
	if winExt(chained.Disks[0].Path) != ".avhdx" {
		t.Fatalf("after a checkpoint the attached image should be an .avhdx, got %s", chained.Disks[0].Path)
	}
	flat, _ := export(chained.Disks[0].ID)
	if es, _ := os.ReadDir(winDir(chained.Disks[0].Path)); len(es) > 0 {
		for _, e := range es {
			if strings.HasPrefix(e.Name(), "unihv-export-") {
				t.Errorf("the temporary export image %s was not removed", e.Name())
			}
		}
	}
	flatVol, err := p.ImportDisk(ctx, vp.DiskImportSpec{StorageID: pr.dir, Name: pr.prefix + "-flat", Format: vp.DiskVHDX, SizeBytes: int64(len(flat))}, bytes.NewReader(flat))
	if err != nil {
		t.Fatalf("the flattened export is not a valid image: %v", err)
	}
	if d := psReadVHD(t, flatVol.Path); d.VhdType != "Dynamic" || d.ParentPath != "" || d.Size != 1<<30 {
		t.Errorf("Get-VHD of the flattened export: %+v; want a standalone 1 GB disk", d)
	}
	if _, err := p.DeleteVolume(ctx, pr.dir, flatVol.Path); err != nil {
		t.Errorf("DeleteVolume(%s): %v", flatVol.Path, err)
	}
	snaps, err := p.ListSnapshots(ctx, vmID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("ListSnapshots = %+v, %v; want the one test checkpoint", snaps, err)
	}

	// --- a RUNNING VM exports through a temporary checkpoint, which is removed again ---
	pr.startOrSkip(vmID)
	rc, info, err := p.ExportVM(ctx, vmID, vp.DiskVHDX)
	if err != nil {
		t.Errorf("ExportVM(running): %v", err)
	} else {
		head := make([]byte, 8)
		_, rerr := io.ReadFull(rc, head)
		n, _ := io.Copy(io.Discard, rc)
		if cerr := rc.Close(); cerr != nil {
			t.Errorf("closing the export: %v", cerr)
		}
		if rerr != nil || string(head) != "vhdxfile" || n+8 != info.SizeBytes || info.DiskCount != 2 {
			t.Errorf("ExportVM(running): head=%q read=%d info=%+v err=%v", head, n+8, info, rerr)
		}
	}
	pr.wantState(vmID, vp.StateRunning)
	if after, err := p.ListSnapshots(ctx, vmID); err != nil || len(after) != 1 || after[0].ID != snaps[0].ID {
		t.Errorf("checkpoints after exporting the running VM = %+v, %v; want only the test's own checkpoint", after, err)
	}
	pr.powerOff(vmID)
	pr.own(vmID, "delete the checkpoint")
	if _, err := p.DeleteSnapshot(ctx, vmID, snaps[0].ID); err != nil {
		t.Errorf("DeleteSnapshot: %v", err)
	}
}

// TestHyperVLiveWRITE_MigrateStorage: a VM's disk moves to another directory.
func TestHyperVLiveWRITE_MigrateStorage(t *testing.T) {
	pr := liveWriteUnproven(t)
	p, ctx := pr.p, t.Context()
	name := pr.prefix + "-mig"
	vmID := pr.proofVM(vp.VMSpec{Name: name, Firmware: vp.FirmwareUEFI, Disks: []vp.DiskSpec{{CapacityGB: 1}}})
	vm := pr.own(vmID, "reading the disk")
	oldPath := vm.Disks[0].Path
	target := pr.dir + `\moved`
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sum := func(path string) [32]byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		return sha256.Sum256(b)
	}
	before := sum(oldPath)

	for why, tgt := range map[string]string{"the directory it is in": pr.dir, "outside the storage roots": `C:\Windows\Temp`, "empty": ""} {
		if _, err := p.MigrateStorage(ctx, vmID, vm.Disks[0].ID, tgt); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("MigrateStorage(%s) = %v, want ErrInvalidSpec", why, err)
		}
	}
	if _, err := p.MigrateStorage(ctx, vmID, vmID+"-disk-3", target); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("MigrateStorage(unknown disk) = %v, want ErrNotFound", err)
	}
	if got := pr.own(vmID, "checking nothing moved"); got.Disks[0].Path != oldPath || !fileExists(oldPath) {
		t.Fatalf("a refused migration moved the disk: %+v", got.Disks)
	}

	pr.own(vmID, "MigrateStorage")
	if _, err := p.MigrateStorage(ctx, vmID, vm.Disks[0].ID, target); err != nil {
		t.Fatalf("MigrateStorage: %v", err)
	}
	moved := pr.own(vmID, "reading the disk after the move")
	newPath := moved.Disks[0].Path
	cleanTarget, _ := winClean(target)
	cleanNew, _ := winClean(newPath)
	if !winPathWithin(cleanTarget, cleanNew) || !fileExists(newPath) {
		t.Fatalf("after the move the disk is at %s, want it inside %s", newPath, target)
	}
	if fileExists(oldPath) {
		t.Errorf("the old disk file %s is still there", oldPath)
	}
	if w := psReadVM(t, name); len(w.Disks) != 1 || !strings.EqualFold(w.Disks[0], newPath) {
		t.Errorf("Get-VMHardDiskDrive after the move: %v, want %s", w.Disks, newPath)
	}
	if sum(newPath) != before {
		t.Errorf("the disk content changed during the move")
	}
	// A disk with a checkpoint is refused.
	pr.own(vmID, "checkpoint")
	if _, err := p.Snapshot(ctx, vmID, vp.SnapshotOptions{Name: "proof-mig"}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	chained := pr.own(vmID, "reading the disk after the checkpoint")
	if _, err := p.MigrateStorage(ctx, vmID, chained.Disks[0].ID, pr.dir); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("MigrateStorage(disk with a checkpoint) = %v, want ErrConflict", err)
	}
	snaps, err := p.ListSnapshots(ctx, vmID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("ListSnapshots: %+v, %v", snaps, err)
	}
	pr.own(vmID, "delete the checkpoint")
	if _, err := p.DeleteSnapshot(ctx, vmID, snaps[0].ID); err != nil {
		t.Errorf("DeleteSnapshot: %v", err)
	}
}

// TestHyperVLiveWRITE_Events: creating, starting, stopping and deleting a VM each
// arrive on the event stream.
func TestHyperVLiveWRITE_Events(t *testing.T) {
	pr := liveWriteUnproven(t)
	p := pr.p
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	// wait returns the first event of the given kind about vmID ("" = any VM).
	wait := func(kind vp.EventKind, vmID, contains string) (vp.Event, bool) {
		t.Helper()
		deadline := time.After(30 * time.Second)
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatalf("the event stream closed while waiting for %s", kind)
				}
				if ev.Kind == vp.EventAlert {
					t.Fatalf("the event stream failed: %s", ev.Message)
				}
				if ev.Kind == kind && (vmID == "" || strings.EqualFold(ev.EntityID, vmID)) && strings.Contains(ev.Message, contains) {
					return ev, true
				}
			case <-deadline:
				t.Errorf("no %s event (%q) for %s within 30 s", kind, contains, vmID)
				return vp.Event{}, false
			}
		}
	}
	name := pr.prefix + "-evt"
	vmID := pr.proofVM(vp.VMSpec{Name: name, Firmware: vp.FirmwareUEFI, MemoryMB: 256})
	if ev, ok := wait(vp.EventVMCreated, vmID, name); ok && ev.ProviderID != p.ID() {
		t.Errorf("creation event = %+v", ev)
	}
	pr.startOrSkip(vmID)
	wait(vp.EventVMStateChanged, vmID, "running")
	pr.powerOff(vmID)
	wait(vp.EventVMStateChanged, vmID, "stopped")
	pr.own(vmID, "delete")
	if _, err := p.DeleteVM(context.Background(), vmID, vp.DeleteOptions{DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	wait(vp.EventVMDeleted, vmID, name)
	cancel()
	closed := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		case <-closed:
			t.Fatal("the event stream was not closed after its context was cancelled")
		}
	}
}
