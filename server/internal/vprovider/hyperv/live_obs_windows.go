//go:build windows

package hyperv

// Observability of the live backend: real metrics, guest information through the
// integration services, the WMI event stream, and the host maintenance state.
// The interpretation of the figures is in obs_logic.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- metrics -----------------------------------------------------------------------------

// metrics returns the current figures of a VM or of the host as a one-sample series
// (Hyper-V keeps no history; the caller builds the time series by polling). A VM that
// is not running yields a series without samples. Every figure comes from the host:
//
//	VM CPU / memory   Msvm_SummaryInformation (ProcessorLoad, MemoryUsage, MemoryAvailable)
//	VM disk bytes     Win32_PerfRawData_Counters_HyperVVirtualStorageDevice
//	VM network bytes  Win32_PerfRawData_NvspNicStats_HyperVVirtualNetworkAdapter
//	host CPU          Win32_PerfFormattedData_HvStats_HyperVHypervisorLogicalProcessor (_Total)
//	host memory       Win32_OperatingSystem
//	host disk / net   Win32_PerfRawData_PerfDisk_PhysicalDisk, Win32_PerfRawData_Tcpip_NetworkInterface
//
// A figure that cannot be read makes the call fail: no zero is served in its place.
func (l *liveBackend) metrics(ctx context.Context, entityID string, _ vp.MetricWindow) (*vp.MetricSeries, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	series := &vp.MetricSeries{EntityID: entityID, Samples: []vp.MetricSample{}}
	if entityID != "" && strings.EqualFold(entityID, l.hostID()) {
		s, err := l.hostSample()
		if err != nil {
			return nil, fmt.Errorf("hyperv: host metrics: %w", err)
		}
		series.Samples = append(series.Samples, s)
		return series, nil
	}
	vm, err := l.getVM(entityID)
	if err != nil {
		return nil, err
	}
	if vm.State != enabledRunning {
		return series, nil
	}
	c := vmCounters{Running: true, LimitMB: vm.Mem.MaxMB}
	if !vm.Mem.Dynamic {
		c.LimitMB = vm.Mem.StartupMB
	}
	err = l.run(func(conn *wmiConn) error {
		sum, err := conn.first(fmt.Sprintf(
			"SELECT Name,EnabledState,ProcessorLoad,MemoryUsage,MemoryAvailable FROM Msvm_SummaryInformation WHERE Name='%s'",
			wqlEscape(vm.VMID)))
		if err != nil {
			return err
		}
		if sum == nil {
			return errors.New("Hyper-V returned no summary information for the VM")
		}
		c.CPUPercent, c.CPUKnown = propIntOK(sum, "ProcessorLoad")
		c.AssignedMB = propInt(sum, "MemoryUsage")
		c.MemAvailablePct, c.MemAvailKnown = propIntOK(sum, "MemoryAvailable")
		running := propInt(sum, "EnabledState") == 2
		sum.Release()
		if !running {
			c.Running = false // it stopped between the two reads
			return nil
		}
		if conn.cim == nil {
			return errors.New(`the root\cimv2 namespace (performance counters) is not available on this connection`)
		}
		nics, err := queryIn(conn.cim, "SELECT Name,BytesReceivedPersec,BytesSentPersec FROM Win32_PerfRawData_NvspNicStats_HyperVVirtualNetworkAdapter")
		if err != nil {
			return err
		}
		for _, n := range nics {
			if perfNICOfVM(prop(n, "Name"), vm.VMID) {
				c.NetRx += uint64(propInt(n, "BytesReceivedPersec"))
				c.NetTx += uint64(propInt(n, "BytesSentPersec"))
			}
		}
		releaseAll(nics)
		// A disk's counter instance is named after the image file that was attached
		// when the VM started; a checkpoint taken since then leaves that name on the
		// instance. So every file of each disk's chain identifies its instance.
		want := map[string]bool{}
		for _, d := range vm.Disks {
			p := d.Path
			for depth := 0; depth < 64 && p != ""; depth++ {
				want[perfDiskInstance(p)] = true
				p = conn.vhdParentPath(p)
			}
		}
		if len(vm.Disks) > 0 {
			devs, err := queryIn(conn.cim, "SELECT Name,ReadBytesPersec,WriteBytesPersec FROM Win32_PerfRawData_Counters_HyperVVirtualStorageDevice")
			if err != nil {
				return err
			}
			matched := 0
			for _, d := range devs {
				if want[strings.ToLower(prop(d, "Name"))] {
					matched++
					c.DiskRead += uint64(propInt(d, "ReadBytesPersec"))
					c.DiskWrite += uint64(propInt(d, "WriteBytesPersec"))
				}
			}
			releaseAll(devs)
			if matched == 0 {
				return errors.New("no storage performance counter matches the VM's disks; its disk activity cannot be reported")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hyperv: metrics of VM %s: %w", entityID, err)
	}
	if s, ok := vmSample(time.Now(), c); ok {
		series.Samples = append(series.Samples, s)
	}
	return series, nil
}

func (l *liveBackend) hostSample() (vp.MetricSample, error) {
	s := vp.MetricSample{Timestamp: time.Now().UTC()}
	err := l.run(func(c *wmiConn) error {
		if c.cim == nil {
			return errors.New(`the root\cimv2 namespace is not available on this connection`)
		}
		one := func(wql string, fn func(o *ole.IDispatch)) error {
			objs, err := queryIn(c.cim, wql)
			if err != nil {
				return err
			}
			defer releaseAll(objs)
			if len(objs) == 0 {
				return fmt.Errorf("no result for %q", wql)
			}
			for _, o := range objs {
				fn(o)
			}
			return nil
		}
		var cpuOK bool
		if err := one("SELECT PercentTotalRunTime FROM Win32_PerfFormattedData_HvStats_HyperVHypervisorLogicalProcessor WHERE Name='_Total'",
			func(o *ole.IDispatch) {
				var n int64
				if n, cpuOK = propIntOK(o, "PercentTotalRunTime"); cpuOK {
					s.CPUPercent = float64(n)
				}
			}); err != nil {
			return err
		}
		if !cpuOK {
			return errors.New("the hypervisor logical-processor counter returned no value")
		}
		if s.CPUPercent > 100 {
			s.CPUPercent = 100
		}
		if err := one("SELECT TotalVisibleMemorySize,FreePhysicalMemory FROM Win32_OperatingSystem", func(o *ole.IDispatch) {
			total, free := propInt(o, "TotalVisibleMemorySize"), propInt(o, "FreePhysicalMemory")
			if total > 0 && free >= 0 && free <= total {
				s.MemLimitBytes = uint64(total) * 1024
				s.MemUsageBytes = uint64(total-free) * 1024
			}
		}); err != nil {
			return err
		}
		if s.MemLimitBytes == 0 {
			return errors.New("the host memory figures could not be read")
		}
		if err := one("SELECT DiskReadBytesPersec,DiskWriteBytesPersec FROM Win32_PerfRawData_PerfDisk_PhysicalDisk WHERE Name='_Total'",
			func(o *ole.IDispatch) {
				s.DiskReadBytes = uint64(propInt(o, "DiskReadBytesPersec"))
				s.DiskWriteBytes = uint64(propInt(o, "DiskWriteBytesPersec"))
			}); err != nil {
			return err
		}
		nics, err := queryIn(c.cim, "SELECT Name,BytesReceivedPersec,BytesSentPersec FROM Win32_PerfRawData_Tcpip_NetworkInterface")
		if err != nil {
			return err
		}
		defer releaseAll(nics)
		for _, n := range nics {
			if hostPhysicalNIC(prop(n, "Name")) {
				s.NetRxBytes += uint64(propInt(n, "BytesReceivedPersec"))
				s.NetTxBytes += uint64(propInt(n, "BytesSentPersec"))
			}
		}
		return nil
	})
	return s, err
}

// --- guest information (integration services) ------------------------------------------------

// integrationClasses are the integration components read for a VM.
var integrationClasses = []struct{ name, class string }{
	{"KVP", "Msvm_KvpExchangeComponent"},
	{"Heartbeat", "Msvm_HeartbeatComponent"},
	{"Shutdown", "Msvm_ShutdownComponent"},
	{"VSS", "Msvm_VssComponent"},
	{"TimeSync", "Msvm_TimeSyncComponent"},
	{"GuestService", "Msvm_GuestServiceInterfaceComponent"},
}

// guestKVP reads the guest's intrinsic KVP items and the state of the KVP component.
func (c *wmiConn) guestKVP(vmID string) (map[string]string, integrationState, error) {
	st := integrationState{Name: "KVP"}
	o, err := c.first(fmt.Sprintf("SELECT * FROM Msvm_KvpExchangeComponent WHERE SystemName='%s'", wqlEscape(vmID)))
	if err != nil || o == nil {
		return map[string]string{}, st, err
	}
	defer o.Release()
	st.Present, st.Enabled, st.Status = true, int(propInt(o, "EnabledState")), propInts(o, "OperationalStatus")
	return kvpItems(propStrings(o, "GuestIntrinsicExchangeItems")), st, nil
}

// guestAdapterIPs reads the addresses the guest reports on the given adapters
// (Msvm_GuestNetworkAdapterConfiguration, reached from each adapter setting).
func (c *wmiConn) guestAdapterIPs(portPaths []string) ([]string, error) {
	var ips []string
	for _, p := range portPaths {
		if p == "" {
			continue
		}
		objs, err := c.query(fmt.Sprintf("ASSOCIATORS OF {%s} WHERE ResultClass=Msvm_GuestNetworkAdapterConfiguration", p))
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			ips = append(ips, propStrings(o, "IPAddresses")...)
		}
		releaseAll(objs)
	}
	return ips, nil
}

// nicPortPaths lists the WMI paths of a VM's adapter settings.
func (c *wmiConn) nicPortPaths(vmID string) ([]string, error) {
	vssd, err := c.vssdPath(vmID)
	if err != nil {
		return nil, err
	}
	nics, err := c.children(vssd, classSEPSD)
	if err != nil {
		return nil, err
	}
	defer releaseAll(nics)
	var out []string
	for _, n := range nics {
		out = append(out, objPath(n))
	}
	return out, nil
}

func (l *liveBackend) guestInfo(vmID string) (*vp.GuestInfo, error) {
	var gi *vp.GuestInfo
	err := l.run(func(c *wmiConn) error {
		o, err := c.vmObject(vmID)
		if err != nil {
			return err
		}
		running := enabledStateFromV2(int(propInt(o, "EnabledState"))) == enabledRunning
		o.Release()
		if !running {
			gi = buildGuestInfo(false, integrationState{}, nil, nil, nil)
			return nil
		}
		kvp, kvpState, err := c.guestKVP(vmID)
		if err != nil {
			return err
		}
		ports, err := c.nicPortPaths(vmID)
		if err != nil {
			return err
		}
		ips, err := c.guestAdapterIPs(ports)
		if err != nil {
			return err
		}
		services := []integrationState{kvpState}
		for _, ic := range integrationClasses[1:] {
			st := integrationState{Name: ic.name}
			s, err := c.first(fmt.Sprintf("SELECT EnabledState,OperationalStatus FROM %s WHERE SystemName='%s'", ic.class, wqlEscape(vmID)))
			if err != nil {
				return err
			}
			if s != nil {
				st.Present, st.Enabled, st.Status = true, int(propInt(s, "EnabledState")), propInts(s, "OperationalStatus")
				s.Release()
			}
			services = append(services, st)
		}
		gi = buildGuestInfo(true, kvpState, kvp, ips, services)
		return nil
	})
	if err != nil {
		if errors.Is(err, vp.ErrNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("hyperv: guest information of VM %s: %w", vmID, err)
	}
	return gi, nil
}

// GuestInfo returns what the guest reports through the Hyper-V integration services
// (vp.GuestAgentProvider): host name, operating system and addresses from the data
// exchange (KVP) service and the guest network adapters, plus the state of each
// integration service in Note. A guest that reports nothing gives
// AgentConnected=false and empty fields.
func (p *Provider) GuestInfo(ctx context.Context, vmID string) (*vp.GuestInfo, error) {
	if !p.caps.Has(vp.CapGuestAgent) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	return be.guestInfo(vmID)
}

// --- events ------------------------------------------------------------------------------------

const (
	// vmEventQuery subscribes to creation, deletion and modification of VMs.
	vmEventQuery = "SELECT * FROM __InstanceOperationEvent WITHIN 2 WHERE TargetInstance ISA 'Msvm_ComputerSystem'"
	// wbemErrTimedOut is what NextEvent returns when no event arrived in time.
	wbemErrTimedOut = 0x80043001
)

var eventPollInterval = 500 * time.Millisecond

func isWbemTimeout(err error) bool {
	var oe *ole.OleError
	if !errors.As(err, &oe) {
		return false
	}
	if uint32(oe.Code()) == wbemErrTimedOut {
		return true
	}
	switch ei := oe.SubError().(type) {
	case ole.EXCEPINFO:
		return ei.SCODE() == wbemErrTimedOut
	case *ole.EXCEPINFO:
		return ei != nil && ei.SCODE() == wbemErrTimedOut
	}
	return false
}

// embedded returns an embedded-object property of a WMI object (caller releases).
func embedded(obj *ole.IDispatch, name string) *ole.IDispatch {
	v, err := obj.GetProperty(name)
	if err != nil {
		return nil
	}
	switch {
	case v.VT == ole.VT_DISPATCH && v.Val != 0:
		return v.ToIDispatch()
	case v.VT == ole.VT_UNKNOWN && v.Val != 0:
		u := v.ToIUnknown()
		d, err := u.QueryInterface(ole.IID_IDispatch)
		u.Release()
		if err != nil {
			return nil
		}
		return d
	}
	_ = v.Clear()
	return nil
}

// wmiEvent is one received instance event, reduced to what the callers use.
type wmiEvent struct {
	Class    string // __InstanceCreationEvent | __InstanceDeletionEvent | __InstanceModificationEvent
	Target   map[string]string
	Previous map[string]string
	HavePrev bool
}

func objClass(obj *ole.IDispatch) string {
	pv, err := obj.GetProperty("Path_")
	if err != nil || pv.VT != ole.VT_DISPATCH || pv.Val == 0 {
		return ""
	}
	po := pv.ToIDispatch()
	defer po.Release()
	return prop(po, "Class")
}

// drainEvents reads the events already queued on an event source, without waiting
// (COM thread only). props are the instance properties to keep.
func drainEvents(src *ole.IDispatch, props []string, max int) ([]wmiEvent, error) {
	var out []wmiEvent
	for len(out) < max {
		v, err := oleutil.CallMethod(src, "NextEvent", 1)
		if err != nil {
			if isWbemTimeout(err) {
				return out, nil
			}
			return out, err
		}
		if v == nil || v.VT != ole.VT_DISPATCH || v.Val == 0 {
			return out, nil
		}
		ev := v.ToIDispatch()
		we := wmiEvent{Class: objClass(ev), Target: map[string]string{}, Previous: map[string]string{}}
		if t := embedded(ev, "TargetInstance"); t != nil {
			for _, p := range props {
				we.Target[p] = prop(t, p)
			}
			t.Release()
		}
		if pr := embedded(ev, "PreviousInstance"); pr != nil {
			we.HavePrev = true
			for _, p := range props {
				we.Previous[p] = prop(pr, p)
			}
			pr.Release()
		}
		ev.Release()
		out = append(out, we)
	}
	return out, nil
}

// subscribe starts a WMI event subscription on a namespace and delivers the received
// events to handle until ctx is done or the subscription fails (handle then gets the
// error and the loop ends). It returns once the subscription is established.
func (l *liveBackend) subscribe(ctx context.Context, pick func(c *wmiConn) *ole.IDispatch, wql string, props []string,
	handle func(evs []wmiEvent, err error) bool, done func()) error {
	var src *ole.IDispatch
	err := l.run(func(c *wmiConn) error {
		svc := pick(c)
		if svc == nil {
			return errors.New("the WMI namespace is not available on this connection")
		}
		v, err := oleutil.CallMethod(svc, "ExecNotificationQuery", wql)
		if err != nil {
			return fmt.Errorf("ExecNotificationQuery(%q): %w", wql, err)
		}
		if v.VT != ole.VT_DISPATCH || v.Val == 0 {
			return errors.New("ExecNotificationQuery returned no event source")
		}
		src = v.ToIDispatch()
		return nil
	})
	if err != nil {
		return fmt.Errorf("hyperv: event subscription: %w", err)
	}
	go func() {
		defer done()
		defer func() { _ = l.run(func(*wmiConn) error { src.Release(); return nil }) }()
		for {
			var evs []wmiEvent
			err := l.run(func(*wmiConn) error {
				var derr error
				evs, derr = drainEvents(src, props, 64)
				return derr
			})
			if len(evs) > 0 || err != nil {
				if !handle(evs, err) || err != nil {
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(eventPollInterval):
			}
		}
	}()
	return nil
}

// streamEvents feeds ch with VM events from a WMI subscription on Msvm_ComputerSystem
// (creation, deletion, state change) until ctx is done, then closes it. If the
// subscription breaks, one alert event says so before the channel closes.
func (l *liveBackend) streamEvents(ctx context.Context, providerID string, ch chan<- vp.Event) error {
	send := func(ev vp.Event) bool {
		select {
		case ch <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	atoi := func(s string) int {
		n := 0
		_, _ = fmt.Sscanf(strings.TrimSpace(s), "%d", &n)
		return n
	}
	// The last state seen for each VM: Hyper-V's own event provider does not always
	// supply the previous instance, and a modification that leaves the state alone
	// (uptime, health...) is not a state change.
	last := map[string]int{}
	if err := l.run(func(c *wmiConn) error {
		objs, err := c.query("SELECT Name,EnabledState FROM Msvm_ComputerSystem")
		if err != nil {
			return err
		}
		defer releaseAll(objs)
		for _, o := range objs {
			last[strings.ToUpper(prop(o, "Name"))] = int(propInt(o, "EnabledState"))
		}
		return nil
	}); err != nil {
		return fmt.Errorf("hyperv: event subscription: reading the current VM states: %w", err)
	}
	return l.subscribe(ctx, func(c *wmiConn) *ole.IDispatch { return c.svc }, vmEventQuery,
		[]string{"Name", "ElementName", "EnabledState"},
		func(evs []wmiEvent, err error) bool {
			for _, e := range evs {
				id, now := e.Target["Name"], atoi(e.Target["EnabledState"])
				key := strings.ToUpper(id)
				prev, known := last[key]
				if e.HavePrev {
					prev, known = atoi(e.Previous["EnabledState"]), true
				}
				switch e.Class {
				case "__InstanceDeletionEvent":
					delete(last, key)
				default:
					last[key] = now
				}
				ev, ok := vmEvent(providerID, e.Class, id, e.Target["ElementName"], prev, now, known, time.Now())
				if ok && !send(ev) {
					return false
				}
			}
			if err != nil {
				send(vp.Event{Kind: vp.EventAlert, ProviderID: providerID, Timestamp: time.Now().UTC(),
					Message: "the Hyper-V event stream stopped: " + err.Error()})
			}
			return true
		}, func() { close(ch) })
}

// --- host maintenance ------------------------------------------------------------------------------

// EnterMaintenance marks the host as in maintenance (vp.MaintenanceProvider). A
// standalone Hyper-V host has no maintenance mode of its own, so the state is
// RECORDED by this provider (for the lifetime of the connection): the host reports
// NodeMaintenance and refuses to create or start VMs until ExitMaintenance.
// Evacuation needs a second node; on this single host evacuate=true is refused while
// VMs are running — they are never reported as moved.
func (p *Provider) EnterMaintenance(ctx context.Context, hostID string, evacuate bool) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMaintenance) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := be.getHost(hostID); !ok {
		return nil, vp.ErrNotFound
	}
	note := "host marked as in maintenance (recorded by UniHV): creating and starting VMs is refused"
	if evacuate {
		vms, err := be.listVMs()
		if err != nil {
			return nil, err
		}
		running := 0
		for _, vm := range vms {
			if vm.State != enabledStopped && vm.State != enabledSaved {
				running++
			}
		}
		if running > 0 {
			return nil, fmt.Errorf("%w: %d VM(s) are running on %s and this standalone Hyper-V host has no other node to evacuate them to; stop or save them, or enter maintenance without evacuation",
				vp.ErrConflict, running, hostID)
		}
		note += "; no VM was running, nothing to evacuate"
	}
	be.maintenance.Store(true)
	t := p.finishTask("enterMaintenance", hostID)
	t.Message = note
	return t, nil
}

// ExitMaintenance clears the recorded maintenance state (idempotent).
func (p *Provider) ExitMaintenance(ctx context.Context, hostID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMaintenance) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := be.getHost(hostID); !ok {
		return nil, vp.ErrNotFound
	}
	be.maintenance.Store(false)
	return p.finishTask("exitMaintenance", hostID), nil
}

// maintenanceError refuses an operation that places load on a host in maintenance.
func (l *liveBackend) maintenanceError(op string) error {
	if l.maintenance.Load() {
		return fmt.Errorf("%w: the host is in maintenance; %s is refused until it leaves maintenance", vp.ErrConflict, op)
	}
	return nil
}

var (
	_ vp.GuestAgentProvider  = (*Provider)(nil)
	_ vp.MaintenanceProvider = (*Provider)(nil)
	_ metricsBackend         = (*liveBackend)(nil)
	_ eventBackend           = (*liveBackend)(nil)
)
