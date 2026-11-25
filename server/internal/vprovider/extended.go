package vprovider

import (
	"context"
	"io"
	"time"
)

// This file defines OPTIONAL capability interfaces that a HypervisorProvider may
// additionally implement: graphical console, network write, storage/ISO write.
// They are kept separate from the core HypervisorProvider interface so providers
// can adopt them incrementally without a breaking change to the core contract, and
// the API discovers support via a type assertion + the matching CapabilityMatrix
// bit. A provider that lacks a feature simply does not implement the interface (or
// does not set the bit); the API then greys out the action pre-flight (§3.4).

// --- graphical console ---

// ConsoleKind is the remote-console protocol a provider exposes.
type ConsoleKind string

const (
	ConsoleVNC   ConsoleKind = "vnc"   // KVM/libvirt, ESXi (MKS over VNC)
	ConsoleSPICE ConsoleKind = "spice" // KVM/libvirt SPICE
	ConsoleRDP   ConsoleKind = "rdp"   // Hyper-V (VMConnect/RDP)
)

// ConsoleEndpoint describes how to reach a VM's graphical console. The API turns
// this into a browser-reachable websocket (noVNC) or an RDP hand-off. Password is
// a one-shot/short-lived console ticket where the hypervisor issues one.
type ConsoleEndpoint struct {
	Kind     ConsoleKind `json:"kind"`
	Host     string      `json:"host"`               // console host (often the hypervisor host)
	Port     int         `json:"port"`               // console TCP port (VNC/SPICE)
	Password string      `json:"password,omitempty"` // one-shot console ticket, if any
	// TLSPort, if non-zero, is a TLS-wrapped console port (SPICE/VNC over TLS).
	TLSPort int `json:"tlsPort,omitempty"`
	// Path is an optional websocket path when the hypervisor fronts the console
	// with its own websocket proxy (e.g. ESXi /ticket).
	Path string `json:"path,omitempty"`
}

// ConsoleProvider is implemented by providers that expose a graphical console.
// Requires CapConsole in the CapabilityMatrix.
type ConsoleProvider interface {
	// Console returns the connection details for a VM's graphical console.
	Console(ctx context.Context, vmID string) (*ConsoleEndpoint, error)
}

// --- network write ---

// NetworkSpec is a normalized virtual-network create request.
type NetworkSpec struct {
	Name   string `json:"name"`
	Type   string `json:"type"`             // bridge|nat|vlan|isolated|portgroup
	Bridge string `json:"bridge,omitempty"` // host bridge name (bridge type)
	VLAN   int    `json:"vlan,omitempty"`
	CIDR   string `json:"cidr,omitempty"`   // for nat/managed networks (e.g. 192.168.50.0/24)
	HostID string `json:"hostId,omitempty"`
}

// NetworkWriter is implemented by providers that can create/delete virtual
// networks/switches. Requires CapNetworkWrite.
type NetworkWriter interface {
	CreateNetwork(ctx context.Context, spec NetworkSpec) (*Task, error)
	DeleteNetwork(ctx context.Context, networkID string) (*Task, error)
}

// --- storage / image / ISO write ---

// VolumeSpec is a normalized disk-volume create request.
type VolumeSpec struct {
	Name       string     `json:"name"`
	StorageID  string     `json:"storageId"` // owning pool/datastore
	CapacityGB float64    `json:"capacityGb"`
	Format     DiskFormat `json:"format,omitempty"`
}

// Volume is a normalized storage volume / disk image / ISO in a pool.
type Volume struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	StorageID  string     `json:"storageId"`
	Format     DiskFormat `json:"format,omitempty"`
	CapacityGB float64    `json:"capacityGb"`
	AllocGB    float64    `json:"allocGb"`
	IsISO      bool       `json:"isIso"`
	Path       string     `json:"path,omitempty"`
}

// StorageProvider is implemented by providers that can list/create/delete volumes
// and upload ISO images. Requires CapStorageWrite (writes) / CapListStorage (list).
type StorageProvider interface {
	// ListVolumes returns the volumes (disks + ISOs) in a storage pool.
	ListVolumes(ctx context.Context, storageID string) ([]Volume, error)
	// CreateVolume provisions a new disk volume.
	CreateVolume(ctx context.Context, spec VolumeSpec) (*Task, error)
	// DeleteVolume removes a volume.
	DeleteVolume(ctx context.Context, storageID, volumeID string) (*Task, error)
	// UploadISO streams an ISO image into a pool under name; returns the volume.
	UploadISO(ctx context.Context, storageID, name string, size int64, r io.Reader) (*Volume, error)
}

// --- hot-plug device management (live attach/detach on a RUNNING VM) ---

// DeviceManager is implemented by providers that can hot-add / hot-remove devices
// (disks, NICs) and insert/eject ISO media on a RUNNING VM with NO reboot. The
// changes apply to the live instance AND persist to the domain config so they
// survive a power cycle. Requires CapHotPlug.
//
// Disks/NICs are described with the SAME normalized DiskSpec/NICSpec the create
// path uses. Detach is by the normalized device id (Disk.ID / NIC.ID as surfaced
// by GetVM). MountISO inserts media into the VM's existing CD-ROM; UnmountISO
// ejects it (leaving the empty CD-ROM in place).
type DeviceManager interface {
	// AttachDisk hot-attaches a disk to a running VM. A size-only spec (no
	// SourcePath) provisions a backing volume first.
	AttachDisk(ctx context.Context, vmID string, spec DiskSpec) (*Task, error)
	// DetachDisk hot-removes the disk identified by diskID.
	DetachDisk(ctx context.Context, vmID, diskID string) (*Task, error)
	// AttachNIC hot-attaches a virtual NIC to a running VM.
	AttachNIC(ctx context.Context, vmID string, spec NICSpec) (*Task, error)
	// DetachNIC hot-removes the NIC identified by nicID.
	DetachNIC(ctx context.Context, vmID, nicID string) (*Task, error)
	// MountISO inserts the ISO at isoPath into the VM's CD-ROM (no reboot).
	MountISO(ctx context.Context, vmID, isoPath string) (*Task, error)
	// UnmountISO ejects the media from the VM's CD-ROM.
	UnmountISO(ctx context.Context, vmID string) (*Task, error)
}

// --- guest agent (qemu-ga) ---

// GuestInfo is the in-guest view a running qemu-guest-agent reports through
// libvirt (DomainGetGuestInfo + DomainInterfaceAddresses source=AGENT). It is
// best-effort: AgentConnected is false (and the rest may be empty) when the agent
// is not installed/running in the guest — the caller MUST treat its absence as a
// soft, non-error condition (the prompt's "fall back silently" requirement).
type GuestInfo struct {
	// AgentConnected reports whether the qemu-guest-agent answered at all.
	AgentConnected bool `json:"agentConnected"`
	// Hostname is the guest's reported hostname ("" if unknown).
	Hostname string `json:"hostname,omitempty"`
	// OS is the guest OS pretty-name/name as the agent reports it ("" if unknown).
	OS string `json:"os,omitempty"`
	// IPAddresses are the guest-reported IPs (loopback filtered out).
	IPAddresses []string `json:"ipAddresses,omitempty"`
	// Note carries a human-readable explanation when the agent is absent or partial.
	Note string `json:"note,omitempty"`
}

// GuestAgentProvider is implemented by providers that can query a running
// in-guest agent (KVM: qemu-guest-agent over libvirt). Requires CapGuestAgent.
// GuestInfo NEVER returns ErrUnsupported for "agent not connected" — it returns a
// GuestInfo with AgentConnected=false so the UI can show the soft state.
type GuestAgentProvider interface {
	// GuestInfo returns the in-guest hostname/OS/IPs reported by the guest agent.
	GuestInfo(ctx context.Context, vmID string) (*GuestInfo, error)
}

// --- online disk resize ---

// --- host maintenance mode + evacuation ---

// MaintenanceProvider is implemented by providers that can put a HOST into
// maintenance mode and (optionally) evacuate its running VMs to another host
// before doing so (KVM: mark the node maintenance + live-migrate running domains
// off it via MigrateVM where a target host exists). ExitMaintenance clears the
// maintenance mark, returning the host to normal scheduling. Requires
// CapMaintenance.
//
// EnterMaintenance with evacuate=false succeeds immediately (the host is simply
// drained of new placement). With evacuate=true it live-migrates every running
// VM to another available host; when no other host exists it still marks the
// node maintenance but reports an honest "no target" note in the returned Task
// rather than failing (a single-host KVM has nowhere to evacuate to).
type MaintenanceProvider interface {
	// EnterMaintenance marks the host maintenance and, when evacuate is set,
	// live-migrates its running VMs off it where another host is available.
	EnterMaintenance(ctx context.Context, hostID string, evacuate bool) (*Task, error)
	// ExitMaintenance clears the host's maintenance mark.
	ExitMaintenance(ctx context.Context, hostID string) (*Task, error)
}

// DiskResizer is implemented by providers that can grow a VM's virtual disk
// online (KVM: DomainBlockResize on the running domain's block device, growing the
// underlying volume first where needed). Shrink is rejected with ErrInvalidSpec.
// Requires CapDiskResize.
type DiskResizer interface {
	// ResizeDisk grows the disk identified by diskID to newCapacityGB. Shrinking is
	// not permitted (returns ErrInvalidSpec).
	ResizeDisk(ctx context.Context, vmID, diskID string, newCapacityGB float64) (*Task, error)
}

// --- snapshot management (delete-single, tree) ---

// SnapshotManager is implemented by providers that can delete an INDIVIDUAL
// snapshot (KVM: DomainSnapshotDelete). The core ListSnapshots already returns the
// tree fields (ParentID/IsCurrent/HasMemory/CreatedAt). Requires CapSnapshot.
type SnapshotManager interface {
	// DeleteSnapshot removes a single snapshot by id (its children are re-parented
	// by the hypervisor; the disk chain is consolidated as the engine sees fit).
	DeleteSnapshot(ctx context.Context, vmID, snapID string) (*Task, error)
}

// --- VM templates (mark / clone-from-template) ---

// TemplateManager is implemented by providers that can mark an existing VM as a
// TEMPLATE (golden image) and back. For KVM this re-defines the domain with
// <metadata><unihv:template>true</unihv:template></metadata> + the
// "unihv.template=true" Label. Templates are not run as-is; clone-from-template is
// the existing Clone op, which produces a fresh NON-template VM. Requires
// CapTemplates. The VM must be SHUT OFF to (un)mark it.
type TemplateManager interface {
	// MarkTemplate toggles a VM's template status. Returns ErrConflict if the VM is
	// running (it must be shut off to be (un)marked).
	MarkTemplate(ctx context.Context, vmID string, isTemplate bool) (*Task, error)
}

// --- Lot 5A: CPU/memory resource control + per-disk QoS + live storage migration ---

// ResourceController is implemented by providers that can apply vSphere-style
// CPU/memory resource ALLOCATION (reservation/limit/shares) to a VM. For KVM this
// renders <cputune> (shares/period/quota) + <memtune> (hard_limit/soft_limit/
// min_guarantee) onto the persistent domain config (and the live cgroup where
// libvirt permits). The current applied values are surfaced back through GetVM's
// Labels (the VM struct is frozen). Requires CapResourceControl.
type ResourceController interface {
	// SetResources applies the CPU/memory resource-allocation spec to the VM. Zero
	// fields are treated as "unset / leave at hypervisor default".
	SetResources(ctx context.Context, vmID string, spec ResourceSpec) (*Task, error)
}

// DiskQoSManager is implemented by providers that can change per-disk QoS (IOPS /
// bandwidth throttling, libvirt <iotune>) on an EXISTING disk WITHOUT a reboot
// (KVM: DomainSetBlockIoTune / DomainUpdateDeviceFlags on the disk). Requires
// CapDiskQoS.
type DiskQoSManager interface {
	// SetDiskQoS sets the QoS limits on the disk identified by diskID. A zeroed QoS
	// clears all limits (unthrottled).
	SetDiskQoS(ctx context.Context, vmID, diskID string, qos DiskQoS) (*Task, error)
}

// StorageMigrator is implemented by providers that can move a VM's disk to another
// storage pool/datastore (or path) with NO downtime — a LIVE storage migration
// (KVM: DomainBlockCopy to the new path, then pivot). Requires CapStorageMigrate.
type StorageMigrator interface {
	// MigrateStorage live-migrates the disk identified by diskID onto targetStorageID
	// (a pool name) or, when the provider exposes a single pool, an explicit target
	// path. The VM stays running; the copy is mirrored then pivoted.
	MigrateStorage(ctx context.Context, vmID, diskID, targetStorageID string) (*Task, error)
}

// Capability bits for the optional interfaces (continue the CapabilityMatrix).
// They are defined here (not in capability.go) to keep the extension self-contained;
// being in the same package they share the same iota space is NOT required because
// these are explicit high bits chosen to never collide with the core bits in
// capability.go (which use 1<<iota for the first ~22 bits).
const (
	CapConsole      CapabilityMatrix = 1 << 32
	CapNetworkWrite CapabilityMatrix = 1 << 33
	CapStorageWrite CapabilityMatrix = 1 << 34
	// CapHotPlug declares live hot-add/hot-remove of disks/NICs and ISO mount/eject
	// on a RUNNING VM (DeviceManager).
	CapHotPlug CapabilityMatrix = 1 << 35
	// CapGuestAgent declares an in-guest agent integration (qemu-guest-agent over
	// libvirt): guest IPs/hostname/OS, agent-driven graceful shutdown, quiesced
	// (app-consistent) snapshots (GuestAgentProvider).
	CapGuestAgent CapabilityMatrix = 1 << 36
	// CapDiskResize declares online (live) virtual-disk grow (DiskResizer).
	CapDiskResize CapabilityMatrix = 1 << 37
	// CapMaintenance declares host maintenance mode + (optional) evacuation
	// (MaintenanceProvider). 1<<38 is chosen distinct from Lot 4A's CapTemplates.
	CapMaintenance CapabilityMatrix = 1 << 38
	// CapTemplates declares VM template support: mark/unmark a VM as a template
	// (TemplateManager) + clone-from-template (the existing Clone op produces a
	// fresh non-template VM). Lot 4A.
	CapTemplates CapabilityMatrix = 1 << 39
	// CapResourceControl declares CPU/memory resource ALLOCATION (reservation/limit/
	// shares) via <cputune>/<memtune> (ResourceController). Lot 5A.
	CapResourceControl CapabilityMatrix = 1 << 40
	// CapDiskQoS declares per-disk IOPS/bandwidth throttling via <iotune>
	// (DiskQoSManager) — changeable on an existing disk with no reboot. Lot 5A.
	CapDiskQoS CapabilityMatrix = 1 << 41
	// CapStorageMigrate declares LIVE storage migration: move a running VM's disk to
	// another pool/path via DomainBlockCopy + pivot (StorageMigrator). Lot 5A.
	CapStorageMigrate CapabilityMatrix = 1 << 42
	// CapDiskImport declares that a disk IMAGE can be streamed INTO the provider's
	// storage and then attached to a new VM (DiskImporter). It is what makes V2V,
	// backup restore and replication carry real data: without it those engines
	// refuse to run instead of creating a VM with blank disks.
	CapDiskImport CapabilityMatrix = 1 << 43
)

// DiskImportSpec describes one disk image to import into a provider's storage.
type DiskImportSpec struct {
	// StorageID is the target pool/datastore ("" = the provider's default).
	StorageID string
	// Name is the base name of the new volume; the provider makes it unique.
	Name string
	// Format is the format of the image BYTES being streamed.
	Format DiskFormat
	// SizeBytes is the exact length of the stream (required: must be > 0).
	SizeBytes int64
}

// DiskImporter is implemented by providers that can receive a disk image stream
// and store it as a volume a VM can boot from. The returned Volume.Path is what
// the caller passes as DiskSpec.SourcePath to CreateVM. Requires CapDiskImport.
// An implementation MUST store exactly the streamed bytes or return an error —
// never a volume that does not contain the image.
type DiskImporter interface {
	ImportDisk(ctx context.Context, spec DiskImportSpec, r io.Reader) (*Volume, error)
}

// extTokens maps the extension capability bits to wire tokens (appended to the
// core Strings() output by the API layer when present).
var extTokens = []struct {
	bit   CapabilityMatrix
	token string
}{
	{CapConsole, "console"},
	{CapNetworkWrite, "network_write"},
	{CapStorageWrite, "storage_write"},
	{CapHotPlug, "hotplug"},
	{CapGuestAgent, "guest_agent"},
	{CapDiskResize, "disk_resize"},
	{CapMaintenance, "maintenance"},
	{CapTemplates, "templates"},
	{CapResourceControl, "resource_control"},
	{CapDiskQoS, "disk_qos"},
	{CapStorageMigrate, "storage_migrate"},
	{CapDiskImport, "disk_import"},
	{CapSerialConsole, "serial_console"},
	{CapStoragePoolWrite, "storage_pool_write"},
	{CapNetworkIPAM, "network_ipam"},
	{CapFirewall, "firewall"},
	{CapIncrementalBackup, "incremental_backup"},
	{CapHostMigrate, "host_migrate"},
	{CapImageImport, "image_import"},
	{CapHostDetails, "host_details"},
	{CapHostDevices, "host_devices"},
	{CapDiskExport, "disk_export"},
	{CapSnapshotAdvanced, "snapshot_advanced"},
	{CapHardwareOptions, "hardware_options"},
	{CapDiskEncryption, "disk_encryption"},
	{CapDevicePassthrough, "device_passthrough"},
	{CapConsoleStream, "console_stream"},
}

// ExtStrings returns the active EXTENSION capability tokens (console/network_write/
// storage_write). The API concatenates these with the core Strings().
func (c CapabilityMatrix) ExtStrings() []string {
	out := make([]string, 0, len(extTokens))
	for _, t := range extTokens {
		if c.Has(t.bit) {
			out = append(out, t.token)
		}
	}
	return out
}

// =============================================================================
// Hypervisor feature-completion extensions (bits 48+). Each optional interface
// below is discovered by a type assertion + its capability bit, like the ones
// above. A provider advertises a bit ONLY for what it really implements.
// =============================================================================

const (
	// CapSerialConsole declares a text (serial) console stream (SerialConsoleProvider).
	CapSerialConsole CapabilityMatrix = 1 << 48
	// CapStoragePoolWrite declares storage-pool create/delete/start/stop
	// (StoragePoolManager): dir, NFS, iSCSI, LVM, Ceph RBD, ZFS.
	CapStoragePoolWrite CapabilityMatrix = 1 << 49
	// CapNetworkIPAM declares DHCP lease listing + static reservations (NetworkIPAM).
	CapNetworkIPAM CapabilityMatrix = 1 << 50
	// CapFirewall declares per-NIC firewall filters / security groups (FirewallManager).
	CapFirewall CapabilityMatrix = 1 << 51
	// CapIncrementalBackup declares checkpoint-based full + incremental disk backup
	// (IncrementalBackuper).
	CapIncrementalBackup CapabilityMatrix = 1 << 52
	// CapHostMigrate declares migration of a VM to ANOTHER hypervisor host addressed
	// by URI (HostMigrator). Distinct from CapMigrate (intra-provider target host).
	CapHostMigrate CapabilityMatrix = 1 << 53
	// CapImageImport declares import of an OVA/OVF/VMDK/VHDX/qcow2/raw image as a new
	// VM (ImageImporter).
	CapImageImport CapabilityMatrix = 1 << 54
	// CapHostDetails declares host hardware details + the valid hardware choices for
	// new VMs (HostInspector).
	CapHostDetails CapabilityMatrix = 1 << 55
	// CapHostDevices declares host PCI/USB/mediated device listing (HostDeviceLister).
	CapHostDevices CapabilityMatrix = 1 << 56
	// CapDiskExport declares per-disk export (DiskExporter), so multi-disk VMs can be
	// exported disk by disk.
	CapDiskExport CapabilityMatrix = 1 << 57
	// CapSnapshotAdvanced declares explicit snapshot control: memory / disk-only /
	// external / quiesced, and disk-chain consolidation (AdvancedSnapshotter).
	CapSnapshotAdvanced CapabilityMatrix = 1 << 58
	// CapHardwareOptions declares that VMSpec.Hardware and the extended DiskSpec /
	// NICSpec options (bus, cache, VLAN, bandwidth, ...) are honoured and read back.
	CapHardwareOptions CapabilityMatrix = 1 << 59
	// CapDiskEncryption declares encryption at rest for new disks (DiskSpec.Encryption).
	CapDiskEncryption CapabilityMatrix = 1 << 60
	// CapDevicePassthrough declares host device passthrough at VM definition
	// (HardwareSpec.HostDevices, NICSpec SourceType hostdev).
	CapDevicePassthrough CapabilityMatrix = 1 << 61
)

// --- serial console ---

// SerialConsoleProvider is implemented by providers that expose a VM's text
// (serial) console as a byte stream. Requires CapSerialConsole. The caller closes
// the stream. Write may return ErrUnsupported when the transport is output-only.
type SerialConsoleProvider interface {
	SerialConsole(ctx context.Context, vmID string) (io.ReadWriteCloser, error)
}

// --- storage pools ---

// StoragePoolSpec is a normalized storage-pool create request.
type StoragePoolSpec struct {
	Name string `json:"name"`
	// Type is dir | netfs (NFS) | iscsi | logical (LVM) | rbd (Ceph) | zfs.
	Type string `json:"type"`
	// TargetPath is the host mount point / directory (dir, netfs, iscsi, logical).
	TargetPath string `json:"targetPath,omitempty"`
	// SourceHosts are the storage servers ("host" or "host:port"): NFS server, iSCSI
	// portal, Ceph monitors.
	SourceHosts []string `json:"sourceHosts,omitempty"`
	// SourcePath is the NFS export directory.
	SourcePath string `json:"sourcePath,omitempty"`
	// SourceName is the iSCSI target IQN, LVM volume group, Ceph pool or ZFS pool.
	SourceName string `json:"sourceName,omitempty"`
	// SourceDevices are the backing block devices (LVM physical volumes, ZFS vdevs).
	SourceDevices []string `json:"sourceDevices,omitempty"`
	// AuthUsername + AuthSecretUUID authenticate to Ceph / iSCSI CHAP with a secret
	// already stored on the hypervisor.
	AuthUsername   string `json:"authUsername,omitempty"`
	AuthSecretUUID string `json:"authSecretUuid,omitempty"`
	// Autostart starts the pool with the host. Build initialises the target first
	// (creates the directory / mount point).
	Autostart bool `json:"autostart,omitempty"`
	Build     bool `json:"build,omitempty"`
}

// StoragePoolManager is implemented by providers that can define, start, stop and
// remove storage pools. Requires CapStoragePoolWrite.
type StoragePoolManager interface {
	// CreateStoragePool defines the pool and starts it. A pool that cannot be started
	// is not left behind.
	CreateStoragePool(ctx context.Context, spec StoragePoolSpec) (*Task, error)
	// DeleteStoragePool stops and removes the pool definition. Its data is kept
	// unless deleteData is set (and the pool type supports it).
	DeleteStoragePool(ctx context.Context, poolID string, deleteData bool) (*Task, error)
	// SetStoragePoolActive starts or stops a pool.
	SetStoragePoolActive(ctx context.Context, poolID string, active bool) (*Task, error)
}

// --- networks: extended create + IPAM ---

// NetworkOptions are optional create-time settings a NetworkWriter that also
// implements NetworkConfigurer honours.
type NetworkOptions struct {
	// DHCPStart / DHCPEnd override the DHCP range inside NetworkSpec.CIDR.
	DHCPStart string `json:"dhcpStart,omitempty"`
	DHCPEnd   string `json:"dhcpEnd,omitempty"`
	// DisableDHCP creates the managed subnet with no DHCP server.
	DisableDHCP bool `json:"disableDhcp,omitempty"`
	// Hosts are static DHCP reservations.
	Hosts []DHCPHost `json:"hosts,omitempty"`
	// TrunkVLANs trunks these tags (with NetworkSpec.VLAN as the native tag when set).
	TrunkVLANs []int `json:"trunkVlans,omitempty"`
	// OpenVSwitch marks NetworkSpec.Bridge as an Open vSwitch bridge (VLAN tagging on
	// a host bridge needs it; a Linux bridge needs a VLAN sub-interface instead).
	OpenVSwitch bool `json:"openVSwitch,omitempty"`
	// Domain is the DNS domain served on the network.
	Domain string `json:"domain,omitempty"`
}

// NetworkConfigurer creates a network with the extended options. Requires
// CapNetworkWrite.
type NetworkConfigurer interface {
	CreateNetworkWithOptions(ctx context.Context, spec NetworkSpec, opts NetworkOptions) (*Task, error)
}

// DHCPHost is a static DHCP reservation.
type DHCPHost struct {
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
	Name string `json:"name,omitempty"`
}

// DHCPLease is a lease currently held on a managed network.
type DHCPLease struct {
	MAC       string    `json:"mac"`
	IP        string    `json:"ip"`
	Hostname  string    `json:"hostname,omitempty"`
	Interface string    `json:"interface,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

// NetworkIPAM is implemented by providers with basic IP address management on
// managed networks. Requires CapNetworkIPAM.
type NetworkIPAM interface {
	ListDHCPLeases(ctx context.Context, networkID string) ([]DHCPLease, error)
	ListDHCPReservations(ctx context.Context, networkID string) ([]DHCPHost, error)
	// ReserveDHCPHost binds host.IP to host.MAC (live and persistent).
	ReserveDHCPHost(ctx context.Context, networkID string, host DHCPHost) error
	// ReleaseDHCPHost removes the reservation of a MAC.
	ReleaseDHCPHost(ctx context.Context, networkID, mac string) error
}

// --- per-NIC firewall (security groups) ---

// FirewallRule is one packet-filter rule.
type FirewallRule struct {
	// Action is accept | drop | reject.
	Action string `json:"action"`
	// Direction is in | out | inout (relative to the VM).
	Direction string `json:"direction"`
	// Protocol is tcp | udp | icmp | all.
	Protocol string `json:"protocol"`
	// Priority orders rules (lower first). 0 = provider default.
	Priority int `json:"priority,omitempty"`
	// RemoteCIDR restricts the peer address ("" = any): the source of inbound
	// traffic, the destination of outbound traffic.
	RemoteCIDR string `json:"remoteCidr,omitempty"`
	// PortStart / PortEnd restrict the DESTINATION port for tcp/udp (0 = any): the
	// VM's port for inbound traffic, the peer's port for outbound traffic.
	PortStart int `json:"portStart,omitempty"`
	PortEnd   int `json:"portEnd,omitempty"`
}

// FirewallFilter is a named set of rules bound to NICs through NICSpec.FilterRef.
type FirewallFilter struct {
	Name  string         `json:"name"`
	Rules []FirewallRule `json:"rules"`
}

// FirewallManager is implemented by providers with per-NIC packet filtering.
// Requires CapFirewall.
type FirewallManager interface {
	ListFirewallFilters(ctx context.Context) ([]FirewallFilter, error)
	// SetFirewallFilter creates the filter or replaces its rules.
	SetFirewallFilter(ctx context.Context, filter FirewallFilter) error
	DeleteFirewallFilter(ctx context.Context, name string) error
}

// --- incremental backup ---

// BackupRequest asks for a point-in-time copy of a RUNNING VM's disks.
type BackupRequest struct {
	// Checkpoint names the checkpoint created with this backup; the next incremental
	// backup passes it as Since.
	Checkpoint string `json:"checkpoint"`
	// Since, when set, makes the backup INCREMENTAL: only blocks changed since that
	// checkpoint are copied. Empty = full backup.
	Since string `json:"since,omitempty"`
	// StorageID is the pool receiving the backup images ("" = the default pool).
	StorageID string `json:"storageId,omitempty"`
	// DiskIDs restricts the backup to these disks (empty = all).
	DiskIDs []string `json:"diskIds,omitempty"`
}

// BackupDisk is one disk image produced by a backup.
type BackupDisk struct {
	DiskID string `json:"diskId"`
	// Path is the produced image (qcow2). For an incremental backup it holds only
	// the changed blocks.
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
}

// BackupResult describes a completed backup.
type BackupResult struct {
	Checkpoint  string       `json:"checkpoint"`
	Since       string       `json:"since,omitempty"`
	Incremental bool         `json:"incremental"`
	Disks       []BackupDisk `json:"disks"`
}

// BackupCheckpoint is a point in time the hypervisor tracks changed blocks from.
type BackupCheckpoint struct {
	Name      string    `json:"name"`
	ParentID  string    `json:"parentId,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// IncrementalBackuper is implemented by providers with changed-block-tracking
// backup. Requires CapIncrementalBackup.
type IncrementalBackuper interface {
	BackupVM(ctx context.Context, vmID string, req BackupRequest) (*BackupResult, error)
	ListCheckpoints(ctx context.Context, vmID string) ([]BackupCheckpoint, error)
	DeleteCheckpoint(ctx context.Context, vmID, name string) error
}

// --- migration to another host ---

// HostMigrateOptions controls HostMigrator.MigrateToHost.
type HostMigrateOptions struct {
	// Live keeps the VM running during the move (else it must be stopped: offline).
	Live bool `json:"live"`
	// CopyStorage copies the disks to the destination (no shared storage).
	// IncrementalStorage copies only the top layer (shared backing image).
	CopyStorage        bool `json:"copyStorage,omitempty"`
	IncrementalStorage bool `json:"incrementalStorage,omitempty"`
	// KeepSource keeps the VM defined on the source after the move.
	KeepSource bool `json:"keepSource,omitempty"`
	// DestName renames the VM on the destination.
	DestName string `json:"destName,omitempty"`
	// MigrateURI overrides the data-transfer URI (e.g. tcp://10.0.0.2).
	MigrateURI string `json:"migrateUri,omitempty"`
	// BandwidthMiBps caps the transfer rate (0 = unlimited).
	BandwidthMiBps int64 `json:"bandwidthMiBps,omitempty"`
	// AutoConverge throttles the guest when it dirties memory too fast; Compressed
	// compresses the stream.
	AutoConverge bool `json:"autoConverge,omitempty"`
	Compressed   bool `json:"compressed,omitempty"`
	// SkipCPUCheck bypasses the destination CPU compatibility pre-check.
	SkipCPUCheck bool `json:"skipCpuCheck,omitempty"`
}

// MigrationCheck is the result of the pre-flight checks for a host migration.
type MigrationCheck struct {
	Compatible bool     `json:"compatible"`
	Reasons    []string `json:"reasons,omitempty"`
}

// HostMigrator is implemented by providers that can move a VM to another
// hypervisor host addressed by a URI. Requires CapHostMigrate.
type HostMigrator interface {
	// CheckMigration runs the pre-flight checks (destination reachable, CPU
	// compatible, name free) without moving anything.
	CheckMigration(ctx context.Context, vmID, destURI string, opts HostMigrateOptions) (*MigrationCheck, error)
	MigrateToHost(ctx context.Context, vmID, destURI string, opts HostMigrateOptions) (*Task, error)
}

// --- image import (OVA / OVF / VMDK / VHDX) ---

// ImageImportSpec describes an appliance or disk image to import as a new VM.
type ImageImportSpec struct {
	// Name of the VM to create.
	Name string `json:"name"`
	// Format is ova | vmdk | vhdx | vhd | qcow2 | raw ("" = detect).
	Format string `json:"format,omitempty"`
	// StorageID is the pool receiving the disks ("" = default).
	StorageID string `json:"storageId,omitempty"`
	// VCPUs / MemoryMB override the values found in the appliance descriptor (they
	// are required for a bare disk image).
	VCPUs    int       `json:"vcpus,omitempty"`
	MemoryMB int64     `json:"memoryMb,omitempty"`
	Firmware Firmware  `json:"firmware,omitempty"`
	NICs     []NICSpec `json:"nics,omitempty"`
}

// ImageImportResult describes the VM created by an import.
type ImageImportResult struct {
	VMID     string   `json:"vmId"`
	Disks    []Volume `json:"disks"`
	VCPUs    int      `json:"vcpus"`
	MemoryMB int64    `json:"memoryMb"`
}

// ImageImporter is implemented by providers that can turn an appliance / disk
// image stream into a VM. Requires CapImageImport.
type ImageImporter interface {
	ImportImage(ctx context.Context, spec ImageImportSpec, r io.Reader) (*ImageImportResult, error)
}

// --- host details / hardware capabilities / host devices ---

// HostNUMACell is one host NUMA node.
type HostNUMACell struct {
	ID       int   `json:"id"`
	CPUs     []int `json:"cpus"`
	MemoryMB int64 `json:"memoryMb"`
	FreeMB   int64 `json:"freeMb"`
}

// HostHugePages is one huge-page pool of the host.
type HostHugePages struct {
	SizeKB int64 `json:"sizeKb"`
	Total  int64 `json:"total"`
	Free   int64 `json:"free"`
}

// HostDetails is the detailed hardware view of a host.
type HostDetails struct {
	HostID         string          `json:"hostId"`
	Hostname       string          `json:"hostname"`
	Arch           string          `json:"arch,omitempty"`
	CPUModel       string          `json:"cpuModel,omitempty"`
	CPUVendor      string          `json:"cpuVendor,omitempty"`
	CPUFeatures    []string        `json:"cpuFeatures,omitempty"`
	Sockets        int             `json:"sockets,omitempty"`
	CoresPerSocket int             `json:"coresPerSocket,omitempty"`
	ThreadsPerCore int             `json:"threadsPerCore,omitempty"`
	CPUs           int             `json:"cpus"`
	CPUMHz         int             `json:"cpuMhz,omitempty"`
	MemoryMB       int64           `json:"memoryMb"`
	FreeMemoryMB   int64           `json:"freeMemoryMb,omitempty"`
	NUMA           []HostNUMACell  `json:"numa,omitempty"`
	HugePages      []HostHugePages `json:"hugePages,omitempty"`
	// Virtualization is the acceleration in use: "kvm" (hardware) or "qemu"
	// (software emulation, much slower).
	Virtualization    string  `json:"virtualization,omitempty"`
	HypervisorVersion string  `json:"hypervisorVersion,omitempty"`
	LibraryVersion    string  `json:"libraryVersion,omitempty"`
	StoragePools      int     `json:"storagePools"`
	StorageCapacityGB float64 `json:"storageCapacityGb"`
	StorageFreeGB     float64 `json:"storageFreeGb"`
	Networks          int     `json:"networks"`
	// Notes carries human-readable caveats (e.g. "no hardware acceleration").
	Notes []string `json:"notes,omitempty"`
}

// HardwareCapabilities lists what the host accepts for a new VM, so a UI only
// offers valid choices.
type HardwareCapabilities struct {
	VirtType      string   `json:"virtType"`
	MachineType   string   `json:"machineType,omitempty"`
	MachineTypes  []string `json:"machineTypes,omitempty"`
	MaxVCPUs      int      `json:"maxVcpus,omitempty"`
	CPUModes      []string `json:"cpuModes,omitempty"`
	CPUModels     []string `json:"cpuModels,omitempty"`
	DiskBuses     []string `json:"diskBuses,omitempty"`
	NICModels     []string `json:"nicModels,omitempty"`
	VideoModels   []string `json:"videoModels,omitempty"`
	GraphicsTypes []string `json:"graphicsTypes,omitempty"`
	Firmwares     []string `json:"firmwares,omitempty"`
	SecureBoot    bool     `json:"secureBoot,omitempty"`
	TPMModels     []string `json:"tpmModels,omitempty"`
	HostdevTypes  []string `json:"hostdevTypes,omitempty"`
	// Raw is the hypervisor's own capability document (libvirt domainCapabilities XML).
	Raw string `json:"raw,omitempty"`
}

// HostInspector is implemented by providers that expose host hardware details and
// the valid hardware choices. Requires CapHostDetails.
type HostInspector interface {
	HostDetails(ctx context.Context, hostID string) (*HostDetails, error)
	// HardwareCapabilities returns the choices valid for machineType ("" = default).
	HardwareCapabilities(ctx context.Context, hostID, machineType string) (*HardwareCapabilities, error)
}

// HostDevice is a physical/mediated device of a host that can be passed through.
type HostDevice struct {
	// ID is the hypervisor's device name (e.g. pci_0000_01_00_0).
	ID string `json:"id"`
	// Kind is pci | usb | mdev.
	Kind string `json:"kind"`
	// Address is the PCI address dddd:bb:ss.f, or bus.device for USB.
	Address   string `json:"address,omitempty"`
	VendorID  string `json:"vendorId,omitempty"`
	ProductID string `json:"productId,omitempty"`
	Vendor    string `json:"vendor,omitempty"`
	Product   string `json:"product,omitempty"`
	Driver    string `json:"driver,omitempty"`
	// IOMMUGroup is the device's IOMMU group (-1 = none: passthrough impossible).
	IOMMUGroup int `json:"iommuGroup"`
	// SRIOVVirtualFunctions is the number of VFs a physical function exposes;
	// IsVirtualFunction marks a VF.
	SRIOVVirtualFunctions int  `json:"sriovVirtualFunctions,omitempty"`
	IsVirtualFunction     bool `json:"isVirtualFunction,omitempty"`
	// MdevTypes are the mediated-device (vGPU) types the device can create.
	MdevTypes []string `json:"mdevTypes,omitempty"`
}

// HostDeviceLister is implemented by providers that can list host devices
// eligible for passthrough. Requires CapHostDevices.
type HostDeviceLister interface {
	// ListHostDevices lists devices of kind pci | usb | mdev ("" = all three).
	ListHostDevices(ctx context.Context, hostID, kind string) ([]HostDevice, error)
}

// --- per-disk export ---

// DiskExportInfo is the metadata of one exported disk.
type DiskExportInfo struct {
	VMID      string     `json:"vmId"`
	DiskID    string     `json:"diskId"`
	Format    DiskFormat `json:"format"`
	SizeBytes int64      `json:"sizeBytes"` // 0 when streamed without a known length
}

// DiskExporter is implemented by providers that can export ONE disk of a VM. A
// multi-disk VM is exported by calling it for each Disk.ID. Requires CapDiskExport.
type DiskExporter interface {
	ExportDisk(ctx context.Context, vmID, diskID string, format DiskFormat) (io.ReadCloser, *DiskExportInfo, error)
}

// --- explicit snapshot control ---

// SnapshotRequest is the explicit form of a snapshot request.
type SnapshotRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Memory captures the running VM's memory (a revert resumes it running).
	Memory bool `json:"memory,omitempty"`
	// DiskOnly captures the disks only, even on a running VM.
	DiskOnly bool `json:"diskOnly,omitempty"`
	// External stores the snapshot as overlay files instead of inside the image.
	External bool `json:"external,omitempty"`
	// Quiesce freezes the guest filesystems through the guest agent for an
	// application-consistent snapshot. It FAILS when that is impossible, unless
	// QuiesceBestEffort is set (the result then says whether it was quiesced).
	Quiesce           bool `json:"quiesce,omitempty"`
	QuiesceBestEffort bool `json:"quiesceBestEffort,omitempty"`
}

// SnapshotResult reports what was really captured.
type SnapshotResult struct {
	Snapshot Snapshot `json:"snapshot"`
	// Quiesced is true only when the guest filesystems were really frozen.
	Quiesced bool `json:"quiesced"`
	// Note explains a degraded result (e.g. why the snapshot is not quiesced).
	Note string `json:"note,omitempty"`
}

// AdvancedSnapshotter is implemented by providers with explicit snapshot control.
// Requires CapSnapshotAdvanced.
type AdvancedSnapshotter interface {
	SnapshotEx(ctx context.Context, vmID string, req SnapshotRequest) (*SnapshotResult, error)
	// ConsolidateDisks merges the overlay chains left by external snapshots back into
	// each disk's base image and drops those snapshots.
	ConsolidateDisks(ctx context.Context, vmID string) (*Task, error)
}

// --- graphical console as a byte stream ---

// CapConsoleStream declares that the provider can hand the VM's graphical console
// over as a raw RFB (VNC) byte stream (ConsoleStreamProvider). It is the console
// of hypervisors that do not expose a dialable VNC port (Xen: XAPI tunnels the
// console over an HTTP CONNECT). Wire token: "console_stream". Bit 44 is free in
// both ranges above (32-43 and 48-61).
const CapConsoleStream CapabilityMatrix = 1 << 44

// ConsoleStreamProvider is implemented by providers that open a VM's graphical
// console themselves and return it as a byte stream. Requires CapConsoleStream.
//
// The stream is the RFB protocol from its very first byte (the server's
// "RFB 003.00x\n" ProtocolVersion banner): nothing has been read from it and no
// security handshake has been run. The caller owns the stream and closes it.
// A VM that is not running is ErrConflict; an unknown VM is ErrNotFound.
type ConsoleStreamProvider interface {
	ConsoleStream(ctx context.Context, vmID string) (io.ReadWriteCloser, error)
}
