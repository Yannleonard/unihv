//go:build windows

package hyperv

// READ-ONLY on-host tests of the features added on top of the core provider: real
// metrics, guest information, hardware-option read-back, the recorded maintenance
// state, the WMI event subscription and the console endpoint. Gated on
// UNIHV_HYPERV_LIVE=1 like the other TestHyperVLiveRO_* tests. They only read: the
// provider's own reads, and — as an independent witness — read-only Hyper-V
// PowerShell cmdlets (Get-VM, Get-VMProcessor, Get-VMFirmware, Get-VMSecurity,
// Get-VMNetworkAdapter, Get-VMNetworkAdapterVlan).

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	ole "github.com/go-ole/go-ole"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// psJSON runs a READ-ONLY PowerShell script and decodes its JSON output.
func psJSON(t *testing.T, script string, out any) {
	t.Helper()
	for _, verb := range []string{"New-", "Set-", "Remove-", "Start-", "Stop-", "Add-", "Rename-", "Move-", "Export-", "Import-",
		"Checkpoint-", "Restore-", "Save-", "Suspend-", "Resume-", "Restart-", "Enable-", "Disable-", "Connect-", "Disconnect-", "Resize-", "Convert-", "Optimize-", "Merge-", "Mount-", "Dismount-"} {
		if strings.Contains(script, verb) {
			t.Fatalf("psJSON is for read-only cmdlets; the script contains %q", verb)
		}
	}
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		"$ErrorActionPreference='Stop'; [Console]::OutputEncoding=[Text.Encoding]::UTF8; "+script)
	raw, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("powershell: %v\n%s", err, ee.Stderr)
		}
		t.Fatalf("powershell: %v", err)
	}
	raw = []byte(strings.TrimPrefix(string(raw), string([]byte{0xef, 0xbb, 0xbf})))
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("powershell output is not JSON: %v\n%s", err, raw)
	}
}

func TestHyperVLiveRO_Capabilities(t *testing.T) {
	p := liveReadOnly(t)
	c := p.Capabilities()
	for name, bit := range map[string]vp.CapabilityMatrix{"metrics": vp.CapMetrics, "guest agent": vp.CapGuestAgent,
		"maintenance": vp.CapMaintenance, "events": vp.CapEvents, "console": vp.CapConsole} {
		if !c.Has(bit) {
			t.Errorf("the live provider does not advertise %s", name)
		}
	}
	// Not advertised until their on-host write tests have passed, and never migrate.
	for name, bit := range map[string]vp.CapabilityMatrix{"clone": vp.CapClone, "migrate": vp.CapMigrate, "hot-plug": vp.CapHotPlug,
		"disk resize": vp.CapDiskResize, "templates": vp.CapTemplates, "resource control": vp.CapResourceControl,
		"storage migrate": vp.CapStorageMigrate, "disk import": vp.CapDiskImport, "disk export": vp.CapDiskExport} {
		if c.Has(bit) {
			t.Errorf("the live provider advertises %s, which is not proven on a host", name)
		}
	}
	if liveFullCaps&liveUnprovenCaps != 0 {
		t.Errorf("liveFullCaps and liveUnprovenCaps overlap: %b", liveFullCaps&liveUnprovenCaps)
	}
	// Without the capability the operations are refused before anything is read.
	ctx := t.Context()
	if _, err := p.Clone(ctx, "00000000-0000-4000-8000-000000000000", vp.CloneSpec{Name: "x"}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("Clone = %v, want ErrUnsupported", err)
	}
	if _, err := p.MarkTemplate(ctx, "x", true); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("MarkTemplate = %v, want ErrUnsupported", err)
	}
	if _, err := p.ImportDisk(ctx, vp.DiskImportSpec{Format: vp.DiskVHDX, SizeBytes: 1}, strings.NewReader("x")); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("ImportDisk = %v, want ErrUnsupported", err)
	}
	if _, err := p.MigrateVM(ctx, "x", "y", vp.MigrateOptions{}); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("MigrateVM = %v, want ErrUnsupported", err)
	}
}

// TestHyperVLiveRO_Metrics: real figures for every VM and for the host; a VM that is
// not running has no sample; memory is checked against Get-VM.
func TestHyperVLiveRO_Metrics(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	var ps []struct {
		Id             string
		MemoryAssigned int64
		MemoryDemand   int64
		MemoryMaximum  int64
		MemoryStartup  int64
		Dynamic        bool
	}
	psJSON(t, `ConvertTo-Json -Compress @(Get-VM | ForEach-Object { @{Id=$_.Id.Guid; MemoryAssigned=$_.MemoryAssigned; MemoryDemand=$_.MemoryDemand; MemoryMaximum=$_.MemoryMaximum; MemoryStartup=$_.MemoryStartup; Dynamic=$_.DynamicMemoryEnabled} })`, &ps)
	witness := map[string]int{}
	for i, v := range ps {
		witness[strings.ToUpper(v.Id)] = i
	}
	running := 0
	for _, v := range vms {
		s1, err := p.GetMetrics(ctx, v.ID, vp.MetricWindow{})
		if err != nil {
			t.Errorf("GetMetrics(%q): %v", v.Name, err)
			continue
		}
		if s1.EntityID != v.ID {
			t.Errorf("%q: series is for %q", v.Name, s1.EntityID)
		}
		if v.State != vp.StateRunning {
			if len(s1.Samples) != 0 {
				t.Errorf("%q is %s but has %d metric sample(s): %+v", v.Name, v.State, len(s1.Samples), s1.Samples)
			}
			continue
		}
		if len(s1.Samples) != 1 {
			t.Errorf("%q is running but has %d samples", v.Name, len(s1.Samples))
			continue
		}
		running++
		a := s1.Samples[0]
		t.Logf("%q: cpu=%.0f%% mem=%d/%d MiB net rx/tx=%d/%d disk r/w=%d/%d", v.Name, a.CPUPercent,
			a.MemUsageBytes>>20, a.MemLimitBytes>>20, a.NetRxBytes, a.NetTxBytes, a.DiskReadBytes, a.DiskWriteBytes)
		if a.CPUPercent < 0 || a.CPUPercent > 100 || a.MemUsageBytes == 0 || a.MemLimitBytes == 0 || time.Since(a.Timestamp) > time.Minute {
			t.Errorf("%q: implausible sample %+v", v.Name, a)
		}
		if len(v.Disks) > 0 && a.DiskReadBytes == 0 {
			t.Errorf("%q runs from %d disk(s) but has read 0 bytes: the storage counters were not matched", v.Name, len(v.Disks))
		}
		if i, ok := witness[strings.ToUpper(v.ID)]; !ok {
			t.Errorf("%q: Get-VM does not know this VM", v.Name)
		} else {
			w := ps[i]
			limit := w.MemoryStartup
			if w.Dynamic {
				limit = w.MemoryMaximum
			}
			if limit < w.MemoryAssigned {
				limit = w.MemoryAssigned
			}
			if int64(a.MemLimitBytes) != limit {
				t.Errorf("%q: memory limit %d, Get-VM says %d", v.Name, a.MemLimitBytes, limit)
			}
			// Demand moves between the two reads: accept 30 %, or the assigned memory
			// when the guest reports no demand.
			want := w.MemoryDemand
			if want == 0 {
				want = w.MemoryAssigned
			}
			if diff := float64(int64(a.MemUsageBytes)-want) / float64(want); diff > 0.3 || diff < -0.3 {
				t.Errorf("%q: memory usage %d MiB, Get-VM demand %d MiB (assigned %d MiB)", v.Name, a.MemUsageBytes>>20, w.MemoryDemand>>20, w.MemoryAssigned>>20)
			}
		}
		// Counters are cumulative: a second read is never lower.
		s2, err := p.GetMetrics(ctx, v.ID, vp.MetricWindow{})
		if err != nil || len(s2.Samples) != 1 {
			t.Errorf("%q: second read: %v (%d samples)", v.Name, err, len(s2.Samples))
			continue
		}
		b := s2.Samples[0]
		if b.NetRxBytes < a.NetRxBytes || b.NetTxBytes < a.NetTxBytes || b.DiskReadBytes < a.DiskReadBytes || b.DiskWriteBytes < a.DiskWriteBytes {
			t.Errorf("%q: counters went backwards: %+v then %+v", v.Name, a, b)
		}
	}
	t.Logf("%d running VM(s) measured", running)

	hosts, err := p.ListHosts(ctx)
	if err != nil || len(hosts) != 1 {
		t.Fatalf("ListHosts: %+v, %v", hosts, err)
	}
	hs, err := p.GetMetrics(ctx, hosts[0].ID, vp.MetricWindow{})
	if err != nil || len(hs.Samples) != 1 {
		t.Fatalf("host metrics: %+v, %v", hs, err)
	}
	h := hs.Samples[0]
	t.Logf("host: cpu=%.0f%% mem=%d/%d MiB net rx/tx=%d/%d disk r/w=%d/%d", h.CPUPercent, h.MemUsageBytes>>20, h.MemLimitBytes>>20,
		h.NetRxBytes, h.NetTxBytes, h.DiskReadBytes, h.DiskWriteBytes)
	if h.CPUPercent < 0 || h.CPUPercent > 100 || h.MemUsageBytes == 0 || h.MemUsageBytes > h.MemLimitBytes {
		t.Errorf("implausible host sample %+v", h)
	}
	if d := int64(h.MemLimitBytes>>20) - hosts[0].MemoryMB; d > 1024 || d < -1024 {
		t.Errorf("host memory limit %d MiB, ListHosts says %d MB", h.MemLimitBytes>>20, hosts[0].MemoryMB)
	}
	if h.DiskReadBytes == 0 || h.DiskWriteBytes == 0 || h.NetRxBytes == 0 {
		t.Errorf("host disk / network counters not read: %+v", h)
	}
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "nope", ""} {
		if s, err := p.GetMetrics(ctx, id, vp.MetricWindow{}); !errors.Is(err, vp.ErrNotFound) {
			t.Errorf("GetMetrics(%q) = %+v, %v; want ErrNotFound", id, s, err)
		}
	}
}

// TestHyperVLiveRO_GuestInfo: what the integration services report, checked against
// Get-VMNetworkAdapter; nothing for a VM that is off.
func TestHyperVLiveRO_GuestInfo(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	var ps []struct {
		Id  string
		IPs []string
	}
	psJSON(t, `ConvertTo-Json -Compress -Depth 4 @(Get-VM | ForEach-Object { @{Id=$_.Id.Guid; IPs=@($_.NetworkAdapters | ForEach-Object { $_.IPAddresses } | Where-Object { $_ })} })`, &ps)
	witness := map[string][]string{}
	for _, v := range ps {
		witness[strings.ToUpper(v.Id)] = v.IPs
	}
	connected := 0
	for _, v := range vms {
		gi, err := p.GuestInfo(ctx, v.ID)
		if err != nil {
			t.Errorf("GuestInfo(%q): %v", v.Name, err)
			continue
		}
		t.Logf("%q (%s): connected=%v host=%q os=%q ips=%v note=%q", v.Name, v.State, gi.AgentConnected, gi.Hostname, gi.OS, gi.IPAddresses, gi.Note)
		if v.State != vp.StateRunning {
			if gi.AgentConnected || gi.Hostname != "" || gi.OS != "" || len(gi.IPAddresses) != 0 || gi.Note == "" {
				t.Errorf("%q is %s but GuestInfo = %+v", v.Name, v.State, gi)
			}
			if v.GuestOS != "" || len(v.IPAddresses) != 0 {
				t.Errorf("%q is %s but the inventory shows guest data: os=%q ips=%v", v.Name, v.State, v.GuestOS, v.IPAddresses)
			}
			continue
		}
		have := map[string]bool{}
		for _, ip := range gi.IPAddresses {
			have[strings.ToLower(ip)] = true
			if net.ParseIP(ip) == nil || net.ParseIP(ip).IsLoopback() {
				t.Errorf("%q: %q is not a usable guest address", v.Name, ip)
			}
		}
		for _, ip := range witness[strings.ToUpper(v.ID)] {
			if !have[strings.ToLower(ip)] {
				t.Errorf("%q: Get-VMNetworkAdapter reports %s, GuestInfo does not (%v)", v.Name, ip, gi.IPAddresses)
			}
		}
		if gi.AgentConnected {
			connected++
			if gi.OS == "" || gi.Hostname == "" || !strings.Contains(gi.Note, "KVP=ok") {
				t.Errorf("%q: connected but OS / host name / service state missing: %+v", v.Name, gi)
			}
			// The inventory carries the same guest data.
			if v.GuestOS != gi.OS || len(v.IPAddresses) != len(gi.IPAddresses) {
				t.Errorf("%q: inventory os=%q ips=%v, GuestInfo os=%q ips=%v", v.Name, v.GuestOS, v.IPAddresses, gi.OS, gi.IPAddresses)
			}
		} else if gi.Hostname != "" || gi.OS != "" {
			t.Errorf("%q: not connected but has guest data: %+v", v.Name, gi)
		}
	}
	t.Logf("%d guest(s) reporting", connected)
	if _, err := p.GuestInfo(ctx, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("GuestInfo(unknown) = %v, want ErrNotFound", err)
	}
}

// TestHyperVLiveRO_OptionsReadBack: the hardware options the provider reads from WMI
// are what the Hyper-V PowerShell cmdlets report for every VM of the host.
func TestHyperVLiveRO_OptionsReadBack(t *testing.T) {
	p := liveReadOnly(t)
	be, _ := p.live()
	type psNIC struct {
		Mac                 string
		Spoof, Dhcp, Router string
		VlanMode            string
		Vlan                int
		MaxBandwidth        int64
		Static              bool
	}
	var ps []struct {
		Id, Name                        string
		Generation                      int
		Dynamic                         bool
		MinMB, MaxMB, StartupMB         int64
		Buffer, Priority                int
		AutoStart, AutoStop, Checkpoint string
		AutoStartDelay                  int
		Notes                           string
		Nested                          bool
		Reserve, Maximum, Weight        int
		SecureBoot, SecureBootTemplate  string
		Tpm                             bool
		NICs                            []psNIC
	}
	psJSON(t, `ConvertTo-Json -Compress -Depth 5 @(Get-VM | ForEach-Object {
  $vm=$_; $cpu=Get-VMProcessor -VM $vm; $mem=Get-VMMemory -VM $vm
  $fw=$null; $tpm=$false
  if ($vm.Generation -eq 2) { $fw=Get-VMFirmware -VM $vm; $tpm=(Get-VMSecurity -VM $vm).TpmEnabled }
  @{ Id=$vm.Id.Guid; Name=$vm.Name; Generation=$vm.Generation; Dynamic=$vm.DynamicMemoryEnabled
     MinMB=[int64]($vm.MemoryMinimum/1MB); MaxMB=[int64]($vm.MemoryMaximum/1MB); StartupMB=[int64]($vm.MemoryStartup/1MB)
     Buffer=$mem.Buffer; Priority=$mem.Priority
     AutoStart="$($vm.AutomaticStartAction)"; AutoStop="$($vm.AutomaticStopAction)"; Checkpoint="$($vm.CheckpointType)"
     AutoStartDelay=$vm.AutomaticStartDelay; Notes="$($vm.Notes)"
     Nested=$cpu.ExposeVirtualizationExtensions; Reserve=$cpu.Reserve; Maximum=$cpu.Maximum; Weight=$cpu.RelativeWeight
     SecureBoot="$($fw.SecureBoot)"; SecureBootTemplate="$($fw.SecureBootTemplate)"; Tpm=$tpm
     NICs=@(Get-VMNetworkAdapter -VM $vm | ForEach-Object { $v=Get-VMNetworkAdapterVlan -VMNetworkAdapter $_
        @{ Mac=$_.MacAddress; Spoof="$($_.MacAddressSpoofing)"; Dhcp="$($_.DhcpGuard)"; Router="$($_.RouterGuard)"
           VlanMode="$($v.OperationMode)"; Vlan=$v.AccessVlanId; MaxBandwidth=[int64]$_.BandwidthSetting.MaximumBandwidth; Static=(-not $_.DynamicMacAddressEnabled) } }) } })`, &ps)
	if len(ps) == 0 {
		t.Fatal("Get-VM returned no VM")
	}
	autoStart := map[string]string{"Nothing": "nothing", "StartIfRunning": "startIfRunning", "Start": "start"}
	autoStop := map[string]string{"TurnOff": "turnOff", "Save": "save", "ShutDown": "shutdown"}
	checkpoint := map[string]string{"Disabled": "disabled", "Production": "production", "ProductionOnly": "productionOnly", "Standard": "standard"}
	str := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	for _, w := range ps {
		vm, err := be.getVM(strings.ToUpper(w.Id))
		if err != nil {
			t.Errorf("getVM(%s %q): %v", w.Id, w.Name, err)
			continue
		}
		o := vm.Opts
		t.Logf("%q: %v", w.Name, surfacedLabels(vm))
		bad := func(what string, got, want any) {
			t.Errorf("%q: %s read as %v, PowerShell says %v", w.Name, what, got, want)
		}
		if vm.Generation != w.Generation {
			bad("generation", vm.Generation, w.Generation)
		}
		if o.DynamicMemory == nil || *o.DynamicMemory != w.Dynamic || vm.Mem.Dynamic != w.Dynamic {
			bad("dynamic memory", vm.Mem.Dynamic, w.Dynamic)
		}
		if vm.Mem.StartupMB != w.StartupMB || vm.MemoryMB != w.StartupMB {
			bad("startup memory", vm.Mem.StartupMB, w.StartupMB)
		}
		if w.Dynamic {
			if vm.Mem.MinMB != w.MinMB || vm.Mem.MaxMB != w.MaxMB || o.MemMinMB == nil || *o.MemMinMB != w.MinMB || o.MemMaxMB == nil || *o.MemMaxMB != w.MaxMB {
				bad("memory minimum / maximum", []int64{vm.Mem.MinMB, vm.Mem.MaxMB}, []int64{w.MinMB, w.MaxMB})
			}
			if o.MemBufferPercent == nil || *o.MemBufferPercent != w.Buffer {
				bad("memory buffer", vm.Mem.Buffer, w.Buffer)
			}
		} else if o.MemMinMB != nil || o.MemMaxMB != nil {
			bad("memory minimum / maximum on static memory", "set", "not applicable")
		}
		if o.MemPriority == nil || *o.MemPriority != w.Priority {
			bad("memory priority", vm.Mem.Weight/100, w.Priority)
		}
		if str(o.AutoStart) != autoStart[w.AutoStart] {
			bad("automatic start action", str(o.AutoStart), w.AutoStart)
		}
		if str(o.AutoStop) != autoStop[w.AutoStop] {
			bad("automatic stop action", str(o.AutoStop), w.AutoStop)
		}
		if str(o.CheckpointType) != checkpoint[w.Checkpoint] {
			bad("checkpoint type", str(o.CheckpointType), w.Checkpoint)
		}
		if o.AutoStartDelaySec == nil || *o.AutoStartDelaySec != w.AutoStartDelay {
			bad("automatic start delay", o.AutoStartDelaySec, w.AutoStartDelay)
		}
		if o.NestedVirt == nil || *o.NestedVirt != w.Nested {
			bad("nested virtualization", o.NestedVirt, w.Nested)
		}
		if o.CPUReservePercent == nil || *o.CPUReservePercent != w.Reserve || o.CPULimitPercent == nil || *o.CPULimitPercent != w.Maximum ||
			o.CPUWeight == nil || *o.CPUWeight != w.Weight {
			bad("CPU reserve / maximum / weight", surfacedLabels(vm), []int{w.Reserve, w.Maximum, w.Weight})
		}
		// Notes: the administrator's text plus our metadata line is what Hyper-V stores.
		if enc, _ := encodeNotes(str(o.Notes), vm.Meta); strings.TrimSpace(enc) != strings.TrimSpace(strings.ReplaceAll(w.Notes, "\r\n", "\n")) {
			bad("notes", enc, w.Notes)
		}
		if w.Generation == 2 {
			if o.SecureBoot == nil || *o.SecureBoot != (w.SecureBoot == "On") {
				bad("secure boot", o.SecureBoot, w.SecureBoot)
			}
			if w.SecureBootTemplate != "" && str(o.SecureBootTemplate) != w.SecureBootTemplate {
				bad("secure boot template", str(o.SecureBootTemplate), w.SecureBootTemplate)
			}
			if o.TPM == nil || *o.TPM != w.Tpm {
				bad("vTPM", o.TPM, w.Tpm)
			}
			if len(o.BootOrder) == 0 {
				bad("boot order", o.BootOrder, "at least one entry")
			}
		} else if o.SecureBoot != nil || o.TPM != nil {
			bad("secure boot / vTPM on generation 1", "set", "not applicable")
		}
		for _, k := range o.BootOrder {
			if _, ok := bootKinds[k]; !ok || k == "" {
				bad("boot entry", k, "a known device kind")
			}
		}
		if len(vm.NICs) != len(w.NICs) {
			bad("adapter count", len(vm.NICs), len(w.NICs))
			continue
		}
		byMAC := map[string]psNIC{}
		for _, n := range w.NICs {
			byMAC[strings.ToUpper(n.Mac)] = n
		}
		for _, n := range vm.NICs {
			wn, ok := byMAC[strings.ReplaceAll(n.MAC, ":", "")]
			if !ok {
				bad("adapter MAC", n.MAC, w.NICs)
				continue
			}
			no := o.NICs[n.Index]
			if no == nil || no.VLAN == nil || no.MacSpoofing == nil || no.DHCPGuard == nil || no.RouterGuard == nil || no.BandwidthMaxMbps == nil {
				bad("adapter options", no, "all read")
				continue
			}
			wantVLAN := 0
			if wn.VlanMode == "Access" {
				wantVLAN = wn.Vlan
			}
			if *no.VLAN != wantVLAN || n.VLAN != wantVLAN {
				bad("adapter VLAN", *no.VLAN, wantVLAN)
			}
			if *no.MacSpoofing != (wn.Spoof == "On") || *no.DHCPGuard != (wn.Dhcp == "On") || *no.RouterGuard != (wn.Router == "On") {
				bad("adapter MAC spoofing / DHCP guard / router guard", []bool{*no.MacSpoofing, *no.DHCPGuard, *no.RouterGuard}, []string{wn.Spoof, wn.Dhcp, wn.Router})
			}
			if *no.BandwidthMaxMbps != wn.MaxBandwidth/1000000 {
				bad("adapter bandwidth limit (Mbps)", *no.BandwidthMaxMbps, wn.MaxBandwidth/1000000)
			}
			if n.StaticMAC != wn.Static {
				bad("adapter static MAC", n.StaticMAC, wn.Static)
			}
		}
		for _, d := range vm.Disks {
			if d.Bus != "scsi" && d.Bus != "ide" {
				bad("disk bus of "+d.Path, d.Bus, "scsi or ide")
			}
			if vm.Generation == 2 && d.Bus != "scsi" {
				bad("disk bus of a generation-2 VM", d.Bus, "scsi")
			}
		}
		// The surfaced labels parse back as options (minus the read-only ones).
		in := map[string]string{}
		for k, v := range surfacedLabels(vm) {
			if isOptionKey(k) && k != optGeneration && !strings.HasSuffix(k, "."+optNICStaticMAC) {
				in[k] = v
			}
		}
		if _, _, err := splitLabels(in); err != nil {
			t.Errorf("%q: the surfaced option labels do not parse back: %v", w.Name, err)
		}
	}
}

// TestHyperVLiveRO_Maintenance: the recorded maintenance state. Nothing on the host
// changes: the state lives in the provider.
func TestHyperVLiveRO_Maintenance(t *testing.T) {
	p := liveReadOnly(t)
	be, _ := p.live()
	ctx := t.Context()
	hosts, err := p.ListHosts(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].State != vp.NodeUp {
		t.Fatalf("ListHosts: %+v, %v", hosts, err)
	}
	host := hosts[0].ID
	state := func() vp.NodeStateKind {
		ns, err := p.NodeState(ctx, host)
		if err != nil {
			t.Fatalf("NodeState: %v", err)
		}
		hs, err := p.ListHosts(ctx)
		if err != nil || hs[0].State != ns.State {
			t.Fatalf("ListHosts state %+v differs from NodeState %s (%v)", hs, ns.State, err)
		}
		return ns.State
	}
	if _, err := p.EnterMaintenance(ctx, "not-this-host", false); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("EnterMaintenance(unknown host) = %v, want ErrNotFound", err)
	}
	if err := be.maintenanceError("starting a VM"); err != nil {
		t.Errorf("a host that is not in maintenance refuses work: %v", err)
	}
	// Evacuation: this host has running VMs and no second node.
	running, err := p.ListVMs(ctx, vp.ListOptions{State: vp.StateRunning})
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(running) > 0 {
		if task, err := p.EnterMaintenance(ctx, host, true); !errors.Is(err, vp.ErrConflict) || task != nil {
			t.Errorf("EnterMaintenance(evacuate) with %d running VM(s) = %+v, %v; want ErrConflict", len(running), task, err)
		}
		if state() != vp.NodeUp {
			t.Errorf("a refused evacuation still put the host in maintenance")
		}
	} else {
		t.Log("no running VM: the refusal of an evacuation could not be exercised")
	}
	task, err := p.EnterMaintenance(ctx, host, false)
	if err != nil || task.State != vp.TaskSucceeded || task.Message == "" {
		t.Fatalf("EnterMaintenance = %+v, %v", task, err)
	}
	if state() != vp.NodeMaintenance {
		t.Errorf("host state after EnterMaintenance = %s", state())
	}
	if err := be.maintenanceError("starting a VM"); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("a host in maintenance must refuse to start / create VMs, got %v", err)
	}
	// The VMs are untouched by the maintenance state.
	still, err := p.ListVMs(ctx, vp.ListOptions{State: vp.StateRunning})
	if err != nil || len(still) != len(running) {
		t.Errorf("running VMs changed while entering maintenance: %d -> %d (%v)", len(running), len(still), err)
	}
	if _, err := p.ExitMaintenance(ctx, host); err != nil {
		t.Fatalf("ExitMaintenance: %v", err)
	}
	if state() != vp.NodeUp || be.maintenanceError("x") != nil {
		t.Errorf("host state after ExitMaintenance = %s", state())
	}
	if _, err := p.ExitMaintenance(ctx, host); err != nil {
		t.Errorf("ExitMaintenance must be idempotent: %v", err)
	}
}

// TestHyperVLiveRO_Events: the WMI event machinery. The delivery path (subscription,
// NextEvent, embedded TargetInstance / PreviousInstance) is exercised with an event
// that needs no change on the host — the clock of root\cimv2 — and the VM stream is
// then established, watched for a few seconds and cancelled.
func TestHyperVLiveRO_Events(t *testing.T) {
	p := liveReadOnly(t)
	be, _ := p.live()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	got := make(chan wmiEvent, 16)
	finished := make(chan struct{})
	err := be.subscribe(ctx, func(c *wmiConn) *ole.IDispatch { return c.cim },
		"SELECT * FROM __InstanceModificationEvent WITHIN 1 WHERE TargetInstance ISA 'Win32_LocalTime'",
		[]string{"Second", "Year"},
		func(evs []wmiEvent, err error) bool {
			if err != nil {
				t.Errorf("clock subscription failed: %v", err)
			}
			for _, e := range evs {
				select {
				case got <- e:
				default:
				}
			}
			return true
		}, func() { close(finished) })
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	select {
	case e := <-got:
		t.Logf("clock event: class=%s second %s -> %s", e.Class, e.Previous["Second"], e.Target["Second"])
		if e.Class != "__InstanceModificationEvent" {
			t.Errorf("event class not read: %+v", e)
		}
		if y, err := strconv.Atoi(e.Target["Year"]); err != nil || y < 2024 {
			t.Errorf("TargetInstance.Year = %q", e.Target["Year"])
		}
		if _, err := strconv.Atoi(e.Target["Second"]); err != nil {
			t.Errorf("TargetInstance not read: %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Error("no clock event within 10 s: the subscription delivers nothing")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Error("the subscription did not end after its context was cancelled")
	}

	// The VM event stream: established, quiet or reporting real changes, closed on cancel.
	sctx, scancel := context.WithCancel(t.Context())
	ch, err := p.StreamEvents(sctx)
	if err != nil {
		scancel()
		t.Fatalf("StreamEvents: %v", err)
	}
	deadline := time.After(4 * time.Second)
watch:
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("the event stream closed by itself")
			}
			t.Logf("VM event while watching: %s %s %q", ev.Kind, ev.EntityID, ev.Message)
			if ev.Kind == vp.EventAlert {
				t.Errorf("the event stream reported a failure: %s", ev.Message)
			} else if !isGUID(ev.EntityID) || ev.ProviderID != p.ID() {
				t.Errorf("malformed VM event %+v", ev)
			}
		case <-deadline:
			break watch
		}
	}
	scancel()
	closed := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				// A bad query is reported by StreamEvents itself, not by a silent stream.
				if _, err := be.subscribeErr(t.Context()); err == nil {
					t.Error("a subscription to a class that does not exist returned no error")
				}
				return
			}
		case <-closed:
			t.Fatal("the event stream was not closed after its context was cancelled")
		}
	}
}

// subscribeErr tries a subscription that cannot work.
func (l *liveBackend) subscribeErr(ctx context.Context) (struct{}, error) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return struct{}{}, l.subscribe(cctx, func(c *wmiConn) *ole.IDispatch { return c.svc },
		"SELECT * FROM __InstanceModificationEvent WITHIN 1 WHERE TargetInstance ISA 'Msvm_NoSuchClass'", nil,
		func([]wmiEvent, error) bool { return true }, func() {})
}

// TestHyperVLiveRO_Console: the console endpoint is the host's VMConnect port, is
// reachable, and carries no credential.
func TestHyperVLiveRO_Console(t *testing.T) {
	p := liveReadOnly(t)
	ctx := t.Context()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil || len(vms) == 0 {
		t.Fatalf("ListVMs: %d, %v", len(vms), err)
	}
	hostName, _ := os.Hostname()
	for _, v := range vms {
		ep, err := p.Console(ctx, v.ID)
		if err != nil {
			t.Errorf("Console(%q): %v", v.Name, err)
			continue
		}
		if ep.Kind != vp.ConsoleRDP || ep.Port != 2179 || !strings.EqualFold(ep.Host, hostName) {
			t.Errorf("Console(%q) = %+v; want RDP on %s:2179", v.Name, ep, hostName)
		}
		if ep.Password != "" || ep.Path != "" || ep.TLSPort != 0 {
			t.Errorf("Console(%q) carries data WMI does not issue: %+v", v.Name, ep)
		}
	}
	// The port is the one the Hyper-V management service listens on.
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(hostName, "2179"), 5*time.Second)
	if err != nil {
		t.Errorf("the console port %s:2179 does not accept connections: %v", hostName, err)
	} else {
		_ = conn.Close()
	}
	if _, err := p.Console(ctx, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("Console(unknown) = %v, want ErrNotFound", err)
	}
}
