// live_events.go: the event stream of the live backend. It subscribes to
// libvirt's NATIVE domain lifecycle events (one registration, no per-domain RPC)
// and falls back to polling only when the driver cannot deliver them. It emits
// vm.created / vm.deleted as well as vm.state, survives a reconnect (it
// re-subscribes and resynchronises), and never fabricates an event.
package kvm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// eventPollInterval is the polling period of the fallback path; eventResync the
// period of the safety resynchronisation while native events flow.
var (
	eventPollInterval = 5 * time.Second
	eventResync       = 2 * time.Minute
)

// libvirt virDomainEventType values.
const (
	evDefined     = 0
	evUndefined   = 1
	evStarted     = 2
	evSuspended   = 3
	evResumed     = 4
	evStopped     = 5
	evShutdown    = 6
	evPMSuspended = 7
	evCrashed     = 8
)

var lifecycleNames = map[int32]string{
	evDefined: "defined", evUndefined: "undefined", evStarted: "started", evSuspended: "suspended",
	evResumed: "resumed", evStopped: "stopped", evShutdown: "shutdown", evPMSuspended: "pmsuspended", evCrashed: "crashed",
}

type knownDomain struct {
	name  string
	state libvirtState
}

// eventStream is the per-subscriber state.
type eventStream struct {
	b          *liveBackend
	ctx        context.Context
	providerID string
	out        chan<- vp.Event
	known      map[string]knownDomain
}

func (s *eventStream) emit(kind vp.EventKind, uuid, msg string, data any) bool {
	ev := vp.Event{Kind: kind, ProviderID: s.providerID, EntityID: uuid, Message: msg, Timestamp: time.Now().UTC()}
	if data != nil {
		if raw, err := json.Marshal(data); err == nil {
			ev.Data = raw
		}
	}
	select {
	case s.out <- ev:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *eventStream) emitState(uuid, name string, st libvirtState, source string) bool {
	return s.emit(vp.EventVMStateChanged, uuid, fmt.Sprintf("%s is %s", name, normalizeState(st)),
		map[string]string{"state": string(normalizeState(st)), "stateRaw": st.raw(), "source": source})
}

// listStates is the cheap inventory used for (re)synchronisation: one listing +
// one DomainGetState per domain, no XML.
func (s *eventStream) listStates() (map[string]knownDomain, error) {
	l, err := s.b.lv()
	if err != nil {
		return nil, err
	}
	doms, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		s.b.fail(err)
		return nil, err
	}
	out := make(map[string]knownDomain, len(doms))
	for _, d := range doms {
		st, _, err := l.DomainGetState(d, 0)
		if err != nil {
			continue // vanished meanwhile
		}
		out[uuidString(d.UUID)] = knownDomain{name: d.Name, state: libvirtState(st)}
	}
	return out, nil
}

// sync compares the real inventory with what was already reported and emits the
// difference. The very first sync is the initial snapshot (one vm.state each).
func (s *eventStream) sync(initial bool) bool {
	now, err := s.listStates()
	if err != nil {
		return true // connection trouble: the caller's loop deals with it
	}
	for uuid, d := range now {
		prev, seen := s.known[uuid]
		switch {
		case !seen && initial:
			if !s.emitState(uuid, d.name, d.state, "snapshot") {
				return false
			}
		case !seen:
			if !s.emit(vp.EventVMCreated, uuid, d.name+" was created", map[string]string{"source": "resync"}) ||
				!s.emitState(uuid, d.name, d.state, "resync") {
				return false
			}
		case prev.state != d.state:
			if !s.emitState(uuid, d.name, d.state, "resync") {
				return false
			}
		}
	}
	for uuid, d := range s.known {
		if _, still := now[uuid]; !still {
			if !s.emit(vp.EventVMDeleted, uuid, d.name+" was deleted", map[string]string{"source": "resync"}) {
				return false
			}
		}
	}
	s.known = now
	return true
}

// handle turns one native lifecycle event into normalized events.
func (s *eventStream) handle(l *libvirt.Libvirt, ev libvirt.DomainEventLifecycleMsg) bool {
	uuid, name := uuidString(ev.Dom.UUID), ev.Dom.Name
	data := map[string]any{"event": lifecycleNames[ev.Event], "detail": ev.Detail, "source": "libvirt"}
	setState := func(st libvirtState) bool {
		prev, seen := s.known[uuid]
		if !seen {
			// A transient domain starts without ever being "defined".
			if !s.emit(vp.EventVMCreated, uuid, name+" was created", data) {
				return false
			}
		} else if prev.state == st {
			return true
		}
		s.known[uuid] = knownDomain{name: name, state: st}
		data["state"], data["stateRaw"] = string(normalizeState(st)), st.raw()
		return s.emit(vp.EventVMStateChanged, uuid, fmt.Sprintf("%s is %s", name, normalizeState(st)), data)
	}
	switch ev.Event {
	case evDefined:
		if _, seen := s.known[uuid]; seen {
			s.known[uuid] = knownDomain{name: name, state: s.known[uuid].state} // redefinition / rename
			return true
		}
		st := domShutoff
		if cur, _, err := l.DomainGetState(ev.Dom, 0); err == nil {
			st = libvirtState(cur)
		}
		s.known[uuid] = knownDomain{name: name, state: st}
		return s.emit(vp.EventVMCreated, uuid, name+" was created", data)
	case evUndefined:
		if _, seen := s.known[uuid]; !seen {
			return true
		}
		// Undefining a RUNNING domain only makes it transient: it still exists.
		if _, _, err := l.DomainGetState(ev.Dom, 0); err == nil {
			return true
		}
		delete(s.known, uuid)
		return s.emit(vp.EventVMDeleted, uuid, name+" was deleted", data)
	case evStarted, evResumed:
		return setState(domRunning)
	case evSuspended:
		return setState(domPaused)
	case evPMSuspended:
		return setState(domPMSuspended)
	case evCrashed:
		return setState(domCrashed)
	case evStopped:
		if !setState(domShutoff) {
			return false
		}
		// A transient domain disappears when it stops.
		if _, _, err := l.DomainGetState(ev.Dom, 0); err != nil && !isTransportError(err) {
			delete(s.known, uuid)
			return s.emit(vp.EventVMDeleted, uuid, name+" was deleted", data)
		}
		return true
	default: // evShutdown: the guest finished shutting down; "stopped" follows.
		return true
	}
}

// streamEvents implements eventBackend. The goroutine owns `out` and closes it
// when ctx ends or the backend is closed.
func (b *liveBackend) streamEvents(ctx context.Context, providerID string, out chan<- vp.Event) {
	defer close(out)
	s := &eventStream{b: b, ctx: ctx, providerID: providerID, out: out, known: map[string]knownDomain{}}
	initial := true
	for {
		if !b.waitConnected(ctx) {
			return
		}
		l, err := b.lv()
		if err != nil {
			continue
		}
		gen := b.generation()
		subCtx, cancel := context.WithCancel(ctx)
		events, subErr := l.LifecycleEvents(subCtx)
		// Synchronise AFTER subscribing, so nothing that happens in between is lost.
		if !s.sync(initial) {
			cancel()
			return
		}
		initial = false
		if subErr != nil {
			cancel()
			if isTransportError(subErr) {
				b.fail(subErr)
				continue
			}
			// The driver has no event support: poll (state only, no XML).
			if !s.pollUntilReconnect(gen) {
				return
			}
			continue
		}
		resync := time.NewTicker(eventResync)
		alive := true
		for alive {
			select {
			case <-ctx.Done():
				resync.Stop()
				cancel()
				return
			case <-b.closedCh:
				resync.Stop()
				cancel()
				return
			case ev, ok := <-events:
				if !ok {
					alive = false // connection lost: reconnect, re-subscribe, resync
					break
				}
				if !s.handle(l, ev) {
					resync.Stop()
					cancel()
					return
				}
			case <-resync.C:
				if !s.sync(false) {
					resync.Stop()
					cancel()
					return
				}
			}
		}
		resync.Stop()
		cancel()
		b.kickSupervisor()
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// pollUntilReconnect is the fallback when native events are unavailable. It
// returns false when the stream must end, true when the connection changed.
func (s *eventStream) pollUntilReconnect(gen int) bool {
	ticker := time.NewTicker(eventPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return false
		case <-s.b.closedCh:
			return false
		case <-ticker.C:
			if s.b.generation() != gen {
				return true
			}
			if !s.sync(false) {
				return false
			}
		}
	}
}
