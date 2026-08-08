// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_vsphere_events.go defines the eventBackend seam consumed by
// Provider.StreamEvents and implements it on the live govmomi backend. It is
// PURE Go (govmomi SOAP, no cgo) and carries NO build tag.
//
// The live backend reports REAL VM lifecycle transitions by polling the live VM
// inventory and diffing power-state / existence against the previous sample: a VM
// that newly appears emits vm.created; a VM that disappears emits vm.deleted; a
// power-state change emits vm.state. This is a REAL fact about the live inventory
// — nothing is fabricated. (A richer EventManager/HistoryCollector integration can
// be layered on later; this state-diff poller is the honest baseline that keeps a
// disconnected/permission-restricted backend correct.)
package esxi

import (
	"context"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// eventBackend is the OPTIONAL seam a vsphereBackend may satisfy to stream REAL
// events. The live govmomi backend implements it; the in-memory simBackend does
// NOT, so Provider.StreamEvents falls back to the inventory-state snapshot path
// (sim only — never a live provider).
type eventBackend interface {
	streamEvents(ctx context.Context, providerID string, ch chan<- vp.Event)
}

// streamEvents polls the live VM inventory every pollInterval and emits a real
// vp.Event for each detected transition (created/deleted/state-change). It closes
// ch when ctx is cancelled. It satisfies the eventBackend seam consumed by
// Provider.StreamEvents.
func (b *liveBackend) streamEvents(ctx context.Context, providerID string, ch chan<- vp.Event) {
	defer close(ch)

	const pollInterval = 5 * time.Second
	// prev maps VM moRef -> normalized power state, retained across polls to diff.
	prev := map[string]string{}

	// emit an initial snapshot of the current real state so subscribers learn the
	// starting inventory (same honest pattern as the KVM/Xen live backends).
	emit := func(kind vp.EventKind, entityID, msg string, ts time.Time) bool {
		select {
		case ch <- vp.Event{Kind: kind, ProviderID: providerID, EntityID: entityID, Message: msg, Timestamp: ts}:
			return true
		case <-ctx.Done():
			return false
		}
	}

	// first sample: establish the baseline (emit a vm.state per known VM).
	first := b.snapshotVMStates()
	for id, st := range first {
		prev[id] = st
		if !emit(vp.EventVMStateChanged, id, "VM present: "+st, time.Now().UTC()) {
			return
		}
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !b.healthy() {
			return
		}
		now := time.Now().UTC()
		cur := b.snapshotVMStates()
		// New / changed VMs.
		for id, st := range cur {
			old, existed := prev[id]
			if !existed {
				if !emit(vp.EventVMCreated, id, "VM created: "+st, now) {
					return
				}
			} else if old != st {
				if !emit(vp.EventVMStateChanged, id, "VM state: "+old+" -> "+st, now) {
					return
				}
			}
			prev[id] = st
		}
		// Removed VMs.
		for id := range prev {
			if _, ok := cur[id]; !ok {
				if !emit(vp.EventVMDeleted, id, "VM removed", now) {
					return
				}
				delete(prev, id)
			}
		}
	}
}

// snapshotVMStates returns a map of VM moRef -> normalized contract power state
// for the current live inventory. It is a read-only view of the REAL vSphere
// inventory (no fabrication).
func (b *liveBackend) snapshotVMStates() map[string]string {
	out := map[string]string{}
	for _, vm := range b.listVMs() {
		out[vm.MoRef] = string(normalizeState(vm.Power))
	}
	return out
}

// compile-time assertion: *liveBackend satisfies the optional eventBackend seam
// consumed by Provider.StreamEvents (esxi.go).
var _ eventBackend = (*liveBackend)(nil)
