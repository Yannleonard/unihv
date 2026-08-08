package vprovider

import (
	"context"
	"io"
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
	ConsoleVNC    ConsoleKind = "vnc"    // KVM/libvirt, ESXi (MKS over VNC)
	ConsoleSPICE  ConsoleKind = "spice"  // KVM/libvirt SPICE
	ConsoleRDP    ConsoleKind = "rdp"    // Hyper-V (VMConnect/RDP)
	ConsoleNative ConsoleKind = "native" // Hypervisor framebuffer + typed input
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

// NativeConsoleFrame is a real framebuffer snapshot produced by a hypervisor.
// Data contains an encoded image of MIMEType (currently image/png), never mock
// pixels or guest credentials.
type NativeConsoleFrame struct {
	MIMEType string `json:"mimeType"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Data     []byte `json:"data"`
}

// NativeConsoleAbsMax is the upper bound of the device-independent absolute pointer
// space used by NativeConsoleMouse. Callers normalize the pointer position against
// the FRAME they are displaying; the provider re-scales to whatever the hypervisor
// expects. The frame is a SCALED thumbnail of the guest screen, so raw frame pixels
// are NOT a valid pointer position: Hyper-V's Msvm_SyntheticMouse.SetAbsolutePosition
// takes guest-screen pixels ("The new horizontal position of the mouse cursor, in
// pixels", per the shipped root\virtualization\v2 MOF), which the provider derives
// from Msvm_VideoHead.Current{Horizontal,Vertical}Resolution.
const NativeConsoleAbsMax = 65535

// NativeConsoleProvider exposes a host-native framebuffer and typed input path.
// It is used for Hyper-V VMConnect semantics, which are not ordinary RDP and
// therefore cannot truthfully be sent to guacd on TCP 2179.
type NativeConsoleProvider interface {
	NativeConsoleFrame(ctx context.Context, vmID string, width, height int) (*NativeConsoleFrame, error)
	// NativeConsoleKey presses/releases one Windows Virtual-Key code (1..255).
	NativeConsoleKey(ctx context.Context, vmID string, keyCode uint32, down bool) error
	// NativeConsoleMouse moves the absolute pointer and sets the button state.
	// x and y are normalized to 0..NativeConsoleAbsMax (NOT frame pixels — see
	// NativeConsoleAbsMax). buttons is a bit mask matching the DOM MouseEvent.buttons
	// low bits: bit0=left, bit1=right, bit2=middle, which is also the 1-based button
	// index order Msvm_SyntheticMouse.SetButtonState expects (1=left, 2=right, 3=middle).
	NativeConsoleMouse(ctx context.Context, vmID string, x, y int, buttons uint8) error
	NativeConsoleCtrlAltDel(ctx context.Context, vmID string) error
}

// --- network write ---

// NetworkSpec is a normalized virtual-network create request.
type NetworkSpec struct {
	Name   string `json:"name"`
	Type   string `json:"type"`             // bridge|nat|vlan|isolated|portgroup
	Bridge string `json:"bridge,omitempty"` // host bridge name (bridge type)
	VLAN   int    `json:"vlan,omitempty"`
	CIDR   string `json:"cidr,omitempty"` // for nat/managed networks (e.g. 192.168.50.0/24)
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

// SharedISO identifies an immutable master artifact. Remote outbound agents use
// the ID to pull bytes from the mTLS gateway; the digest is verified before the
// provider reports the replica ready.
type SharedISO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

// SharedISOProvider is implemented when a provider can materialize a shared ISO
// without the API process streaming an io.Reader directly (notably Hyper-V agents).
type SharedISOProvider interface {
	SyncSharedISO(ctx context.Context, storageID string, iso SharedISO) (*Volume, error)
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

// --- HA failover (FailoverProvider) ---

// FailoverProvider is implemented by providers that can trigger an HA failover
// (move a VM to another node because its current host failed / is being drained).
// For ESXi this is a real VirtualMachine.Relocate (vMotion / cold relocate) onto a
// healthy host; for KVM it reuses MigrateVM where a target host exists. Requires
// CapFailover. The sim backend does NOT implement it → ErrUnsupported.
type FailoverProvider interface {
	// FailoverVM moves vmID to a healthy node in its cluster (HA restart / drain).
	// If targetNodeID is empty, the provider selects the best node automatically
	// (least-loaded healthy host in the VM's cluster).
	FailoverVM(ctx context.Context, vmID, targetNodeID string) (*Task, error)
}

// --- DRS-style placement recommendations (PlacementProvider) ---

// PlacementRecommendation is a DRS-style VM placement suggestion.
type PlacementRecommendation struct {
	VMID         string `json:"vmId"`
	VMName       string `json:"vmName,omitempty"`
	TargetNodeID string `json:"targetNodeId"`
	TargetName   string `json:"targetName,omitempty"`
	Reason       string `json:"reason,omitempty"`   // "balance-load" | "anti-affinity" | "power-on-placement"
	Priority     int    `json:"priority,omitempty"` // 1=high, 5=low (DRS priority)
}

// PlacementProvider is implemented by providers that compute DRS-style placement
// recommendations for a cluster. For ESXi this surfaces the native
// ClusterComputeResource.Recommendation list; when DRS is disabled or the cluster
// is balanced the result is empty — NEVER fabricated. Requires CapDRSPlacement.
type PlacementProvider interface {
	// PlacementRecommendations returns DRS-style placement suggestions for VMs in
	// clusterID (balance, power-on placement, rule violations).
	PlacementRecommendations(ctx context.Context, clusterID string) ([]PlacementRecommendation, error)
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
	// CapFailover declares a triggered HA failover: relocate a VM onto a healthy
	// node in its cluster (HA restart / host drain) via FailoverProvider.
	CapFailover CapabilityMatrix = 1 << 43
	// CapDRSPlacement declares DRS-style cluster placement recommendations
	// (balance / power-on placement / rule violations) via PlacementProvider.
	CapDRSPlacement CapabilityMatrix = 1 << 44
	// CapNativeConsole declares a host-native framebuffer + typed-input console
	// (NativeConsoleProvider), used for Hyper-V VMConnect semantics which are NOT
	// ordinary RDP and cannot be sent to guacd on TCP 2179. Assigned a unique high
	// bit: it previously ALIASED CapNetworkWrite (both were 1<<33), which silently
	// conflated the two capabilities — a provider advertising one appeared to
	// advertise the other. Keep this the highest bit so it never collides.
	CapNativeConsole CapabilityMatrix = 1 << 45
	// CapSharedISO declares that the provider can materialize a shared ISO on its own
	// (SharedISOProvider) instead of having the API stream an io.Reader into it.
	// It is DELIBERATELY separate from CapStorageWrite: an outbound Hyper-V agent can
	// pull an ISO by id over the mTLS gateway and verify its digest without
	// implementing any of ListVolumes/CreateVolume/DeleteVolume/UploadISO. Gating ISO
	// sync on CapStorageWrite conflated the two and silently disabled a real, working
	// feature the day the agent provider stopped advertising a storage bit it never
	// honoured.
	CapSharedISO CapabilityMatrix = 1 << 46
)

// extTokens maps the extension capability bits to wire tokens (appended to the
// core Strings() output by the API layer when present).
var extTokens = []struct {
	bit   CapabilityMatrix
	token string
}{
	{CapConsole, "console"},
	{CapNativeConsole, "native_console"},
	{CapSharedISO, "shared_iso"},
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
	{CapFailover, "failover"},
	{CapDRSPlacement, "drs_placement"},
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
