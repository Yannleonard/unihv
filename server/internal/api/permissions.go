package api

import "github.com/gtek-it/castor/server/internal/authz"

// permissionCatalog is the single source of truth for known permission strings.
// The UI's rbac.ts mirrors this list; the role editor offers exactly these.
//
// EVERY entry must be enforced by a real call site — az.RequirePermission on a
// mounted route, or user.Can inside a handler. A permission with no call site is
// worse than a missing one: an admin grants it, the role editor and the UI act as
// if the capability exists, and the operator only finds out it enforces nothing
// when they look for the route. TestEveryCatalogPermissionIsEnforced parses this
// package and fails on any entry that no call site names, so the list cannot drift
// back. Removed for exactly that reason (2026-08-09, wave V1 item 9):
// docker.container.pause / .unpause (no route, and provider.Provider exposes no
// pause verb at all — only the StatePaused it can report), tenant.read /
// tenant.write (there are no tenant ROUTES: store/tenant.go carries the CRUD and
// server/internal/tenant/ exists, but nothing mounts them and nothing imports the
// package, so the permissions gate nothing), and vm.export (a disk export is reachable only
// through the V2V engine, which is gated by v2v.migrate). Add each back in the
// same commit as the route that enforces it.
var permissionCatalog = []string{
	"*",
	// docker containers
	"docker.container.read",
	"docker.container.start",
	"docker.container.stop",
	"docker.container.restart",
	"docker.container.remove",
	"docker.container.logs",
	"docker.container.stats",
	"docker.container.exec",
	"docker.container.create",
	"docker.container.inspect.secrets",
	// docker images
	"docker.image.read",
	"docker.image.pull",
	"docker.image.delete",
	// docker networks
	"docker.network.read",
	"docker.network.delete",
	// docker volumes
	"docker.volume.read",
	"docker.volume.remove",
	"docker.volume.backup",
	"docker.volume.restore",
	// container endpoint enrollment (multi-host: remote Docker TCP+TLS/SSH,
	// Kubernetes multi-cluster kubeconfig upload). Admin-grade infra action.
	"container.endpoint.read",
	"container.endpoint.create",
	"container.endpoint.delete",
	// enterprise storage backends (TrueNAS / NetApp / Ceph SAN-NAS provisioning).
	"storage.enterprise.read",
	"storage.enterprise.create",
	"storage.enterprise.delete",
	"storage.enterprise.volume.write",
	// physical network devices (OVS / HAProxy / switches) + centralised VLAN + LB.
	"network.device.read",
	"network.device.create",
	"network.device.delete",
	"network.vlan.write",
	"network.lb.write",
	// swarm (read + service/node lifecycle writes)
	"swarm.service.read",
	"swarm.task.read",
	"swarm.node.read",
	"swarm.service.create",
	"swarm.service.scale",
	"swarm.service.update",
	"swarm.service.remove",
	"swarm.node.update",
	// swarm secrets + configs (read metadata / write = create+delete).
	// Secret values are write-only (never returned on read); config payloads are
	// non-secret and returned on a single-config GET (still gated by .read).
	"swarm.secret.read",
	"swarm.secret.write",
	"swarm.config.read",
	"swarm.config.write",
	// kubernetes (read + deployment/pod/manifest writes)
	"k8s.pod.read",
	"k8s.deployment.read",
	"k8s.node.read",
	"k8s.deployment.scale",
	"k8s.deployment.restart",
	"k8s.deployment.resources",
	"k8s.workload.delete",
	"k8s.manifest.apply",
	// kubernetes autoscaling + core cluster objects (Wave 3)
	"k8s.hpa.read",
	"k8s.hpa.write",
	"k8s.namespace.read",
	"k8s.namespace.write",
	"k8s.service.read",
	"k8s.config.read",
	// kubernetes ingresses (read + delete; create/update via manifest apply)
	"k8s.ingress.read",
	"k8s.ingress.write",
	// kubernetes live metrics (metrics-server: node + pod CPU/memory usage)
	"k8s.metrics.read",
	// kubernetes storage (read PV/PVC/StorageClass + PVC create/delete)
	"k8s.storage.read",
	"k8s.storage.write",
	// helm (chart repositories + release lifecycle)
	"helm.repo.read",
	"helm.repo.write",
	"helm.release.read",
	"helm.release.install",
	"helm.release.upgrade",
	"helm.release.rollback",
	"helm.release.uninstall",
	// rbac
	"rbac.user.create",
	"rbac.user.read",
	"rbac.user.update",
	"rbac.user.delete",
	"rbac.role.create",
	"rbac.role.read",
	"rbac.role.update",
	"rbac.role.delete",
	"rbac.binding.create",
	"rbac.binding.delete",
	// UniHV VM / hypervisor domain. Reads: vm.read (VMs), vm.cluster/storage/
	// network.read, vm.metrics.read, inventory.read (unified VM+container view).
	// Writes: vm.power (start/stop/reset/suspend), vm.snapshot (snap+revert),
	// vm.reconfigure, vm.clone, vm.migrate (intra-hypervisor), vm.create +
	// vm.delete (provisioning/destruction, admin-grade).
	"vm.read",
	"vm.cluster.read",
	"vm.storage.read",
	"vm.network.read",
	"vm.metrics.read",
	"inventory.read",
	"vm.power",
	"vm.snapshot",
	"vm.reconfigure",
	"vm.clone",
	"vm.migrate",
	// HA failover: relocate a VM onto a healthy node in its cluster (HA restart /
	// host drain). Operator-grade (alongside vm.migrate).
	"vm.failover",
	"vm.create",
	"vm.delete",
	// Lot 4B: host maintenance mode + evacuation (admin-grade). Putting a host
	// into maintenance drains/evacuates its VMs, an infrastructure-level action.
	"vm.host.maintenance",
	// UniHV VM extension features: graphical console, virtual-network write,
	// storage volume/ISO write (the matching vm.storage.read is listed with the
	// other reads above — it used to appear twice, which showed up as a duplicate
	// entry in the role editor).
	"vm.console",
	"vm.network.write",
	"vm.storage.write",
	// Hot-plug device management: live attach/detach disk & NIC, mount/eject ISO on
	// a RUNNING VM (no reboot). Operator-grade.
	"vm.hotplug",
	// Online disk resize (grow a VM's disk live via DomainBlockResize). Operator-grade.
	"vm.disk.resize",
	// Lot 5A: CPU/memory resource control (<cputune>/<memtune> reservation/limit/
	// shares) + resource-pool management; per-disk QoS (<iotune> IOPS/bandwidth); live
	// storage migration (DomainBlockCopy + pivot). Operator-grade allocation tuning.
	"vm.resource",
	"vm.disk.qos",
	"vm.storage.migrate",
	// Lot 4A: mark/unmark a VM as a golden-image template. Admin-grade
	// (provisioning-class); clone-from-template reuses vm.clone.
	"vm.template",
	// UniHV V2V cross-hypervisor migration: read job status / run a migration.
	"v2v.read",
	"v2v.migrate",
	// UniHV cross-hypervisor VM REPLICATION (DR): read policy status/RPO/history;
	// write covers create/delete a policy + trigger a run + failover. Operator-grade.
	"replication.read",
	"replication.write",
	// UniHV pluggable storage backends (SAN/NAS + cloud object stores). Read lists
	// registered backends (secrets redacted); write covers create/test/delete +
	// credential management — admin-grade infrastructure configuration.
	"storage.backend.read",
	"storage.backend.write",
	// Lot 5B: scheduled VM backups (snapshot+export to a storage backend with
	// retention). vm.backup covers list/run/verify/delete + backup-policy CRUD
	// (operator-grade, like vm.snapshot). vm.backup.restore imports a backup as a
	// NEW VM (provisioning-class), so it is admin-grade (via "*") — and is refused
	// by the engine today, since no provider can import a disk image.
	"vm.backup",
	"vm.backup.restore",
	// UniHV FinOps (unified cost & rightsizing) + Insights (drift/health rules
	// feed). Reads are viewer-grade analytics over the unified inventory; editing
	// the rate card / thresholds reuses settings.update (admin-grade).
	"finops.read",
	"insights.read",
	// UniHV vSphere-style ALARMS (threshold-driven, stateful health rules over the
	// unified inventory/metrics). Read lists definitions/channels + current firing
	// alarms; write covers definition/channel CRUD + sending a test notification —
	// admin-grade (only the "*" grant satisfies it).
	"alarms.read",
	"alarms.write",
	// audit & settings
	"audit.read",
	"settings.read",
	"settings.update",
	// marketplace: image registries (private/public pull credentials)
	"marketplace.registry.read",
	"marketplace.registry.write",
	// marketplace: remote template catalogs
	"marketplace.catalog.read",
	"marketplace.catalog.write",
	// marketplace: custom app templates (operator-authored; admin)
	"marketplace.template.create",
	"marketplace.template.update",
	"marketplace.template.delete",
	// SSO / external identity providers (LDAP + OIDC) — admin-only configuration.
	// Read lists provider config (secrets redacted); write covers create/update/
	// delete/test + group-role mapping CRUD. Only admin's "*" grant satisfies these.
	"auth.provider.read",
	"auth.provider.write",
}

// catalogSet is the lookup set for validation.
var catalogSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(permissionCatalog))
	for _, p := range permissionCatalog {
		m[p] = struct{}{}
	}
	return m
}()

// PermissionCatalog returns a copy of the permission catalog.
func PermissionCatalog() []string {
	out := make([]string, len(permissionCatalog))
	copy(out, permissionCatalog)
	return out
}

// validatePermissions rejects unknown permission strings (also accepts dotted
// wildcards like "docker.container.*" and "docker.*").
func validatePermissions(perms []string) error {
	for _, p := range perms {
		if _, ok := catalogSet[p]; ok {
			continue
		}
		if isWildcardPermission(p) {
			continue
		}
		return authz.Errorf(authz.ErrValidation, "Unknown permission: "+p)
	}
	return nil
}

// isWildcardPermission accepts hierarchical wildcards ending in ".*" whose
// prefix is a known domain/resource.
func isWildcardPermission(p string) bool {
	if len(p) < 3 || p[len(p)-2:] != ".*" {
		return false
	}
	prefix := p[:len(p)-2]
	for known := range catalogSet {
		if known == prefix || hasDotPrefix(known, prefix) {
			return true
		}
	}
	return false
}

func hasDotPrefix(s, prefix string) bool {
	return len(s) > len(prefix) && s[:len(prefix)] == prefix && s[len(prefix)] == '.'
}
