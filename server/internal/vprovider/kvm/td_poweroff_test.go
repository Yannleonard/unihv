package kvm_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestTestDriver_PowerOff: the hard power-off stops a running domain at once, and is
// a conflict (not a silent success) on a domain that is already off. Found on a real
// KVM host: the graceful stop is ignored by a guest with no operating system, and
// there was no way to turn such a VM off.
func TestTestDriver_PowerOff(t *testing.T) {
	p := testDriverProvider(t)
	defer p.Close()
	ctx := context.Background()
	name := fmt.Sprintf("unihv-off-%d", time.Now().UnixNano())
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: name, VCPUs: 1, MemoryMB: 128, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, Format: vp.DiskQcow2}}})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	vm := task.EntityID
	defer func() { _, _ = p.DeleteVM(ctx, vm, vp.DeleteOptions{Force: true, DeleteDisks: true}) }()
	if _, err := p.PowerOp(ctx, vm, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart: %v", err)
	}
	if _, err := p.PowerOp(ctx, vm, vp.PowerOff); err != nil {
		t.Fatalf("PowerOff: %v", err)
	}
	if d, err := p.GetVM(ctx, vm); err != nil || d.State != vp.StateStopped {
		t.Fatalf("after PowerOff: %+v, %v; want stopped", d, err)
	}
	if _, err := p.PowerOp(ctx, vm, vp.PowerOff); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("PowerOff on a stopped VM = %v; want ErrConflict", err)
	}
	// Offline disk resize: the volume grows without a running domain.
	d, _ := p.GetVM(ctx, vm)
	if _, err := p.ResizeDisk(ctx, vm, d.Disks[0].ID, 2); err != nil {
		if strings.Contains(err.Error(), "not supported by the connection driver") {
			t.Skipf("the libvirt test driver has no virStorageVolResize; proven on a real qemu host instead: %v", err)
		}
		t.Fatalf("ResizeDisk on a stopped VM: %v", err)
	}
	if d, _ = p.GetVM(ctx, vm); d.Disks[0].CapacityGB < 1.99 {
		t.Errorf("disk is %.2f GB after the offline resize, want 2", d.Disks[0].CapacityGB)
	}
}
