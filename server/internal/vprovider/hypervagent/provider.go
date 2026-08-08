// Package hypervagent adapts authoritative inventory received from an outbound
// Windows agent to the common hypervisor provider seam.
package hypervagent

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/gtek-it/castor/server/internal/agentgateway"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

var errUnavailable = errors.New("hyperv agent: authoritative inventory unavailable because the agent is disconnected")

type Provider struct {
	id      string
	gateway *agentgateway.Gateway
}

func New(id string, gateway *agentgateway.Gateway) *Provider {
	return &Provider{id: id, gateway: gateway}
}

func (p *Provider) Kind() vp.HypervisorKind { return vp.KindHyperV }
func (p *Provider) ID() string              { return p.id }
func (p *Provider) Capabilities() vp.CapabilityMatrix {
	caps := vp.CapListHosts | vp.CapListVMs | vp.CapGetVM |
		vp.CapListStorage | vp.CapListNetworks | vp.CapStorageWrite | vp.CapCreateVM | vp.CapDeleteVM |
		vp.CapPowerStart | vp.CapPowerStop | vp.CapPowerReset | vp.CapPowerSuspend
	if p.gateway.HasCapability(p.id, "console.native") {
		caps |= vp.CapConsole | vp.CapNativeConsole
	}
	return caps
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
	inv, ok := p.gateway.Inventory(p.id)
	if !ok || !p.gateway.Connected(p.id) {
		return nil, errUnavailable
	}
	return append([]vp.Host(nil), inv.Hosts...), nil
}

func (p *Provider) ListVMs(_ context.Context, opts vp.ListOptions) ([]vp.VM, error) {
	inv, ok := p.gateway.Inventory(p.id)
	if !ok || !p.gateway.Connected(p.id) {
		return nil, errUnavailable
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
	inv, ok := p.gateway.Inventory(p.id)
	if !ok || !p.gateway.Connected(p.id) {
		return nil, errUnavailable
	}
	return append([]vp.StoragePool(nil), inv.Storage...), nil
}
func (p *Provider) ListNetworks(context.Context) ([]vp.Network, error) {
	inv, ok := p.gateway.Inventory(p.id)
	if !ok || !p.gateway.Connected(p.id) {
		return nil, errUnavailable
	}
	return append([]vp.Network(nil), inv.Networks...), nil
}
func (p *Provider) CreateVM(ctx context.Context, spec vp.VMSpec) (*vp.Task, error) {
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
func (p *Provider) SyncSharedISO(ctx context.Context, storageID string, iso vp.SharedISO) (*vp.Volume, error) {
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
func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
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
	if !p.gateway.HasCapability(p.id, "console.native") {
		return nil, vp.ErrUnsupported
	}
	if _, err := p.GetVM(ctx, vmID); err != nil {
		return nil, err
	}
	return &vp.ConsoleEndpoint{Kind: vp.ConsoleNative, Path: "agent-mtls"}, nil
}
func (p *Provider) NativeConsoleFrame(ctx context.Context, vmID string, width, height int) (*vp.NativeConsoleFrame, error) {
	if !p.gateway.HasCapability(p.id, "console.native") {
		return nil, vp.ErrUnsupported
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
	return p.gateway.Call(ctx, p.id, "console.key", map[string]any{"vmId": vmID, "keyCode": keyCode, "down": down}, nil)
}

// NativeConsoleMouse forwards a NORMALIZED pointer position (0..vp.NativeConsoleAbsMax)
// to the agent, which expands it with the guest's real screen resolution — the frame is
// a scaled thumbnail, so frame pixels are not a valid position. absMax travels with the
// call so the agent can reject a version skew explicitly instead of pointing somewhere
// wrong (agents older than 0.6.0 expected frame pixels and will return a clear error).
func (p *Provider) NativeConsoleMouse(ctx context.Context, vmID string, x, y int, buttons uint8) error {
	params := map[string]any{"vmId": vmID, "x": x, "y": y, "absMax": vp.NativeConsoleAbsMax, "buttons": buttons}
	return p.gateway.Call(ctx, p.id, "console.mouse", params, nil)
}
func (p *Provider) NativeConsoleCtrlAltDel(ctx context.Context, vmID string) error {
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
