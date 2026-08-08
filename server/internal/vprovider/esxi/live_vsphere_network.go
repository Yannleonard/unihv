// modeled on server/internal/vprovider/kvm/live_libvirt.go network extension
// (see CASTOR-REUSE.md)
//
// live_vsphere_network.go implements the network write extension
// (vprovider.NetworkWriter) on the live govmomi vSphere backend. It is PURE Go
// (govmomi SOAP, no cgo) and carries NO build tag. The simBackend does NOT
// implement extBackend, so the default sim-backed provider does not advertise
// CapNetworkWrite and these methods return ErrUnsupported at the Provider seam.
//
// Official vSphere API surface used (via govmomi, 1:1 with the vim25 SOAP API):
//   create : HostSystem.ConfigManager().NetworkSystem -> HostNetworkSystem
//            AddVirtualSwitch (idempotent: AlreadyExists swallowed) +
//            AddPortGroup (HostPortGroupSpec: Name/VswitchName/VlanId)
//   delete : HostNetworkSystem.RemovePortGroup (by portgroup name, resolved from
//            the Network moRef)
//
// This implements STANDARD vSwitch / port-group management (the standalone-ESXi
// surface). vSphere Distributed Switches (dvportgroups) are created/removed via
// the DistributedVirtualSwitch / DVSManager APIs and are out of scope here; a
// dvportgroup removal surfaces as a NotFound from RemovePortGroup (mapped to
// ErrNotFound at the contract boundary).
package esxi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/task"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// hostNetworkSystem resolves a host's HostNetworkSystem (the standard-vSwitch
// management surface). hostID selects the host; if empty, the first cached host
// is used (the standalone-ESXi case). The host cache is warmed on first use.
func (b *liveBackend) hostNetworkSystem(ctx context.Context, hostID string) (*object.HostNetworkSystem, error) {
	client := b.clientRef()
	if client == nil {
		return nil, errNoConn
	}
	b.mu.RLock()
	n := len(b.hostRefs)
	b.mu.RUnlock()
	if n == 0 {
		b.listHosts()
	}
	ref, ok := b.hostRefFor(hostID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	host := object.NewHostSystem(client, ref)
	return host.ConfigManager().NetworkSystem(ctx)
}

// hostRefFor resolves a host moRef from the cache. An empty hostID yields the
// first cached host (standalone-ESXi convenience).
func (b *liveBackend) hostRefFor(hostID string) (types.ManagedObjectReference, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if hostID != "" {
		if ref, ok := b.hostRefs[hostID]; ok {
			return ref, true
		}
		return types.ManagedObjectReference{}, false
	}
	for _, ref := range b.hostRefs {
		return ref, true
	}
	return types.ManagedObjectReference{}, false
}

// createNetwork creates a standard vSwitch port group. spec.Bridge names the
// vSwitch to use (created idempotently if missing; defaults to vSwitch0). VLAN is
// applied when > 0.
func (b *liveBackend) createNetwork(spec vp.NetworkSpec) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ns, err := b.hostNetworkSystem(ctx, spec.HostID)
	if err != nil {
		return err
	}
	vswitchName := strings.TrimSpace(spec.Bridge)
	if vswitchName == "" {
		vswitchName = "vSwitch0"
	}
	// Ensure the vSwitch exists. AddVirtualSwitch faults AlreadyExists when it is
	// already present — swallow that so createNetwork is idempotent.
	if err := ns.AddVirtualSwitch(ctx, vswitchName, nil); err != nil && !isAlreadyExistsErr(err) {
		return mapVimErr(err)
	}
	pgSpec := types.HostPortGroupSpec{
		Name:        spec.Name,
		VswitchName: vswitchName,
		VlanId:      int32(spec.VLAN),
		Policy:      types.HostNetworkPolicy{},
	}
	if err := ns.AddPortGroup(ctx, pgSpec); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// deleteNetwork removes a standard port group. networkID is the Network moRef;
// the portgroup name is resolved from it via the property collector, then
// RemovePortGroup is invoked on the (first) host's HostNetworkSystem.
func (b *liveBackend) deleteNetwork(networkID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := b.clientRef()
	if client == nil {
		return errNoConn
	}
	name, err := b.networkName(ctx, networkID)
	if err != nil {
		return err
	}
	ns, err := b.hostNetworkSystem(ctx, "")
	if err != nil {
		return err
	}
	if err := ns.RemovePortGroup(ctx, name); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// networkName resolves a Network moRef's name (the portgroup name).
func (b *liveBackend) networkName(ctx context.Context, networkID string) (string, error) {
	ref := types.ManagedObjectReference{Type: "Network", Value: networkID}
	var moNet mo.Network
	pc := property.DefaultCollector(b.clientRef())
	if err := pc.RetrieveOne(ctx, ref, []string{"name"}, &moNet); err != nil {
		return "", mapVimErr(err)
	}
	return moNet.Name, nil
}

// isAlreadyExistsErr reports a vSphere AlreadyExists fault (used to make
// AddVirtualSwitch idempotent).
func isAlreadyExistsErr(err error) bool {
	if err == nil {
		return false
	}
	if soap.IsVimFault(err) {
		if _, ok := soap.ToVimFault(err).(*types.AlreadyExists); ok {
			return true
		}
	}
	var te task.Error
	if errors.As(err, &te) && te.Fault() != nil {
		if _, ok := te.Fault().(*types.AlreadyExists); ok {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}
