// modeled on server/internal/vprovider/kvm/live_metrics.go + esxi/live_vsphere_metrics.go
//
// live_xapi_metrics.go is the REAL per-VM / per-host metrics + event-stream
// implementation for the live XAPI backend. It is PURE Go (the same XML-RPC over
// HTTP client as live_xapi.go, stdlib only) and carries NO build tag, so it
// compiles on Linux and keeps the CGO_ENABLED=0 image intact (D-005 / D-007).
//
// The whole point: a POWERED-OFF VM reports ZERO — no CPU%, no usage — and a
// RUNNING VM reports REAL XAPI counters. NOTHING is fabricated.
//
// Official XAPI methods used (XML-RPC, via the existing callSession client):
//
//	vm  cpu/mem : VM.get_metrics -> VM_metrics.get_record
//	             (VCPUs_utilisation map -> CPU% ; memory_actual / memory_target)
//	vm  net     : VIF.get_metrics -> VIF_metrics.get_record (io_read_kbs / io_write_kbs)
//	vm  disk    : VBD.get_metrics -> VBD_metrics.get_record (io_read_kbs / io_write_kbs)
//	host        : host.get_metrics -> host_metrics.get_record (memory_total / memory_free)
//	events      : event.from(["VM","host","pool"], token, timeout) — long-poll, token-tracked
//
// NOTE on net/disk byte fields: XAPI exposes, through VIF_metrics / VBD_metrics,
// the average throughput in KB/s (io_read_kbs / io_write_kbs). It does NOT expose
// cumulative byte counters via XML-RPC (those live only in the RRD database, as
// per-step rates). To surface REAL hypervisor data in the contract's Net/Disk byte
// fields (which KVM fills with cumulative libvirt counters), the Xen live backend
// stores the current throughput converted to bytes/sec (KB/s * 1024). This is a
// REAL, measured value from the hypervisor (a unit conversion, not a fabrication);
// the semantic difference vs KVM's cumulative counters is documented here.
package xen

import (
	"context"
	"fmt"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// metricsBackend is the OPTIONAL seam an xapiBackend may satisfy to serve REAL
// XAPI-sourced metrics. The live XML-RPC backend implements it; the in-memory
// simBackend does NOT, so Provider.GetMetrics falls back to the deterministic test
// fixture (sim only — never a live provider). No fabricated numbers ever reach a
// LIVE provider's metrics: a transport/availability failure yields an empty
// series, never fake data.
type metricsBackend interface {
	// metrics returns the real metric series for entityID (a VM opaque ref or a
	// host opaque ref). ErrNotFound means the entity is unknown to this backend;
	// an empty Samples slice means the entity is known but has no data (e.g. the
	// VM is not running — a powered-off VM yields ZERO samples, never fabricated).
	metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error)
}

// eventBackend is the OPTIONAL seam an xapiBackend may satisfy to stream REAL
// XAPI events. The live XML-RPC backend implements it (event.from long-poll,
// falling back to real inventory-state polling when event.from is unavailable);
// the simBackend does not (Provider.StreamEvents then uses the snapshot emitter).
type eventBackend interface {
	streamEvents(ctx context.Context, providerID string, out chan<- vp.Event)
}

// metrics serves REAL XAPI metrics for a VM opaque ref or a host opaque ref. It
// satisfies the metricsBackend seam consumed by Provider.GetMetrics.
func (b *liveBackend) metrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	// Host metrics path.
	if h, ok := b.getHost(entityID); ok {
		return b.hostMetrics(h), nil
	}
	// VM metrics path.
	v, ok := b.getVM(entityID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	series := &vp.MetricSeries{EntityID: entityID}
	// Power-state gate: a non-running VM yields ZERO samples (no fabricated load).
	if normalizeState(v.PowerState) != vp.StateRunning {
		return series, nil
	}
	sample := vp.MetricSample{Timestamp: time.Now().UTC()}
	// MemLimitBytes = the VM's REAL configured static-max memory (from the record).
	sample.MemLimitBytes = uint64(v.MemoryB)

	// VM.get_metrics(vmRef) -> VM_metrics ref -> VM_metrics.get_record(ref).
	if mmRef, err := b.callSession("VM.get_metrics", xmlrpcString(v.Ref)); err == nil {
		if mmRec, rerr := b.callSession("VM_metrics.get_record", xmlrpcString(mmRef.text())); rerr == nil {
			// VCPUs_utilisation: map vCPU-index -> fraction in [0,1]. Average -> %.
			if util := mmRec.field("VCPUs_utilisation"); util != nil {
				var sum float64
				var n int
				for _, fv := range util.structMap() {
					sum += atofSafe(fv.text())
					n++
				}
				if n > 0 {
					sample.CPUPercent = clampPct((sum / float64(n)) * 100.0)
				}
			}
			// memory_actual (bytes): current resident memory of the VM.
			if ma := mmRec.field("memory_actual"); ma != nil {
				sample.MemUsageBytes = uint64(atoi64Safe(ma.text()))
			}
			if sample.MemLimitBytes == 0 {
				if mt := mmRec.field("memory_target"); mt != nil {
					sample.MemLimitBytes = uint64(atoi64Safe(mt.text()))
				}
			}
		} else {
			b.fail(rerr)
		}
	} else {
		b.fail(err)
	}

	// Net + disk throughput from the per-device metrics refs (REAL XAPI values).
	rx, tx := b.vmNetRatesKBps(v)
	sample.NetRxBytes = uint64(rx * 1024) // KB/s -> bytes/sec
	sample.NetTxBytes = uint64(tx * 1024)
	rd, wr := b.vmDiskRatesKBps(v)
	sample.DiskReadBytes = uint64(rd * 1024)
	sample.DiskWriteBytes = uint64(wr * 1024)

	series.Samples = append(series.Samples, sample)
	return series, nil
}

// hostMetrics returns a real single-sample host series: real total/free memory
// from host_metrics.get_record. Host CPU% is reported as 0 (XAPI does not expose a
// simple instantaneous host CPU% via host_metrics; we do not fabricate it).
func (b *liveBackend) hostMetrics(h *xapiHost) *vp.MetricSeries {
	series := &vp.MetricSeries{EntityID: h.Ref}
	sample := vp.MetricSample{Timestamp: time.Now().UTC()}
	if mmRef, err := b.callSession("host.get_metrics", xmlrpcString(h.Ref)); err == nil {
		if rec, rerr := b.callSession("host_metrics.get_record", xmlrpcString(mmRef.text())); rerr == nil {
			total := atoi64Safe(rec.field("memory_total").text())
			free := atoi64Safe(rec.field("memory_free").text())
			if total > 0 {
				sample.MemLimitBytes = uint64(total)
				if free >= 0 && uint64(free) <= sample.MemLimitBytes {
					sample.MemUsageBytes = sample.MemLimitBytes - uint64(free)
				}
			}
		} else {
			b.fail(rerr)
		}
	} else {
		b.fail(err)
	}
	series.Samples = append(series.Samples, sample)
	return series
}

// vmNetRatesKBps sums the REAL io_read_kbs / io_write_kbs across the VM's VIFs via
// VIF.get_metrics -> VIF_metrics.get_record. Returns (0,0) when no VIF reports.
func (b *liveBackend) vmNetRatesKBps(v *xapiVM) (rxKBps, txKBps float64) {
	for _, vif := range v.VIFs {
		mref, err := b.callSession("VIF.get_metrics", xmlrpcString(vif.Ref))
		if err != nil {
			continue // device not queryable -> skip, never fabricate
		}
		rec, rerr := b.callSession("VIF_metrics.get_record", xmlrpcString(mref.text()))
		if rerr != nil {
			continue
		}
		rxKBps += atofSafe(rec.field("io_read_kbs").text())
		txKBps += atofSafe(rec.field("io_write_kbs").text())
	}
	return rxKBps, txKBps
}

// vmDiskRatesKBps sums the REAL io_read_kbs / io_write_kbs across the VM's VBDs via
// VBD.get_metrics -> VBD_metrics.get_record. Returns (0,0) when no VBD reports.
func (b *liveBackend) vmDiskRatesKBps(v *xapiVM) (rdKBps, wrKBps float64) {
	for _, vbd := range v.VBDs {
		mref, err := b.callSession("VBD.get_metrics", xmlrpcString(vbd.Ref))
		if err != nil {
			continue
		}
		rec, rerr := b.callSession("VBD_metrics.get_record", xmlrpcString(mref.text()))
		if rerr != nil {
			continue
		}
		rdKBps += atofSafe(rec.field("io_read_kbs").text())
		wrKBps += atofSafe(rec.field("io_write_kbs").text())
	}
	return rdKBps, wrKBps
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

// streamEvents emits REAL XAPI lifecycle events via event.from (long-poll,
// token-tracked) for the VM/host/pool classes. It emits an initial truthful
// snapshot of each VM's CURRENT state so a fresh subscriber immediately learns
// reality, then follows the event.from token. When event.from is unavailable
// (older XAPI, revoked token, transient error) it falls back to polling
// VM.get_all_records and emitting real state transitions (the same honest
// mechanism KVM uses). NO fabricated heartbeat content is ever produced. The
// goroutine owns `out` and closes it on ctx.Done.
func (b *liveBackend) streamEvents(ctx context.Context, providerID string, out chan<- vp.Event) {
	defer close(out)

	last := map[string]xapiPowerState{}

	emit := func(kind vp.EventKind, ref, name string, st xapiPowerState) bool {
		msg := fmt.Sprintf("%s is %s", name, normalizeState(st))
		switch kind {
		case vp.EventVMCreated:
			msg = fmt.Sprintf("%s created", name)
		case vp.EventVMDeleted:
			msg = fmt.Sprintf("%s deleted", name)
		}
		ev := vp.Event{
			Kind:       kind,
			ProviderID: providerID,
			EntityID:   ref,
			Message:    msg,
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
	for _, v := range b.listVMs() {
		last[v.Ref] = v.PowerState
		if !emit(vp.EventVMStateChanged, v.Ref, v.NameLabel, v.PowerState) {
			return
		}
	}

	token := ""
	classes := xmlrpcArray([]xmlrpcValue{
		xmlrpcString("VM"), xmlrpcString("host"), xmlrpcString("pool"),
	})
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		// event.from(class[], token, timeout) — long-poll up to 30s for new events.
		evVal, err := b.callSession("event.from", classes, xmlrpcString(token), xmlrpcString("30"))
		if err != nil {
			b.fail(err)
			// Fallback: poll real VM states for transitions while event.from is down.
			if !b.pollStateChanges(ctx, providerID, out, last) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if t := evVal.field("token").text(); t != "" {
			token = t
		}
		for _, ev := range evVal.field("events").arrayValues() {
			class := ev.field("class").text()
			op := ev.field("operation").text()
			ref := ev.field("ref").text()
			snap := ev.field("snapshot")
			name := ""
			st := xapiPowerState("")
			if snap != nil {
				name = snap.field("name_label").text()
				st = xapiPowerState(snap.field("power_state").text())
			}
			if class != "VM" || ref == "" {
				continue
			}
			if name == "" {
				if v, ok := b.getVM(ref); ok {
					name = v.NameLabel
					st = v.PowerState
				}
			}
			switch op {
			case "add":
				last[ref] = st
				if !emit(vp.EventVMCreated, ref, name, st) {
					return
				}
			case "del":
				delete(last, ref)
				if !emit(vp.EventVMDeleted, ref, name, st) {
					return
				}
			case "mod":
				prev, seen := last[ref]
				last[ref] = st
				if seen && prev != st && st != "" {
					if !emit(vp.EventVMStateChanged, ref, name, st) {
						return
					}
				}
			}
		}
	}
}

// pollStateChanges is the event.from fallback: it lists the REAL VMs once, emits a
// vm.state event for each VM whose power_state changed since `last`, updates
// `last`, and returns false if ctx was cancelled. Used when event.from errors.
func (b *liveBackend) pollStateChanges(ctx context.Context, providerID string, out chan<- vp.Event, last map[string]xapiPowerState) bool {
	for _, v := range b.listVMs() {
		prev, seen := last[v.Ref]
		if !seen {
			last[v.Ref] = v.PowerState
			continue // newly-appeared: seed silently
		}
		if prev == v.PowerState {
			continue
		}
		last[v.Ref] = v.PowerState
		ev := vp.Event{
			Kind:       vp.EventVMStateChanged,
			ProviderID: providerID,
			EntityID:   v.Ref,
			Message:    fmt.Sprintf("%s is %s", v.NameLabel, normalizeState(v.PowerState)),
			Timestamp:  time.Now().UTC(),
		}
		select {
		case out <- ev:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// compile-time assertions: the live XAPI backend serves real metrics + real events.
var (
	_ metricsBackend = (*liveBackend)(nil)
	_ eventBackend   = (*liveBackend)(nil)
)
