//go:build windows

// modeled on server/internal/vprovider/kvm/live_metrics.go + esxi/live_vsphere_metrics.go
//
// live_windows_metrics.go is the REAL per-VM / per-host metrics + event-stream
// implementation for the live Hyper-V WMI backend. It is compiled ONLY on Windows
// (//go:build windows) like the rest of the live backend, because it queries the
// real Hyper-V performance counters via WMI (root\cimv2 Win32_PerfFormattedData_HyperV_*)
// using go-ole COM — the same transport live_windows.go uses for root\virtualization\v2.
//
// The whole point: a STOPPED VM reports ZERO samples — no CPU%, no usage — a RUNNING
// VM reports REAL Hyper-V perf counters, and a counter that publishes NOTHING for the
// VM is an ERROR. NOTHING is fabricated, and in particular no field of a MetricSample
// is ever published at its Go zero value as if it had been read: a MetricSample carries
// no "unmeasured" marker, so a 0 in CPUPercent is indistinguishable from a measured 0%.
// Both metrics paths therefore carry explicit `measured` flags (see hostMetrics, which
// has had them since the alarm engine was found to be consuming unmeasured zeros).
//
// WMI classes queried (root\cimv2, FORMATTED perf data — pre-computed values, so no
// raw-counter delta math is needed):
//
//	Win32_PerfFormattedData_HyperV_HyperV_Hypervisor_Virtual_Processor
//	    PercentGuestRunTime (0-100, per vCPU instance "<vm>:Hv V <n>")
//	Win32_PerfFormattedData_HyperV_HyperV_VM_Memory
//	    PhysicalMemory (bytes, instance Name == vm ElementName)
//	Win32_PerfFormattedData_HyperV_HyperV_Virtual_Storage_Device
//	    ReadBytesPersec / WriteBytesPersec (bytes/sec)
//	Win32_PerfFormattedData_HyperV_HyperV_Virtual_Network_Adapter
//	    BytesReceivedPersec / BytesSentPersec (bytes/sec)
//	host : Win32_PerfFormattedData_HvStats_HyperVHypervisorLogicalProcessor
//	    PercentTotalRunTime (_Total instance) + Win32_OperatingSystem
//	    (TotalVisibleMemorySize / FreePhysicalMemory, in KB)
//	events: Msvm_ComputerSystem EnabledState polling (real state transitions)
//
// UNVERIFIED (2026-08-09): the four per-VM class names above have NEVER been checked
// against a real Hyper-V host, and the capability audit reports them as nonexistent —
// note that the host path 40 lines further down uses a visibly different naming shape
// (..._HvStats_HyperVHypervisorLogicalProcessor) for the sibling counter. perfQuery
// returns nil for a class WMI does not know, which is why every one of those queries
// used to yield a silent zero. Correcting the list requires running
// `Get-CimClass -Namespace root\cimv2 -ClassName Win32_PerfFormattedData_*HyperV*` on
// the reference host and freezing the real names here; that measurement is scheduled in
// docs/PLAN-LIVRAISON-2026-08-09.md wave V2 and is deliberately NOT guessed here. Until
// it happens, the honest outcome of the VM path on a live host is very probably the
// error below rather than a sample — which is the point: an error degrades the Monitor
// tab, a fabricated zero arms and silences alarms (server/internal/api/alarms.go).
//
// NOTE on net/disk byte fields: Hyper-V perf counters expose throughput as
// bytes/sec (ReadBytesPersec / BytesReceivedPersec ...), not cumulative byte
// counters (libvirt's DomainBlockStats/DomainInterfaceStats are cumulative). To
// surface REAL hypervisor data in the contract's Net/Disk byte fields (which KVM
// fills with cumulative counters), the Hyper-V live backend stores the current
// throughput (bytes/sec). This is a REAL, measured value from the hypervisor (no
// unit conversion needed — the formatted counters already report bytes/sec); the
// semantic difference vs KVM's cumulative counters is documented here.
package hyperv

import (
	"context"
	"fmt"
	"strings"
	"time"

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// cimv2Namespace is the WMI namespace hosting the Hyper-V performance counters
// (Win32_PerfFormattedData_HyperV_* and Win32_OperatingSystem).
const cimv2Namespace = `root\cimv2`

// metrics serves REAL Hyper-V perf-counter metrics for a VM GUID or host id. It
// satisfies the metricsBackend seam (defined in provider.go) consumed by
// Provider.GetMetrics.
func (l *liveBackend) metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	// Host metrics path.
	if h, ok := l.getHost(entityID); ok {
		return l.hostMetrics(h)
	}
	// VM metrics path.
	vm, ok := l.getVM(entityID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	series := &vp.MetricSeries{EntityID: entityID}
	// Power-state gate: a non-running VM yields ZERO samples (no fabricated load).
	if normalizeState(vm.State) != vp.StateRunning {
		return series, nil
	}
	sample := vp.MetricSample{Timestamp: time.Now().UTC()}
	// MemLimitBytes = the VM's REAL configured memory (Msvm_MemorySettingData).
	if vm.MemoryMB > 0 {
		sample.MemLimitBytes = uint64(vm.MemoryMB) * (1 << 20)
	}

	vmName := strings.TrimSpace(vm.Name)
	cimOK := true
	// measured flags — the VM-path mirror of hostMetrics' cpuMeasured. A flag is raised
	// when a perf-counter INSTANCE belonging to this VM was actually found, not when its
	// value is non-zero: an adapter genuinely idling at 0 bytes/sec is a measurement, a
	// class WMI does not publish is not. Without them, perfQuery returning nil (unknown
	// class, ACL failure, counters disabled) produced a fully-zero sample that the API
	// serves as a reading and the alarm engine treats as one.
	var cpuMeasured, memMeasured, netMeasured, diskMeasured bool
	l.withCOM(func() {
		svc := l.cimv2()
		if svc == nil {
			// root\cimv2 (Hyper-V perf counters) is not accessible: flag so the
			// method returns a CLEAR ErrUnsupported below — never a fabricated or
			// misleadingly partial series.
			cimOK = false
			return
		}

		// CPU%: average PercentGuestRunTime over the VM's virtual-processor instances.
		var cpuSum float64
		var cpuN int
		for _, o := range l.perfQuery(svc, "Win32_PerfFormattedData_HyperV_HyperV_Hypervisor_Virtual_Processor") {
			if instanceForVM(prop(o, "Name"), vmName) {
				pct := propInt(o, "PercentGuestRunTime")
				if pct < 0 {
					pct = 0
				} else if pct > 100 {
					pct = 100
				}
				cpuSum += float64(pct)
				cpuN++
			}
			o.Release()
		}
		if cpuN > 0 {
			sample.CPUPercent = clampPct(cpuSum / float64(cpuN))
			cpuMeasured = true
		}

		// Memory: PhysicalMemory (bytes) for the VM (instance Name == vm name).
		for _, o := range l.perfQuery(svc, "Win32_PerfFormattedData_HyperV_HyperV_VM_Memory") {
			if instanceForVM(prop(o, "Name"), vmName) {
				memMeasured = true
				if pm := propInt(o, "PhysicalMemory"); pm > 0 {
					sample.MemUsageBytes = uint64(pm)
				}
			}
			o.Release()
		}

		// Network: sum BytesReceivedPersec / BytesSentPersec across the VM's adapters.
		for _, o := range l.perfQuery(svc, "Win32_PerfFormattedData_HyperV_HyperV_Virtual_Network_Adapter") {
			if instanceForVM(prop(o, "Name"), vmName) {
				netMeasured = true
				if v := propInt(o, "BytesReceivedPersec"); v > 0 {
					sample.NetRxBytes += uint64(v)
				}
				if v := propInt(o, "BytesSentPersec"); v > 0 {
					sample.NetTxBytes += uint64(v)
				}
			}
			o.Release()
		}

		// Disk: sum ReadBytesPersec / WriteBytesPersec across the VM's storage devices.
		for _, o := range l.perfQuery(svc, "Win32_PerfFormattedData_HyperV_HyperV_Virtual_Storage_Device") {
			if instanceForVM(prop(o, "Name"), vmName) {
				diskMeasured = true
				if v := propInt(o, "ReadBytesPersec"); v > 0 {
					sample.DiskReadBytes += uint64(v)
				}
				if v := propInt(o, "WriteBytesPersec"); v > 0 {
					sample.DiskWriteBytes += uint64(v)
				}
			}
			o.Release()
		}
	})

	if !cimOK {
		// root\cimv2 (the Hyper-V perf-counter namespace) is not accessible: this
		// host cannot serve REAL metrics. Surface a CLEAR ErrUnsupported rather than
		// a partial / fabricated series. (A merely STOPPED VM took the zero-sample
		// path above; this is the genuine "WMI metrics unavailable" case.)
		return nil, vp.ErrUnsupported
	}
	// Every field of the sample below must have been MEASURED, because the sample is
	// published as one reading and nothing downstream can tell an unread field from a
	// field read as zero. This is the VM-path equivalent of hostMetrics' cpuMeasured
	// check, and it exists for the same consumer: server/internal/api/alarms.go feeds
	// LatestSample straight into the threshold comparison, so a VM whose counters were
	// never found would make "CPU > 90%" unfireable and "CPU < 10%" permanently true.
	//
	// A running VM always has virtual processors and memory, so those two counters are
	// unconditionally required. Net and disk are required only when the VM actually has
	// adapters / disks attached: a VM with no NIC genuinely transfers 0 bytes/sec, and
	// that zero is a fact rather than a gap.
	if !cpuMeasured {
		return nil, fmt.Errorf(
			"hyperv: CPU unavailable for running VM %s (%q): no instance of "+
				"Win32_PerfFormattedData_HyperV_HyperV_Hypervisor_Virtual_Processor was published "+
				"for it (class name unverified on a real host — see the note at the top of this file)",
			entityID, vmName)
	}
	if !memMeasured {
		return nil, fmt.Errorf(
			"hyperv: memory usage unavailable for running VM %s (%q): no instance of "+
				"Win32_PerfFormattedData_HyperV_HyperV_VM_Memory was published for it "+
				"(class name unverified on a real host — see the note at the top of this file)",
			entityID, vmName)
	}
	if len(vm.NICs) > 0 && !netMeasured {
		return nil, fmt.Errorf(
			"hyperv: network throughput unavailable for running VM %s (%q), which has %d "+
				"adapter(s): no instance of Win32_PerfFormattedData_HyperV_HyperV_Virtual_Network_Adapter "+
				"was published for it (class name unverified on a real host — see the note at the "+
				"top of this file)", entityID, vmName, len(vm.NICs))
	}
	if len(vm.Disks) > 0 && !diskMeasured {
		return nil, fmt.Errorf(
			"hyperv: disk throughput unavailable for running VM %s (%q), which has %d disk(s): "+
				"no instance of Win32_PerfFormattedData_HyperV_HyperV_Virtual_Storage_Device was "+
				"published for it (class name unverified on a real host — see the note at the top "+
				"of this file)", entityID, vmName, len(vm.Disks))
	}

	series.Samples = append(series.Samples, sample)
	return series, nil
}

// hostMetrics returns a real single-sample host series: host CPU% from the Hyper-V
// hypervisor logical-processor counter and total/used memory from Win32_OperatingSystem
// (both root\cimv2).
//
// It returns an ERROR rather than a sample when root\cimv2 is unreachable or the
// hypervisor counter is absent. That distinction is load-bearing: a MetricSample has no
// "unmeasured" marker, so appending one with CPUPercent left at its zero value publishes
// 0% as if it were a reading. This function used to do exactly that, and the alarm engine
// consumes host samples through the same LatestSample path as VM samples
// (server/internal/api/alarms.go) — so "host CPU > 90%" could never fire and
// "host CPU < 5%" fired permanently. An error is honest; a zero is not.
//
// PercentTotalRunTime on the _Total instance of the hypervisor logical processor is the
// correct host-wide figure on a Hyper-V host: the parent partition's
// Win32_PerfFormattedData_PerfOS_Processor only sees its own partition and undercounts
// whenever guests are busy.
func (l *liveBackend) hostMetrics(h *hypervHost) (*vp.MetricSeries, error) {
	series := &vp.MetricSeries{EntityID: h.HostID}
	sample := vp.MetricSample{Timestamp: time.Now().UTC()}
	cpuMeasured := false
	reachable := false
	l.withCOM(func() {
		svc := l.cimv2()
		if svc == nil {
			return
		}
		reachable = true
		for _, o := range l.perfQuery(svc, "Win32_PerfFormattedData_HvStats_HyperVHypervisorLogicalProcessor") {
			if strings.EqualFold(strings.TrimSpace(prop(o, "Name")), "_Total") && !cpuMeasured {
				sample.CPUPercent = float64(propInt(o, "PercentTotalRunTime"))
				cpuMeasured = true
			}
			o.Release()
		}
		for _, o := range l.perfQuery(svc, "Win32_OperatingSystem") {
			total := propInt(o, "TotalVisibleMemorySize") // KB
			free := propInt(o, "FreePhysicalMemory")      // KB
			if total > 0 {
				sample.MemLimitBytes = uint64(total) * 1024
				if free >= 0 && uint64(free) <= uint64(total) {
					sample.MemUsageBytes = (uint64(total) - uint64(free)) * 1024
				}
			}
			o.Release()
			break // a single Win32_OperatingSystem instance exists per host
		}
	})
	if !reachable {
		return nil, fmt.Errorf("hyperv: host metrics unavailable for %s: the root\\cimv2 perf-counter namespace could not be reached", h.HostID)
	}
	if !cpuMeasured {
		return nil, fmt.Errorf("hyperv: host CPU unavailable for %s: the Hyper-V hypervisor logical-processor counter (_Total) is not published on this host", h.HostID)
	}
	if h.MemoryBytes > 0 && sample.MemLimitBytes == 0 {
		sample.MemLimitBytes = uint64(h.MemoryBytes)
	}
	series.Samples = append(series.Samples, sample)
	return series, nil
}

// cimv2 returns a SWbemServices for root\cimv2 (where the Hyper-V perf counters
// live), lazily connected via the same SWbemLocator + credentials as the
// virtualization namespace. Returns nil (no fabricated metrics) when the
// connection cannot be established.
func (l *liveBackend) cimv2() *ole.IDispatch {
	if l.cimSvc != nil {
		return l.cimSvc
	}
	if l.uni == nil {
		return nil
	}
	var connRes *ole.VARIANT
	var err error
	if isLocalServer(l.computerName) {
		connRes, err = oleutil.CallMethod(l.uni, "ConnectServer", ".", cimv2Namespace)
	} else if l.cimUser != "" {
		connRes, err = oleutil.CallMethod(l.uni, "ConnectServer", l.computerName, cimv2Namespace, l.cimUser, l.cimPass)
	} else {
		connRes, err = oleutil.CallMethod(l.uni, "ConnectServer", l.computerName, cimv2Namespace)
	}
	if err != nil {
		return nil
	}
	l.cimSvc = connRes.ToIDispatch()
	return l.cimSvc
}

// perfQuery runs a WQL SELECT * against a root\cimv2 perf class and returns the
// result objects. The caller MUST Release each. Returns nil on error.
func (l *liveBackend) perfQuery(svc *ole.IDispatch, class string) []*ole.IDispatch {
	if svc == nil {
		return nil
	}
	resRaw, err := oleutil.CallMethod(svc, "ExecQuery", "SELECT * FROM "+class)
	if err != nil {
		return nil
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	return enumDispatch(res)
}

// instanceForVM reports whether a perf-counter instance Name belongs to the VM
// named vmName. Hyper-V names instances as "<vmName>" (memory, storage),
// "<vmName>:Hv V <n>" (virtual processors) or "<vmName> <adapter>" (network).
// The match is case-insensitive (WMI Name capitalization varies by locale).
func instanceForVM(name, vmName string) bool {
	name = strings.TrimSpace(name)
	if name == "" || vmName == "" {
		return false
	}
	lname := strings.ToLower(name)
	lvm := strings.ToLower(vmName)
	if lname == lvm {
		return true
	}
	if strings.HasPrefix(lname, lvm+":") {
		return true
	}
	if strings.HasPrefix(lname, lvm+" ") {
		return true
	}
	return false
}

// clampPct clamps a CPU percentage into [0,100].
func clampPct(p float64) float64 {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// streamEvents emits REAL Hyper-V lifecycle events by polling the real
// Msvm_ComputerSystem EnabledState of every VM and emitting a vm.state event
// whenever a VM's real state changes (a genuine lifecycle transition), plus an
// initial truthful snapshot of current states so a fresh subscriber immediately
// learns reality. This is the same honest polling mechanism KVM uses
// (DomainGetState polling) — NO fabricated heartbeat content is ever produced.
// (A WMI __InstanceModificationEvent subscription would be the event-driven
// equivalent, but SWbemServices event sinking is awkward from go-ole; the
// poller reads REAL WMI state and is robust.) The goroutine owns `out` and
// closes it on ctx.Done.
func (l *liveBackend) streamEvents(ctx context.Context, providerID string, out chan<- vp.Event) {
	defer close(out)

	last := map[string]enabledState{}

	emit := func(vmID, name string, st enabledState) bool {
		ev := vp.Event{
			Kind:       vp.EventVMStateChanged,
			ProviderID: providerID,
			EntityID:   vmID,
			Message:    fmt.Sprintf("%s is %s", name, normalizeState(st)),
			Timestamp:  time.Now().UTC(),
		}
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	// Initial snapshot: emit each VM's CURRENT real state once.
	for _, vm := range l.listVMs() {
		last[vm.VMID] = vm.State
		if !emit(vm.VMID, vm.Name, vm.State) {
			return
		}
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, vm := range l.listVMs() {
				prev, seen := last[vm.VMID]
				if !seen {
					// Newly-appeared VM: seed `last` silently to avoid a burst of
					// duplicate "initial" events on every poll.
					last[vm.VMID] = vm.State
					continue
				}
				if prev == vm.State {
					continue
				}
				last[vm.VMID] = vm.State
				if !emit(vm.VMID, vm.Name, vm.State) {
					return
				}
			}
		}
	}
}

// compile-time assertions: the live (Windows) WMI backend serves real metrics +
// real events (the interfaces are defined in provider.go so the type assertions
// in GetMetrics/StreamEvents compile on the cross-platform build too).
var (
	_ metricsBackend = (*liveBackend)(nil)
	_ eventBackend   = (*liveBackend)(nil)
)
