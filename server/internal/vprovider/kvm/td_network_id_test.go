package kvm_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestTestDriver_NICByNetworkUUID: ListNetworks identifies a network by its UUID, and
// that is what the UI sends back as NICSpec.NetworkID. libvirt only resolves a NAME in
// <source network='…'>: a domain defined with the UUID was accepted but could never
// start ("no network with matching name '<uuid>'", found on a real KVM host). The VM
// must be defined against the network's name and must start.
func TestTestDriver_NICByNetworkUUID(t *testing.T) {
	p := testDriverProvider(t)
	defer p.Close()
	ctx := context.Background()
	nets, err := p.ListNetworks(ctx)
	if err != nil || len(nets) == 0 {
		t.Fatalf("ListNetworks: %d, %v", len(nets), err)
	}
	net := nets[0]
	if net.ID == net.Name {
		t.Skipf("this driver identifies network %q by name; nothing to resolve", net.Name)
	}
	name := fmt.Sprintf("unihv-netid-%d", time.Now().UnixNano())
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: name, VCPUs: 1, MemoryMB: 128, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, Format: vp.DiskQcow2}},
		NICs:  []vp.NICSpec{{NetworkID: net.ID}}})
	if err != nil {
		t.Fatalf("CreateVM with the network's listed ID %q: %v", net.ID, err)
	}
	vm := task.EntityID
	defer func() { _, _ = p.DeleteVM(ctx, vm, vp.DeleteOptions{Force: true, DeleteDisks: true}) }()
	d, err := p.GetVM(ctx, vm)
	if err != nil || len(d.NICs) != 1 {
		t.Fatalf("GetVM: %+v, %v", d, err)
	}
	if d.NICs[0].NetworkID != net.Name {
		t.Errorf("the NIC is defined on %q; libvirt needs the network NAME %q", d.NICs[0].NetworkID, net.Name)
	}
	if _, err := p.PowerOp(ctx, vm, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart of a VM created with the network's listed ID: %v", err)
	}
	// Hot-attach by ID resolves the same way.
	if _, err := p.AttachNIC(ctx, vm, vp.NICSpec{NetworkID: net.ID}); err == nil {
		if d, err = p.GetVM(ctx, vm); err == nil {
			for _, n := range d.NICs {
				if n.NetworkID != net.Name {
					t.Errorf("hot-attached NIC is on %q, want %q", n.NetworkID, net.Name)
				}
			}
		}
	}
}
