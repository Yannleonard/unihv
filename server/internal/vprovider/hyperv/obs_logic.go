package hyperv

// Observability logic of the live backend that needs no COM: turning the figures
// Hyper-V reports (Msvm_SummaryInformation, the Hyper-V performance counters, the
// KVP exchange items, the integration components) into contract values. No build
// tag: unit-tested on Linux.

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- metrics -------------------------------------------------------------------------

// summaryUnknown is what Msvm_SummaryInformation reports for a memory figure it does
// not have (a VM that is off, or whose guest does not report).
const summaryUnknown = 2147483647

// vmCounters are the raw figures read for one VM.
type vmCounters struct {
	Running         bool
	CPUKnown        bool
	CPUPercent      int64 // Msvm_SummaryInformation.ProcessorLoad
	AssignedMB      int64 // Msvm_SummaryInformation.MemoryUsage: memory the host has given the VM
	MemAvailablePct int64 // Msvm_SummaryInformation.MemoryAvailable (summaryUnknown when not reported)
	MemAvailKnown   bool
	LimitMB         int64 // configured maximum (dynamic memory) or startup size (static)
	NetRx, NetTx    uint64
	DiskRead        uint64
	DiskWrite       uint64
}

// memDemandMB is the memory the guest currently needs, as Hyper-V computes it:
// assigned memory minus the share the guest reports as available. ok is false when
// the guest does not report (no integration services, or the VM is off).
func memDemandMB(assignedMB, availablePct int64, known bool) (int64, bool) {
	if !known || assignedMB <= 0 || availablePct == summaryUnknown || availablePct > 100 {
		return 0, false
	}
	// A negative percentage means the guest wants more than it has.
	return assignedMB * (100 - availablePct) / 100, true
}

// vmSample builds the single "now" sample of a VM. ok is false for a VM that is not
// running: it has no load, and none is invented.
//
//	CPUPercent      share of the VM's own vCPUs in use
//	MemUsageBytes   memory demand when the guest reports it, else the memory assigned
//	MemLimitBytes   the most memory the VM can be given (maximum / startup size)
//	Net*, Disk*     cumulative byte counters since the VM started
func vmSample(now time.Time, c vmCounters) (vp.MetricSample, bool) {
	if !c.Running {
		return vp.MetricSample{}, false
	}
	s := vp.MetricSample{Timestamp: now.UTC(),
		NetRxBytes: c.NetRx, NetTxBytes: c.NetTx, DiskReadBytes: c.DiskRead, DiskWriteBytes: c.DiskWrite}
	if c.CPUKnown {
		s.CPUPercent = float64(c.CPUPercent)
		if s.CPUPercent > 100 {
			s.CPUPercent = 100
		}
	}
	used := c.AssignedMB
	if d, ok := memDemandMB(c.AssignedMB, c.MemAvailablePct, c.MemAvailKnown); ok {
		used = d
	}
	if used > 0 {
		s.MemUsageBytes = uint64(used) << 20
	}
	limit := c.LimitMB
	if limit < c.AssignedMB {
		limit = c.AssignedMB
	}
	if limit > 0 {
		s.MemLimitBytes = uint64(limit) << 20
	}
	return s, true
}

// perfDiskInstance is the instance name the "Hyper-V Virtual Storage Device"
// performance counters use for a virtual disk file: its path with every backslash
// replaced by a dash.
func perfDiskInstance(path string) string {
	return strings.ToLower(strings.ReplaceAll(path, `\`, "-"))
}

// perfNICOfVM reports whether a "Hyper-V Virtual Network Adapter" counter instance
// ("<vm name>_<adapter name>_<vm guid>--<adapter guid>") belongs to the VM.
func perfNICOfVM(instance, vmID string) bool {
	return vmID != "" && strings.Contains(strings.ToLower(instance), "_"+strings.ToLower(vmID)+"--")
}

// hostPhysicalNIC reports whether a Tcpip network-interface counter instance is a
// physical adapter: the host's virtual Ethernet adapters would count the same bytes
// a second time, and loopback / tunnel pseudo-interfaces carry no real traffic.
func hostPhysicalNIC(instance string) bool {
	n := strings.ToLower(instance)
	for _, skip := range []string{"hyper-v virtual", "loopback", "isatap", "teredo", "6to4", "wan miniport", "kernel debug", "wi-fi direct", "bluetooth"} {
		if strings.Contains(n, skip) {
			return false
		}
	}
	return strings.TrimSpace(n) != ""
}

// --- guest information -------------------------------------------------------------------

// kvpItems parses Msvm_KvpExchangeComponent.GuestIntrinsicExchangeItems (CIM-XML
// Msvm_KvpExchangeDataItem instances) into name -> data.
func kvpItems(items []string) map[string]string {
	out := map[string]string{}
	for _, it := range items {
		name, ok := cimXMLProperty(it, "Name")
		if !ok || name == "" {
			continue
		}
		data, _ := cimXMLProperty(it, "Data")
		out[name] = data
	}
	return out
}

// integrationState is one integration component of a VM.
type integrationState struct {
	Name    string // KVP, Heartbeat, Shutdown, VSS, TimeSync, GuestService
	Present bool
	Enabled int   // EnabledState: 2 enabled, 3 disabled
	Status  []int // OperationalStatus
}

// text names the state: "ok", "disabled", "no contact", "absent"...
func (s integrationState) text() string {
	if !s.Present {
		return "absent"
	}
	if s.Enabled == 3 {
		return "disabled"
	}
	if len(s.Status) == 0 {
		return "unknown"
	}
	switch s.Status[0] {
	case 2:
		if len(s.Status) > 1 && s.Status[1] == 32775 {
			return "ok (guest update needed)"
		}
		return "ok"
	case 3:
		return "degraded"
	case 12:
		return "no contact"
	case 13:
		return "lost communication"
	}
	return fmt.Sprintf("status %d", s.Status[0])
}

func (s integrationState) ok() bool {
	return s.Present && s.Enabled == 2 && len(s.Status) > 0 && s.Status[0] == 2
}

// guestIPs cleans the addresses the guest reports on its network adapters
// (Msvm_GuestNetworkAdapterConfiguration): only real IP addresses, without
// duplicates and without loopback addresses. The KVP items NetworkAddressIPv4 /
// NetworkAddressIPv6 are deliberately not used: current hosts return a deprecation
// notice in them instead of addresses.
func guestIPs(adapterIPs []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range adapterIPs {
		ip := strings.TrimSpace(raw)
		bare := ip
		if i := strings.Index(bare, "%"); i >= 0 {
			bare = bare[:i] // IPv6 zone
		}
		parsed := net.ParseIP(bare)
		l := strings.ToLower(ip)
		if parsed == nil || parsed.IsLoopback() || parsed.IsUnspecified() || seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, ip)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// buildGuestInfo assembles the contract GuestInfo. Nothing is invented: a field the
// guest did not report stays empty, and AgentConnected is true only when the KVP
// exchange component is in contact with the guest and returned data.
func buildGuestInfo(running bool, kvpState integrationState, kvp map[string]string, adapterIPs []string, services []integrationState) *vp.GuestInfo {
	gi := &vp.GuestInfo{}
	if !running {
		gi.Note = "the VM is not running"
		return gi
	}
	var parts []string
	sorted := append([]integrationState(nil), services...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, s := range sorted {
		parts = append(parts, s.Name+"="+s.text())
	}
	svcNote := ""
	if len(parts) > 0 {
		svcNote = "integration services: " + strings.Join(parts, ", ")
	}
	if !kvpState.ok() || len(kvp) == 0 {
		gi.Note = "the guest does not report through the Hyper-V data exchange (KVP) service (" + kvpState.text() + ")"
		if svcNote != "" {
			gi.Note += "; " + svcNote
		}
		// Addresses reported by the adapters without KVP are still real guest data.
		gi.IPAddresses = guestIPs(adapterIPs)
		return gi
	}
	gi.AgentConnected = true
	gi.Hostname = strings.TrimSpace(kvp["FullyQualifiedDomainName"])
	gi.OS = strings.TrimSpace(kvp["OSName"])
	gi.IPAddresses = guestIPs(adapterIPs)
	if v := strings.TrimSpace(kvp["IntegrationServicesVersion"]); v != "" {
		if svcNote != "" {
			svcNote += "; "
		}
		svcNote += "version " + v
	}
	gi.Note = svcNote
	return gi
}

// --- events --------------------------------------------------------------------------------

// vmEvent maps one WMI instance event on Msvm_ComputerSystem onto a contract event.
// ok is false for an event that is not worth reporting (a modification that did not
// change the VM's state, or an event about the host's own object).
func vmEvent(providerID, eventClass, vmID, name string, prevState, newState int, havePrev bool, now time.Time) (vp.Event, bool) {
	if !isGUID(vmID) {
		return vp.Event{}, false
	}
	ev := vp.Event{ProviderID: providerID, EntityID: vmID, Timestamp: now.UTC()}
	switch eventClass {
	case "__InstanceCreationEvent":
		ev.Kind = vp.EventVMCreated
		ev.Message = fmt.Sprintf("%s was created", name)
	case "__InstanceDeletionEvent":
		ev.Kind = vp.EventVMDeleted
		ev.Message = fmt.Sprintf("%s was deleted", name)
	case "__InstanceModificationEvent":
		if havePrev && prevState == newState {
			return vp.Event{}, false
		}
		ev.Kind = vp.EventVMStateChanged
		st := normalizeState(enabledStateFromV2(newState))
		ev.Message = fmt.Sprintf("%s is %s", name, st)
		ev.Data = []byte(fmt.Sprintf(`{"enabledState":%d,"state":%q}`, newState, st))
	default:
		return vp.Event{}, false
	}
	return ev, true
}
