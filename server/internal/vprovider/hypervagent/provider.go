// Package hypervagent adapts authoritative inventory received from an outbound
// Windows agent to the common hypervisor provider seam.
package hypervagent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gtek-it/castor/server/internal/agentgateway"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// errUnavailable covers BOTH "no live mTLS session" and "session up but the agent
// has not pushed an inventory frame yet": in either case there is no authoritative
// inventory, and this provider returns that error instead of inventing one.
var errUnavailable = errors.New("hyperv agent: authoritative inventory unavailable (agent disconnected, or no inventory frame received yet)")

// agentConn is the narrow view of *agentgateway.Gateway that this provider uses.
// It exists so the hello-token -> capability mapping in Capabilities() can be
// unit-tested with a stub declaring an arbitrary token set; the only production
// implementation is *agentgateway.Gateway (server/internal/agentgateway/gateway.go),
// and New() still takes the concrete type so no caller changes.
type agentConn interface {
	// HasCapability reports a token declared by the CURRENTLY LIVE session only.
	HasCapability(agentID, capability string) bool
	Connected(agentID string) bool
	Inventory(agentID string) (agentgateway.Inventory, bool)
	Call(ctx context.Context, agentID, method string, params any, result any) error
}

type Provider struct {
	id      string
	gateway agentConn
}

func New(id string, gateway *agentgateway.Gateway) *Provider {
	return &Provider{id: id, gateway: gateway}
}

func (p *Provider) Kind() vp.HypervisorKind { return vp.KindHyperV }
func (p *Provider) ID() string              { return p.id }

// Capabilities is derived ENTIRELY from the capability tokens the connected agent
// declared in its hello frame (server/cmd/hyperv-agent/main_windows.go). The lookup
// is agentgateway.Gateway.HasCapability, which reads the live session, so a stale
// database row can never light up a feature and a disconnected agent advertises
// nothing at all.
//
//	hello token     capability bits advertised
//	--------------  ----------------------------------------------------------------
//	inventory.read  CapListHosts|CapListVMs|CapGetVM|CapListStorage|CapListNetworks
//	                (CapGetVM also gates the targeted "vm.get" RPC, which the agent
//	                gates on this same token)
//	vm.power        CapPowerStart|CapPowerStop|CapPowerSuspend
//	vm.create       CapCreateVM
//	vm.delete       CapDeleteVM
//	console.native  CapConsole|CapNativeConsole  (kept COUPLED: the UI derives the
//	                Console tab from the "console" token and only then picks the
//	                native VMConnect renderer)
//	iso.cache       CapSharedISO (NOT CapStorageWrite: the agent pulls the image by id
//	                over the mTLS gateway and verifies its digest, without implementing
//	                any of ListVolumes/CreateVolume/DeleteVolume/UploadISO)
//	metrics         CapMetrics ("metrics.get" -> the agent's LOCAL hyperv.NewLive
//	                metrics backend, i.e. root\cimv2 Win32_PerfFormattedData_HyperV_*)
//	vm.snapshot     CapSnapshot|CapRevertSnapshot ("snapshot.list/create/revert/delete",
//	                driven on the host by Get-VMSnapshot / Checkpoint-VM /
//	                Restore-VMSnapshot / Remove-VMSnapshot with a post-condition check)
//	network.write   CapNetworkWrite ("net.create"/"net.delete" ->
//	                Msvm_VirtualEthernetSwitchManagementService DefineSystem/DestroySystem)
//	cluster.read    CapListClusters|CapNodeState ("cluster.list"/"node.state" ->
//	                MSCluster_Cluster / MSCluster_Node)
//
// Deliberately NOT advertised, whatever the agent declares:
//   - CapStorageWrite: this provider implements none of ListVolumes/CreateVolume/
//     DeleteVolume/UploadISO, i.e. it does not satisfy vp.StorageProvider at all, so
//     the bit only lit up UI affordances ("Volumes", "Upload ISO") whose requests can
//     never be served. It comes back the day the storage RPCs land on the agent AND
//     this provider implements vp.StorageProvider.
//   - CapPowerReset: there is no reset RPC in the gateway's method allowlist, and the
//     in-process hyperv core maps reset onto start — which is not a reset.
//   - CapClusterTopology: cluster.read brings cluster.list and node.state ONLY. There
//     is no cluster.topology RPC on the agent nor in the gateway allowlist, so
//     GetClusterTopology below stays ErrUnsupported and this bit stays dark — the two
//     must move together or the Topology tab renders a request that cannot be served.
//   - CapReconfigureVM, CapClone, CapMigrate, CapExport, CapEvents: no RPC exists for
//     any of them on either side, and their methods below still return ErrUnsupported.
//
// KNOWN IMPRECISION, stated rather than hidden: the agent declares "metrics"
// unconditionally at hello time, because it cannot cheaply probe root\cimv2 there
// (its host-metrics path answers with zeroes instead of ErrUnsupported when that
// namespace is down — hyperv/live_windows_metrics.go hostMetrics). So CapMetrics
// means "the connected agent claims a metrics backend", and a host whose perf
// namespace is unreachable surfaces that as an ERROR from GetMetrics, not as a
// missing bit.
//
// Until this was token-derived the provider advertised 12 bits unconditionally: a
// live 0.1.0 agent declaring only inventory.read + vm.power still showed "Create VM",
// "Delete" and "Upload ISO" in the UI, and every click returned 500/405.
func (p *Provider) Capabilities() vp.CapabilityMatrix {
	var caps vp.CapabilityMatrix
	if p.gateway.HasCapability(p.id, "inventory.read") {
		caps |= vp.CapListHosts | vp.CapListVMs | vp.CapGetVM | vp.CapListStorage | vp.CapListNetworks
	}
	if p.gateway.HasCapability(p.id, "vm.power") {
		caps |= vp.CapPowerStart | vp.CapPowerStop | vp.CapPowerSuspend
	}
	if p.gateway.HasCapability(p.id, "vm.create") {
		caps |= vp.CapCreateVM
	}
	if p.gateway.HasCapability(p.id, "vm.delete") {
		caps |= vp.CapDeleteVM
	}
	if p.gateway.HasCapability(p.id, "console.native") {
		caps |= vp.CapConsole | vp.CapNativeConsole
	}
	if p.gateway.HasCapability(p.id, "iso.cache") {
		caps |= vp.CapSharedISO
	}
	if p.gateway.HasCapability(p.id, "metrics") {
		caps |= vp.CapMetrics
	}
	if p.gateway.HasCapability(p.id, "vm.snapshot") {
		caps |= vp.CapSnapshot | vp.CapRevertSnapshot
	}
	if p.gateway.HasCapability(p.id, "network.write") {
		caps |= vp.CapNetworkWrite
	}
	if p.gateway.HasCapability(p.id, "cluster.read") {
		caps |= vp.CapListClusters | vp.CapNodeState
	}
	return caps
}

// requireToken turns an operation the connected agent never declared into
// vp.ErrUnsupported (405) instead of an opaque RPC failure from the far end. This
// guard is load-bearing, not merely cosmetic: the API's VMPowerOp/VMCreate/VMDelete
// handlers (server/internal/api/vm_mutations.go) call the provider WITHOUT checking
// the capability bits first, so hiding the button in the UI is not enough.
func (p *Provider) requireToken(token string) error {
	if !p.gateway.HasCapability(p.id, token) {
		return fmt.Errorf("hyperv agent: %w: the connected agent did not declare the %q capability", vp.ErrUnsupported, token)
	}
	return nil
}

// callTask issues one task-returning RPC and REFUSES an empty task.
//
// agentgateway.Gateway.Call leaves the destination struct untouched when the
// response frame carries no result field, and json.Unmarshal of a literal `null`
// is likewise a no-op. Without this check either case would surface as a
// *vp.Task with no id, no state and no message — an operation the UI reports as
// started while nothing on the host confirmed it ran. Every task the agent builds
// carries an id (store.NewUUID() in createVMOnHost/deleteVMOnHost/the checkpoint
// helpers, and hyperv.Provider.finishTask for the in-process ops), so an id-less
// task can only mean a protocol mismatch, and saying so is the honest answer.
func (p *Provider) callTask(ctx context.Context, method string, params any, timeout time.Duration) (*vp.Task, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var task vp.Task
	if err := p.gateway.Call(callCtx, p.id, method, params, &task); err != nil {
		return nil, err
	}
	if task.ID == "" {
		return nil, fmt.Errorf("hyperv agent: %q returned no task: the agent answered without the task describing what it did on the host, so the result is unknown", method)
	}
	return &task, nil
}

// inventorySnapshot returns the last authoritative inventory frame, or an error
// explaining precisely why there is none. It never substitutes a default value.
func (p *Provider) inventorySnapshot() (agentgateway.Inventory, error) {
	if err := p.requireToken("inventory.read"); err != nil {
		return agentgateway.Inventory{}, err
	}
	inv, ok := p.gateway.Inventory(p.id)
	if !ok || !p.gateway.Connected(p.id) {
		return agentgateway.Inventory{}, errUnavailable
	}
	return inv, nil
}

func (p *Provider) Close() error { return nil }

func (p *Provider) HealthCheck(context.Context) (vp.HealthStatus, error) {
	now := time.Now().UTC()
	if !p.gateway.Connected(p.id) {
		return vp.HealthStatus{Healthy: false, Message: "Hyper-V agent disconnected", CheckedAt: now}, nil
	}
	if _, ok := p.gateway.Inventory(p.id); !ok {
		return vp.HealthStatus{Healthy: false, Message: "Waiting for authoritative Hyper-V inventory", CheckedAt: now}, nil
	}
	return vp.HealthStatus{Healthy: true, Message: "Hyper-V agent connected over mTLS", CheckedAt: now}, nil
}

func (p *Provider) ListHosts(context.Context) ([]vp.Host, error) {
	inv, err := p.inventorySnapshot()
	if err != nil {
		return nil, err
	}
	return append([]vp.Host(nil), inv.Hosts...), nil
}

func (p *Provider) ListVMs(_ context.Context, opts vp.ListOptions) ([]vp.VM, error) {
	inv, err := p.inventorySnapshot()
	if err != nil {
		return nil, err
	}
	out := make([]vp.VM, 0, len(inv.VMs))
	for _, vm := range inv.VMs {
		if opts.HostID != "" && vm.HostID != opts.HostID {
			continue
		}
		if opts.ClusterID != "" && vm.ClusterID != opts.ClusterID {
			continue
		}
		if opts.State != "" && vm.State != opts.State {
			continue
		}
		out = append(out, vm)
	}
	return out, nil
}

// GetVM answers from the agent's TARGETED "vm.get" RPC, which runs a
// SELECT ... FROM Msvm_ComputerSystem WHERE Name='<guid>' against
// root\virtualization\v2 ON THE HOST and returns a VMDetail whose Raw carries the
// projection of that query. The 60 s inventory push carries no Raw at all, which is
// exactly why the Inspect panel was empty for a VM the VM list already showed.
//
// FALLBACK, and ONLY on vp.ErrUnsupported: an agent older than 0.7.0 has no vm.get
// handler and refuses the method, which the gateway classifies as ErrUnsupported
// (from the response frame's code on 0.7.0+, from the "unsupported RPC method"
// message text on the agents built before that field existed). Those agents keep the
// previous behaviour — the VM projected out of the last inventory frame, WITHOUT Raw
// — instead of regressing a working Inspect tab to a 405 the day this shipped.
//
// Every OTHER failure is returned as is. In particular ErrNotFound from the host is
// authoritative and is NOT retried against the cache: serving a VM the host says is
// gone, out of a snapshot up to 60 s old, is the stale-read this seam exists to avoid.
func (p *Provider) GetVM(ctx context.Context, id string) (*vp.VMDetail, error) {
	if err := p.requireToken("inventory.read"); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, vp.ErrInvalidSpec
	}
	// Slightly above the agent's own 30 s budget for this handler, so a slow host
	// answers with ITS error rather than being cut off by ours.
	callCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	var detail vp.VMDetail
	err := p.gateway.Call(callCtx, p.id, "vm.get", map[string]any{"vmId": id}, &detail)
	switch {
	case err == nil:
		if detail.ID == "" {
			return nil, fmt.Errorf("hyperv agent: vm.get answered without a VM identity for %q", id)
		}
		return &detail, nil
	case errors.Is(err, vp.ErrUnsupported):
		return p.vmFromInventory(id)
	default:
		return nil, err
	}
}

// vmFromInventory projects one VM out of the last authoritative inventory frame.
// The VMDetail it returns has NO Raw: the inventory push does not carry the
// hypervisor-native document, and an empty Raw is what tells the Inspect panel there
// is no native object to show. It is deliberately not filled with a re-marshalled
// copy of the normalized VM, which would look like an engine document and be none.
func (p *Provider) vmFromInventory(id string) (*vp.VMDetail, error) {
	inv, err := p.inventorySnapshot()
	if err != nil {
		return nil, err
	}
	for _, vm := range inv.VMs {
		if vm.ID == id {
			return &vp.VMDetail{VM: vm}, nil
		}
	}
	return nil, vp.ErrNotFound
}

// ListClusters forwards to the agent's "cluster.list" RPC (MSCluster_Cluster +
// MSCluster_Node through the agent's local provider). A host WITHOUT the Failover
// Clustering feature has no root\MSCluster namespace and answers with an EMPTY list;
// neither the agent nor this method synthesizes a single-node cluster for it.
func (p *Provider) ListClusters(ctx context.Context) ([]vp.Cluster, error) {
	if err := p.requireToken("cluster.read"); err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var clusters []vp.Cluster
	// An empty params object rather than nil: the agent's frame decoder is fed a
	// concrete JSON value for every other method, and this keeps that uniform.
	if err := p.gateway.Call(callCtx, p.id, "cluster.list", map[string]any{}, &clusters); err != nil {
		return nil, err
	}
	return clusters, nil
}
func (p *Provider) ListStorage(context.Context) ([]vp.StoragePool, error) {
	inv, err := p.inventorySnapshot()
	if err != nil {
		return nil, err
	}
	return append([]vp.StoragePool(nil), inv.Storage...), nil
}
func (p *Provider) ListNetworks(context.Context) ([]vp.Network, error) {
	inv, err := p.inventorySnapshot()
	if err != nil {
		return nil, err
	}
	return append([]vp.Network(nil), inv.Networks...), nil
}
func (p *Provider) CreateVM(ctx context.Context, spec vp.VMSpec) (*vp.Task, error) {
	if err := p.requireToken("vm.create"); err != nil {
		return nil, err
	}
	if spec.Name == "" || spec.VCPUs <= 0 || spec.MemoryMB < 512 {
		return nil, vp.ErrInvalidSpec
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var task vp.Task
	if err := p.gateway.Call(callCtx, p.id, "vm.create", spec, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

// SyncSharedISO asks the agent to pull the master ISO from the mTLS gateway and
// materialize it in one of its own storage pools ("iso.cache" RPC). It is gated on
// the iso.cache token so an agent that never declared it gets 405 rather than an
// "unknown method" error from the far end.
//
// NOTE for the reader auditing why the ISO button is greyed out: the API's ISOSync
// handler (server/internal/api/iso_library.go, the CapStorageWrite check) requires
// CapStorageWrite in ADDITION to the SharedISOProvider assertion, and this provider
// no longer advertises that bit because it implements no volume write path at all.
// So the shared-ISO route is unreachable from the API today. That is a gap, not a
// lie — it is fixed either by implementing vp.StorageProvider here, or by having the
// API gate the SharedISOProvider branch on its own capability instead.
func (p *Provider) SyncSharedISO(ctx context.Context, storageID string, iso vp.SharedISO) (*vp.Volume, error) {
	if err := p.requireToken("iso.cache"); err != nil {
		return nil, err
	}
	if storageID == "" || iso.ID == "" || iso.Name == "" || iso.SizeBytes <= 0 || iso.SHA256 == "" {
		return nil, vp.ErrInvalidSpec
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	var volume vp.Volume
	params := map[string]any{"storageId": storageID, "iso": iso}
	if err := p.gateway.Call(callCtx, p.id, "iso.cache", params, &volume); err != nil {
		return nil, err
	}
	return &volume, nil
}

// PowerOp forwards start/stop/suspend/resume to the agent's "vm.power" RPC. Each
// op is checked against the bit it needs (vp.PowerOpCapability), which is itself
// derived from the hello tokens — so reset returns ErrUnsupported here: the agent
// exposes no reset RPC and mapping it onto start would be a silent lie.
func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
	}
	if !p.Capabilities().Has(vp.PowerOpCapability(op)) {
		return nil, fmt.Errorf("hyperv agent: %w: power operation %q is not available on this agent", vp.ErrUnsupported, op)
	}
	callCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	var task vp.Task
	if err := p.gateway.Call(callCtx, p.id, "vm.power", map[string]any{"vmId": vmID, "op": op}, &task); err != nil {
		return nil, err
	}
	return &task, nil
}
func (p *Provider) DeleteVM(ctx context.Context, vmID string, opts vp.DeleteOptions) (*vp.Task, error) {
	if err := p.requireToken("vm.delete"); err != nil {
		return nil, err
	}
	if vmID == "" {
		return nil, vp.ErrInvalidSpec
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var task vp.Task
	params := map[string]any{"vmId": vmID, "force": opts.Force, "deleteDisks": opts.DeleteDisks}
	if err := p.gateway.Call(callCtx, p.id, "vm.delete", params, &task); err != nil {
		return nil, err
	}
	return &task, nil
}
func (p *Provider) Console(_ context.Context, vmID string) (*vp.ConsoleEndpoint, error) {
	if err := p.requireToken("console.native"); err != nil {
		return nil, err
	}
	// Existence is checked against the last inventory frame, NOT the vm.get RPC:
	// this is the check Console has always made, and opening a console must not
	// start depending on a live WMI round-trip to the host now that GetVM does one.
	if _, err := p.vmFromInventory(vmID); err != nil {
		return nil, err
	}
	return &vp.ConsoleEndpoint{Kind: vp.ConsoleNative, Path: "agent-mtls"}, nil
}
func (p *Provider) NativeConsoleFrame(ctx context.Context, vmID string, width, height int) (*vp.NativeConsoleFrame, error) {
	if err := p.requireToken("console.native"); err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var frame vp.NativeConsoleFrame
	if err := p.gateway.Call(callCtx, p.id, "console.frame", map[string]any{"vmId": vmID, "width": width, "height": height}, &frame); err != nil {
		return nil, err
	}
	return &frame, nil
}
func (p *Provider) NativeConsoleKey(ctx context.Context, vmID string, keyCode uint32, down bool) error {
	if err := p.requireToken("console.native"); err != nil {
		return err
	}
	return p.gateway.Call(ctx, p.id, "console.key", map[string]any{"vmId": vmID, "keyCode": keyCode, "down": down}, nil)
}

// NativeConsoleMouse forwards a NORMALIZED pointer position (0..vp.NativeConsoleAbsMax)
// to the agent, which expands it with the guest's real screen resolution — the frame is
// a scaled thumbnail, so frame pixels are not a valid position. absMax travels with the
// call so the agent can reject a version skew explicitly instead of pointing somewhere
// wrong (agents older than 0.6.0 expected frame pixels and will return a clear error).
func (p *Provider) NativeConsoleMouse(ctx context.Context, vmID string, x, y int, buttons uint8) error {
	if err := p.requireToken("console.native"); err != nil {
		return err
	}
	params := map[string]any{"vmId": vmID, "x": x, "y": y, "absMax": vp.NativeConsoleAbsMax, "buttons": buttons}
	return p.gateway.Call(ctx, p.id, "console.mouse", params, nil)
}
func (p *Provider) NativeConsoleCtrlAltDel(ctx context.Context, vmID string) error {
	if err := p.requireToken("console.native"); err != nil {
		return err
	}
	return p.gateway.Call(ctx, p.id, "console.ctrl_alt_del", map[string]any{"vmId": vmID}, nil)
}

// --- checkpoints (vm.snapshot token) ---
//
// None of these proxy the agent's in-process hyperv.Provider snapshot methods: on
// the Windows build those discard the WMI ReturnValue and always report success with
// a fabricated "checkpoint-N" id. The agent instead drives Get-VMSnapshot /
// Checkpoint-VM / Restore-VMSnapshot / Remove-VMSnapshot and verifies the
// post-condition before calling any of them done, so what arrives here is a task
// carrying the REAL checkpoint GUID Hyper-V assigned.

// ListSnapshots returns the VM's real checkpoints ("snapshot.list" -> Get-VMSnapshot,
// with the current checkpoint resolved from Get-VM .ParentSnapshotId).
//
// A nil slice with a nil error means the VM genuinely has NO checkpoints: the agent
// distinguishes that from a failed read and returns an error for the latter.
//
// KNOWN GAP, so the reader does not mistake it for a measurement: Snapshot.HasMemory
// is false on EVERY item. Whether a Hyper-V checkpoint captured guest memory follows
// the VM's CheckpointType and its power state at capture time, and Get-VMSnapshot
// exposes nothing the agent can read to decide it truthfully.
func (p *Provider) ListSnapshots(ctx context.Context, vmID string) ([]vp.Snapshot, error) {
	if err := p.requireToken("vm.snapshot"); err != nil {
		return nil, err
	}
	if vmID == "" {
		return nil, vp.ErrInvalidSpec
	}
	callCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	var snapshots []vp.Snapshot
	if err := p.gateway.Call(callCtx, p.id, "snapshot.list", map[string]any{"vmId": vmID}, &snapshots); err != nil {
		return nil, err
	}
	return snapshots, nil
}

// Snapshot takes a checkpoint ("snapshot.create" -> Checkpoint-VM -Passthru, verified
// against Get-VMSnapshot before the task is reported succeeded).
//
// Description/Memory/Quiesce are FORWARDED rather than dropped or pre-refused here:
// the agent is the authority on what its Hyper-V build can honour, and it refuses
// each of them by name with the reason (no cmdlet writes a checkpoint's Notes;
// memory/quiesce follow the VM's CheckpointType, not a per-call flag). Filtering them
// in this process would duplicate that policy and drift from it. The UI's defaults
// are "" / false, so the default path is a plain accepted checkpoint.
func (p *Provider) Snapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	if err := p.requireToken("vm.snapshot"); err != nil {
		return nil, err
	}
	if vmID == "" || opts.Name == "" {
		return nil, vp.ErrInvalidSpec
	}
	params := map[string]any{
		"vmId":        vmID,
		"name":        opts.Name,
		"description": opts.Description,
		"memory":      opts.Memory,
		"quiesce":     opts.Quiesce,
	}
	// Above the agent's own 5-minute budget for Checkpoint-VM. The caller's request
	// context is usually much shorter and wins; this bound only stops a wedged
	// session from holding the call open forever.
	return p.callTask(ctx, "snapshot.create", params, 6*time.Minute)
}

// RevertSnapshot applies a checkpoint ("snapshot.revert" -> Restore-VMSnapshot, then
// verifies Get-VM .ParentSnapshotId really points at it — the only evidence the
// restore took effect).
func (p *Provider) RevertSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if err := p.requireToken("vm.snapshot"); err != nil {
		return nil, err
	}
	if vmID == "" || snapID == "" {
		return nil, vp.ErrInvalidSpec
	}
	return p.callTask(ctx, "snapshot.revert", map[string]any{"vmId": vmID, "snapshotId": snapID}, 6*time.Minute)
}

// DeleteSnapshot removes ONE checkpoint ("snapshot.delete" -> Remove-VMSnapshot,
// verified absent from Get-VMSnapshot afterwards). It implements vp.SnapshotManager,
// which api.VMSnapshotDelete type-asserts IN ADDITION to requiring CapSnapshot — a
// bit without this method would answer 405 no matter what the agent supports.
//
// The task's message says so, but it bears repeating here: the checkpoint is gone
// from the tree while the differencing-disk merge continues in the background, so
// the reclaimed space appears later than the success.
func (p *Provider) DeleteSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if err := p.requireToken("vm.snapshot"); err != nil {
		return nil, err
	}
	if vmID == "" || snapID == "" {
		return nil, vp.ErrInvalidSpec
	}
	return p.callTask(ctx, "snapshot.delete", map[string]any{"vmId": vmID, "snapshotId": snapID}, 4*time.Minute)
}

// --- virtual switches (network.write token) ---

// CreateNetwork defines a virtual switch ("net.create" ->
// Msvm_VirtualEthernetSwitchManagementService.DefineSystem through the agent's local
// provider, which checks the WMI ReturnValue and resolves the new switch's GUID).
//
// The spec crosses INLINE, exactly like vm.create, because that is the shape the
// agent unmarshals. It is not filtered here beyond an empty name: the agent refuses
// external/internal/nat/bridge types, VLAN tags, CIDRs and bridge bindings BY NAME,
// because its DefineSystem call creates a switch with no port connections — a PRIVATE
// switch. Restating that policy in this process would let the two drift apart, and
// the drift would present as a switch created with properties it does not have.
func (p *Provider) CreateNetwork(ctx context.Context, spec vp.NetworkSpec) (*vp.Task, error) {
	if err := p.requireToken("network.write"); err != nil {
		return nil, err
	}
	if spec.Name == "" {
		return nil, vp.ErrInvalidSpec
	}
	return p.callTask(ctx, "net.create", spec, 2*time.Minute)
}

// DeleteNetwork destroys a virtual switch ("net.delete" -> DestroySystem, then polls
// until the switch object is really gone). networkID is the switch's Name (a GUID) or
// its ElementName; the agent validates the shape and resolves it.
func (p *Provider) DeleteNetwork(ctx context.Context, networkID string) (*vp.Task, error) {
	if err := p.requireToken("network.write"); err != nil {
		return nil, err
	}
	if networkID == "" {
		return nil, vp.ErrInvalidSpec
	}
	return p.callTask(ctx, "net.delete", map[string]any{"networkId": networkID}, 2*time.Minute)
}

// --- cluster & HA (cluster.read token) ---

// NodeState reports one cluster node's state ("node.state" -> MSCluster_Node through
// the agent's local provider). On a standalone host the only node is the machine the
// agent runs on.
func (p *Provider) NodeState(ctx context.Context, nodeID string) (*vp.NodeState, error) {
	if err := p.requireToken("cluster.read"); err != nil {
		return nil, err
	}
	if nodeID == "" {
		return nil, vp.ErrInvalidSpec
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var state vp.NodeState
	if err := p.gateway.Call(callCtx, p.id, "node.state", map[string]any{"nodeId": nodeID}, &state); err != nil {
		return nil, err
	}
	if state.NodeID == "" {
		// The agent's provider always names the node it describes, so an unnamed
		// answer is a protocol mismatch — not a node in an unknown state.
		return nil, fmt.Errorf("hyperv agent: node.state answered without a node identity for %q", nodeID)
	}
	return &state, nil
}

// --- observability (metrics token) ---

// metricUntilSkew is how far in the past a window's Until may sit and still be
// answerable. The agent reads FORMATTED perf counters, which are instantaneous: the
// answer is at most one sample stamped "now". A window that ended long ago cannot
// contain that sample, so honouring it would mean returning a reading from outside
// the range that was asked for. The tolerance matches the clock-skew allowance the
// agent applies to the window's start.
const metricUntilSkew = 5 * time.Minute

// GetMetrics returns REAL Hyper-V perf counters ("metrics.get"). The agent runs
// hyperv.NewLive, i.e. the COM/WMI build, whose metrics backend reads root\cimv2
// Win32_PerfFormattedData_HyperV_Hypervisor_Virtual_Processor (PercentGuestRunTime),
// _HyperV_VM_Memory (PhysicalMemory), _HyperV_Virtual_Network_Adapter and
// _HyperV_Virtual_Storage_Device.
//
// Two answers are deliberately NOT samples, on the agent side: a VM that is not
// running yields ZERO samples (never a fabricated idle load), and an unreachable
// root\cimv2 yields ErrUnsupported, which arrives here as a 405-mapped error.
//
// window.Until is not sent because there is no method parameter for it and no history
// to select from; a window that already closed is refused above rather than answered
// with a "now" reading that falls outside it. window.Since IS sent, and is omitted
// entirely when zero — a zero time.Time's Unix() is a large negative number the agent
// rejects as out of range.
func (p *Provider) GetMetrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	if err := p.requireToken("metrics"); err != nil {
		return nil, err
	}
	if entityID == "" {
		return nil, vp.ErrInvalidSpec
	}
	if !window.Until.IsZero() && window.Until.Before(time.Now().Add(-metricUntilSkew)) {
		return nil, fmt.Errorf("hyperv agent: %w: this agent reads instantaneous Hyper-V perf counters and keeps no metric history, so a window ending at %s cannot be served", vp.ErrUnsupported, window.Until.UTC().Format(time.RFC3339))
	}
	params := map[string]any{"entityId": entityID, "stepSeconds": window.StepSecond}
	if !window.Since.IsZero() {
		params["sinceUnix"] = window.Since.Unix()
	}
	callCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	var series vp.MetricSeries
	if err := p.gateway.Call(callCtx, p.id, "metrics.get", params, &series); err != nil {
		return nil, err
	}
	if series.EntityID == "" {
		// Both of the agent's metric paths stamp the series with the entity they
		// measured, so an unnamed series means nothing was measured. An empty
		// Samples list is a legitimate answer (the VM is not running); an unnamed
		// series is not, and must not be rendered as "no load".
		return nil, fmt.Errorf("hyperv agent: metrics.get answered without a series for %q", entityID)
	}
	return &series, nil
}

// --- still unsupported: no RPC exists on the agent NOR in the gateway allowlist ---
//
// Each of these needs all three layers (agent handler + gateway allowlist + provider)
// before its capability bit may be lit. Capabilities() advertises none of them.

func (p *Provider) ReconfigureVM(context.Context, string, vp.VMReconfigureSpec) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) Clone(context.Context, string, vp.CloneSpec) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) MigrateVM(context.Context, string, string, vp.MigrateOptions) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) ExportVM(context.Context, string, vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	return nil, nil, vp.ErrUnsupported
}

// GetClusterTopology stays unsupported even when the agent declares cluster.read:
// that token brings cluster.list and node.state only. Answering it by stitching those
// two together here would invent the vm -> node placement map a Topology carries.
func (p *Provider) GetClusterTopology(context.Context, string) (*vp.Topology, error) {
	return nil, vp.ErrUnsupported
}

// StreamEvents stays unsupported: the agent pushes inventory frames on a timer and
// emits no event stream, so there is nothing to relay. A channel that never delivers
// would read as "this host is idle".
func (p *Provider) StreamEvents(context.Context) (<-chan vp.Event, error) {
	return nil, vp.ErrUnsupported
}

// Compile-time proof that this provider satisfies the optional interfaces whose
// capability bits Capabilities() can now light up. The API type-asserts EVERY one of
// them IN ADDITION to checking the bit (server/internal/api/vm_ext.go), so a bit
// without its interface is a capability the UI shows and the router answers 405 to —
// exactly the lie the previous wave removed. Adding a bit above without its interface
// here breaks the build instead of shipping.
var (
	_ vp.HypervisorProvider    = (*Provider)(nil)
	_ vp.NetworkWriter         = (*Provider)(nil)
	_ vp.SnapshotManager       = (*Provider)(nil)
	_ vp.SharedISOProvider     = (*Provider)(nil)
	_ vp.ConsoleProvider       = (*Provider)(nil)
	_ vp.NativeConsoleProvider = (*Provider)(nil)
)
