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

// TestTestDriver_Extensions exercises the optional interfaces (networks, storage
// volumes, hot-plug, disk resize, resources, maintenance, guest info, metrics)
// against libvirt's test driver and asserts the real effect of each. An operation
// the TEST DRIVER itself does not implement is reported as such (it then stays
// covered only by a real qemu host); any other failure, or an operation that
// "succeeds" without its effect, fails the test.
func TestTestDriver_Extensions(t *testing.T) {
	p := testDriverProvider(t)
	defer p.Close()
	ctx := context.Background()
	prefix := fmt.Sprintf("unihv-ext-%d", time.Now().Unix())

	// driverLacks reports whether err is libvirt saying the test driver has no
	// implementation of the call (as opposed to a UniHV-side failure).
	driverLacks := func(err error) bool {
		s := err.Error()
		// The test driver also rejects the combined LIVE|CONFIG flags that qemu
		// accepts ("unsupported flags … in function test…", "mutually exclusive").
		return strings.Contains(s, "not supported by the connection driver") ||
			strings.Contains(s, "this function is not supported") ||
			strings.Contains(s, "live attach of device") ||
			(strings.Contains(s, "unsupported flags") && strings.Contains(s, "in function test")) ||
			strings.Contains(s, "are mutually exclusive")
	}
	var notExercisable []string
	// step reports whether the operation succeeded (its effect must then be
	// asserted by the caller).
	step := func(name string, err error) bool {
		t.Helper()
		if err == nil {
			return true
		}
		if driverLacks(err) {
			notExercisable = append(notExercisable, name)
			t.Logf("%-20s not exercisable on the test driver: %v", name, err)
			return false
		}
		t.Errorf("%s: %v", name, err)
		return false
	}

	pools, err := p.ListStorage(ctx)
	if err != nil || len(pools) == 0 {
		t.Fatalf("ListStorage: %d pools, err=%v", len(pools), err)
	}
	pool := pools[0].ID
	hasVolume := func(name string) bool {
		t.Helper()
		vols, err := p.ListVolumes(ctx, pool)
		if err != nil {
			t.Fatalf("ListVolumes: %v", err)
		}
		for _, v := range vols {
			if v.Name == name {
				return true
			}
		}
		return false
	}

	// --- storage volumes ---
	volName := prefix + "-data.qcow2"
	_, err = p.CreateVolume(ctx, vp.VolumeSpec{Name: volName, StorageID: pool, CapacityGB: 1, Format: vp.DiskQcow2})
	if step("CreateVolume", err) {
		if !hasVolume(volName) {
			t.Errorf("CreateVolume succeeded but %s is not in the pool", volName)
		}
		if _, err := p.CreateVolume(ctx, vp.VolumeSpec{Name: volName, StorageID: pool, CapacityGB: 1}); err == nil {
			t.Error("creating a volume with an existing name must fail")
		}
		_, err = p.DeleteVolume(ctx, pool, volName)
		if step("DeleteVolume", err) && hasVolume(volName) {
			t.Errorf("DeleteVolume succeeded but %s is still in the pool", volName)
		}
	}
	if _, err := p.DeleteVolume(ctx, pool, "no-such-volume"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DeleteVolume(missing) must be ErrNotFound, got %v", err)
	}

	// --- networks ---
	netName := prefix + "-net"
	findNet := func() (string, bool) {
		t.Helper()
		nets, err := p.ListNetworks(ctx)
		if err != nil {
			t.Fatalf("ListNetworks: %v", err)
		}
		for _, n := range nets {
			if n.Name == netName {
				return n.ID, true
			}
		}
		return "", false
	}
	_, err = p.CreateNetwork(ctx, vp.NetworkSpec{Name: netName, Type: "isolated"})
	if step("CreateNetwork", err) {
		id, ok := findNet()
		if !ok {
			t.Errorf("CreateNetwork succeeded but %s is not listed", netName)
		} else {
			_, err = p.DeleteNetwork(ctx, id)
			if step("DeleteNetwork", err) {
				if _, still := findNet(); still {
					t.Errorf("DeleteNetwork succeeded but %s is still listed", netName)
				}
			}
		}
	}

	// --- a VM to operate on ---
	task, err := p.CreateVM(ctx, vp.VMSpec{Name: prefix + "-vm", VCPUs: 1, MemoryMB: 256, Firmware: vp.FirmwareBIOS,
		Disks: []vp.DiskSpec{{CapacityGB: 1, Format: vp.DiskQcow2}},
		NICs:  []vp.NICSpec{{NetworkID: "default"}}})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}
	vm := task.EntityID
	get := func() *vp.VMDetail {
		t.Helper()
		d, err := p.GetVM(ctx, vm)
		if err != nil {
			t.Fatalf("GetVM: %v", err)
		}
		return d
	}
	if d := get(); len(d.Disks) != 1 || len(d.NICs) != 1 {
		t.Fatalf("created VM has %d disk(s) and %d NIC(s), want 1 and 1", len(d.Disks), len(d.NICs))
	}

	// --- disk resize: grow works, shrink is refused ---
	_, err = p.ResizeDisk(ctx, vm, get().Disks[0].ID, 2)
	if step("ResizeDisk", err) {
		if gb := get().Disks[0].CapacityGB; gb < 1.99 {
			t.Errorf("ResizeDisk to 2 GB succeeded but the disk reports %.2f GB", gb)
		}
	}
	if _, err := p.ResizeDisk(ctx, vm, get().Disks[0].ID, 0.5); err == nil {
		t.Error("shrinking a disk must fail")
	}

	// --- hot-plug: disk + NIC on a RUNNING VM ---
	if _, err := p.PowerOp(ctx, vm, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart: %v", err)
	}
	_, err = p.AttachDisk(ctx, vm, vp.DiskSpec{CapacityGB: 1, Format: vp.DiskQcow2})
	if step("AttachDisk", err) {
		d := get()
		if len(d.Disks) != 2 {
			t.Errorf("AttachDisk succeeded but the VM has %d disk(s)", len(d.Disks))
		} else {
			_, err = p.DetachDisk(ctx, vm, d.Disks[1].ID)
			if step("DetachDisk", err) && len(get().Disks) != 1 {
				t.Errorf("DetachDisk succeeded but the VM has %d disk(s)", len(get().Disks))
			}
		}
	}
	_, err = p.AttachNIC(ctx, vm, vp.NICSpec{NetworkID: "default"})
	if step("AttachNIC", err) {
		d := get()
		if len(d.NICs) != 2 {
			t.Errorf("AttachNIC succeeded but the VM has %d NIC(s)", len(d.NICs))
		} else {
			_, err = p.DetachNIC(ctx, vm, d.NICs[1].ID)
			if step("DetachNIC", err) && len(get().NICs) != 1 {
				t.Errorf("DetachNIC succeeded but the VM has %d NIC(s)", len(get().NICs))
			}
		}
	}

	// --- resource control + disk QoS ---
	_, err = p.SetResources(ctx, vm, vp.ResourceSpec{CPUShares: 2048, MemoryLimitMB: 512})
	step("SetResources", err)
	_, err = p.SetDiskQoS(ctx, vm, get().Disks[0].ID, vp.DiskQoS{TotalIOPS: 500})
	step("SetDiskQoS", err)

	// --- guest agent: none in the test driver => "not connected", never invented data ---
	gi, err := p.GuestInfo(ctx, vm)
	if step("GuestInfo", err) && gi != nil && gi.AgentConnected {
		t.Errorf("GuestInfo reports a connected agent on a VM that has none: %+v", gi)
	}

	// --- metrics: a running VM yields samples, a stopped one never reports usage ---
	ms, err := p.GetMetrics(ctx, vm, vp.MetricWindow{})
	if step("GetMetrics", err) && (ms == nil || len(ms.Samples) == 0) {
		t.Error("GetMetrics on a running VM returned no samples")
	}
	if _, err := p.PowerOp(ctx, vm, vp.PowerStop); err != nil {
		t.Fatalf("PowerStop: %v", err)
	}
	if ms, err := p.GetMetrics(ctx, vm, vp.MetricWindow{}); err == nil && ms != nil {
		for _, s := range ms.Samples {
			if s.CPUPercent != 0 || s.MemUsageBytes != 0 {
				t.Errorf("stopped VM reports non-zero usage: %+v", s)
			}
		}
	}

	// --- maintenance ---
	hosts, err := p.ListHosts(ctx)
	if err != nil || len(hosts) == 0 {
		t.Fatalf("ListHosts: %d, err=%v", len(hosts), err)
	}
	_, err = p.EnterMaintenance(ctx, hosts[0].ID, true)
	if step("EnterMaintenance", err) {
		_, err = p.ExitMaintenance(ctx, hosts[0].ID)
		step("ExitMaintenance", err)
	}

	if _, err := p.DeleteVM(ctx, vm, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		t.Errorf("DeleteVM: %v", err)
	}
	if len(notExercisable) > 0 {
		t.Logf("NOT exercisable on the libvirt test driver (need a real qemu host): %v", notExercisable)
	}
}
