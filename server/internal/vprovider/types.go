package vprovider

import (
	"encoding/json"
	"time"
)

// VMState is the normalized lifecycle state across hypervisors.
type VMState string

const (
	StateRunning   VMState = "running"
	StateStopped   VMState = "stopped"
	StateSuspended VMState = "suspended"
	StatePaused    VMState = "paused"
	StateCreating  VMState = "creating"
	StateMigrating VMState = "migrating"
	StateError     VMState = "error"
	StateUnknown   VMState = "unknown"
)

// Firmware is the normalized VM firmware type.
type Firmware string

const (
	FirmwareBIOS Firmware = "bios"
	FirmwareUEFI Firmware = "uefi"
)

// DiskFormat is a normalized virtual-disk format (used by export + V2V).
type DiskFormat string

const (
	DiskVMDK  DiskFormat = "vmdk"  // VMware
	DiskQcow2 DiskFormat = "qcow2" // KVM/QEMU
	DiskRaw   DiskFormat = "raw"   // KVM/QEMU
	DiskVHDX  DiskFormat = "vhdx"  // Hyper-V
	DiskVHD   DiskFormat = "vhd"   // Hyper-V (legacy)
)

// Valid reports whether f is a known disk format.
func (f DiskFormat) Valid() bool {
	switch f {
	case DiskVMDK, DiskQcow2, DiskRaw, DiskVHDX, DiskVHD:
		return true
	}
	return false
}

// VM is the unified, hypervisor-agnostic virtual-machine shape the API, unified
// inventory and UI consume. One VM == one Hyper-V VM | one KVM domain | one Xen
// VM | one vSphere VirtualMachine.
type VM struct {
	// ID is the provider-native id (libvirt uuid, vSphere moRef, Hyper-V VMId,
	// Xen opaque ref). Unique within (ProviderID).
	ID string `json:"id"`
	// Name is the human-friendly VM name.
	Name string `json:"name"`
	// Kind is the hypervisor family this VM came from.
	Kind HypervisorKind `json:"kind"`
	// ProviderID is the provider instance that owns this VM. Equals Provider.ID().
	ProviderID string `json:"providerId"`
	// HostID is the host the VM currently runs on ("" if undefined/clustered-floating).
	HostID string `json:"hostId,omitempty"`
	// ClusterID is the cluster the VM belongs to ("" if standalone host).
	ClusterID string `json:"clusterId,omitempty"`

	State    VMState `json:"state"`
	StateRaw string  `json:"stateRaw,omitempty"` // engine-native state string, verbatim

	// Hardware (normalized).
	VCPUs     int    `json:"vcpus"`
	MemoryMB  int64  `json:"memoryMb"`
	GuestOS   string `json:"guestOs,omitempty"`  // best-effort normalized guest OS label
	Firmware  Firmware `json:"firmware,omitempty"`

	// Disks & NICs (summary; full detail in VMDetail.Raw).
	Disks []Disk `json:"disks,omitempty"`
	NICs  []NIC  `json:"nics,omitempty"`

	// IPAddresses are guest IPs reported by tools/agent (best-effort).
	IPAddresses []string `json:"ipAddresses,omitempty"`

	// Labels are merged tags/annotations used by the UI for grouping/filtering.
	Labels map[string]string `json:"labels,omitempty"`

	// SnapshotCount is the number of snapshots (0 if none/unknown).
	SnapshotCount int `json:"snapshotCount"`

	CreatedAt time.Time `json:"createdAt,omitzero"`

	// Protected marks system/critical VMs the UI must not delete by accident
	// (defense-in-depth with RBAC), mirroring Castor's Workload.Protected.
	Protected bool `json:"protected"`

	// Hardware reports the advanced hardware options read back from the hypervisor
	// (machine type, memory/CPU tuning, devices, boot order). Nil when the provider
	// does not surface them.
	Hardware *HardwareSpec `json:"hardware,omitempty"`
}

// Disk is a normalized virtual disk attached to a VM.
type Disk struct {
	ID         string     `json:"id"`
	Label      string     `json:"label,omitempty"`
	Format     DiskFormat `json:"format"`
	CapacityGB float64    `json:"capacityGb"`
	StorageID  string     `json:"storageId,omitempty"` // owning StoragePool id
	Path       string     `json:"path,omitempty"`

	// Bus is the guest-visible controller (virtio|scsi|sata|ide|usb|nvme).
	Bus string `json:"bus,omitempty"`
	// Cache / IOMode are the host cache and I/O modes (see DiskSpec).
	Cache  string `json:"cache,omitempty"`
	IOMode string `json:"ioMode,omitempty"`
	// SourceType is how the disk is backed: file|block|network|volume.
	SourceType string `json:"sourceType,omitempty"`
	// BootOrder is the per-device boot priority (1 = first; 0 = not in the boot order).
	BootOrder int `json:"bootOrder,omitempty"`
	// Encrypted reports encryption at rest (LUKS).
	Encrypted bool `json:"encrypted,omitempty"`
}

// NIC is a normalized virtual network interface.
type NIC struct {
	ID        string `json:"id"`
	MAC       string `json:"mac,omitempty"`
	NetworkID string `json:"networkId,omitempty"` // owning Network id
	Model     string `json:"model,omitempty"`
	Connected bool   `json:"connected"`

	// SourceType is network|bridge|direct|hostdev (see NICSpec).
	SourceType string `json:"sourceType,omitempty"`
	// VLAN is the access VLAN tag; TrunkVLANs the trunked tags.
	VLAN       int   `json:"vlan,omitempty"`
	TrunkVLANs []int `json:"trunkVlans,omitempty"`
	// Bandwidth is the per-NIC traffic shaping applied by the hypervisor.
	Bandwidth *NICBandwidth `json:"bandwidth,omitempty"`
	// FilterRef is the firewall filter / security group bound to the NIC.
	FilterRef string `json:"filterRef,omitempty"`
	BootOrder int    `json:"bootOrder,omitempty"`
}

// Host is a normalized hypervisor host (physical node running VMs).
type Host struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Kind        HypervisorKind `json:"kind"`
	ProviderID  string         `json:"providerId"`
	ClusterID   string         `json:"clusterId,omitempty"`
	State       NodeStateKind  `json:"state"`
	CPUCores    int            `json:"cpuCores"`
	CPUMHz      int            `json:"cpuMhz,omitempty"`
	MemoryMB    int64          `json:"memoryMb"`
	MemUsedMB   int64          `json:"memUsedMb,omitempty"`
	VMCount     int            `json:"vmCount"`
	Version     string         `json:"version,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// Cluster is a normalized cluster of hypervisor hosts.
type Cluster struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Kind       HypervisorKind `json:"kind"`
	ProviderID string         `json:"providerId"`
	HostIDs    []string       `json:"hostIds"`
	HAEnabled  bool           `json:"haEnabled"`
	DRSEnabled bool           `json:"drsEnabled,omitempty"` // vSphere DRS / equivalent
}

// StoragePool is a normalized datastore / storage pool.
type StoragePool struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Kind        HypervisorKind `json:"kind"`
	ProviderID  string         `json:"providerId"`
	Type        string         `json:"type,omitempty"` // nfs|iscsi|local|ceph|zfs|vmfs|...
	CapacityGB  float64        `json:"capacityGb"`
	FreeGB      float64        `json:"freeGb"`
	HostIDs     []string       `json:"hostIds,omitempty"`
	Accessible  bool           `json:"accessible"`

	// TargetPath is where the pool is mounted/exposed on the host (when it has one).
	TargetPath string `json:"targetPath,omitempty"`
	// Autostart reports whether the pool is started with the host.
	Autostart bool `json:"autostart,omitempty"`
}

// Network is a normalized virtual network / port group.
type Network struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Kind       HypervisorKind `json:"kind"`
	ProviderID string         `json:"providerId"`
	Type       string         `json:"type,omitempty"` // bridge|nat|vlan|portgroup|...
	VLAN       int            `json:"vlan,omitempty"`

	// Bridge is the host bridge device backing the network.
	Bridge string `json:"bridge,omitempty"`
	// CIDR / DHCPStart / DHCPEnd describe the managed subnet and its DHCP range.
	CIDR      string `json:"cidr,omitempty"`
	DHCPStart string `json:"dhcpStart,omitempty"`
	DHCPEnd   string `json:"dhcpEnd,omitempty"`
	// TrunkVLANs are the VLAN tags trunked by the network (when any).
	TrunkVLANs []int `json:"trunkVlans,omitempty"`
	// Active reports whether the network is started.
	Active bool `json:"active,omitempty"`
}

// Snapshot is a normalized VM snapshot.
type Snapshot struct {
	ID          string    `json:"id"`
	VMID        string    `json:"vmId"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	ParentID    string    `json:"parentId,omitempty"`
	HasMemory   bool      `json:"hasMemory"`
	IsCurrent   bool      `json:"isCurrent"`
	CreatedAt   time.Time `json:"createdAt,omitzero"`

	// DiskOnly marks a snapshot that captured disks only (no VM state).
	DiskOnly bool `json:"diskOnly,omitempty"`
	// External marks a snapshot stored as overlay files (not inside the image).
	External bool `json:"external,omitempty"`
}

// --- specs (write operations) ---

// VMSpec is the normalized create-VM specification.
type VMSpec struct {
	Name      string            `json:"name"`
	HostID    string            `json:"hostId,omitempty"`
	ClusterID string            `json:"clusterId,omitempty"`
	VCPUs     int               `json:"vcpus"`
	MemoryMB  int64             `json:"memoryMb"`
	GuestOS   string            `json:"guestOs,omitempty"`
	Firmware  Firmware          `json:"firmware,omitempty"`
	Disks     []DiskSpec        `json:"disks"`
	NICs      []NICSpec         `json:"nics,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	BootISO   string            `json:"bootIso,omitempty"` // optional install ISO path/id

	// --- security/firmware (vTPM + Secure Boot) ---
	// TPM requests an emulated TPM 2.0 device (swtpm) — required for Windows 11.
	TPM bool `json:"tpm,omitempty"`
	// SecureBoot enables UEFI Secure Boot (implies UEFI firmware + signed OVMF).
	SecureBoot bool `json:"secureBoot,omitempty"`

	// --- guest customization (cloud-init / NoCloud) ---
	// CloudInit, when non-nil, generates a NoCloud seed ISO (user-data + meta-data)
	// attached to the VM so a cloud-init-enabled guest image self-configures on boot.
	CloudInit *CloudInitSpec `json:"cloudInit,omitempty"`

	// --- CPU topology / model (vSphere "CPU" advanced) ---
	// CPU, when non-nil, sets explicit sockets/cores/threads + an optional CPU model
	// (instead of a flat vCPU count). Improves guest perf and live-migrate/EVC compat.
	CPU *CPUSpec `json:"cpu,omitempty"`

	// --- templates / customization ---
	// IsTemplate marks the created VM as a TEMPLATE (golden image for clone-from-
	// template; not run as-is). For libvirt this is domain metadata + a label.
	IsTemplate bool `json:"isTemplate,omitempty"`
	// Sysprep, when non-nil, requests Windows guest customization (autounattend.xml
	// seed) — the Windows analogue of cloud-init.
	Sysprep *SysprepSpec `json:"sysprep,omitempty"`

	// Hardware, when non-nil, sets advanced hardware options (machine type, memory
	// ballooning / hot-add / hugepages, vCPU hot-add / pinning / NUMA, video, graphics,
	// sound, RNG, watchdog, boot order, autostart, passthrough devices). Nil keeps the
	// provider defaults.
	Hardware *HardwareSpec `json:"hardware,omitempty"`
}

// CPUSpec is the normalized CPU topology + model.
type CPUSpec struct {
	Sockets        int    `json:"sockets,omitempty"`
	CoresPerSocket int    `json:"coresPerSocket,omitempty"`
	ThreadsPerCore int    `json:"threadsPerCore,omitempty"`
	Model          string `json:"model,omitempty"` // "" = hypervisor default (e.g. host-passthrough)
}

// SysprepSpec is normalized Windows guest customization (autounattend.xml).
type SysprepSpec struct {
	ComputerName     string `json:"computerName,omitempty"`
	AdminPassword    string `json:"adminPassword,omitempty"`
	ProductKey       string `json:"productKey,omitempty"`
	OrgName          string `json:"orgName,omitempty"`
	TimeZone         string `json:"timeZone,omitempty"`
	Locale           string `json:"locale,omitempty"`
	UnattendXMLExtra string `json:"unattendXmlExtra,omitempty"` // advanced: raw extra
}

// CloudInitSpec is normalized guest customization applied via a NoCloud seed.
type CloudInitSpec struct {
	Hostname       string   `json:"hostname,omitempty"`
	Username       string   `json:"username,omitempty"`
	Password       string   `json:"password,omitempty"` // plaintext; provider hashes/seeds it
	SSHAuthorizedKeys []string `json:"sshAuthorizedKeys,omitempty"`
	// RunCmd is an optional list of shell commands run on first boot.
	RunCmd []string `json:"runCmd,omitempty"`
	// NetworkConfig is optional raw cloud-init network-config v2 YAML ("" = DHCP).
	NetworkConfig string `json:"networkConfig,omitempty"`
	// UserDataExtra is optional raw extra #cloud-config appended (advanced).
	UserDataExtra string `json:"userDataExtra,omitempty"`
}

// DiskSpec is a disk to create/attach.
type DiskSpec struct {
	CapacityGB float64    `json:"capacityGb"`
	Format     DiskFormat `json:"format,omitempty"` // "" = hypervisor default
	StorageID  string     `json:"storageId,omitempty"`
	SourcePath string     `json:"sourcePath,omitempty"` // import an existing disk image

	// QoS, when non-nil, sets per-disk IOPS/bandwidth limits (libvirt <iotune>).
	QoS *DiskQoS `json:"qos,omitempty"`
	// Provisioning selects thin (sparse) or thick (preallocated). "" = hypervisor default.
	Provisioning string `json:"provisioning,omitempty"` // "thin" | "thick"
	// Discard enables TRIM/UNMAP passthrough (reclaims freed blocks).
	Discard bool `json:"discard,omitempty"`

	// Bus selects the guest controller: virtio (default) | scsi (virtio-scsi) | sata |
	// ide | usb | nvme.
	Bus string `json:"bus,omitempty"`
	// Cache is the host cache mode: none | writeback | writethrough | directsync | unsafe.
	Cache string `json:"cache,omitempty"`
	// IOMode is the host I/O mode: native | threads | io_uring.
	IOMode string `json:"ioMode,omitempty"`
	// BootOrder is the per-device boot priority (1 = first). 0 = not bootable by order.
	BootOrder int `json:"bootOrder,omitempty"`
	// Encryption, when non-nil, encrypts a NEW disk at rest (LUKS).
	Encryption *DiskEncryptionSpec `json:"encryption,omitempty"`
}

// DiskQoS is normalized per-disk throughput/IOPS limits (0 = unlimited).
type DiskQoS struct {
	ReadIOPS   int64 `json:"readIops,omitempty"`
	WriteIOPS  int64 `json:"writeIops,omitempty"`
	TotalIOPS  int64 `json:"totalIops,omitempty"`
	ReadBytesSec  int64 `json:"readBytesSec,omitempty"`
	WriteBytesSec int64 `json:"writeBytesSec,omitempty"`
	TotalBytesSec int64 `json:"totalBytesSec,omitempty"`
}

// NICSpec is a NIC to create/attach.
type NICSpec struct {
	NetworkID string `json:"networkId"`
	Model     string `json:"model,omitempty"`
	MAC       string `json:"mac,omitempty"`

	// SourceType selects how the NIC is connected: network (default; NetworkID is a
	// virtual network) | bridge (NetworkID is a host bridge) | direct (macvtap on the
	// host interface NetworkID) | hostdev (SR-IOV VF passthrough, see HostDevice).
	SourceType string `json:"sourceType,omitempty"`
	// DirectMode is the macvtap mode for SourceType direct: bridge (default) | vepa |
	// private | passthrough.
	DirectMode string `json:"directMode,omitempty"`
	// HostDevice is the PCI address (dddd:bb:ss.f) of the VF for SourceType hostdev.
	HostDevice string `json:"hostDevice,omitempty"`
	// VLAN is the access VLAN tag (0 = untagged). TrunkVLANs trunks several tags.
	VLAN       int   `json:"vlan,omitempty"`
	TrunkVLANs []int `json:"trunkVlans,omitempty"`
	// Bandwidth, when non-nil, shapes the NIC's traffic.
	Bandwidth *NICBandwidth `json:"bandwidth,omitempty"`
	// FilterRef binds a firewall filter / security group (FirewallManager) to the NIC.
	FilterRef string `json:"filterRef,omitempty"`
	// BootOrder is the per-device boot priority (PXE). 0 = not in the boot order.
	BootOrder int `json:"bootOrder,omitempty"`
}

// VMReconfigureSpec is a partial reconfigure; nil fields are left unchanged.
type VMReconfigureSpec struct {
	VCPUs    *int     `json:"vcpus,omitempty"`
	MemoryMB *int64   `json:"memoryMb,omitempty"`
	AddDisks []DiskSpec `json:"addDisks,omitempty"`
	AddNICs  []NICSpec  `json:"addNics,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`

	// Resources, when non-nil, sets vSphere-style CPU/memory reservation, limit and
	// shares (libvirt <cputune>/<memtune>). Nil leaves them unchanged.
	Resources *ResourceSpec `json:"resources,omitempty"`

	// RemoveLabels deletes labels by key.
	RemoveLabels []string `json:"removeLabels,omitempty"`
	// Firmware / CPU / BootOrder / BootMenu / Autostart change the definition of a
	// STOPPED VM (Autostart also applies to a running one). Nil/empty = unchanged.
	Firmware  *Firmware `json:"firmware,omitempty"`
	CPU       *CPUSpec  `json:"cpu,omitempty"`
	BootOrder []string  `json:"bootOrder,omitempty"`
	BootMenu  *bool     `json:"bootMenu,omitempty"`
	Autostart *bool     `json:"autostart,omitempty"`
}

// ResourceSpec is normalized CPU/memory resource control (reservation/limit/shares),
// the vSphere resource-allocation model. Zero fields mean "unset / hypervisor default".
type ResourceSpec struct {
	// CPU shares (relative weight), reservation and limit in MHz (0 = unset).
	CPUShares      int64 `json:"cpuShares,omitempty"`
	CPUReservationMHz int64 `json:"cpuReservationMhz,omitempty"`
	CPULimitMHz    int64 `json:"cpuLimitMhz,omitempty"`
	// Memory shares (relative weight), reservation (guaranteed) and limit in MB.
	MemoryShares      int64 `json:"memoryShares,omitempty"`
	MemoryReservationMB int64 `json:"memoryReservationMb,omitempty"`
	MemoryLimitMB     int64 `json:"memoryLimitMb,omitempty"`
}

// CloneSpec is the normalized clone specification.
type CloneSpec struct {
	Name      string `json:"name"`
	HostID    string `json:"hostId,omitempty"`
	StorageID string `json:"storageId,omitempty"`
	Linked    bool   `json:"linked"` // linked clone where supported, else full
	PowerOn   bool   `json:"powerOn"`
}

// --- cluster/HA observability ---

// NodeStateKind is the normalized health/availability of a host/node.
type NodeStateKind string

const (
	NodeUp          NodeStateKind = "up"
	NodeDown        NodeStateKind = "down"
	NodeMaintenance NodeStateKind = "maintenance"
	NodeDegraded    NodeStateKind = "degraded"
	NodeUnknown     NodeStateKind = "unknown"
)

// NodeState is the detailed state of one node.
type NodeState struct {
	NodeID    string        `json:"nodeId"`
	State     NodeStateKind `json:"state"`
	Message   string        `json:"message,omitempty"`
	VMCount   int           `json:"vmCount"`
	UpdatedAt time.Time     `json:"updatedAt"`
}

// Topology is a cluster's node/placement topology.
type Topology struct {
	ClusterID string         `json:"clusterId"`
	Nodes     []NodeState    `json:"nodes"`
	Placement map[string]string `json:"placement,omitempty"` // vmId -> nodeId
}

// --- metrics & events ---

// MetricSeries is a normalized metric series for one entity.
type MetricSeries struct {
	EntityID string         `json:"entityId"`
	Samples  []MetricSample `json:"samples"`
}

// MetricSample is one normalized resource sample (VM or host), aligned with the
// container-domain StatSample so the unified monitoring layer treats both alike.
type MetricSample struct {
	Timestamp     time.Time `json:"timestamp"`
	CPUPercent    float64   `json:"cpuPercent"`
	MemUsageBytes uint64    `json:"memUsageBytes"`
	MemLimitBytes uint64    `json:"memLimitBytes"`
	NetRxBytes    uint64    `json:"netRxBytes"`
	NetTxBytes    uint64    `json:"netTxBytes"`
	DiskReadBytes uint64    `json:"diskReadBytes"`
	DiskWriteBytes uint64   `json:"diskWriteBytes"`
}

// EventKind classifies a hypervisor event.
type EventKind string

const (
	EventVMStateChanged EventKind = "vm.state"
	EventVMCreated      EventKind = "vm.created"
	EventVMDeleted      EventKind = "vm.deleted"
	EventTaskUpdated    EventKind = "task.updated"
	EventHostStateChanged EventKind = "host.state"
	EventAlert          EventKind = "alert"
)

// Event is a normalized hypervisor event streamed by StreamEvents.
type Event struct {
	Kind       EventKind       `json:"kind"`
	ProviderID string          `json:"providerId"`
	EntityID   string          `json:"entityId,omitempty"`
	Message    string          `json:"message"`
	Timestamp  time.Time       `json:"timestamp"`
	Data       json.RawMessage `json:"data,omitempty"`
}

// --- advanced hardware options (optional; see VMSpec.Hardware) ---

// DiskEncryptionSpec requests encryption at rest for a new disk.
type DiskEncryptionSpec struct {
	// Passphrase unlocks the disk. The provider stores it in the hypervisor's own
	// secret store; it is never written to the VM definition.
	Passphrase string `json:"passphrase,omitempty"`
}

// NICBandwidth is per-NIC traffic shaping. Average/peak are in kilobytes per
// second, burst in kilobytes (the libvirt <bandwidth> units). 0 = unlimited.
type NICBandwidth struct {
	InboundAverageKBps  int64 `json:"inboundAverageKBps,omitempty"`
	InboundPeakKBps     int64 `json:"inboundPeakKBps,omitempty"`
	InboundBurstKB      int64 `json:"inboundBurstKB,omitempty"`
	OutboundAverageKBps int64 `json:"outboundAverageKBps,omitempty"`
	OutboundPeakKBps    int64 `json:"outboundPeakKBps,omitempty"`
	OutboundBurstKB     int64 `json:"outboundBurstKB,omitempty"`
}

// HardwareSpec groups the advanced, optional hardware options of a VM. Every field
// is optional; a zero value means "provider default".
type HardwareSpec struct {
	// MachineType is the chipset: q35 (default) | i440fx.
	MachineType string `json:"machineType,omitempty"`

	// --- memory ---
	// MemoryBalloonMB is the balloon target at boot (currentMemory); it must not
	// exceed the VM's MemoryMB. 0 = no ballooning (current == maximum).
	MemoryBalloonMB int64 `json:"memoryBalloonMb,omitempty"`
	// MemoryMaxMB + MemorySlots enable memory hot-add up to MemoryMaxMB.
	MemoryMaxMB int64 `json:"memoryMaxMb,omitempty"`
	MemorySlots int   `json:"memorySlots,omitempty"`
	// HugePages backs guest memory with host huge pages; HugePageSizeKB picks the
	// page size (0 = host default).
	HugePages      bool  `json:"hugePages,omitempty"`
	HugePageSizeKB int64 `json:"hugePageSizeKb,omitempty"`

	// --- CPU ---
	// MaxVCPUs is the vCPU hot-add ceiling (>= the VM's vCPU count). 0 = no hot-add.
	MaxVCPUs int `json:"maxVcpus,omitempty"`
	// CPUPinning pins vCPUs to host CPUs.
	CPUPinning []VCPUPin `json:"cpuPinning,omitempty"`
	// NUMA is the guest NUMA topology; NUMANodeset/NUMAMode place guest memory on
	// host NUMA nodes (mode: strict | preferred | interleave).
	NUMA        []NUMACell `json:"numa,omitempty"`
	NUMANodeset string     `json:"numaNodeset,omitempty"`
	NUMAMode    string     `json:"numaMode,omitempty"`

	// --- devices ---
	// VideoModel is virtio | qxl | vga | cirrus | bochs | none.
	VideoModel string `json:"videoModel,omitempty"`
	// Graphics is the remote display protocol: vnc (default) | spice | none.
	Graphics string `json:"graphics,omitempty"`
	// SoundModel is ich9 | ich6 | ac97 | usb ("" = no sound card).
	SoundModel string `json:"soundModel,omitempty"`
	// RNG adds a virtio-rng device fed by the host's entropy source.
	RNG bool `json:"rng,omitempty"`
	// WatchdogModel (i6300esb | ib700 | itco) + WatchdogAction (reset | poweroff |
	// shutdown | pause | none) add a hardware watchdog.
	WatchdogModel  string `json:"watchdogModel,omitempty"`
	WatchdogAction string `json:"watchdogAction,omitempty"`
	// USBRedirChannels is the number of SPICE USB redirection channels.
	USBRedirChannels int `json:"usbRedirChannels,omitempty"`
	// HostDevices are host devices passed through to the VM.
	HostDevices []HostDeviceSpec `json:"hostDevices,omitempty"`

	// --- boot ---
	// BootOrder is the boot device class order: hd | cdrom | network | fd. Per-device
	// DiskSpec.BootOrder / NICSpec.BootOrder take precedence when any is set.
	BootOrder []string `json:"bootOrder,omitempty"`
	// BootMenu shows the firmware boot menu at power-on.
	BootMenu bool `json:"bootMenu,omitempty"`
	// Autostart starts the VM when the host boots.
	Autostart bool `json:"autostart,omitempty"`
}

// VCPUPin pins one vCPU to a host CPU set ("0-3,8").
type VCPUPin struct {
	VCPU   int    `json:"vcpu"`
	CPUSet string `json:"cpuSet"`
}

// NUMACell is one guest NUMA node: the vCPUs it holds ("0-1") and its memory.
type NUMACell struct {
	CPUs     string `json:"cpus"`
	MemoryMB int64  `json:"memoryMb"`
}

// HostDeviceSpec is one host device passed through to a VM.
type HostDeviceSpec struct {
	// Type is pci | usb | mdev.
	Type string `json:"type"`
	// Address is the PCI address dddd:bb:ss.f (type pci).
	Address string `json:"address,omitempty"`
	// VendorID / ProductID identify a USB device (hex, e.g. 0x1d6b).
	VendorID  string `json:"vendorId,omitempty"`
	ProductID string `json:"productId,omitempty"`
	// MdevUUID is the mediated device (vGPU) UUID (type mdev).
	MdevUUID string `json:"mdevUuid,omitempty"`
}
