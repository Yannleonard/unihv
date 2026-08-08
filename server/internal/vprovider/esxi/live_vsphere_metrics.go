// modeled on server/internal/vprovider/kvm/live_metrics.go (see CASTOR-REUSE.md)
//
// live_vsphere_metrics.go is the REAL per-VM / per-host metrics implementation
// for the live govmomi vSphere backend. It is PURE Go (govmomi SOAP, no cgo) and
// carries NO build tag, like the rest of the live backend.
//
// The whole point: a LIVE vSphere provider reports REAL PerformanceManager
// counters (cpu.usage.average, mem.usage.average / mem.consumed.average,
// net.received/transmitted.average, disk.read/write.average). NOTHING is
// fabricated — a permission/availability failure surfaces as ErrUnsupported,
// never fake numbers. The native event stream lives in live_vsphere_events.go.
//
// Official vSphere API surface used (via govmomi, 1:1 with the vim25 SOAP API):
//   metrics : performance.NewManager + ProviderSummary (refresh rate) +
//              CounterInfoByName + SampleByName + ToMetricSeries
package esxi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/vmware/govmomi/performance"
	"github.com/vmware/govmomi/task"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// metricsBackend is the OPTIONAL seam a vsphereBackend may satisfy to serve REAL
// vSphere PerformanceManager metrics. The live govmomi backend implements it; the
// in-memory simBackend does NOT, so Provider.GetMetrics falls back to the
// deterministic test fixture (sim only — never a live provider). No fabricated
// numbers ever reach a LIVE provider's metrics: a PerformanceManager permission
// or availability failure returns ErrUnsupported.
type metricsBackend interface {
	// metrics returns the real metric series for entityID (a VM or host moRef).
	// ErrNotFound means the entity is unknown to this backend; ErrUnsupported
	// means PerformanceManager is not available/permissioned; nil error with an
	// empty Samples slice means the entity is known but has no data (e.g. off).
	metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error)
}

// esxiMetricNames are the vSphere PerformanceManager counters mapped to the
// normalized MetricSample. cpu.usage.average is percent (0-100);
// mem.usage.average is percent, mem.consumed.average is KB; net.*/disk.* are
// KBps (converted to bytes/sec in the sample).
var esxiMetricNames = []string{
	"cpu.usage.average",
	"mem.usage.average",
	"mem.consumed.average",
	"net.received.average",
	"net.transmitted.average",
	"disk.read.average",
	"disk.write.average",
}

// metrics serves REAL PerformanceManager metrics for a VM/host moRef. It
// satisfies the metricsBackend seam consumed by Provider.GetMetrics.
func (b *liveBackend) metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	client := b.clientRef()
	if client == nil {
		return nil, errNoConn
	}
	ref, ok := b.entityRef(entityID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	mgr := performance.NewManager(client)

	// Resolve the realtime refresh rate (20s for VM/Host). ProviderSummary also
	// doubles as the PerformanceManager availability probe.
	interval := int32(20)
	summ, err := mgr.ProviderSummary(ctx, ref)
	if err != nil {
		if isPermissionErr(err) {
			return nil, vp.ErrUnsupported
		}
		return nil, mapVimErr(err)
	}
	if summ.RefreshRate > 0 {
		interval = summ.RefreshRate
	}

	// Filter to counters this server actually knows (SampleByName errors if ANY
	// requested name is unknown on this vCenter/ESXi build).
	counters, err := mgr.CounterInfoByName(ctx)
	if err != nil {
		if isPermissionErr(err) {
			return nil, vp.ErrUnsupported
		}
		return nil, mapVimErr(err)
	}
	names := make([]string, 0, len(esxiMetricNames))
	for _, n := range esxiMetricNames {
		if _, ok := counters[n]; ok {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		// No known counters available -> unsupported, never fabricated.
		return nil, vp.ErrUnsupported
	}

	spec := types.PerfQuerySpec{
		MaxSample:  5,
		IntervalId: interval,
		MetricId:   []types.PerfMetricId{{Instance: "*"}},
	}
	if !window.Since.IsZero() {
		t := window.Since
		spec.StartTime = &t
	}
	end := window.Until
	if end.IsZero() {
		end = time.Now().UTC()
	}
	spec.EndTime = &end

	sample, err := mgr.SampleByName(ctx, spec, names, []types.ManagedObjectReference{ref})
	if err != nil {
		if isPermissionErr(err) {
			return nil, vp.ErrUnsupported
		}
		return nil, mapVimErr(err)
	}
	series, err := mgr.ToMetricSeries(ctx, sample)
	if err != nil {
		return nil, mapVimErr(err)
	}

	out := &vp.MetricSeries{EntityID: entityID}
	memLimit := b.entityMemLimitBytes(entityID)

	for _, em := range series {
		n := len(em.SampleInfo)
		if n == 0 {
			continue
		}
		samples := make([]vp.MetricSample, n)
		for i, si := range em.SampleInfo {
			samples[i] = vp.MetricSample{Timestamp: si.Timestamp, MemLimitBytes: memLimit}
		}
		// cpu/mem use ONLY the aggregate (Instance == "") to avoid double-counting
		// per-vCPU / per-device instances; net/disk SUM all instances. vSphere
		// returns -1 for "no data", so guard negatives before the uint cast.
		for _, v := range em.Value {
			m := len(v.Value)
			switch v.Name {
			case "cpu.usage.average":
				if v.Instance != "" {
					continue
				}
				for i := 0; i < m && i < n; i++ {
					if v.Value[i] >= 0 {
						samples[i].CPUPercent = clampMetricPct(float64(v.Value[i]))
					}
				}
			case "mem.consumed.average":
				if v.Instance != "" {
					continue
				}
				for i := 0; i < m && i < n; i++ {
					if v.Value[i] > 0 {
						samples[i].MemUsageBytes = uint64(v.Value[i]) * 1024 // KB -> bytes
					}
				}
			case "mem.usage.average":
				if v.Instance != "" {
					continue
				}
				for i := 0; i < m && i < n; i++ {
					if samples[i].MemUsageBytes == 0 && memLimit > 0 && v.Value[i] > 0 {
						samples[i].MemUsageBytes = uint64(float64(v.Value[i]) / 100.0 * float64(memLimit))
					}
				}
			case "net.received.average":
				for i := 0; i < m && i < n; i++ {
					if v.Value[i] > 0 {
						samples[i].NetRxBytes += uint64(v.Value[i]) * 1024 // KBps -> bytes/sec
					}
				}
			case "net.transmitted.average":
				for i := 0; i < m && i < n; i++ {
					if v.Value[i] > 0 {
						samples[i].NetTxBytes += uint64(v.Value[i]) * 1024
					}
				}
			case "disk.read.average":
				for i := 0; i < m && i < n; i++ {
					if v.Value[i] > 0 {
						samples[i].DiskReadBytes += uint64(v.Value[i]) * 1024
					}
				}
			case "disk.write.average":
				for i := 0; i < m && i < n; i++ {
					if v.Value[i] > 0 {
						samples[i].DiskWriteBytes += uint64(v.Value[i]) * 1024
					}
				}
			}
		}
		out.Samples = append(out.Samples, samples...)
	}
	// Entity known but no samples (powered off / no data): honest empty series.
	return out, nil
}

// entityRef resolves a cached VM/host moRef to its native ManagedObjectReference.
// The cache is warmed by the Provider's GetMetrics entity-existence probe
// (getVM/getHost) before this is called.
func (b *liveBackend) entityRef(entityID string) (types.ManagedObjectReference, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if ref, ok := b.vmRefs[entityID]; ok {
		return ref, true
	}
	if ref, ok := b.hostRefs[entityID]; ok {
		return ref, true
	}
	return types.ManagedObjectReference{}, false
}

// entityMemLimitBytes returns the entity's REAL configured memory limit so mem
// usage percent can be converted to bytes (and MemLimitBytes is populated even
// when consumed/active counters are unavailable).
func (b *liveBackend) entityMemLimitBytes(entityID string) uint64 {
	if vm, ok := b.getVM(entityID); ok && vm.MemoryMB > 0 {
		return uint64(vm.MemoryMB) * 1024 * 1024
	}
	if h, ok := b.getHost(entityID); ok && h.MemoryBytes > 0 {
		return uint64(h.MemoryBytes)
	}
	return 0
}

// clampMetricPct clamps a vSphere percent counter to [0,100].
func clampMetricPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// isPermissionErr reports a vSphere permission fault (PerformanceManager /
// EventManager not accessible to the logged-in user). Used to surface
// ErrUnsupported instead of fabricated data on a LIVE provider.
func isPermissionErr(err error) bool {
	if err == nil {
		return false
	}
	if soap.IsVimFault(err) {
		if _, ok := soap.ToVimFault(err).(*types.NoPermission); ok {
			return true
		}
	}
	var te task.Error
	if errors.As(err, &te) && te.Fault() != nil {
		if _, ok := te.Fault().(*types.NoPermission); ok {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "permission")
}

// compile-time assertion: the live backend serves real PerformanceManager metrics.
// (The eventBackend assertion lives in live_vsphere_events.go.)
var _ metricsBackend = (*liveBackend)(nil)
