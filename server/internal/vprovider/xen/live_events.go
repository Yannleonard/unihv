// live_events.go implements the provider event stream on top of the XAPI event
// long-poll:
//
//	event.from(session, classes : string set, token : string, timeout : float)
//	  -> { events: [{id, timestamp, class, operation ("add"|"mod"|"del"), ref,
//	                 snapshot (the object record, absent on "del")}],
//	       valid_ref_counts, token }
//
// The first call (token "") returns every existing object as an "add": that batch
// only SEEDS the known state and emits nothing. Afterwards a new VM is vm.created,
// a removed VM is vm.deleted, a power_state change is vm.state and a host
// enabled/disabled change is host.state. Nothing is emitted that XAPI did not
// report.
package xen

import (
	"context"
	"fmt"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// eventRetryDelay is the pause before resubscribing after a failed poll.
var eventRetryDelay = 5 * time.Second

type eventState struct {
	vmPower     map[string]string // VM ref -> power_state
	vmName      map[string]string
	hostEnabled map[string]bool
	seeded      bool
}

// streamEvents runs the event.from loop until ctx is done (or emit returns false),
// calling emit for every real change. A failing poll is reported as an alert event
// and retried with a fresh subscription.
func (b *liveBackend) streamEvents(ctx context.Context, providerID string, emit func(vp.Event) bool) {
	st := &eventState{vmPower: map[string]string{}, vmName: map[string]string{}, hostEnabled: map[string]bool{}}
	token := ""
	for ctx.Err() == nil {
		val, err := b.callSession(ctx, "event.from",
			xmlrpcStringSet("vm", "host"), xmlrpcString(token), xmlrpcDouble(eventPollSeconds))
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !emit(vp.Event{Kind: vp.EventAlert, ProviderID: providerID,
				Message: "XAPI event stream interrupted: " + err.Error(), Timestamp: time.Now().UTC()}) {
				return
			}
			token = "" // EVENTS_LOST / reconnect: resubscribe from scratch
			select {
			case <-ctx.Done():
				return
			case <-time.After(eventRetryDelay):
			}
			continue
		}
		token = val.field("token").text()
		for _, ev := range val.field("events").arrayValues() {
			for _, out := range st.apply(ev, providerID) {
				if !emit(out) {
					return
				}
			}
		}
		st.seeded = true
	}
}

// apply folds one XAPI event into the known state and returns the contract events
// it implies.
func (st *eventState) apply(ev *xmlrpcValue, providerID string) []vp.Event {
	class := strings.ToLower(ev.field("class").text())
	op := ev.field("operation").text()
	ref := ev.field("ref").text()
	snap := ev.field("snapshot")
	now := time.Now().UTC()
	mk := func(kind vp.EventKind, msg string) []vp.Event {
		return []vp.Event{{Kind: kind, ProviderID: providerID, EntityID: ref, Message: msg, Timestamp: now}}
	}
	switch class {
	case "vm":
		if op == "del" {
			name, known := st.vmName[ref]
			delete(st.vmPower, ref)
			delete(st.vmName, ref)
			if !known {
				return nil
			}
			return mk(vp.EventVMDeleted, fmt.Sprintf("%s was deleted", name))
		}
		if snap == nil || snap.kind != kindStruct || xapiBool(snap.field("is_a_snapshot").text()) ||
			xapiBool(snap.field("is_a_template").text()) || xapiBool(snap.field("is_control_domain").text()) {
			return nil
		}
		name := snap.field("name_label").text()
		power := snap.field("power_state").text()
		prev, known := st.vmPower[ref]
		st.vmPower[ref] = power
		st.vmName[ref] = name
		switch {
		case !known && st.seeded:
			return mk(vp.EventVMCreated, fmt.Sprintf("%s was created (%s)", name, power))
		case known && prev != power:
			return mk(vp.EventVMStateChanged, fmt.Sprintf("%s is %s", name, normalizeState(xapiPowerState(power))))
		}
	case "host":
		if op == "del" {
			delete(st.hostEnabled, ref)
			return nil
		}
		if snap == nil || snap.kind != kindStruct {
			return nil
		}
		enabled := xapiBool(snap.field("enabled").text())
		prev, known := st.hostEnabled[ref]
		st.hostEnabled[ref] = enabled
		if known && prev != enabled {
			state := vp.NodeUp
			if !enabled {
				state = vp.NodeMaintenance
			}
			return mk(vp.EventHostStateChanged, fmt.Sprintf("%s is %s", snap.field("name_label").text(), state))
		}
	}
	return nil
}
