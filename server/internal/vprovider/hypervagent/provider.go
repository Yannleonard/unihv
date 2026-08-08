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
//	vm.power        CapPowerStart|CapPowerStop|CapPowerSuspend
//	vm.create       CapCreateVM
//	vm.delete       CapDeleteVM
//	console.native  CapConsole|CapNativeConsole  (kept COUPLED: the UI derives the
//	                Console tab from the "console" token and only then picks the
//	                native VMConnect renderer)
//	iso.cache       CapSharedISO (NOT CapStorageWrite: the agent pulls the image by id
//	                over the mTLS gateway and verifies its digest, without implementing
//	                any of ListVolumes/CreateVolume/DeleteVolume/UploadISO)
//
// Deliberately NOT advertised, whatever the agent declares:
//   - CapStorageWrite: this provider implements none of ListVolumes/CreateVolume/
//     DeleteVolume/UploadISO, i.e. it does not satisfy vp.StorageProvider at all, so
//     the bit only lit up UI affordances ("Volumes", "Upload ISO") whose requests can
//     never be served. It comes back the day the storage RPCs land on the agent AND
//     this provider implements vp.StorageProvider.
//   - CapPowerReset: there is no reset RPC in the gateway's method allowlist, and the
//     in-process hyperv core maps reset onto start — which is not a reset.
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

func (p *Provider) GetVM(ctx context.Context, id string) (*vp.VMDetail, error) {
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, vm := range vms {
		if vm.ID == id {
			return &vp.VMDetail{VM: vm}, nil
		}
	}
	return nil, vp.ErrNotFound
}

func (p *Provider) ListClusters(context.Context) ([]vp.Cluster, error) { return nil, vp.ErrUnsupported }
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
func (p *Provider) Console(ctx context.Context, vmID string) (*vp.ConsoleEndpoint, error) {
	if err := p.requireToken("console.native"); err != nil {
		return nil, err
	}
	if _, err := p.GetVM(ctx, vmID); err != nil {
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
func (p *Provider) ReconfigureVM(context.Context, string, vp.VMReconfigureSpec) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) Snapshot(context.Context, string, vp.SnapshotOptions) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) RevertSnapshot(context.Context, string, string) (*vp.Task, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) ListSnapshots(context.Context, string) ([]vp.Snapshot, error) {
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
func (p *Provider) GetClusterTopology(context.Context, string) (*vp.Topology, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) NodeState(context.Context, string) (*vp.NodeState, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) GetMetrics(context.Context, string, vp.MetricWindow) (*vp.MetricSeries, error) {
	return nil, vp.ErrUnsupported
}
func (p *Provider) StreamEvents(context.Context) (<-chan vp.Event, error) {
	return nil, vp.ErrUnsupported
}
