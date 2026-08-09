// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
package kvm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// FullCaps is the realistic libvirt/KVM capability set. libvirt/QEMU supports the
// entire contract: inventory reads, full lifecycle, snapshots/revert, clone
// (virt-clone), migration, disk export for V2V (qemu-img), per-domain metrics and the
// event stream. KVM has no NATIVE cluster object, but this provider models ONE
// logical cluster grouping its hosts, so it legitimately declares CapListClusters +
// CapClusterTopology + CapNodeState (see D-005 / prompt item 4). All bits are
// therefore set.
//
// CapClone caveat: the bit is REAL on both backends, but they honour it differently and
// the live one has a precondition. The live backend copies every disk volume with
// StorageVolCreateXMLFrom and regenerates the MACs (cloneBackend, live_libvirt.go), which
// requires the SOURCE DOMAIN TO BE SHUT OFF — copying an image a guest is writing to
// yields a torn filesystem, so Clone returns ErrConflict for a running domain. See Clone.
//
// CapMigrate caveat: the bit is REAL for the in-memory backend (where moving a domain
// between the modelled hosts is the whole system of record) and for the degenerate
// "migrate to the host it is already on" case. A CROSS-HOST migration against a real
// libvirtd is NOT wired — the provider cannot resolve a peer libvirtd URI from a
// logical host id — and MigrateVM returns a clear error there instead of pretending.
// See MigrateVM.
const FullCaps = vp.CapListHosts | vp.CapListVMs | vp.CapGetVM | vp.CapListClusters |
	vp.CapListStorage | vp.CapListNetworks | vp.CapCreateVM | vp.CapPowerStart |
	vp.CapPowerStop | vp.CapPowerReset | vp.CapPowerSuspend | vp.CapDeleteVM |
	vp.CapReconfigureVM | vp.CapSnapshot | vp.CapRevertSnapshot | vp.CapClone |
	vp.CapMigrate | vp.CapExport | vp.CapClusterTopology | vp.CapNodeState |
	vp.CapMetrics | vp.CapEvents | vp.CapMaintenance | vp.CapTemplates

// libvirtBackend is the seam between the pure-Go normalization core and a concrete
// libvirt transport. The default build wires it to an in-memory simulator
// (simBackend, sim_backend.go). A live pure-Go socket client (go-libvirt) can be
// wired behind //go:build libvirt_live (live.go) without touching this core.
//
// Methods operate in libvirt-native terms (UUIDs, state ints, KiB, byte sizes);
// the Provider does all contract normalization and capability/error mapping.
type libvirtBackend interface {
	// connection
	version() string
	healthy() bool
	close() error

	// inventory (libvirt-native)
	listNodes() []*libvirtNode
	getNode(id string) (*libvirtNode, bool)
	listDomains() []*libvirtDomain
	getDomain(uuid string) (*libvirtDomain, bool)
	listPools() []*libvirtPool
	listNets() []*libvirtNet

	// lifecycle. These WRITE methods return an error so a live libvirt RPC
	// failure propagates to the Provider (and on to the API as 409/422) instead
	// of becoming a false success. The in-memory sim mutates a struct and always
	// returns nil.
	defineDomain(d *libvirtDomain) error // create/define a new domain
	undefineDomain(uuid string) error    // delete a domain
	// setDomainState drives the domain TOWARD state s. Requesting the state a domain
	// is already in is a no-op success — in particular a start on a running domain
	// must NOT reset it (see resetDomain).
	setDomainState(uuid string, s libvirtState) error
	// resetDomain hard power-cycles a RUNNING domain (virDomainReset). It is separate
	// from setDomainState because it is destructive: the guest gets no ACPI event and
	// no filesystem flush, so it must only ever run when the caller explicitly asked
	// for a reset. Returns ErrConflict when the domain is not running.
	resetDomain(uuid string) error
	// reconfigureDomain applies a vCPU and/or memory change to the persistent
	// (CONFIG) definition and, when the domain is live, to the running instance.
	// vcpus / memMB are nil when that field is unchanged.
	reconfigureDomain(uuid string, vcpus *int, memMB *int64) error
	domainsOnHost(hostID string) int
	// markTemplate (Lot 4A) toggles a domain's TEMPLATE status. The live backend
	// re-defines the domain (DomainDefineXML) with/without the <unihv:template>
	// metadata + adjusts the "unihv.template" Label; the sim mutates its struct.
	markTemplate(uuid string, isTemplate bool) error

	// snapshots
	listSnapshots(uuid string) []vp.Snapshot
	// createSnapshot creates a snapshot. opts carries Memory/Quiesce so the live
	// backend can request a QUIESCE (app-consistent) snapshot when the guest agent
	// is present, falling back to non-quiesced otherwise.
	createSnapshot(uuid string, snap vp.Snapshot, opts vp.SnapshotOptions) error
	setCurrentSnapshot(uuid, snapID string) (bool, error)

	// host/cluster
	hostIDs() []string

	// identity
	clusterName() string
}

// inventoryErrorBackend is implemented by live transports whose legacy backend
// seam cannot return read errors directly. It prevents an RPC failure from being
// presented to API callers as a successful empty inventory. The simulator does
// not implement it because its in-memory reads cannot fail.
type inventoryErrorBackend interface {
	inventoryError() error
}

// extBackend is the OPTIONAL extension seam a libvirtBackend may also satisfy to
// expose the official-libvirt console / network-write / storage-write surface
// (extended.go: ConsoleProvider, NetworkWriter, StorageProvider). The real
// liveBackend implements it; the in-memory simBackend does not, so the default
// (sim-backed) kvm provider does NOT advertise the extension capability bits and
// the Provider extension methods return ErrUnsupported. These methods DO return
// errors (unlike the core seam) because they map libvirt RPC failures to the
// contract sentinels directly.
type extBackend interface {
	// console: parse <graphics> from the domain XML (DomainGetXMLDesc).
	console(uuid string) (*vp.ConsoleEndpoint, error)
	// network write: NetworkDefineXML + NetworkCreate + NetworkSetAutostart /
	// NetworkLookupBy* + NetworkDestroy + NetworkUndefine.
	createNetwork(spec vp.NetworkSpec) error
	deleteNetwork(id string) error
	// storage write: StoragePool* + StorageVol* (+ StorageVolUpload stream).
	listVolumes(storageID string) ([]vp.Volume, error)
	createVolume(spec vp.VolumeSpec) error
	deleteVolume(storageID, volumeID string) error
	uploadISO(storageID, name string, size int64, r io.Reader) (*vp.Volume, error)
	// exportDisk streams the domain's primary disk converted to `format` (real
	// qemu-img convert from the on-disk source). Returns the stream + byte size.
	// This is what makes V2V a REAL disk export, not a placeholder.
	exportDisk(uuid string, format vp.DiskFormat) (io.ReadCloser, int64, error)

	// hot-plug device management (DeviceManager): live attach/detach on a RUNNING
	// domain via DomainAttachDeviceFlags/DomainDetachDeviceFlags (LIVE|CONFIG) and
	// ISO mount/eject via DomainUpdateDeviceFlags.
	attachDisk(uuid string, spec vp.DiskSpec) error
	detachDisk(uuid, diskID string) error
	attachNIC(uuid string, spec vp.NICSpec) error
	detachNIC(uuid, nicID string) error
	mountISO(uuid, isoPath string) error
	unmountISO(uuid string) error

	// guest agent (qemu-ga over libvirt): DomainGetGuestInfo (hostname/OS) +
	// DomainInterfaceAddresses(source=AGENT) for guest IPs. Never errors on
	// "agent not connected"; returns AgentConnected=false instead.
	guestInfo(uuid string) (*vp.GuestInfo, error)
	// guestShutdown attempts a guest-agent graceful shutdown (DomainShutdownFlags
	// GUEST_AGENT), falling back to ACPI. Returns true if the agent path was taken.
	guestShutdown(uuid string) (agentUsed bool, err error)

	// snapshot management: delete a single snapshot (DomainSnapshotDelete) and
	// parent-aware listing (DomainSnapshotGetXMLDesc parses <parent>).
	deleteSnapshot(uuid, snapID string) error

	// online disk resize: DomainBlockResize on the running domain's block device
	// (growing the underlying StorageVol first when needed).
	resizeDisk(uuid, diskID string, newCapacityGB float64) error

	// --- Lot 5A ---
	// setResources applies CPU/memory resource allocation (reservation/limit/shares)
	// to the persistent (and, where possible, live) domain via <cputune>/<memtune>.
	setResources(uuid string, spec vp.ResourceSpec) error
	// setDiskQoS changes the per-disk <iotune> throttle on an EXISTING disk via
	// DomainUpdateDeviceFlags (LIVE|CONFIG), no reboot.
	setDiskQoS(uuid, diskID string, qos vp.DiskQoS) error
	// migrateStorage live-migrates the disk to targetStorageID (pool) / path via
	// DomainBlockCopy + pivot (DomainBlockJobAbort PIVOT).
	migrateStorage(uuid, diskID, targetStorageID string) error
}

// Provider is the KVM/libvirt HypervisorProvider. The core is CGO-free; the
// libvirt-specific bits live behind the libvirtBackend seam.
type Provider struct {
	id        string
	kind      vp.HypervisorKind
	caps      vp.CapabilityMatrix
	clusterID string // logical cluster id (KVM has no native cluster)

	backend libvirtBackend
	tracker *vp.TaskTracker

	mu     sync.Mutex
	seq    int64
	closed bool
	// maint tracks hosts placed into maintenance mode by EnterMaintenance. KVM's
	// libvirt node has no native maintenance flag, so the provider records it here
	// and reflects it in normalizeNode/ListHosts. Keyed by host id.
	maint map[string]bool
}

// Option configures a Provider.
type Option func(*Provider)

// WithCaps overrides the capability matrix (default: FullCaps). Used by tests to
// confirm capability gating returns ErrUnsupported for undeclared operations.
func WithCaps(c vp.CapabilityMatrix) Option { return func(p *Provider) { p.caps = c } }

// WithBackend injects a libvirtBackend (default in the default build: a seeded
// in-memory simulator). Live transport is injected via the libvirt_live build.
func WithBackend(b libvirtBackend) Option { return func(p *Provider) { p.backend = b } }

// New constructs a KVM provider. With no WithBackend option it uses the seeded
// in-memory simulator so it can be constructed in tests without libvirtd.
func New(id string, opts ...Option) *Provider {
	p := &Provider{
		id:        id,
		kind:      vp.KindKVM,
		caps:      FullCaps,
		clusterID: "kvm-logical-cluster",
		tracker:   vp.NewTaskTracker(),
		maint:     map[string]bool{},
	}
	for _, o := range opts {
		o(p)
	}
	if p.backend == nil {
		p.backend = newSimBackend()
	}
	return p
}

func (p *Provider) nextID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, atomic.AddInt64(&p.seq, 1))
}

// finishTask records a synchronous-but-async-shaped successful task.
func (p *Provider) finishTask(kind, entityID string) *vp.Task {
	now := time.Now().UTC()
	t := p.tracker.Start(p.nextID("task"), kind, p.id, entityID, now)
	return p.tracker.Finish(t.ID, vp.TaskSucceeded, "", now)
}

// --- identity / health ---

func (p *Provider) Kind() vp.HypervisorKind            { return p.kind }
func (p *Provider) ID() string                         { return p.id }
func (p *Provider) Capabilities() vp.CapabilityMatrix  { return p.caps }

func (p *Provider) HealthCheck(ctx context.Context) (vp.HealthStatus, error) {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed || !p.backend.healthy() {
		return vp.HealthStatus{Healthy: false, Message: "libvirt connection unavailable",
			CheckedAt: time.Now().UTC()}, nil
	}
	return vp.HealthStatus{Healthy: true, Version: p.backend.version(),
		CheckedAt: time.Now().UTC()}, nil
}

func (p *Provider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return p.backend.close()
}

// --- inventory ---

func (p *Provider) ListHosts(ctx context.Context) ([]vp.Host, error) {
	if !p.caps.Has(vp.CapListHosts) {
		return nil, vp.ErrUnsupported
	}
	nodes := p.backend.listNodes()
	out := make([]vp.Host, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, p.normalizeNode(n))
	}
	return out, nil
}

func (p *Provider) ListVMs(ctx context.Context, opts vp.ListOptions) ([]vp.VM, error) {
	if !p.caps.Has(vp.CapListVMs) {
		return nil, vp.ErrUnsupported
	}
	doms := p.backend.listDomains()
	if reporter, ok := p.backend.(inventoryErrorBackend); ok {
		if err := reporter.inventoryError(); err != nil {
			return nil, fmt.Errorf("kvm: list virtual machines: %w", err)
		}
	}
	out := make([]vp.VM, 0, len(doms))
	for _, d := range doms {
		v := p.normalizeDomain(d)
		if opts.HostID != "" && v.HostID != opts.HostID {
			continue
		}
		if opts.ClusterID != "" && v.ClusterID != opts.ClusterID {
			continue
		}
		if opts.State != "" && v.State != opts.State {
			continue
		}
		if !labelsMatch(v.Labels, opts.Labels) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

func (p *Provider) GetVM(ctx context.Context, id string) (*vp.VMDetail, error) {
	if !p.caps.Has(vp.CapGetVM) {
		return nil, vp.ErrUnsupported
	}
	d, ok := p.backend.getDomain(id)
	if !ok {
		return nil, vp.ErrNotFound
	}
	v := p.normalizeDomain(d)
	// Raw mirrors what a libvirt inspect would surface (domain XML-ish view).
	raw, _ := json.Marshal(map[string]any{
		"uuid":     d.UUID,
		"name":     d.Name,
		"stateInt": int(d.State),
		"state":    d.State.raw(),
		"vcpu":     d.VCPUs,
		"memoryKiB": d.MemoryKB,
		"osType":   d.OSType,
		"firmware": d.Firmware,
	})
	return &vp.VMDetail{VM: v, Raw: raw}, nil
}

func (p *Provider) ListClusters(ctx context.Context) ([]vp.Cluster, error) {
	if !p.caps.Has(vp.CapListClusters) {
		return nil, vp.ErrUnsupported
	}
	// KVM has no native cluster object; model exactly one logical cluster that
	// groups every host this provider knows about.
	return []vp.Cluster{{
		ID:         p.clusterID,
		Name:       p.backend.clusterName(),
		Kind:       p.kind,
		ProviderID: p.id,
		HostIDs:    p.backend.hostIDs(),
		HAEnabled:  false, // plain libvirt has no built-in HA
	}}, nil
}

func (p *Provider) ListStorage(ctx context.Context) ([]vp.StoragePool, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	pools := p.backend.listPools()
	out := make([]vp.StoragePool, 0, len(pools))
	for _, pl := range pools {
		out = append(out, p.normalizePool(pl))
	}
	return out, nil
}

func (p *Provider) ListNetworks(ctx context.Context) ([]vp.Network, error) {
	if !p.caps.Has(vp.CapListNetworks) {
		return nil, vp.ErrUnsupported
	}
	nets := p.backend.listNets()
	out := make([]vp.Network, 0, len(nets))
	for _, n := range nets {
		out = append(out, p.normalizeNet(n))
	}
	return out, nil
}

// --- lifecycle ---

func (p *Provider) CreateVM(ctx context.Context, spec vp.VMSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapCreateVM) {
		return nil, vp.ErrUnsupported
	}
	// vCPUs may be supplied either as a flat count OR as a CPU topology
	// (sockets*cores*threads); accept the create when EITHER yields a positive count.
	if strings.TrimSpace(spec.Name) == "" || spec.MemoryMB <= 0 ||
		(spec.VCPUs <= 0 && cpuTopologyVCPUs(spec.CPU) <= 0) {
		return nil, vp.ErrInvalidSpec
	}
	uuid := p.nextID("dom")
	// Secure Boot requires UEFI firmware (signed OVMF + SMM); force it on when the
	// caller requests Secure Boot regardless of the firmware they sent.
	firmware := spec.Firmware
	if spec.SecureBoot {
		firmware = vp.FirmwareUEFI
	}
	d := &libvirtDomain{
		UUID:       uuid,
		Name:       spec.Name,
		State:      domShutoff, // freshly defined domains are shutoff
		HostID:     spec.HostID,
		VCPUs:      spec.VCPUs,
		MemoryKB:   spec.MemoryMB * 1024,
		OSType:     spec.GuestOS,
		Firmware:   firmware,
		TPM:        spec.TPM,
		SecureBoot: spec.SecureBoot,
		Labels:     spec.Labels,
		Created:    time.Now().UTC().Unix(),
		BootISO:    spec.BootISO,
		// CloudInit is consumed by the LIVE backend's defineDomain, which builds the
		// NoCloud 'cidata' seed ISO and attaches it as an extra cdrom. The sim backend
		// ignores it (cloud-init is a live-only feature; the create still succeeds).
		CloudInit:  spec.CloudInit,
		// CPU topology/model (Lot 4A): when set, renderDomainXML emits <cpu> + a
		// <topology> and computes <vcpu> = sockets*cores*threads.
		CPU: spec.CPU,
		// IsTemplate (Lot 4A): renderDomainXML emits the template metadata and the
		// backend also reflects it as the Label "unihv.template=true".
		IsTemplate: spec.IsTemplate,
		// Sysprep (Lot 4A): the LIVE backend builds a Windows autounattend.xml seed
		// ISO and attaches it as an extra cdrom; the sim backend ignores it.
		Sysprep: spec.Sysprep,
	}
	if spec.IsTemplate {
		if d.Labels == nil {
			d.Labels = map[string]string{}
		} else {
			// copy so we don't mutate the caller's map
			cp := make(map[string]string, len(d.Labels)+1)
			for k, val := range d.Labels {
				cp[k] = val
			}
			d.Labels = cp
		}
		d.Labels[labelTemplate] = "true"
	}
	// When a CPU topology is given, derive the effective vCPU count so the rest of the
	// model (and the sim) stays consistent with sockets*cores*threads.
	if n := cpuTopologyVCPUs(spec.CPU); n > 0 {
		d.VCPUs = n
	}
	for i, dk := range spec.Disks {
		d.Disks = append(d.Disks, libvirtDisk{
			Target:       "vd" + string(rune('a'+i)),
			Driver:       string(normalizeDiskFormat(string(dk.Format))),
			Source:       dk.SourcePath,
			Pool:         dk.StorageID,
			CapBytes:     int64(dk.CapacityGB * bytesPerGB),
			QoS:          dk.QoS,
			Provisioning: dk.Provisioning,
			Discard:      dk.Discard,
		})
	}
	for _, n := range spec.NICs {
		d.NICs = append(d.NICs, libvirtNIC{
			MAC:     n.MAC,
			Network: n.NetworkID,
			Model:   n.Model,
			Link:    true,
		})
	}
	if err := p.backend.defineDomain(d); err != nil {
		return nil, err
	}
	// d.UUID is reflected back to the real libvirt-assigned UUID by the live backend.
	return p.finishTask("createVM", d.UUID), nil
}

func (p *Provider) PowerOp(ctx context.Context, vmID string, op vp.PowerOp) (*vp.Task, error) {
	if !op.Valid() {
		return nil, vp.ErrInvalidSpec
	}
	if !p.caps.Has(vp.PowerOpCapability(op)) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	var err error
	switch op {
	case vp.PowerStart, vp.PowerResume:
		// start: shutoff->running (DomainCreate); resume: paused->running
		// (DomainResume) or pmsuspended->running (DomainPmWakeup). A start/resume on a
		// domain that is ALREADY running is a no-op success: it is in the requested
		// state. It must NOT be silently upgraded to a reset — that would hard
		// power-cycle a live guest and report it as a successful start.
		err = p.backend.setDomainState(vmID, domRunning)
	case vp.PowerReset:
		// reset: a REAL hard power-cycle (virDomainReset) of a RUNNING domain, with no
		// ACPI event and no filesystem flush. It has its own backend call so it can
		// only ever happen when the caller explicitly asked for it. Resetting a
		// non-running domain is a conflict, not an implicit start.
		err = p.backend.resetDomain(vmID)
	case vp.PowerStop:
		// Graceful shutdown: prefer the qemu-guest-agent path (clean OS shutdown)
		// when the live backend + CapGuestAgent are available, falling back to ACPI
		// inside guestShutdown. If the agent path is unavailable we use the existing
		// ACPI-then-destroy behavior via setDomainState.
		if e, ok := p.ext(); ok && p.caps.Has(vp.CapGuestAgent) {
			_, err = e.guestShutdown(vmID)
		} else {
			err = p.backend.setDomainState(vmID, domShutoff)
		}
	case vp.PowerSuspend:
		// suspend == save state / guest-PM suspend -> pmsuspended.
		err = p.backend.setDomainState(vmID, domPMSuspended)
	}
	if err != nil {
		return nil, err
	}
	return p.finishTask("powerOp", vmID), nil
}

func (p *Provider) DeleteVM(ctx context.Context, vmID string, opts vp.DeleteOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapDeleteVM) {
		return nil, vp.ErrUnsupported
	}
	d, ok := p.backend.getDomain(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if normalizeState(d.State) == vp.StateRunning && !opts.Force {
		return nil, vp.ErrConflict
	}
	// DeleteDisks on a REAL libvirt connection: REFUSE. undefineDomain is
	// DomainUndefineFlags (live_libvirt.go) — it removes the domain definition, its
	// managed-save image, its snapshot metadata and its NVRAM, and deliberately touches no
	// storage volume. Deleting the data is the separate `virsh undefine
	// --remove-all-storage` pass: enumerate the domain's <disk><source file>, resolve each
	// to a StorageVol and StorageVolDelete it — while skipping the cdroms and refusing to
	// destroy an image another domain still references. None of that is implemented here.
	// The option was accepted, persisted and displayed by the UI, and honoured by nobody
	// (audit finding §7): the operator ticked "also delete the disks", got a success, and
	// the qcow2 files stayed in the pool consuming space nobody tracks any more. Refusing
	// names the gap; deleting the domain anyway would silently perform a DIFFERENT
	// operation from the one requested.
	//
	// DeleteDisks:false is honoured exactly as asked — that IS what undefine does — so the
	// common path is unaffected. extBackend is the live marker here (the sim implements
	// none of the extension seams), and on the sim a modelled domain's disks are fields of
	// its own record, so destroying the record destroys them with it.
	if opts.DeleteDisks {
		if _, live := p.ext(); live {
			return nil, fmt.Errorf(
				"%w: kvm cannot delete a domain's storage volumes: DomainUndefineFlags removes "+
					"the domain definition only, and no volume-deletion pass (the equivalent of "+
					"`virsh undefine --remove-all-storage`) is implemented on this build; domain %s "+
					"was NOT deleted. Re-run without deleteDisks to undefine it and delete its "+
					"volumes from the pool manually", vp.ErrUnsupported, vmID)
		}
	}
	// Force on a running domain destroys it first (virDomainDestroy).
	if normalizeState(d.State) == vp.StateRunning && opts.Force {
		if err := p.backend.setDomainState(vmID, domShutoff); err != nil {
			return nil, err
		}
	}
	if err := p.backend.undefineDomain(vmID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVM", vmID), nil
}

func (p *Provider) ReconfigureVM(ctx context.Context, vmID string, spec vp.VMReconfigureSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapReconfigureVM) {
		return nil, vp.ErrUnsupported
	}
	d, ok := p.backend.getDomain(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if spec.VCPUs != nil && *spec.VCPUs <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if spec.MemoryMB != nil && *spec.MemoryMB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	// vCPU / memory changes are REAL libvirt writes (DomainSetVcpusFlags /
	// DomainSetMemoryFlags with the CONFIG flag, plus the live value when the
	// domain is running). The live backend surfaces libvirt rejections (e.g.
	// "requested vcpus is greater than max allowable") as errors -> 409/422.
	if spec.VCPUs != nil || spec.MemoryMB != nil {
		if err := p.backend.reconfigureDomain(vmID, spec.VCPUs, spec.MemoryMB); err != nil {
			return nil, err
		}
		// Keep the in-memory model consistent (no-op for the live backend, which
		// re-reads from libvirt, but correct for the sim).
		if spec.VCPUs != nil {
			d.VCPUs = *spec.VCPUs
		}
		if spec.MemoryMB != nil {
			d.MemoryKB = *spec.MemoryMB * 1024
		}
	}
	for i, dk := range spec.AddDisks {
		d.Disks = append(d.Disks, libvirtDisk{
			Target:       "vd" + string(rune('a'+len(d.Disks)+i)),
			Driver:       string(normalizeDiskFormat(string(dk.Format))),
			Source:       dk.SourcePath,
			Pool:         dk.StorageID,
			CapBytes:     int64(dk.CapacityGB * bytesPerGB),
			QoS:          dk.QoS,
			Provisioning: dk.Provisioning,
			Discard:      dk.Discard,
		})
	}
	for _, n := range spec.AddNICs {
		d.NICs = append(d.NICs, libvirtNIC{MAC: n.MAC, Network: n.NetworkID, Model: n.Model, Link: true})
	}
	// Resource control (Lot 5A): apply CPU/memory reservation/limit/shares via the
	// live backend's <cputune>/<memtune>. CONFIG (+LIVE cgroup where libvirt allows).
	if spec.Resources != nil {
		if e, ok := p.ext(); ok && p.caps.Has(vp.CapResourceControl) {
			if err := e.setResources(vmID, *spec.Resources); err != nil {
				return nil, err
			}
		}
		// Keep the model consistent (no-op for the live backend, correct for the sim).
		rs := *spec.Resources
		d.Resources = &rs
	}
	if spec.Labels != nil {
		if d.Labels == nil {
			d.Labels = map[string]string{}
		}
		for k, val := range spec.Labels {
			d.Labels[k] = val
		}
	}
	return p.finishTask("reconfigureVM", vmID), nil
}

// --- snapshots & clones ---

func (p *Provider) Snapshot(ctx context.Context, vmID string, opts vp.SnapshotOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	snap := vp.Snapshot{
		ID:          p.nextID("snap"),
		VMID:        vmID,
		Name:        opts.Name,
		Description: opts.Description,
		HasMemory:   opts.Memory,
		IsCurrent:   true,
		CreatedAt:   time.Now().UTC(),
	}
	if err := p.backend.createSnapshot(vmID, snap, opts); err != nil {
		return nil, err
	}
	return p.finishTask("snapshot", vmID), nil
}

func (p *Provider) RevertSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapRevertSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	ok, err := p.backend.setCurrentSnapshot(vmID, snapID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, vp.ErrNotFound
	}
	return p.finishTask("revertSnapshot", vmID), nil
}

func (p *Provider) ListSnapshots(ctx context.Context, vmID string) ([]vp.Snapshot, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	return p.backend.listSnapshots(vmID), nil
}

func (p *Provider) Clone(ctx context.Context, vmID string, spec vp.CloneSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapClone) {
		return nil, vp.ErrUnsupported
	}
	src, ok := p.backend.getDomain(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	// A REAL clone copies the source's disk images block for block, so the source must be
	// SHUT OFF: copying a qcow2 that a running guest is writing to yields a torn image
	// whose filesystem may not even mount. virt-clone refuses the same way. This applies
	// to any backend that actually copies bytes (cloneBackend); the in-memory model has no
	// bytes to tear.
	if _, wired := p.backend.(cloneBackend); wired && normalizeState(src.State) == vp.StateRunning {
		return nil, fmt.Errorf(
			"%w: kvm cannot clone a RUNNING domain: the disk copy would be taken while the "+
				"guest is writing to it and the clone's filesystem would be inconsistent; "+
				"shut down %s first (or snapshot it and clone the snapshot)", vp.ErrConflict, vmID)
	}
	uuid := p.nextID("dom")
	clone := *src
	clone.UUID = uuid
	clone.Name = spec.Name
	clone.Labels = cloneLabels(src.Labels)
	clone.State = domShutoff
	if spec.PowerOn {
		clone.State = domRunning
	}
	if spec.HostID != "" {
		clone.HostID = spec.HostID
	}
	// Clone-from-template ALWAYS produces a fresh, NON-template VM: a deployed VM is
	// runnable and must not itself be a golden image. Strip the template marking +
	// label from the clone (Lot 4A).
	clone.IsTemplate = false
	delete(clone.Labels, labelTemplate)
	// deep-copy the disk/NIC SLICES so rewriting the clone's disk sources below cannot
	// touch the source's records. This alone does NOT make the clone independent on a real
	// host: the copied libvirtDisk values still name the source's qcow2 files, and that is
	// what cloneDomain fixes.
	clone.Disks = append([]libvirtDisk(nil), src.Disks...)
	clone.NICs = append([]libvirtNIC(nil), src.NICs...)
	// LIVE path: copy each backing volume into a new independent image
	// (StorageVolCreateXMLFrom), regenerate the MACs and define the copy. cloneDomain
	// hard-errors — and deletes whatever it had already copied — rather than defining a
	// domain that shares an image with the source.
	if cb, wired := p.backend.(cloneBackend); wired {
		if err := cb.cloneDomain(src, &clone); err != nil {
			return nil, err
		}
		return p.finishTask("clone", clone.UUID), nil
	}
	// SIM/TEST backend only: the model IS the system of record, so the copied disk/NIC
	// records ARE the clone's disks and NICs; there are no images to duplicate.
	if err := p.backend.defineDomain(&clone); err != nil {
		return nil, err
	}
	return p.finishTask("clone", clone.UUID), nil
}

// --- templates (Lot 4A): mark / unmark a VM as a template ---

// MarkTemplate toggles a VM's TEMPLATE status (TemplateManager). It re-defines the
// domain with/without the <unihv:template> metadata + the "unihv.template" Label.
// The VM must be SHUT OFF (a running VM cannot be (un)marked — templates are not
// run as-is), so a running domain returns ErrConflict.
func (p *Provider) MarkTemplate(ctx context.Context, vmID string, isTemplate bool) (*vp.Task, error) {
	if !p.caps.Has(vp.CapTemplates) {
		return nil, vp.ErrUnsupported
	}
	d, ok := p.backend.getDomain(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if normalizeState(d.State) == vp.StateRunning {
		return nil, vp.ErrConflict
	}
	if err := p.backend.markTemplate(vmID, isTemplate); err != nil {
		return nil, err
	}
	// Keep the in-memory model consistent (no-op for the live backend, which re-reads
	// from libvirt; correct for the sim).
	d.IsTemplate = isTemplate
	if isTemplate {
		if d.Labels == nil {
			d.Labels = map[string]string{}
		}
		d.Labels[labelTemplate] = "true"
	} else {
		delete(d.Labels, labelTemplate)
	}
	return p.finishTask("markTemplate", vmID), nil
}

// cpuTopologyVCPUs returns sockets*cores*threads for a CPUSpec (0 when nil or any
// dimension is unset/<=0 — the caller then keeps the flat VCPUs count).
func cpuTopologyVCPUs(c *vp.CPUSpec) int {
	if c == nil {
		return 0
	}
	s, co, t := c.Sockets, c.CoresPerSocket, c.ThreadsPerCore
	if s <= 0 || co <= 0 || t <= 0 {
		return 0
	}
	return s * co * t
}

// --- migration ---

// hostMigrator is the OPTIONAL seam a libvirtBackend satisfies when it is backed by a
// REAL libvirtd connection capable of a genuine domain migration
// (DomainMigratePerform3Params). Its presence is how MigrateVM distinguishes the two
// worlds it can be called in:
//
//   - backend does NOT implement it (the in-memory sim): the model IS the system of
//     record, so re-pointing the domain's HostID genuinely moves it.
//   - backend DOES implement it (liveBackend): a real hypervisor is behind this, and
//     re-pointing a struct field would report a migration that never happened.
type hostMigrator interface {
	migrate(uuid, destURI string, live bool) error
}

// cloneBackend is the OPTIONAL seam a libvirtBackend satisfies when it can perform a REAL
// clone: copy every backing volume of the source domain into a NEW, independent volume
// and define the copy with fresh MAC addresses. The live backend implements it with
// StorageVolCreateXMLFrom (libvirt's own volume copy — what virt-clone uses); the
// in-memory sim does not, and does not need to: there the disks are struct fields, so
// copying the record IS copying the disks.
//
// Its presence is what stops Provider.Clone from doing what it did until 2026-08-09:
// hand defineDomain a struct copy whose Disks still carried the SOURCE's <source file>
// paths. defineDomain only provisions a volume for a disk with an EMPTY Source
// (live_libvirt.go), so the clone was defined pointing at the original's qcow2 — two
// domains writing the same image — and renderDomainXML re-emitted the source's MAC
// verbatim. Starting that clone corrupted the source's filesystem and duplicated its
// address on the network (audit finding §6).
type cloneBackend interface {
	// cloneDomain copies src's disks into new independent volumes, rewrites clone's disk
	// sources onto them, gives clone fresh MACs and defines it. It returns the REAL
	// libvirt error on any failure, having removed any volume it had already created, so
	// a failed clone leaves neither a half-copied image nor a domain behind.
	cloneDomain(src, clone *libvirtDomain) error
}

// MigrateVM moves a domain to targetHost.
//
// Honest behaviour on a REAL libvirt connection: one libvirt connection == one host
// (liveBackend.listNodes returns exactly the connected node), so the only target that
// resolves is the host the domain is already on — which is a genuine no-op and is
// reported as such. A cross-host request cannot be honoured because libvirt migration
// needs a destination libvirtd URI (qemu+ssh://…/system) and the provider has no
// inventory mapping a logical host id to a peer libvirtd endpoint. Rather than
// silently rewriting the in-memory HostID and calling that a migration, we return a
// clear error saying the wiring does not exist.
func (p *Provider) MigrateVM(ctx context.Context, vmID, targetHost string, opts vp.MigrateOptions) (*vp.Task, error) {
	if !p.caps.Has(vp.CapMigrate) {
		return nil, vp.ErrUnsupported
	}
	d, ok := p.backend.getDomain(vmID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	if _, ok := p.backend.getNode(targetHost); !ok {
		return nil, vp.ErrInvalidSpec
	}
	// Already on the requested host: nothing to move, and saying so is the truth.
	if d.HostID == targetHost {
		t := p.finishTask("migrate", vmID)
		t.Message = fmt.Sprintf("already on host %s; no migration performed", targetHost)
		return t, nil
	}
	if _, live := p.backend.(hostMigrator); live {
		return nil, fmt.Errorf("%w: cross-host migration is not wired for libvirt — no destination libvirtd URI is known for host %q (one libvirt connection manages one host)", vp.ErrUnsupported, targetHost)
	}
	// In-memory (sim) backend ONLY: the model is the system of record, so this IS the
	// move. Unreachable once a real libvirt connection is attached (that backend
	// implements hostMigrator and was rejected above).
	d.HostID = targetHost
	return p.finishTask("migrate", vmID), nil
}

func (p *Provider) ExportVM(ctx context.Context, vmID string, format vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	if !p.caps.Has(vp.CapExport) {
		return nil, nil, vp.ErrUnsupported
	}
	if !format.Valid() {
		return nil, nil, vp.ErrInvalidSpec
	}
	d, ok := p.backend.getDomain(vmID)
	if !ok {
		return nil, nil, vp.ErrNotFound
	}
	info := &vp.ExportInfo{
		Format:     format,
		DiskCount:  len(d.Disks),
		SourceVMID: vmID,
		GuestOS:    d.OSType,
		Firmware:   d.Firmware,
	}
	// LIVE path: when the backend is the real libvirt backend (it implements
	// extBackend; the in-memory sim backend does NOT), ExportVM must yield a REAL
	// disk stream or a HARD ERROR — never a fabricated placeholder. A file-backed
	// qcow2 disk exports for real via qemu-img. A non-file disk (block/LVM
	// <source dev>, network/RBD/iSCSI) has no real export path, so exportDisk
	// returns errNoRealDisk and we surface a clear ErrUnsupported instead of
	// streaming a worthless stub (which would record backup/V2V as false-success).
	if eb, ok := p.backend.(extBackend); ok {
		rc, size, err := eb.exportDisk(vmID, format)
		if err == nil {
			info.SizeBytes = size
			return rc, info, nil
		}
		if err == errNoRealDisk {
			return nil, nil, fmt.Errorf("%w: disk source type not supported for export; only file-backed disks can be exported", vp.ErrUnsupported)
		}
		return nil, nil, mapExportErr(err)
	}
	// SIM/in-memory backend ONLY: there is no real disk, so a tiny placeholder
	// stream is returned. This path is reached EXCLUSIVELY by the hardware-free
	// conformance/unit tests; it can never run when a live backend is attached.
	payload := fmt.Sprintf("KVMEXPORT\x00provider=%s\x00domain=%s\x00format=%s\n", p.id, vmID, format)
	info.SizeBytes = int64(len(payload))
	return io.NopCloser(strings.NewReader(payload)), info, nil
}

// errNoRealDisk signals the backend has no real disk to export (sim path).
var errNoRealDisk = fmt.Errorf("kvm: no real disk to export")

// mapExportErr maps an export failure to a contract sentinel.
func mapExportErr(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %v", vp.ErrInvalidSpec, err)
}

// --- cluster & HA ---

func (p *Provider) GetClusterTopology(ctx context.Context, clusterID string) (*vp.Topology, error) {
	if !p.caps.Has(vp.CapClusterTopology) {
		return nil, vp.ErrUnsupported
	}
	if clusterID != p.clusterID {
		return nil, vp.ErrNotFound
	}
	top := &vp.Topology{ClusterID: clusterID, Placement: map[string]string{}}
	for _, n := range p.backend.listNodes() {
		h := p.normalizeNode(n)
		top.Nodes = append(top.Nodes, vp.NodeState{
			NodeID: h.ID, State: h.State, VMCount: h.VMCount, UpdatedAt: time.Now().UTC(),
		})
	}
	for _, d := range p.backend.listDomains() {
		top.Placement[d.UUID] = d.HostID
	}
	return top, nil
}

func (p *Provider) NodeState(ctx context.Context, nodeID string) (*vp.NodeState, error) {
	if !p.caps.Has(vp.CapNodeState) {
		return nil, vp.ErrUnsupported
	}
	n, ok := p.backend.getNode(nodeID)
	if !ok {
		return nil, vp.ErrNotFound
	}
	h := p.normalizeNode(n)
	return &vp.NodeState{
		NodeID: nodeID, State: h.State, VMCount: h.VMCount, UpdatedAt: time.Now().UTC(),
	}, nil
}

// --- observability ---

// metricsBackend is the OPTIONAL seam a libvirtBackend may satisfy to serve REAL
// per-domain / per-host metrics. The live libvirt backend implements it (real
// DomainGetInfo CPU-time sampling, DomainMemoryStats, DomainInterfaceStats,
// DomainBlockStats — see live_libvirt.go). The in-memory simBackend does NOT
// implement it; GetMetrics then uses the deterministic test fixture below, which
// honours power state (a shut-off domain yields ZERO samples). No fabricated
// numbers ever reach a LIVE provider's metrics.
type metricsBackend interface {
	// metrics returns the real metric series for entityID (a domain UUID or a
	// host/node id). A NOT-running domain MUST return a series with no samples (or
	// all-zero samples) — never fabricated values. ok=false means the entity is not
	// known to this backend (-> ErrNotFound at the Provider boundary).
	metrics(entityID string, window vp.MetricWindow) (series *vp.MetricSeries, ok bool)
}

func (p *Provider) GetMetrics(ctx context.Context, entityID string, window vp.MetricWindow) (*vp.MetricSeries, error) {
	if !p.caps.Has(vp.CapMetrics) {
		return nil, vp.ErrUnsupported
	}
	// LIVE path: the real libvirt backend serves REAL libvirt-sourced metrics and,
	// crucially, ZERO for a powered-off domain. This is the production path.
	if mb, ok := p.backend.(metricsBackend); ok {
		series, found := mb.metrics(entityID, window)
		if !found {
			return nil, vp.ErrNotFound
		}
		return series, nil
	}
	// SIM/TEST path: deterministic fixture (NOT production). Still honours power
	// state — a shut-off domain returns an EMPTY series so tests exercise the same
	// "stopped == zero" contract the live backend enforces.
	dom, domOK := p.backend.getDomain(entityID)
	_, nodeOK := p.backend.getNode(entityID)
	if !domOK && !nodeOK {
		return nil, vp.ErrNotFound
	}
	series := &vp.MetricSeries{EntityID: entityID}
	if domOK && normalizeState(dom.State) != vp.StateRunning {
		// Stopped/paused/etc: no fabricated load. Empty series (zero samples).
		return series, nil
	}
	base := window.Since
	if base.IsZero() {
		base = time.Now().Add(-5 * time.Minute).UTC()
	}
	step := window.StepSecond
	if step <= 0 {
		step = 30
	}
	// Deterministic TEST FIXTURE values (sim backend only). These are intentionally
	// fixed so the conformance suite is reproducible; they NEVER run for a live
	// provider (which takes the metricsBackend path above). For a domain, reflect
	// the domain's REAL configured memory limit so even the fixture is internally
	// consistent with the modeled VM.
	memLimit := uint64(4) << 30
	if domOK {
		memLimit = uint64(dom.MemoryKB) * 1024
	}
	for i := 0; i < 5; i++ {
		series.Samples = append(series.Samples, vp.MetricSample{
			Timestamp:      base.Add(time.Duration(i*step) * time.Second),
			CPUPercent:     float64(8 + i*7),
			MemUsageBytes:  uint64(1<<30) + uint64(i)<<20,
			MemLimitBytes:  memLimit,
			NetRxBytes:     uint64(i) * 1500,
			NetTxBytes:     uint64(i) * 1100,
			DiskReadBytes:  uint64(i) * 4096,
			DiskWriteBytes: uint64(i) * 8192,
		})
	}
	return series, nil
}

func (p *Provider) StreamEvents(ctx context.Context) (<-chan vp.Event, error) {
	if !p.caps.Has(vp.CapEvents) {
		return nil, vp.ErrUnsupported
	}
	// REAL events only. The live backend (eventBackend) emits libvirt-sourced
	// lifecycle events (real domain state, observed via polling DomainGetState);
	// the sim backend emits a single truthful snapshot of current domain states.
	// NO fabricated heartbeat content is ever produced.
	ch := make(chan vp.Event, 8)
	if eb, ok := p.backend.(eventBackend); ok {
		go eb.streamEvents(ctx, p.id, ch)
		return ch, nil
	}
	go p.streamSnapshotEvents(ctx, ch)
	return ch, nil
}

// streamSnapshotEvents emits ONE truthful event per known domain describing its
// CURRENT real state (vm.state), then closes. This is a real fact about the
// modeled inventory — not a fabricated heartbeat. Used by the sim/non-live
// backend so StreamEvents still surfaces genuine inventory state.
func (p *Provider) streamSnapshotEvents(ctx context.Context, ch chan<- vp.Event) {
	defer close(ch)
	now := time.Now().UTC()
	doms := p.backend.listDomains()
	if len(doms) == 0 {
		// Nothing to report: emit a single truthful connection event so consumers
		// know the stream is live (no synthetic load/metric content).
		select {
		case ch <- vp.Event{Kind: vp.EventAlert, ProviderID: p.id,
			Message: "event stream established (no domains)", Timestamp: now}:
		case <-ctx.Done():
		}
		return
	}
	for _, d := range doms {
		v := p.normalizeDomain(d)
		select {
		case ch <- vp.Event{
			Kind:       vp.EventVMStateChanged,
			ProviderID: p.id,
			EntityID:   v.ID,
			Message:    fmt.Sprintf("%s is %s", v.Name, v.State),
			Timestamp:  now,
		}:
		case <-ctx.Done():
			return
		}
	}
}

// eventBackend is the OPTIONAL seam a libvirtBackend may satisfy to stream REAL
// libvirt lifecycle events. The live backend implements it (polling real
// DomainGetState transitions); the sim backend does not (it uses the snapshot
// emitter above).
type eventBackend interface {
	streamEvents(ctx context.Context, providerID string, out chan<- vp.Event)
}

// --- helpers ---

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func cloneLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func itoa(i int) string      { return strconv.Itoa(i) }
func unixUTC(s int64) time.Time { return time.Unix(s, 0).UTC() }

// ext returns the backend's extension surface if it implements one (i.e. the live
// libvirt backend); the sim backend does not, so callers fall back to ErrUnsupported.
func (p *Provider) ext() (extBackend, bool) {
	e, ok := p.backend.(extBackend)
	return e, ok
}

// --- extension: graphical console (ConsoleProvider) ---

// Console returns the VM's graphical console endpoint, read from the live domain
// XML's <graphics type='vnc'|'spice'> element (the official libvirt way to expose
// a console). Requires CapConsole and a live backend.
func (p *Provider) Console(ctx context.Context, vmID string) (*vp.ConsoleEndpoint, error) {
	if !p.caps.Has(vp.CapConsole) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	return e.console(vmID)
}

// --- extension: network write (NetworkWriter) ---

func (p *Provider) CreateNetwork(ctx context.Context, spec vp.NetworkSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.createNetwork(spec); err != nil {
		return nil, err
	}
	return p.finishTask("createNetwork", spec.Name), nil
}

func (p *Provider) DeleteNetwork(ctx context.Context, networkID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := e.deleteNetwork(networkID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteNetwork", networkID), nil
}

// --- extension: storage / ISO write (StorageProvider) ---

func (p *Provider) ListVolumes(ctx context.Context, storageID string) ([]vp.Volume, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	return e.listVolumes(storageID)
}

func (p *Provider) CreateVolume(ctx context.Context, spec vp.VolumeSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" || spec.CapacityGB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.createVolume(spec); err != nil {
		return nil, err
	}
	return p.finishTask("createVolume", spec.Name), nil
}

func (p *Provider) DeleteVolume(ctx context.Context, storageID, volumeID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := e.deleteVolume(storageID, volumeID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVolume", volumeID), nil
}

func (p *Provider) UploadISO(ctx context.Context, storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	return e.uploadISO(storageID, name, size, r)
}

// --- extension: hot-plug device management (DeviceManager) ---
//
// Each method gates on CapHotPlug + a live extBackend (the sim backend does NOT
// implement extBackend, so the default sim-backed provider returns ErrUnsupported
// — it never advertises CapHotPlug either). The real work is a live libvirt
// DomainAttachDeviceFlags / DomainDetachDeviceFlags / DomainUpdateDeviceFlags with
// the LIVE|CONFIG flags so the change applies to the running domain AND persists.

func (p *Provider) AttachDisk(ctx context.Context, vmID string, spec vp.DiskSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapHotPlug) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if spec.SourcePath == "" && spec.CapacityGB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.attachDisk(vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("attachDisk", vmID), nil
}

func (p *Provider) DetachDisk(ctx context.Context, vmID, diskID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapHotPlug) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(diskID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.detachDisk(vmID, diskID); err != nil {
		return nil, err
	}
	return p.finishTask("detachDisk", vmID), nil
}

func (p *Provider) AttachNIC(ctx context.Context, vmID string, spec vp.NICSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapHotPlug) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(spec.NetworkID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.attachNIC(vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("attachNIC", vmID), nil
}

func (p *Provider) DetachNIC(ctx context.Context, vmID, nicID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapHotPlug) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(nicID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.detachNIC(vmID, nicID); err != nil {
		return nil, err
	}
	return p.finishTask("detachNIC", vmID), nil
}

func (p *Provider) MountISO(ctx context.Context, vmID, isoPath string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapHotPlug) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(isoPath) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.mountISO(vmID, isoPath); err != nil {
		return nil, err
	}
	return p.finishTask("mountISO", vmID), nil
}

func (p *Provider) UnmountISO(ctx context.Context, vmID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapHotPlug) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if err := e.unmountISO(vmID); err != nil {
		return nil, err
	}
	return p.finishTask("unmountISO", vmID), nil
}

// --- extension: guest agent (GuestAgentProvider) ---

// GuestInfo queries the in-guest qemu-guest-agent (via libvirt DomainGetGuestInfo
// + DomainInterfaceAddresses source=AGENT) for the guest hostname/OS/IPs. It does
// NOT error when the agent is simply absent: it returns a GuestInfo with
// AgentConnected=false and a note (the contract's "fall back silently" rule).
func (p *Provider) GuestInfo(ctx context.Context, vmID string) (*vp.GuestInfo, error) {
	if !p.caps.Has(vp.CapGuestAgent) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	return e.guestInfo(vmID)
}

// --- extension: snapshot management (SnapshotManager) ---

// DeleteSnapshot removes a single snapshot (DomainSnapshotDelete). Requires
// CapSnapshot + a live backend.
func (p *Provider) DeleteSnapshot(ctx context.Context, vmID, snapID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapSnapshot) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(snapID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.deleteSnapshot(vmID, snapID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteSnapshot", vmID), nil
}

// --- extension: online disk resize (DiskResizer) ---

// ResizeDisk grows the VM's disk online via DomainBlockResize (and the underlying
// StorageVol when needed). Shrinking is rejected (ErrInvalidSpec). Requires
// CapDiskResize + a live backend.
func (p *Provider) ResizeDisk(ctx context.Context, vmID, diskID string, newCapacityGB float64) (*vp.Task, error) {
	if !p.caps.Has(vp.CapDiskResize) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(diskID) == "" || newCapacityGB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.resizeDisk(vmID, diskID, newCapacityGB); err != nil {
		return nil, err
	}
	return p.finishTask("resizeDisk", vmID), nil
}

// --- extension: CPU/memory resource control (ResourceController, Lot 5A) ---

// SetResources applies vSphere-style CPU/memory reservation/limit/shares to a VM via
// libvirt <cputune>/<memtune>. Requires CapResourceControl + a live backend.
func (p *Provider) SetResources(ctx context.Context, vmID string, spec vp.ResourceSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapResourceControl) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if err := e.setResources(vmID, spec); err != nil {
		return nil, err
	}
	return p.finishTask("setResources", vmID), nil
}

// --- extension: per-disk QoS (DiskQoSManager, Lot 5A) ---

// SetDiskQoS changes a disk's IOPS/bandwidth throttle (<iotune>) on a RUNNING or
// shut-off VM (DomainUpdateDeviceFlags LIVE|CONFIG). Requires CapDiskQoS + a live
// backend. A zeroed QoS clears all limits.
func (p *Provider) SetDiskQoS(ctx context.Context, vmID, diskID string, qos vp.DiskQoS) (*vp.Task, error) {
	if !p.caps.Has(vp.CapDiskQoS) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(diskID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.setDiskQoS(vmID, diskID, qos); err != nil {
		return nil, err
	}
	return p.finishTask("setDiskQoS", vmID), nil
}

// --- extension: live storage migration (StorageMigrator, Lot 5A) ---

// MigrateStorage moves a VM's disk to another storage pool/path with NO downtime via
// DomainBlockCopy + pivot. Requires CapStorageMigrate + a live backend.
func (p *Provider) MigrateStorage(ctx context.Context, vmID, diskID, targetStorageID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageMigrate) {
		return nil, vp.ErrUnsupported
	}
	e, ok := p.ext()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, ok := p.backend.getDomain(vmID); !ok {
		return nil, vp.ErrNotFound
	}
	if strings.TrimSpace(diskID) == "" || strings.TrimSpace(targetStorageID) == "" {
		return nil, vp.ErrInvalidSpec
	}
	if err := e.migrateStorage(vmID, diskID, targetStorageID); err != nil {
		return nil, err
	}
	return p.finishTask("migrateStorage", vmID), nil
}

// compile-time assertion: *Provider satisfies the contract.
var _ vp.HypervisorProvider = (*Provider)(nil)

// *Provider also satisfies the extension contracts; whether a given instance
// actually services them depends on the backend (live vs sim) + capability bits.
var (
	_ vp.ConsoleProvider     = (*Provider)(nil)
	_ vp.NetworkWriter       = (*Provider)(nil)
	_ vp.StorageProvider     = (*Provider)(nil)
	_ vp.DeviceManager       = (*Provider)(nil)
	_ vp.GuestAgentProvider  = (*Provider)(nil)
	_ vp.SnapshotManager     = (*Provider)(nil)
	_ vp.DiskResizer         = (*Provider)(nil)
	_ vp.TemplateManager     = (*Provider)(nil)
	_ vp.ResourceController  = (*Provider)(nil)
	_ vp.DiskQoSManager      = (*Provider)(nil)
	_ vp.StorageMigrator     = (*Provider)(nil)
)
