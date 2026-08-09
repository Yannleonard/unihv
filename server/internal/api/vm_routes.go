package api

import "github.com/go-chi/chi/v5"

// mountVMRoutes wires the UniHV VM / hypervisor surface and the unified inventory.
// Reads are gated by vm.* / inventory.read at provider scope (a global grant
// matches everything). Mutations follow the same fixed chain as the container
// side: AuditWrap (OUTERMOST, records one row even when a later gate denies) ->
// RequireAAL -> RequirePermission -> handler. Power/snapshot/reconfigure/clone/
// migrate/export are operator-grade (granted to the operator role); create and
// delete are admin-grade (only admin's "*" satisfies them).
func (s *Server) mountVMRoutes(pr chi.Router) {
	az := s.authz

	// Unified inventory (VM + containers) — the single-pane read.
	pr.With(az.RequirePermission("inventory.read", nil)).Get("/inventory", s.UnifiedInventory)

	// Hypervisor providers + capabilities (pre-flight greying).
	pr.With(az.RequirePermission("vm.read", nil)).Get("/vm/providers", s.VMProviders)

	// Per-provider reads.
	pr.With(az.RequirePermission("vm.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms", s.VMs)
	pr.With(az.RequirePermission("vm.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms/{vmID}", s.VMDetailHandler)
	pr.With(az.RequirePermission("vm.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms/{vmID}/snapshots", s.VMSnapshots)
	// Guest-agent info (qemu-ga): in-guest hostname/OS/IPs + agent-connected flag.
	pr.With(az.RequirePermission("vm.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms/{vmID}/guest", s.VMGuestInfo)
	pr.With(az.RequirePermission("vm.metrics.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms/{vmID}/metrics", s.VMMetrics)
	pr.With(az.RequirePermission("vm.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/hosts", s.VMHosts)
	pr.With(az.RequirePermission("vm.cluster.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/clusters", s.VMClusters)
	pr.With(az.RequirePermission("vm.cluster.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/clusters/{clusterID}/topology", s.VMClusterTopology)
	// DRS-style placement recommendations for a cluster (balance / power-on placement /
	// rule violations). Read-only analytics, gated by inventory.read. The handler
	// type-asserts PlacementProvider + CapDRSPlacement, else 405.
	pr.With(az.RequirePermission("inventory.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/clusters/{clusterID}/placement", s.VMPlacement)
	pr.With(az.RequirePermission("vm.storage.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/storage", s.VMStorage)
	pr.With(az.RequirePermission("vm.network.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/networks", s.VMNetworks)

	// Lifecycle mutations.
	pr.With(az.AuditWrap("vm.power"), az.RequireAAL, az.RequirePermission("vm.power", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/power/{op}", s.VMPowerOp)
	pr.With(az.AuditWrap("vm.create"), az.RequireAAL, az.RequirePermission("vm.create", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms", s.VMCreate)
	pr.With(az.AuditWrap("vm.reconfigure"), az.RequireAAL, az.RequirePermission("vm.reconfigure", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/reconfigure", s.VMReconfigure)
	pr.With(az.AuditWrap("vm.delete"), az.RequireAAL, az.RequirePermission("vm.delete", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/vms/{vmID}", s.VMDelete)

	// Snapshots & clones.
	pr.With(az.AuditWrap("vm.snapshot.create"), az.RequireAAL, az.RequirePermission("vm.snapshot", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/snapshots", s.VMSnapshotCreate)
	pr.With(az.AuditWrap("vm.snapshot.revert"), az.RequireAAL, az.RequirePermission("vm.snapshot", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/snapshots/{snapID}/revert", s.VMSnapshotRevert)
	// Delete a SINGLE snapshot (DomainSnapshotDelete). Operator-grade (vm.snapshot).
	pr.With(az.AuditWrap("vm.snapshot.delete"), az.RequireAAL, az.RequirePermission("vm.snapshot", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/vms/{vmID}/snapshots/{snapID}", s.VMSnapshotDelete)
	pr.With(az.AuditWrap("vm.clone"), az.RequireAAL, az.RequirePermission("vm.clone", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/clone", s.VMClone)

	// Migration (intra-hypervisor; cross-hypervisor V2V is the migrate engine, Phase 4).
	pr.With(az.AuditWrap("vm.migrate"), az.RequireAAL, az.RequirePermission("vm.migrate", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/migrate", s.VMMigrate)

	// HA failover: relocate a VM onto a healthy node in its cluster (HA restart / host
	// drain). Operator-grade, gated by vm.failover. The handler type-asserts
	// FailoverProvider + CapFailover, else 405.
	pr.With(az.AuditWrap("vm.failover"), az.RequireAAL, az.RequirePermission("vm.failover", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/failover", s.VMFailover)

	// --- extension features (console / network write / storage+ISO) ---

	// Graphical console (VNC/SPICE/RDP). Read-grade ticket, gated by vm.console.
	pr.With(az.AuditWrap("vm.console"), az.RequirePermission("vm.console", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms/{vmID}/console", s.VMConsole)
	// Integrated interactive console websocket: bridges the browser (guacamole-
	// common-js) to guacd to VNC/RDP. Gated by vm.console; Origin re-checked at upgrade.
	pr.With(az.RequirePermission("vm.console", scopeFromProvider)).
		Get("/vm/providers/{providerID}/vms/{vmID}/console/ws", s.VMConsoleWS)

	// Virtual network create/delete.
	pr.With(az.AuditWrap("vm.network.create"), az.RequireAAL, az.RequirePermission("vm.network.write", scopeFromProvider)).
		Post("/vm/providers/{providerID}/networks", s.VMNetworkCreate)
	pr.With(az.AuditWrap("vm.network.delete"), az.RequireAAL, az.RequirePermission("vm.network.write", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/networks/{networkID}", s.VMNetworkDelete)

	// Storage volumes + ISO library.
	// The shared catalog stores each ISO once and tracks provider-native replicas.
	pr.With(az.RequirePermission("vm.storage.read", nil)).
		Get("/vm/iso-library", s.ISOList)
	pr.With(az.AuditWrap("vm.iso.library.upload"), az.RequireAAL, az.RequirePermission("vm.storage.write", nil)).
		Post("/vm/iso-library", s.ISOUpload)
	pr.With(az.AuditWrap("vm.iso.library.sync"), az.RequireAAL, az.RequirePermission("vm.storage.write", scopeFromProvider)).
		Post("/vm/iso-library/{isoID}/providers/{providerID}", s.ISOSync)
	pr.With(az.RequirePermission("vm.storage.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/storage/{storageID}/volumes", s.VMVolumes)
	pr.With(az.AuditWrap("vm.volume.create"), az.RequireAAL, az.RequirePermission("vm.storage.write", scopeFromProvider)).
		Post("/vm/providers/{providerID}/storage/{storageID}/volumes", s.VMVolumeCreate)
	pr.With(az.AuditWrap("vm.volume.delete"), az.RequireAAL, az.RequirePermission("vm.storage.write", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/storage/{storageID}/volumes/{volumeID}", s.VMVolumeDelete)
	pr.With(az.AuditWrap("vm.iso.upload"), az.RequireAAL, az.RequirePermission("vm.storage.write", scopeFromProvider)).
		Post("/vm/providers/{providerID}/storage/{storageID}/iso", s.VMISOUpload)

	// --- hot-plug device management (DeviceManager): live attach/detach on a
	// RUNNING VM (disk, NIC, ISO). Operator-grade, gated by vm.hotplug. The handler
	// type-asserts DeviceManager + CapHotPlug, else 405. ---
	pr.With(az.AuditWrap("vm.disk.attach"), az.RequireAAL, az.RequirePermission("vm.hotplug", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/disks", s.VMDiskAttach)
	pr.With(az.AuditWrap("vm.disk.detach"), az.RequireAAL, az.RequirePermission("vm.hotplug", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/vms/{vmID}/disks/{diskID}", s.VMDiskDetach)
	pr.With(az.AuditWrap("vm.nic.attach"), az.RequireAAL, az.RequirePermission("vm.hotplug", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/nics", s.VMNICAttach)
	pr.With(az.AuditWrap("vm.nic.detach"), az.RequireAAL, az.RequirePermission("vm.hotplug", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/vms/{vmID}/nics/{nicID}", s.VMNICDetach)
	pr.With(az.AuditWrap("vm.iso.mount"), az.RequireAAL, az.RequirePermission("vm.hotplug", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/iso", s.VMISOMount)
	pr.With(az.AuditWrap("vm.iso.unmount"), az.RequireAAL, az.RequirePermission("vm.hotplug", scopeFromProvider)).
		Delete("/vm/providers/{providerID}/vms/{vmID}/iso", s.VMISOUnmount)

	// Online disk resize (DomainBlockResize): grow a disk on a RUNNING VM (no
	// reboot). Operator-grade, gated by the dedicated vm.disk.resize permission. The
	// handler type-asserts DiskResizer + CapDiskResize, else 405.
	pr.With(az.AuditWrap("vm.disk.resize"), az.RequireAAL, az.RequirePermission("vm.disk.resize", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/disks/{diskID}/resize", s.VMDiskResize)

	// --- VM templates (Lot 4A): mark/unmark a VM as a template + list templates.
	// Mark is admin-grade (vm.template — provisioning-class golden-image management);
	// the handler type-asserts TemplateManager + CapTemplates, else 405. The list is
	// a plain read (vm.read), reusing ListVMs with the template Label filter. ---
	pr.With(az.AuditWrap("vm.template"), az.RequireAAL, az.RequirePermission("vm.template", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/template", s.VMMarkTemplate)
	pr.With(az.RequirePermission("vm.read", scopeFromProvider)).
		Get("/vm/providers/{providerID}/templates", s.VMTemplates)

	// --- Lot 5A: CPU/memory resource control + per-disk QoS + live storage migration.
	// Operator-grade (day-to-day allocation tuning). Each handler type-asserts the
	// optional provider interface + its cap bit, else 405. ---
	pr.With(az.AuditWrap("vm.resource"), az.RequireAAL, az.RequirePermission("vm.resource", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/resources", s.VMSetResources)
	pr.With(az.AuditWrap("vm.disk.qos"), az.RequireAAL, az.RequirePermission("vm.disk.qos", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/disks/{diskID}/qos", s.VMDiskQoS)
	pr.With(az.AuditWrap("vm.storage.migrate"), az.RequireAAL, az.RequirePermission("vm.storage.migrate", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/disks/{diskID}/migrate", s.VMStorageMigrate)

	// --- Lot 5A: resource pools (persisted construct). List/assign are read+reconfigure
	// grade; create/update/delete are admin-grade pool management (gated by vm.resource).
	pr.With(az.RequirePermission("vm.read", nil)).
		Get("/vm/pools", s.VMPools)
	pr.With(az.AuditWrap("vm.pool.create"), az.RequireAAL, az.RequirePermission("vm.resource", nil)).
		Post("/vm/pools", s.VMPoolCreate)
	pr.With(az.AuditWrap("vm.pool.update"), az.RequireAAL, az.RequirePermission("vm.resource", nil)).
		Put("/vm/pools/{poolID}", s.VMPoolUpdate)
	pr.With(az.AuditWrap("vm.pool.delete"), az.RequireAAL, az.RequirePermission("vm.resource", nil)).
		Delete("/vm/pools/{poolID}", s.VMPoolDelete)
	pr.With(az.AuditWrap("vm.pool.assign"), az.RequireAAL, az.RequirePermission("vm.resource", scopeFromProvider)).
		Post("/vm/providers/{providerID}/vms/{vmID}/pool", s.VMPoolAssign)
}
