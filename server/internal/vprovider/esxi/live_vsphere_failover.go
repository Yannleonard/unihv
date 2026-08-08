// modeled on server/internal/vprovider/esxi/live_vsphere_storage.go extension seam
//
// live_vsphere_failover.go implements the HA-failover extension
// (vprovider.FailoverProvider) on the live govmomi vSphere backend. It is PURE Go
// (govmomi SOAP, no cgo) and carries NO build tag, like the rest of the live
// backend. The simBackend does NOT implement failoverBackend, so the default
// sim-backed provider does not advertise CapFailover and FailoverVM returns
// ErrUnsupported at the Provider seam.
//
// Official vSphere API surface used (via govmomi, 1:1 with the vim25 SOAP API):
//   failover: object.VirtualMachine.Relocate (RelocateVM_Task) with a
//             types.VirtualMachineRelocateSpec{Host: targetHostRef}, scheduled at
//             high priority so vSphere does not defer the relocate. This is the
//             transport for an HA restart / host-drain: a powered-on VM is
//             vMotioned off the failed/drained host; a powered-off VM is
//             cold-relocated.
package esxi

import (
	"context"
	"time"

	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// failoverBackend is the OPTIONAL seam a vsphereBackend may satisfy to trigger a
// REAL HA failover: relocate (vMotion / cold relocate) a VM onto a chosen healthy
// host (VirtualMachine.Relocate, RelocateVM_Task) at high priority. The live
// govmomi backend implements it; the simBackend does NOT, so Provider.FailoverVM
// (gated by CapFailover, advertised only in LiveCaps) returns ErrUnsupported for
// the default sim-backed provider.
type failoverBackend interface {
	// failoverVM relocates vmID onto targetNodeID (a HostSystem moRef). It is the
	// transport for an HA restart / host-drain failover; a transport failure
	// surfaces as a mapped contract sentinel.
	failoverVM(ctx context.Context, vmID, targetNodeID string) error
}

// failoverVM performs a REAL VirtualMachine.Relocate onto targetNodeID at high
// priority (RelocateVM_Task). It is the HA-failover transport: a powered-on VM is
// vMotioned off the failed/drained host; a powered-off VM is cold-relocated. A
// transport failure surfaces as a mapped contract sentinel (ErrNotFound /
// ErrConflict / ErrInvalidSpec) — never a fabricated success. vMotion can be long,
// so the relocate is capped at 30 minutes (the same bound migrate() uses), rooted
// in the caller's ctx so an API cancellation still aborts it.
func (b *liveBackend) failoverVM(ctx context.Context, vmID, targetNodeID string) error {
	_, vm, ok := b.vmObject(vmID)
	if !ok {
		return vp.ErrNotFound
	}
	hostRef := types.ManagedObjectReference{Type: "HostSystem", Value: targetNodeID}
	spec := types.VirtualMachineRelocateSpec{Host: &hostRef}
	// HA failover is urgent: request high-priority scheduling so vSphere does not
	// defer the relocate behind lower-priority work.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	t, err := vm.Relocate(ctx, spec, types.VirtualMachineMovePriorityHighPriority)
	if err != nil {
		return mapVimErr(err)
	}
	if _, err := t.WaitForResult(ctx, nil); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// compile-time assertion: the live backend serves the HA-failover extension.
var _ failoverBackend = (*liveBackend)(nil)
