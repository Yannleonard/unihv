// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package hyperv

import (
	"context"
	"fmt"
	"sync"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// simBackend is a pure-Go, in-memory Hyper-V/WMI fake — the moral equivalent of a
// recorded WMI fixture / mock of the root\virtualization\v2 namespace, faked in Go.
// It lets the Hyper-V provider be constructed and conformance-tested with
// CGO_ENABLED=0 on Linux/alpine and WITHOUT a Windows Hyper-V host (and without any
// WMI dependency in go.mod). It models a tiny but realistic Hyper-V inventory: one
// Failover Cluster, two cluster-node hosts, three VMs whose native WMI EnabledState
// ints exercise the mapping (2=Enabled/running, 2=Enabled/running, 3=Disabled/
// stopped), one Cluster Shared Volume (CSV) + one SMB share, one external virtual
// switch. VM ids use GUID-like Msvm_ComputerSystem.Name values. Concurrency-safe.
type simBackend struct {
	mu        sync.RWMutex
	closed    bool
	hosts     map[string]*hypervHost
	vms       map[string]*hypervVM
	clusters  map[string]*hypervCluster
	storage   []*hypervStorage
	switches  []*hypervSwitch
	snapshots map[string][]vp.Snapshot
	order     []string // stable VM id order for deterministic listing
}

const simVersion = "Microsoft Hyper-V Server 2022 (10.0.20348) / WMI root\\virtualization\\v2"

// newSimBackend returns a seeded in-memory Hyper-V model: 1 failover cluster,
// 2 nodes, 3 VMs (Enabled/Enabled/Disabled), 1 CSV + 1 SMB share, 1 external switch.
func newSimBackend() *simBackend {
	b := &simBackend{
		hosts:     map[string]*hypervHost{},
		vms:       map[string]*hypervVM{},
		clusters:  map[string]*hypervCluster{},
		snapshots: map[string][]vp.Snapshot{},
	}
	b.seed()
	return b
}

func (b *simBackend) seed() {
	const clusterID = "cluster-1"
	b.clusters[clusterID] = &hypervCluster{
		ClusterID: clusterID, Name: "HV-FAILOVER-CL",
		NodeIDs: []string{"node-1", "node-2"}, HAEnabled: true,
	}

	for _, h := range []*hypervHost{
		{HostID: "node-1", Name: "HV-NODE-01", ClusterID: clusterID,
			NodeState: "Up", CPUCores: 32, CPUMHz: 3200,
			MemoryBytes: 256 * (1 << 30), MemUsedMB: 64 * 1024, Version: simVersion},
		{HostID: "node-2", Name: "HV-NODE-02", ClusterID: clusterID,
			NodeState: "Up", CPUCores: 32, CPUMHz: 3200,
			MemoryBytes: 256 * (1 << 30), MemUsedMB: 48 * 1024, Version: simVersion},
	} {
		b.hosts[h.HostID] = h
	}

	b.storage = []*hypervStorage{
		{StorageID: "csv-1", Name: "ClusterStorage Volume1", Type: "csv",
			Path: "C:\\ClusterStorage\\Volume1", CapacityBytes: 4 * 1024 * bytesPerGB,
			FreeBytes: 3 * 1024 * bytesPerGB, HostIDs: []string{"node-1", "node-2"}, Accessible: true},
		{StorageID: "smb-1", Name: "SMB3 VM Store", Type: "smb",
			Path: "\\\\fileserver\\vmstore", CapacityBytes: 8 * 1024 * bytesPerGB,
			FreeBytes: 6 * 1024 * bytesPerGB, HostIDs: []string{"node-1", "node-2"}, Accessible: true},
	}
	b.switches = []*hypervSwitch{
		{SwitchID: "switch-1", Name: "External vSwitch", Type: "external", VLAN: 0},
	}

	// Native WMI EnabledState ints: 2 (Enabled/running), 2, 3 (Disabled/stopped).
	seeds := []struct {
		state enabledState
		host  string
		gen   int
	}{
		{enabledRunning, "node-1", 2},
		{enabledRunning, "node-1", 2},
		{enabledStopped, "node-2", 1},
	}
	for i, s := range seeds {
		// GUID-like Msvm_ComputerSystem.Name
		vmID := fmt.Sprintf("5FD3F32E-0000-4000-8000-00000000000%d", i+1)
		vm := &hypervVM{
			VMID:       vmID,
			Name:       fmt.Sprintf("hyperv-vm-%d", i+1),
			State:      s.state,
			HostID:     s.host,
			ClusterID:  clusterID,
			VCPUs:      4,
			MemoryMB:   8192,
			GuestOS:    "Windows Server 2022",
			Generation: s.gen,
			Disks: []hypervDisk{{
				Index: 0, Label: "Hard Drive 0",
				Path:      fmt.Sprintf("C:\\ClusterStorage\\Volume1\\%s\\%s.vhdx", vmID, vmID),
				StorageID: "csv-1", Format: vp.DiskVHDX, SizeBytes: 60 * bytesPerGB,
			}},
			NICs: []hypervNIC{{
				Index: 0, MAC: fmt.Sprintf("00:15:5D:00:00:0%d", i+1),
				SwitchID: "switch-1", Connected: true,
			}},
			GuestIPs: []string{fmt.Sprintf("10.0.0.2%d", i+1)},
			Created:  1700000000,
		}
		b.vms[vmID] = vm
		b.order = append(b.order, vmID)
	}
}

func (b *simBackend) version() string { return simVersion }

// isLive reports false: this is the in-memory test fake, so ExportVM may safely
// return its placeholder stream (used only by hardware-free conformance tests).
func (b *simBackend) isLive() bool { return false }

func (b *simBackend) healthy() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return !b.closed
}

func (b *simBackend) close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return nil
}

func (b *simBackend) listHosts() []*hypervHost {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]*hypervHost, 0, len(b.hosts))
	for _, h := range b.hosts {
		cp := *h
		out = append(out, &cp)
	}
	return out
}

func (b *simBackend) getHost(hostID string) (*hypervHost, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	h, ok := b.hosts[hostID]
	if !ok {
		return nil, false
	}
	cp := *h
	return &cp, true
}

func (b *simBackend) listVMs() ([]*hypervVM, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]*hypervVM, 0, len(b.vms))
	// stable order: seeded order first, then any newly created (appended) ids
	for _, id := range b.order {
		if vm, ok := b.vms[id]; ok {
			out = append(out, vm)
		}
	}
	return out, nil
}

func (b *simBackend) getVM(vmID string) (*hypervVM, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	vm, ok := b.vms[vmID]
	if !ok {
		return nil, vp.ErrNotFound
	}
	return vm, nil
}

func (b *simBackend) listClusters() []*hypervCluster {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]*hypervCluster, 0, len(b.clusters))
	for _, c := range b.clusters {
		cp := *c
		out = append(out, &cp)
	}
	return out
}

func (b *simBackend) getCluster(clusterID string) (*hypervCluster, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	c, ok := b.clusters[clusterID]
	if !ok {
		return nil, false
	}
	cp := *c
	return &cp, true
}

func (b *simBackend) listStorage() []*hypervStorage {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]*hypervStorage(nil), b.storage...)
}

func (b *simBackend) listSwitches() ([]*hypervSwitch, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]*hypervSwitch(nil), b.switches...), nil
}

// createVM registers the model VM the Provider built from the spec (the simulator
// has no disks or switches to provision, so spec is not consulted).
func (b *simBackend) createVM(_ context.Context, vm *hypervVM, _ vp.VMSpec) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.vms[vm.VMID]; !exists {
		b.order = append(b.order, vm.VMID)
	}
	b.vms[vm.VMID] = vm
	return nil
}

func (b *simBackend) destroyVM(_ context.Context, vmID string, _ vp.DeleteOptions) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.vms[vmID]; !ok {
		return vp.ErrNotFound
	}
	delete(b.vms, vmID)
	delete(b.snapshots, vmID)
	for i, id := range b.order {
		if id == vmID {
			b.order = append(b.order[:i], b.order[i+1:]...)
			break
		}
	}
	return nil
}

// powerOp applies the model state transition: start / resume / reset -> Enabled,
// stop -> Disabled, suspend -> Saved.
func (b *simBackend) powerOp(_ context.Context, vmID string, op vp.PowerOp) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	vm, ok := b.vms[vmID]
	if !ok {
		return vp.ErrNotFound
	}
	switch op {
	case vp.PowerStart, vp.PowerResume, vp.PowerReset:
		vm.State = enabledRunning
	case vp.PowerStop, vp.PowerOff:
		vm.State = enabledStopped
	case vp.PowerSuspend:
		vm.State = enabledSaved
	default:
		return vp.ErrInvalidSpec
	}
	return nil
}

func (b *simBackend) reconfigureVM(_ context.Context, vmID string, spec vp.VMReconfigureSpec) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	vm, ok := b.vms[vmID]
	if !ok {
		return vp.ErrNotFound
	}
	if spec.VCPUs != nil {
		vm.VCPUs = *spec.VCPUs
	}
	if spec.MemoryMB != nil {
		vm.MemoryMB = *spec.MemoryMB
	}
	for i, d := range spec.AddDisks {
		vm.Disks = append(vm.Disks, hypervDisk{
			Index:     len(vm.Disks),
			Label:     fmt.Sprintf("Hard Drive %d", len(vm.Disks)),
			Path:      fmt.Sprintf("%s\\%s\\%s_add%d.vhdx", csvOrDefault(d.StorageID), vm.Name, vm.Name, i),
			StorageID: d.StorageID,
			Format:    diskFormatOrDefault(d.Format),
			SizeBytes: int64(d.CapacityGB * bytesPerGB),
		})
	}
	for _, n := range spec.AddNICs {
		vm.NICs = append(vm.NICs, hypervNIC{
			Index:     len(vm.NICs),
			MAC:       n.MAC,
			SwitchID:  n.NetworkID,
			Connected: true,
		})
	}
	if spec.Labels != nil {
		if vm.Labels == nil {
			vm.Labels = map[string]string{}
		}
		for k, val := range spec.Labels {
			vm.Labels[k] = val
		}
	}
	return nil
}

func (b *simBackend) vmsOnHost(hostID string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	n := 0
	for _, vm := range b.vms {
		if vm.HostID == hostID {
			n++
		}
	}
	return n
}

func (b *simBackend) listSnapshots(vmID string) ([]vp.Snapshot, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	src := b.snapshots[vmID]
	out := make([]vp.Snapshot, len(src))
	copy(out, src)
	return out, nil
}

// createSnapshot appends a checkpoint as a child of the current one and makes it
// current.
func (b *simBackend) createSnapshot(_ context.Context, vmID string, snap vp.Snapshot, _ vp.SnapshotOptions) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.snapshots[vmID] {
		if b.snapshots[vmID][i].IsCurrent {
			snap.ParentID = b.snapshots[vmID][i].ID
		}
		b.snapshots[vmID][i].IsCurrent = false
	}
	b.snapshots[vmID] = append(b.snapshots[vmID], snap)
	return nil
}

func (b *simBackend) applySnapshot(_ context.Context, vmID, snapID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	found := false
	for i := range b.snapshots[vmID] {
		if b.snapshots[vmID][i].ID == snapID {
			found = true
		}
	}
	if !found {
		return vp.ErrNotFound
	}
	for i := range b.snapshots[vmID] {
		b.snapshots[vmID][i].IsCurrent = b.snapshots[vmID][i].ID == snapID
	}
	return nil
}

// deleteSnapshot removes one checkpoint and re-parents its children onto its parent.
func (b *simBackend) deleteSnapshot(_ context.Context, vmID, snapID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	snaps := b.snapshots[vmID]
	idx := -1
	for i := range snaps {
		if snaps[i].ID == snapID {
			idx = i
		}
	}
	if idx < 0 {
		return vp.ErrNotFound
	}
	gone := snaps[idx]
	out := make([]vp.Snapshot, 0, len(snaps)-1)
	for i, s := range snaps {
		if i == idx {
			continue
		}
		if s.ParentID == gone.ID {
			s.ParentID = gone.ParentID
		}
		out = append(out, s)
	}
	b.snapshots[vmID] = out
	return nil
}

// compile-time assertion: *simBackend satisfies wmiBackend.
var _ wmiBackend = (*simBackend)(nil)
