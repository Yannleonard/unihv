// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
//
// kvm_maintenance.go adds the OPTIONAL MaintenanceProvider surface (host
// maintenance mode + evacuation) to the KVM provider WITHOUT touching the create/
// render path (renderDomainXML/CreateVM are owned elsewhere). It composes the
// existing libvirtBackend seam (listNodes/listDomains) and the provider's own
// MigrateVM.
//
// What evacuation can actually do depends on the backend, and the Task note says so
// rather than glossing over it:
//
//   - in-memory sim backend: several modelled hosts exist and MigrateVM really moves
//     a domain between them, so evacuation is real for that model.
//   - REAL libvirt backend: one libvirt connection manages exactly one host
//     (liveBackend.listNodes returns just the connected node), so there is never
//     another node to evacuate TO — the "no evacuation target" branch is the only one
//     reachable, and the host is marked maintenance with its VMs left in place. If a
//     target ever did appear, MigrateVM returns a hard error there (cross-host libvirt
//     migration is not wired), which shows up in the note as a FAILED count, never as
//     a silent success.
package kvm

import (
	"context"
	"fmt"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// isMaint reports whether host hostID is currently marked maintenance.
func (p *Provider) isMaint(hostID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maint[hostID]
}

// EnterMaintenance marks hostID maintenance and, when evacuate is set, attempts to
// live-migrate its RUNNING VMs to another available host via MigrateVM. When evacuate
// is requested but no OTHER host exists (the case for EVERY real libvirt connection,
// which manages exactly one host), the node is still marked maintenance and the
// returned Task carries an honest "no evacuation target" note rather than failing —
// there is simply nowhere to move the VMs.
//
// The note reports what actually happened. VMs whose migration failed are named as
// STILL ON the host: a host that is marked maintenance while its VMs never moved must
// not read as a completed evacuation.
func (p *Provider) EnterMaintenance(ctx context.Context, hostID string, evacuate bool) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMaintenance) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getNode(hostID); !ok {
		return nil, vp.ErrNotFound
	}

	note := "host marked maintenance (no evacuation requested)"
	if evacuate {
		// Pick a target host: any OTHER node known to the backend.
		target := ""
		for _, n := range p.backend.listNodes() {
			if n.ID != hostID {
				target = n.ID
				break
			}
		}
		if target == "" {
			note = "host marked maintenance; no evacuation target (single host) — running VMs left in place"
		} else {
			migrated, failed := 0, 0
			var firstErr error
			for _, d := range p.backend.listDomains() {
				if d.HostID != hostID {
					continue
				}
				if normalizeState(d.State) != vp.StateRunning {
					continue // only running VMs need live evacuation
				}
				// MigrateVM is the single source of truth about whether a move really
				// happened: it errors rather than pretending when the backend cannot
				// perform a genuine migration. We count its verdict, we do not assume.
				if _, err := p.MigrateVM(ctx, d.UUID, target, vp.MigrateOptions{Live: true}); err != nil {
					failed++
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				migrated++
			}
			switch {
			case migrated == 0 && failed == 0:
				note = fmt.Sprintf("host marked maintenance; no running VM to evacuate to %s", target)
			case failed == 0:
				note = fmt.Sprintf("host marked maintenance; evacuated %d running VM(s) to %s", migrated, target)
			default:
				// Do NOT lead with an "evacuated" claim when the host was not emptied.
				note = fmt.Sprintf("host marked maintenance; evacuation INCOMPLETE: %d of %d running VM(s) moved to %s, %d still on %s (first error: %v)",
					migrated, migrated+failed, target, failed, hostID, firstErr)
			}
		}
	}

	// Mark the node maintenance AFTER evacuation so the placement reads above are
	// not themselves affected.
	p.mu.Lock()
	if p.maint == nil {
		p.maint = map[string]bool{}
	}
	p.maint[hostID] = true
	p.mu.Unlock()

	t := p.finishTask("enterMaintenance", hostID)
	t.Message = note
	return t, nil
}

// ExitMaintenance clears the maintenance mark on hostID, returning it to normal
// scheduling. It is idempotent (exiting a non-maintenance host succeeds).
func (p *Provider) ExitMaintenance(ctx context.Context, hostID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMaintenance) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getNode(hostID); !ok {
		return nil, vp.ErrNotFound
	}
	p.mu.Lock()
	delete(p.maint, hostID)
	p.mu.Unlock()
	return p.finishTask("exitMaintenance", hostID), nil
}

// compile-time assertion: *Provider satisfies the MaintenanceProvider contract.
var _ vp.MaintenanceProvider = (*Provider)(nil)
