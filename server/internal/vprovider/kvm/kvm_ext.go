// kvm_ext.go: the Provider side of the feature-completion extensions. Every
// method gates on its capability bit AND on the live backend: the sim-backed
// provider (kvm.New) advertises none of these bits and returns ErrUnsupported.
package kvm

import (
	"context"
	"fmt"
	"io"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// live returns the real libvirt backend, if that is what this provider runs on.
func (p *Provider) live() (*liveBackend, bool) {
	b, ok := p.backend.(*liveBackend)
	return b, ok
}

// liveFor is the common gate: capability + live backend.
func (p *Provider) liveFor(c vp.CapabilityMatrix) (*liveBackend, error) {
	if !p.caps.Has(c) {
		return nil, vp.ErrUnsupported
	}
	b, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	return b, nil
}

// requireVM returns ErrNotFound (or the transport error) unless the VM exists.
func (p *Provider) requireVM(vmID string) error {
	d, err := p.getDomainE(vmID)
	if err != nil {
		return err
	}
	if d == nil {
		return vp.ErrNotFound
	}
	return nil
}

// requireHost checks hostID designates this connection's host ("" = it).
func (p *Provider) requireHost(hostID string) error {
	if hostID == "" {
		return nil
	}
	if _, ok := p.backend.getNode(hostID); !ok {
		return vp.ErrNotFound
	}
	return nil
}

// inventory seam with error reporting (live backend). The sim never fails.
type errInventory interface {
	listNodesE() ([]*libvirtNode, error)
	listDomainsE() ([]*libvirtDomain, error)
	getDomainE(uuid string) (*libvirtDomain, error)
	listPoolsE() ([]*libvirtPool, error)
	listNetsE() ([]*libvirtNet, error)
}

func (p *Provider) listDomainsE() ([]*libvirtDomain, error) {
	if e, ok := p.backend.(errInventory); ok {
		return e.listDomainsE()
	}
	return p.backend.listDomains(), nil
}

func (p *Provider) getDomainE(uuid string) (*libvirtDomain, error) {
	if e, ok := p.backend.(errInventory); ok {
		return e.getDomainE(uuid)
	}
	d, _ := p.backend.getDomain(uuid)
	return d, nil
}

// --- serial console ---

// SerialConsole opens the VM's text console as a byte stream (vp.SerialConsoleProvider).
func (p *Provider) SerialConsole(ctx context.Context, vmID string) (io.ReadWriteCloser, error) {
	b, err := p.liveFor(vp.CapSerialConsole)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	rwc, err := b.serialConsole(vmID)
	if err != nil {
		return nil, err
	}
	// Closing the session when the caller's context ends frees the connection.
	go func() {
		<-ctx.Done()
		_ = rwc.Close()
	}()
	return rwc, nil
}

// --- storage pools ---

func (p *Provider) CreateStoragePool(ctx context.Context, spec vp.StoragePoolSpec) (*vp.Task, error) {
	b, err := p.liveFor(vp.CapStoragePoolWrite)
	if err != nil {
		return nil, err
	}
	if err := b.createPool(spec); err != nil {
		return nil, err
	}
	return p.finishTask("createStoragePool", spec.Name), nil
}

func (p *Provider) DeleteStoragePool(ctx context.Context, poolID string, deleteData bool) (*vp.Task, error) {
	b, err := p.liveFor(vp.CapStoragePoolWrite)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(poolID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := b.deletePool(poolID, deleteData); err != nil {
		return nil, err
	}
	return p.finishTask("deleteStoragePool", poolID), nil
}

func (p *Provider) SetStoragePoolActive(ctx context.Context, poolID string, active bool) (*vp.Task, error) {
	b, err := p.liveFor(vp.CapStoragePoolWrite)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(poolID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := b.setPoolActive(poolID, active); err != nil {
		return nil, err
	}
	return p.finishTask("setStoragePoolActive", poolID), nil
}

// --- networks ---

func (p *Provider) CreateNetworkWithOptions(ctx context.Context, spec vp.NetworkSpec, opts vp.NetworkOptions) (*vp.Task, error) {
	b, err := p.liveFor(vp.CapNetworkWrite)
	if err != nil {
		return nil, err
	}
	if err := b.createNetworkOpts(spec, opts); err != nil {
		return nil, err
	}
	return p.finishTask("createNetwork", spec.Name), nil
}

func (p *Provider) ListDHCPLeases(ctx context.Context, networkID string) ([]vp.DHCPLease, error) {
	b, err := p.liveFor(vp.CapNetworkIPAM)
	if err != nil {
		return nil, err
	}
	return b.listDHCPLeases(networkID)
}

func (p *Provider) ListDHCPReservations(ctx context.Context, networkID string) ([]vp.DHCPHost, error) {
	b, err := p.liveFor(vp.CapNetworkIPAM)
	if err != nil {
		return nil, err
	}
	return b.listDHCPReservations(networkID)
}

func (p *Provider) ReserveDHCPHost(ctx context.Context, networkID string, host vp.DHCPHost) error {
	b, err := p.liveFor(vp.CapNetworkIPAM)
	if err != nil {
		return err
	}
	return b.reserveDHCPHost(networkID, host)
}

func (p *Provider) ReleaseDHCPHost(ctx context.Context, networkID, mac string) error {
	b, err := p.liveFor(vp.CapNetworkIPAM)
	if err != nil {
		return err
	}
	return b.releaseDHCPHost(networkID, mac)
}

// --- firewall ---

func (p *Provider) ListFirewallFilters(ctx context.Context) ([]vp.FirewallFilter, error) {
	b, err := p.liveFor(vp.CapFirewall)
	if err != nil {
		return nil, err
	}
	return b.listFirewallFilters()
}

func (p *Provider) SetFirewallFilter(ctx context.Context, filter vp.FirewallFilter) error {
	b, err := p.liveFor(vp.CapFirewall)
	if err != nil {
		return err
	}
	return b.setFirewallFilter(filter)
}

func (p *Provider) DeleteFirewallFilter(ctx context.Context, name string) error {
	b, err := p.liveFor(vp.CapFirewall)
	if err != nil {
		return err
	}
	return b.deleteFirewallFilter(name)
}

// --- incremental backup ---

func (p *Provider) BackupVM(ctx context.Context, vmID string, req vp.BackupRequest) (*vp.BackupResult, error) {
	b, err := p.liveFor(vp.CapIncrementalBackup)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	return b.backup(ctx, vmID, req)
}

func (p *Provider) ListCheckpoints(ctx context.Context, vmID string) ([]vp.BackupCheckpoint, error) {
	b, err := p.liveFor(vp.CapIncrementalBackup)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	return b.listCheckpoints(vmID)
}

func (p *Provider) DeleteCheckpoint(ctx context.Context, vmID, name string) error {
	b, err := p.liveFor(vp.CapIncrementalBackup)
	if err != nil {
		return err
	}
	if err := p.requireVM(vmID); err != nil {
		return err
	}
	return b.deleteCheckpoint(vmID, name)
}

// --- migration to another host ---

// CheckMigration runs the migration pre-flight checks (vp.HostMigrator).
func (p *Provider) CheckMigration(ctx context.Context, vmID, destURI string, opts vp.HostMigrateOptions) (*vp.MigrationCheck, error) {
	b, err := p.liveFor(vp.CapHostMigrate)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	check, _, _, err := b.checkMigration(vmID, destURI, opts)
	return check, err
}

// MigrateToHost moves the VM to another libvirt host (vp.HostMigrator).
func (p *Provider) MigrateToHost(ctx context.Context, vmID, destURI string, opts vp.HostMigrateOptions) (*vp.Task, error) {
	b, err := p.liveFor(vp.CapHostMigrate)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	if err := b.migrateToHost(ctx, vmID, destURI, opts); err != nil {
		return nil, err
	}
	return p.finishTask("migrateToHost", vmID), nil
}

// --- host details / hardware capabilities / host devices ---

func (p *Provider) HostDetails(ctx context.Context, hostID string) (*vp.HostDetails, error) {
	b, err := p.liveFor(vp.CapHostDetails)
	if err != nil {
		return nil, err
	}
	if err := p.requireHost(hostID); err != nil {
		return nil, err
	}
	return b.hostDetails()
}

func (p *Provider) HardwareCapabilities(ctx context.Context, hostID, machineType string) (*vp.HardwareCapabilities, error) {
	b, err := p.liveFor(vp.CapHostDetails)
	if err != nil {
		return nil, err
	}
	if err := p.requireHost(hostID); err != nil {
		return nil, err
	}
	if machineType != "" && !nameRe.MatchString(machineType) {
		return nil, invalid("bad machine type %q", machineType)
	}
	return b.hardwareCapabilities(machineType)
}

func (p *Provider) ListHostDevices(ctx context.Context, hostID, kind string) ([]vp.HostDevice, error) {
	b, err := p.liveFor(vp.CapHostDevices)
	if err != nil {
		return nil, err
	}
	if err := p.requireHost(hostID); err != nil {
		return nil, err
	}
	return b.listHostDevices(kind)
}

// --- per-disk export ---

// ExportDisk exports ONE disk of a VM (vp.DiskExporter).
func (p *Provider) ExportDisk(ctx context.Context, vmID, diskID string, format vp.DiskFormat) (io.ReadCloser, *vp.DiskExportInfo, error) {
	b, err := p.liveFor(vp.CapDiskExport)
	if err != nil {
		return nil, nil, err
	}
	if !format.Valid() || strings.TrimSpace(diskID) == "" {
		return nil, nil, vp.ErrInvalidSpec
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, nil, err
	}
	rc, size, err := b.exportDiskCtx(ctx, vmID, diskID, format)
	if err != nil {
		if err == errNoRealDisk {
			return nil, nil, fmt.Errorf("%w: this disk has no storage that can be exported", vp.ErrUnsupported)
		}
		return nil, nil, err
	}
	return rc, &vp.DiskExportInfo{VMID: vmID, DiskID: diskID, Format: format, SizeBytes: size}, nil
}

// --- explicit snapshots ---

func (p *Provider) SnapshotEx(ctx context.Context, vmID string, req vp.SnapshotRequest) (*vp.SnapshotResult, error) {
	b, err := p.liveFor(vp.CapSnapshotAdvanced)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	return b.snapshotEx(vmID, req)
}

func (p *Provider) ConsolidateDisks(ctx context.Context, vmID string) (*vp.Task, error) {
	b, err := p.liveFor(vp.CapSnapshotAdvanced)
	if err != nil {
		return nil, err
	}
	if err := p.requireVM(vmID); err != nil {
		return nil, err
	}
	if _, err := b.consolidate(ctx, vmID); err != nil {
		return nil, err
	}
	return p.finishTask("consolidateDisks", vmID), nil
}

// interface assertions for the feature-completion extensions.
var (
	_ vp.SerialConsoleProvider = (*Provider)(nil)
	_ vp.StoragePoolManager    = (*Provider)(nil)
	_ vp.NetworkConfigurer     = (*Provider)(nil)
	_ vp.NetworkIPAM           = (*Provider)(nil)
	_ vp.FirewallManager       = (*Provider)(nil)
	_ vp.IncrementalBackuper   = (*Provider)(nil)
	_ vp.HostMigrator          = (*Provider)(nil)
	_ vp.ImageImporter         = (*Provider)(nil)
	_ vp.HostInspector         = (*Provider)(nil)
	_ vp.HostDeviceLister      = (*Provider)(nil)
	_ vp.DiskExporter          = (*Provider)(nil)
	_ vp.AdvancedSnapshotter   = (*Provider)(nil)
)
