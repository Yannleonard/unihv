// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
//
// Package kvm implements a HypervisorProvider for KVM/libvirt. Per D-005 it is
// split into a pure-Go, CGO-free core (this file + kvm.go) that normalizes
// libvirt-native data (domain state ints, domain XML, storage pools, networks)
// into the vprovider contract entities, and a pluggable backend (libvirtBackend)
// that the default build satisfies with an in-memory simulator (libvirt test://
// faked in Go, see sim_backend.go). Real libvirt transport over the RPC socket
// (pure-Go github.com/digitalocean/go-libvirt) is sketched behind the
// `//go:build libvirt_live` tag (live.go) and is NOT imported by the default
// build — keeping the distroless CGO_ENABLED=0 image intact.
package kvm

import (
	"strconv"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// libvirtState mirrors libvirt's virDomainState enum (the integer codes a real
// libvirt connection reports). Normalization maps these to vp.VMState.
//
// Reference (libvirt.h virDomainState):
//
//	0 VIR_DOMAIN_NOSTATE     no state
//	1 VIR_DOMAIN_RUNNING     the domain is running
//	2 VIR_DOMAIN_BLOCKED     blocked on resource
//	3 VIR_DOMAIN_PAUSED      paused by user
//	4 VIR_DOMAIN_SHUTDOWN    being shut down
//	5 VIR_DOMAIN_SHUTOFF     shut off
//	6 VIR_DOMAIN_CRASHED     crashed
//	7 VIR_DOMAIN_PMSUSPENDED suspended by guest power management
type libvirtState int

const (
	domNostate     libvirtState = 0
	domRunning     libvirtState = 1
	domBlocked     libvirtState = 2
	domPaused      libvirtState = 3
	domShutdown    libvirtState = 4
	domShutoff     libvirtState = 5
	domCrashed     libvirtState = 6
	domPMSuspended libvirtState = 7
)

// raw returns the libvirt-native state string (verbatim, for VM.StateRaw).
func (s libvirtState) raw() string {
	switch s {
	case domNostate:
		return "nostate"
	case domRunning:
		return "running"
	case domBlocked:
		return "blocked"
	case domPaused:
		return "paused"
	case domShutdown:
		return "shutdown"
	case domShutoff:
		return "shutoff"
	case domCrashed:
		return "crashed"
	case domPMSuspended:
		return "pmsuspended"
	default:
		return "unknown"
	}
}

// normalizeState maps a libvirt virDomainState int to the contract VMState.
//
//   - running/blocked  -> running   (blocked is "running but on a resource wait")
//   - shutoff/shutdown -> stopped   (shutdown is the transient toward shutoff)
//   - paused           -> paused    (libvirt "paused" == CPUs paused, RAM kept)
//   - pmsuspended      -> suspended (S3/S4 guest-PM suspend == saved/suspended)
//   - crashed          -> error
//   - nostate/default  -> unknown
func normalizeState(s libvirtState) vp.VMState {
	switch s {
	case domRunning, domBlocked:
		return vp.StateRunning
	case domShutoff, domShutdown:
		return vp.StateStopped
	case domPaused:
		return vp.StatePaused
	case domPMSuspended:
		return vp.StateSuspended
	case domCrashed:
		return vp.StateError
	default:
		return vp.StateUnknown
	}
}

// libvirtDomain is a tiny subset of a libvirt domain's parsed XML/runtime info —
// enough to normalize faithfully without depending on a libvirt SDK. A real
// backend would populate this from <domain> XML + virDomainGetInfo.
type libvirtDomain struct {
	// VirtType is the <domain type> to render ("" = "kvm"). Set by the live backend
	// from the libvirt driver in use (the test driver only accepts "test").
	VirtType string
	UUID     string // libvirt domain UUID -> vp.VM.ID
	Name     string
	State    libvirtState
	HostID   string // host the domain is placed on (logical, KVM has no native host id)
	VCPUs    int    // <vcpu>
	MemoryKB int64  // <memory unit='KiB'> ; libvirt reports memory in KiB
	OSType   string // <os><type> / metadata -> GuestOS
	Firmware vp.Firmware
	// TPM requests an emulated TPM 2.0 device (<tpm model='tpm-crb'><backend
	// type='emulator' version='2.0'/></tpm>) — required for Windows 11. Backed by
	// swtpm on the libvirt host.
	TPM bool
	// SecureBoot enables UEFI Secure Boot: it forces the secure-boot OVMF firmware
	// (loader secure='yes' + the MS-keys-enrolled VARS template) and <smm state='on'/>
	// (SMM is mandatory for secure boot). Implies UEFI firmware.
	SecureBoot bool
	Disks    []libvirtDisk
	NICs     []libvirtNIC
	IPs      []string
	Labels   map[string]string
	Created  int64  // unix seconds
	BootISO  string // optional boot CD-ROM ISO path (from VMSpec.BootISO)

	// --- guest customization (cloud-init / NoCloud) ---
	// CloudInit, when non-nil, requests a NoCloud seed ISO at define time. The LIVE
	// backend builds it (buildSeedISO) and sets SeedISO to the resulting path; the
	// sim backend ignores it (cloud-init is a live-only feature).
	CloudInit *vp.CloudInitSpec
	// SeedISO is the on-disk path of the generated NoCloud 'cidata' seed ISO. When
	// set, renderDomainXML attaches it as an additional read-only cdrom so the guest
	// reads the cloud-init datasource from a CD labeled 'cidata'.
	SeedISO string

	// --- CPU topology + model (Lot 4A) ---
	// CPU, when non-nil, requests an explicit <cpu> topology (sockets/cores/threads)
	// and/or a CPU model. renderDomainXML emits <cpu mode=...><topology .../></cpu>
	// and sets <vcpu> = sockets*cores*threads. nil falls back to the flat VCPUs count
	// and the default CPU model (host-passthrough).
	CPU *vp.CPUSpec

	// --- templates (Lot 4A) ---
	// IsTemplate marks the domain as a TEMPLATE (golden image): renderDomainXML emits
	// <metadata><unihv:template>true</unihv:template></metadata> AND the backend sets
	// the Label "unihv.template=true". Templates are not run as-is; they are the
	// source for clone-from-template.
	IsTemplate bool

	// --- Windows sysprep (Lot 4A) ---
	// Sysprep, when non-nil, requests a Windows autounattend.xml seed ISO at define
	// time (the Windows analogue of cloud-init). The LIVE backend builds it
	// (buildSysprepISO) and sets SysprepISO; the sim backend ignores it.
	Sysprep *vp.SysprepSpec
	// SysprepISO is the on-disk path of the generated 'sysprep' autounattend seed ISO.
	// When set, renderDomainXML attaches it as an additional read-only cdrom so the
	// Windows installer/specialize pass reads autounattend.xml from a CD.
	SysprepISO string

	// --- CPU/memory resource control (Lot 5A) ---
	// Resources, when non-nil, requests vSphere-style CPU/memory reservation/limit/
	// shares. renderDomainXML emits <cputune> (shares/period/quota) + <memtune>
	// (hard_limit/soft_limit/min_guarantee); ReconfigureVM/SetResources applies it
	// to the live+config domain. nil leaves the host scheduler defaults.
	Resources *vp.ResourceSpec

	// --- advanced hardware (HardwareSpec) ---
	// HW carries the optional hardware options (machine type, memory/CPU tuning,
	// devices, boot order). The live backend renders them into the domain XML and
	// reads them back; nil means "provider defaults".
	HW *vp.HardwareSpec
	// VNCListen / GraphicsPassword are the listen address and the console password
	// rendered into <graphics> at define time (live backend).
	VNCListen        string
	GraphicsPassword string
	// SeedVolumes are the seed ISO volumes (cloud-init / sysprep) the live backend
	// uploaded for this domain, recorded so a failed define removes them.
	SeedVolumes []string
}

// unihvMetadataNS is the metadata namespace UniHV uses on libvirt domains.
const unihvMetadataNS = "https://unihv.gtek.it/metadata/1"

// labelTemplate is the Label key the provider sets/reads to mark a template VM.
const labelTemplate = "unihv.template"

// libvirtDisk subsets a <disk> element.
type libvirtDisk struct {
	Target   string // dev target e.g. "vda" -> Disk.ID/Label
	Driver   string // <driver type='qcow2'> -> DiskFormat
	Source   string // file path
	Pool     string // owning storage pool name -> StorageID
	CapBytes int64  // capacity in bytes
	// --- per-disk QoS + provisioning + TRIM (Lot 5A) ---
	// QoS, when non-nil, renders an <iotune> throttle block (IOPS/bandwidth).
	QoS *vp.DiskQoS
	// Provisioning is "thin" (sparse) or "thick" (preallocation=full at create time).
	Provisioning string
	// Discard enables TRIM/UNMAP passthrough (<driver discard='unmap'/>).
	Discard bool
	// Bus is the guest controller (virtio|scsi|sata|ide|usb|nvme; "" = virtio).
	Bus string
	// Cache / IO are the <driver cache=... io=...> modes.
	Cache, IO string
	// BootOrder is the per-device <boot order>.
	BootOrder int
	// SrcType is the <disk type>: file | block | network | volume ("" = file).
	SrcType string
	// Encrypted marks a LUKS disk; SecretUUID is the libvirt secret holding its key.
	Encrypted  bool
	SecretUUID string
	// EncPassphrase is the passphrase of a disk to CREATE encrypted (define time only).
	EncPassphrase string
}

// libvirtNIC subsets an <interface> element.
type libvirtNIC struct {
	MAC     string
	Network string // <source network='...'> -> NetworkID
	Model   string // <model type='virtio'>
	Link    bool   // <link state='up'>
	// SrcType is the <interface type>: network | bridge | direct | hostdev.
	SrcType string
	// DirectMode is the macvtap mode (<source mode=...>) for SrcType direct.
	DirectMode string
	// HostDev is the PCI address of the VF for SrcType hostdev.
	HostDev string
	// VLAN / Trunk are the <vlan> tags; Bandwidth the <bandwidth> shaping; FilterRef
	// the nwfilter bound to the NIC; BootOrder the per-device <boot order>.
	VLAN      int
	Trunk     []int
	Bandwidth *vp.NICBandwidth
	FilterRef string
	BootOrder int
}

// libvirtPool subsets a storage pool (virStoragePoolGetInfo + XML).
type libvirtPool struct {
	UUID       string
	Name       string
	Type       string // dir|nfs|iscsi|logical|rbd|zfs ...
	CapBytes   int64
	AvailBytes int64
	Active     bool
	Hosts      []string
	// TargetPath is <target><path>; Autostart the pool's autostart flag.
	TargetPath string
	Autostart  bool
}

// libvirtNet subsets a virtual network (virNetworkGetXMLDesc).
type libvirtNet struct {
	UUID   string
	Name   string
	Mode   string // bridge|nat|route|isolated ...
	VLAN   int
	// Bridge / CIDR / DHCP range / trunk tags read from the network XML.
	Bridge, CIDR, DHCPStart, DHCPEnd string
	Trunk                            []int
	Active                           bool
}

// libvirtNode subsets a libvirt node/host (virNodeGetInfo). KVM has no native
// cluster, so hosts are modeled logically by the backend.
type libvirtNode struct {
	ID       string
	Name     string
	Online   bool
	CPUs     int
	MHz      int
	MemoryKB int64
	UsedKB   int64
	Version  string
}

const bytesPerGB = 1 << 30

// normalizeDomain turns a libvirt domain into the contract VM.
func (p *Provider) normalizeDomain(d *libvirtDomain) vp.VM {
	v := vp.VM{
		ID:          d.UUID,
		Name:        d.Name,
		Kind:        p.kind,
		ProviderID:  p.id,
		HostID:      d.HostID,
		ClusterID:   p.clusterID,
		State:       normalizeState(d.State),
		StateRaw:    d.State.raw(),
		VCPUs:       d.VCPUs,
		MemoryMB:    d.MemoryKB / 1024, // KiB -> MiB
		GuestOS:     d.OSType,
		Firmware:    d.Firmware,
		IPAddresses: append([]string(nil), d.IPs...),
		Labels:      d.Labels,
	}
	// Surface template + CPU topology + resource control through Labels (the VM struct
	// is frozen). The UI reads Labels["unihv.template"] for the template badge, the
	// cpu.* labels for the topology summary, and the res.* / qos.* labels for the
	// Lot 5A Resources/QoS panels. We copy-on-write so we never mutate the backend map.
	if d.IsTemplate || d.CPU != nil || d.Resources != nil || diskHasQoS(d.Disks) {
		lbls := map[string]string{}
		for k, val := range d.Labels {
			lbls[k] = val
		}
		if d.IsTemplate {
			lbls[labelTemplate] = "true"
		}
		if c := d.CPU; c != nil {
			if c.Sockets > 0 {
				lbls["unihv.cpu.sockets"] = itoa(c.Sockets)
			}
			if c.CoresPerSocket > 0 {
				lbls["unihv.cpu.cores"] = itoa(c.CoresPerSocket)
			}
			if c.ThreadsPerCore > 0 {
				lbls["unihv.cpu.threads"] = itoa(c.ThreadsPerCore)
			}
			if c.Model != "" {
				lbls["unihv.cpu.model"] = c.Model
			}
		}
		if r := d.Resources; r != nil {
			putI64(lbls, "unihv.res.cpu.shares", r.CPUShares)
			putI64(lbls, "unihv.res.cpu.reservationMhz", r.CPUReservationMHz)
			putI64(lbls, "unihv.res.cpu.limitMhz", r.CPULimitMHz)
			putI64(lbls, "unihv.res.mem.shares", r.MemoryShares)
			putI64(lbls, "unihv.res.mem.reservationMb", r.MemoryReservationMB)
			putI64(lbls, "unihv.res.mem.limitMb", r.MemoryLimitMB)
		}
		for _, dk := range d.Disks {
			if q := dk.QoS; q != nil {
				prefix := "unihv.qos." + dk.Target + "."
				putI64(lbls, prefix+"readIops", q.ReadIOPS)
				putI64(lbls, prefix+"writeIops", q.WriteIOPS)
				putI64(lbls, prefix+"totalIops", q.TotalIOPS)
				putI64(lbls, prefix+"readBps", q.ReadBytesSec)
				putI64(lbls, prefix+"writeBps", q.WriteBytesSec)
				putI64(lbls, prefix+"totalBps", q.TotalBytesSec)
			}
		}
		v.Labels = lbls
	}
	if d.Created > 0 {
		v.CreatedAt = unixUTC(d.Created)
	}
	for _, dk := range d.Disks {
		v.Disks = append(v.Disks, vp.Disk{
			ID:         d.UUID + "-" + dk.Target,
			Label:      dk.Target,
			Format:     normalizeDiskFormat(dk.Driver),
			CapacityGB: float64(dk.CapBytes) / bytesPerGB,
			StorageID:  dk.Pool,
			Path:       dk.Source,
			Bus:        dk.Bus,
			Cache:      dk.Cache,
			IOMode:     dk.IO,
			SourceType: dk.SrcType,
			BootOrder:  dk.BootOrder,
			Encrypted:  dk.Encrypted,
		})
	}
	for i, n := range d.NICs {
		v.NICs = append(v.NICs, vp.NIC{
			ID:        d.UUID + "-nic" + itoa(i),
			MAC:       n.MAC,
			NetworkID: n.Network,
			Model:     n.Model,
			Connected: n.Link,
			SourceType: n.SrcType,
			VLAN:       n.VLAN,
			TrunkVLANs: append([]int(nil), n.Trunk...),
			Bandwidth:  n.Bandwidth,
			FilterRef:  n.FilterRef,
			BootOrder:  n.BootOrder,
		})
	}
	if d.HW != nil {
		hw := *d.HW
		v.Hardware = &hw
	}
	v.SnapshotCount = len(p.backend.listSnapshots(d.UUID))
	return v
}

// diskHasQoS reports whether any disk carries a non-nil QoS (so normalizeDomain
// knows it must materialize the Labels map).
func diskHasQoS(disks []libvirtDisk) bool {
	for _, d := range disks {
		if d.QoS != nil {
			return true
		}
	}
	return false
}

// putI64 sets lbls[key]=itoa(v) only for a positive v (so unset fields stay absent).
func putI64(lbls map[string]string, key string, v int64) {
	if v > 0 {
		lbls[key] = strconv.FormatInt(v, 10)
	}
}

// normalizeDiskFormat maps a libvirt <driver type='...'> to the contract format.
func normalizeDiskFormat(driver string) vp.DiskFormat {
	switch driver {
	case "qcow2":
		return vp.DiskQcow2
	case "raw":
		return vp.DiskRaw
	case "vmdk":
		return vp.DiskVMDK
	case "vhdx":
		return vp.DiskVHDX
	case "vpc", "vhd":
		return vp.DiskVHD
	default:
		// libvirt/QEMU domains are qcow2/raw; default to qcow2.
		return vp.DiskQcow2
	}
}

func (p *Provider) normalizePool(pl *libvirtPool) vp.StoragePool {
	return vp.StoragePool{
		ID:         pl.UUID,
		Name:       pl.Name,
		Kind:       p.kind,
		ProviderID: p.id,
		Type:       pl.Type,
		CapacityGB: float64(pl.CapBytes) / bytesPerGB,
		FreeGB:     float64(pl.AvailBytes) / bytesPerGB,
		HostIDs:    append([]string(nil), pl.Hosts...),
		Accessible: pl.Active,
		TargetPath: pl.TargetPath,
		Autostart:  pl.Autostart,
	}
}

func (p *Provider) normalizeNet(n *libvirtNet) vp.Network {
	return vp.Network{
		ID:         n.UUID,
		Name:       n.Name,
		Kind:       p.kind,
		ProviderID: p.id,
		Type:       n.Mode,
		VLAN:       n.VLAN,
		Bridge:     n.Bridge,
		CIDR:       n.CIDR,
		DHCPStart:  n.DHCPStart,
		DHCPEnd:    n.DHCPEnd,
		TrunkVLANs: append([]int(nil), n.Trunk...),
		Active:     n.Active,
	}
}

func (p *Provider) normalizeNode(n *libvirtNode) vp.Host {
	state := vp.NodeDown
	if n.Online {
		state = vp.NodeUp
	}
	// A host placed into maintenance via EnterMaintenance overrides the up/down
	// availability so ListHosts / NodeState / topology all reflect it (KVM's
	// libvirt node has no native maintenance flag — the provider tracks it).
	if p.isMaint(n.ID) {
		state = vp.NodeMaintenance
	}
	return vp.Host{
		ID:         n.ID,
		Name:       n.Name,
		Kind:       p.kind,
		ProviderID: p.id,
		ClusterID:  p.clusterID,
		State:      state,
		CPUCores:   n.CPUs,
		CPUMHz:     n.MHz,
		MemoryMB:   n.MemoryKB / 1024,
		MemUsedMB:  n.UsedKB / 1024,
		VMCount:    p.backend.domainsOnHost(n.ID),
		Version:    n.Version,
	}
}
