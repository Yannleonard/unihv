// ui/src/routes.tsx
// Central route table. Public auth routes sit outside the AppShell; everything
// else is wrapped in RequireAuth + AppShell, and admin sections additionally in
// RequirePerm. Route → view → required perm mirrors the locked view list.

import { lazy } from "react";
import { createBrowserRouter, Navigate } from "react-router-dom";
import { AppShell } from "./components/AppShell";
import { RequireAuth, RequirePerm } from "./components/RouteGuards";

// First-load critical views stay static: the auth flow (Login / TotpChallenge /
// Bootstrap) and the post-auth landing page (Dashboard) must render with no
// Suspense round-trip. Everything else is code-split via React.lazy so the
// admin / Helm / K8s / VM views no longer ship in the main bundle — Vite/Rollup
// emit one chunk per dynamic import. A top-level <Suspense> in App.tsx catches
// the suspended route elements.
import { Login } from "./views/Login";
import { TotpChallenge } from "./views/TotpChallenge";
import { Bootstrap } from "./views/Bootstrap";
import { Dashboard } from "./views/Dashboard";

const FinOps = lazy(() => import("./views/FinOps").then((m) => ({ default: m.FinOps })));
const Insights = lazy(() => import("./views/Insights").then((m) => ({ default: m.Insights })));
const Alarms = lazy(() => import("./views/Alarms").then((m) => ({ default: m.Alarms })));
const Hosts = lazy(() => import("./views/Hosts").then((m) => ({ default: m.Hosts })));
const Workloads = lazy(() => import("./views/Workloads").then((m) => ({ default: m.Workloads })));
const WorkloadDetail = lazy(() => import("./views/WorkloadDetail").then((m) => ({ default: m.WorkloadDetail })));
const VirtualMachines = lazy(() => import("./views/VirtualMachines").then((m) => ({ default: m.VirtualMachines })));
const VirtualMachineDetail = lazy(() => import("./views/VirtualMachineDetail").then((m) => ({ default: m.VirtualMachineDetail })));
const VMCreateWizard = lazy(() => import("./views/VMCreateWizard").then((m) => ({ default: m.VMCreateWizard })));
const VMNetworks = lazy(() => import("./views/VMNetworks").then((m) => ({ default: m.VMNetworks })));
const VMStorage = lazy(() => import("./views/VMStorage").then((m) => ({ default: m.VMStorage })));
const VMClusters = lazy(() => import("./views/VMClusters").then((m) => ({ default: m.VMClusters })));
const ResourcePools = lazy(() => import("./views/ResourcePools").then((m) => ({ default: m.ResourcePools })));
const HypervisorConnections = lazy(() => import("./views/HypervisorConnections").then((m) => ({ default: m.HypervisorConnections })));
const StorageBackends = lazy(() => import("./views/StorageBackends").then((m) => ({ default: m.StorageBackends })));
const ContainerEndpoints = lazy(() => import("./views/ContainerEndpoints").then((m) => ({ default: m.ContainerEndpoints })));
const StorageEnterprise = lazy(() => import("./views/StorageEnterprise").then((m) => ({ default: m.StorageEnterprise })));
const NetworkDevices = lazy(() => import("./views/NetworkDevices").then((m) => ({ default: m.NetworkDevices })));
// No lazy import for ./views/Tenants — see the "NO tenants ROUTE" comment in the
// children list below. The module must stay unreferenced so Rollup keeps it out
// of every chunk.
const Migration = lazy(() => import("./views/Migration").then((m) => ({ default: m.Migration })));
const Replication = lazy(() => import("./views/Replication").then((m) => ({ default: m.Replication })));
const VMBackups = lazy(() => import("./views/VMBackups").then((m) => ({ default: m.VMBackups })));
const Stacks = lazy(() => import("./views/Stacks").then((m) => ({ default: m.Stacks })));
const StackEditor = lazy(() => import("./views/StackEditor").then((m) => ({ default: m.StackEditor })));
const Marketplace = lazy(() => import("./views/Marketplace").then((m) => ({ default: m.Marketplace })));
const Images = lazy(() => import("./views/Images").then((m) => ({ default: m.Images })));
const Networks = lazy(() => import("./views/Networks").then((m) => ({ default: m.Networks })));
const Volumes = lazy(() => import("./views/Volumes").then((m) => ({ default: m.Volumes })));
const Backups = lazy(() => import("./views/Backups").then((m) => ({ default: m.Backups })));
const SwarmServices = lazy(() => import("./views/SwarmServices").then((m) => ({ default: m.SwarmServices })));
const K8sWorkloads = lazy(() => import("./views/K8sWorkloads").then((m) => ({ default: m.K8sWorkloads })));
const K8sStorage = lazy(() => import("./views/K8sStorage").then((m) => ({ default: m.K8sStorage })));
const K8sCluster = lazy(() => import("./views/K8sCluster").then((m) => ({ default: m.K8sCluster })));
const Helm = lazy(() => import("./views/Helm").then((m) => ({ default: m.Helm })));
const Audit = lazy(() => import("./views/Audit").then((m) => ({ default: m.Audit })));
const Users = lazy(() => import("./views/Users").then((m) => ({ default: m.Users })));
const Roles = lazy(() => import("./views/Roles").then((m) => ({ default: m.Roles })));
const Registries = lazy(() => import("./views/Registries").then((m) => ({ default: m.Registries })));
const Catalogs = lazy(() => import("./views/Catalogs").then((m) => ({ default: m.Catalogs })));
const Authentication = lazy(() => import("./views/Authentication").then((m) => ({ default: m.Authentication })));
const Settings = lazy(() => import("./views/Settings").then((m) => ({ default: m.Settings })));
const ApiTokens = lazy(() => import("./views/ApiTokens").then((m) => ({ default: m.ApiTokens })));
const Profile = lazy(() => import("./views/Profile").then((m) => ({ default: m.Profile })));
const NotFound = lazy(() => import("./views/NotFound").then((m) => ({ default: m.NotFound })));

export const router = createBrowserRouter([
  { path: "/login", element: <Login /> },
  { path: "/totp", element: <TotpChallenge /> },
  { path: "/bootstrap", element: <Bootstrap /> },
  {
    path: "/",
    element: (
      <RequireAuth>
        <AppShell />
      </RequireAuth>
    ),
    children: [
      { index: true, element: <Dashboard /> },
      {
        path: "finops",
        element: (
          <RequirePerm anyOf={["finops.read", "*"]}>
            <FinOps />
          </RequirePerm>
        ),
      },
      {
        path: "insights",
        element: (
          <RequirePerm anyOf={["insights.read", "*"]}>
            <Insights />
          </RequirePerm>
        ),
      },
      {
        path: "alarms",
        element: (
          <RequirePerm anyOf={["alarms.read", "*"]}>
            <Alarms />
          </RequirePerm>
        ),
      },
      { path: "hosts", element: <Hosts /> },
      { path: "workloads", element: <Workloads /> },
      { path: "workloads/:hostId/:id", element: <WorkloadDetail /> },
      {
        path: "vms",
        element: (
          <RequirePerm anyOf={["vm.read", "*"]}>
            <VirtualMachines />
          </RequirePerm>
        ),
      },
      {
        path: "vms/new",
        element: (
          <RequirePerm anyOf={["vm.create", "*"]}>
            <VMCreateWizard />
          </RequirePerm>
        ),
      },
      {
        path: "vms/:pid/:id",
        element: (
          <RequirePerm anyOf={["vm.read", "*"]}>
            <VirtualMachineDetail />
          </RequirePerm>
        ),
      },
      {
        path: "vm-networks",
        element: (
          <RequirePerm anyOf={["vm.network.read", "vm.network.write", "vm.read", "*"]}>
            <VMNetworks />
          </RequirePerm>
        ),
      },
      {
        path: "vm-storage",
        element: (
          <RequirePerm anyOf={["vm.storage.read", "vm.storage.write", "vm.read", "*"]}>
            <VMStorage />
          </RequirePerm>
        ),
      },
      {
        path: "vm/connections",
        element: (
          <RequirePerm anyOf={["vm.create", "*"]}>
            <HypervisorConnections />
          </RequirePerm>
        ),
      },
      {
        path: "storage-backends",
        element: (
          <RequirePerm anyOf={["storage.backend.read", "storage.backend.write", "*"]}>
            <StorageBackends />
          </RequirePerm>
        ),
      },
      {
        path: "container-endpoints",
        element: (
          <RequirePerm anyOf={["container.endpoint.read", "*"]}>
            <ContainerEndpoints />
          </RequirePerm>
        ),
      },
      {
        path: "storage-enterprise",
        element: (
          <RequirePerm anyOf={["storage.enterprise.read", "*"]}>
            <StorageEnterprise />
          </RequirePerm>
        ),
      },
      {
        path: "network-devices",
        element: (
          <RequirePerm anyOf={["network.device.read", "*"]}>
            <NetworkDevices />
          </RequirePerm>
        ),
      },
      // NO `tenants` ROUTE — deliberately. The view (./views/Tenants) was gated
      // on `tenant.read` here and on `tenant.write` inside the page, but wave V1
      // item 9 removed both strings from api.permissionCatalog and from the
      // admin seed because no call site enforced them, and the HTTP surface they
      // were supposed to guard still does not exist: server/internal/store/
      // tenant.go has ListTenants / CreateTenant / DeleteTenant / SetTenantQuota,
      // yet nothing in server/internal/api mounts them, so none of the four calls
      // the page makes (GET/POST /tenants, PUT /tenants/{id}/quotas, DELETE
      // /tenants/{id}) matches a route: they fall through to the router's
      // not-found path — today `r.NotFound(web.Handler().ServeHTTP)`
      // (api/router.go:126), the SPA fallback, which replies 200 text/html with
      // index.html, so the page would not even fail on a clean 404 but on
      // parsing HTML as JSON. Routing it would put the operator on a screen where
      // every action is broken — the precise failure the capability model exists
      // to prevent — so /tenants now falls through to the catch-all Navigate to
      // /404.
      //
      // To bring it back, in ONE commit, per PLAN-LIVRAISON-2026-08-09 §V11.1
      // ("soit … les routes /tenants existent … soit … la page UI est retirée"):
      //   1. api handlers over those store functions, mounted on the /api/v1
      //      sub-router behind authz.RequirePermission;
      //   2. "tenant.read" / "tenant.write" restored in permissionCatalog and in
      //      store/seed.go — TestEveryCatalogPermissionIsEnforced fails until (1)
      //      exists, which is exactly the guarantee we want;
      //   3. this route entry, its lazy import above, and a nav entry in
      //      AppShell — there is no nav link to /tenants today, so the page was
      //      reachable only by typing the URL.
      // Re-derive the page's DTOs against the real handlers before re-mounting:
      // the ones it carries today match no server type (see its header).
      {
        path: "vm-clusters",
        element: (
          <RequirePerm anyOf={["vm.cluster.read", "vm.read", "*"]}>
            <VMClusters />
          </RequirePerm>
        ),
      },
      {
        path: "resource-pools",
        element: (
          <RequirePerm anyOf={["vm.read", "*"]}>
            <ResourcePools />
          </RequirePerm>
        ),
      },
      {
        path: "migration",
        element: (
          <RequirePerm anyOf={["v2v.read", "*"]}>
            <Migration />
          </RequirePerm>
        ),
      },
      {
        path: "replication",
        element: (
          <RequirePerm anyOf={["replication.read", "*"]}>
            <Replication />
          </RequirePerm>
        ),
      },
      {
        path: "vm-backups",
        element: (
          <RequirePerm anyOf={["vm.backup", "*"]}>
            <VMBackups />
          </RequirePerm>
        ),
      },
      {
        path: "stacks",
        element: (
          <RequirePerm anyOf={["docker.container.read", "*"]}>
            <Stacks />
          </RequirePerm>
        ),
      },
      {
        path: "stacks/new",
        element: (
          <RequirePerm anyOf={["docker.container.create", "*"]}>
            <StackEditor />
          </RequirePerm>
        ),
      },
      {
        path: "stacks/:hostId/:id",
        element: (
          <RequirePerm anyOf={["docker.container.read", "*"]}>
            <StackEditor />
          </RequirePerm>
        ),
      },
      { path: "marketplace", element: <Marketplace /> },
      {
        path: "images",
        element: (
          <RequirePerm anyOf={["docker.image.read", "*"]}>
            <Images />
          </RequirePerm>
        ),
      },
      {
        path: "networks",
        element: (
          <RequirePerm anyOf={["docker.network.read", "*"]}>
            <Networks />
          </RequirePerm>
        ),
      },
      {
        path: "volumes",
        element: (
          <RequirePerm anyOf={["docker.volume.read", "*"]}>
            <Volumes />
          </RequirePerm>
        ),
      },
      {
        path: "backups",
        element: (
          <RequirePerm anyOf={["docker.volume.read", "*"]}>
            <Backups />
          </RequirePerm>
        ),
      },
      {
        path: "swarm",
        element: (
          <RequirePerm anyOf={["swarm.service.read", "swarm.task.read", "swarm.node.read", "*"]}>
            <SwarmServices />
          </RequirePerm>
        ),
      },
      {
        path: "k8s",
        element: (
          <RequirePerm anyOf={["k8s.pod.read", "k8s.deployment.read", "k8s.node.read", "*"]}>
            <K8sWorkloads />
          </RequirePerm>
        ),
      },
      {
        path: "k8s-storage",
        element: (
          <RequirePerm anyOf={["k8s.storage.read", "*"]}>
            <K8sStorage />
          </RequirePerm>
        ),
      },
      {
        path: "k8s-cluster",
        element: (
          <RequirePerm anyOf={["k8s.namespace.read", "k8s.service.read", "k8s.hpa.read", "k8s.config.read", "k8s.ingress.read", "k8s.metrics.read", "*"]}>
            <K8sCluster />
          </RequirePerm>
        ),
      },
      {
        path: "helm",
        element: (
          <RequirePerm anyOf={["helm.release.read", "helm.repo.read", "*"]}>
            <Helm />
          </RequirePerm>
        ),
      },
      {
        path: "audit",
        element: (
          <RequirePerm anyOf={["audit.read", "*"]}>
            <Audit />
          </RequirePerm>
        ),
      },
      {
        path: "users",
        element: (
          <RequirePerm anyOf={["rbac.user.read", "rbac.user.create", "rbac.user.update", "rbac.user.delete", "*"]}>
            <Users />
          </RequirePerm>
        ),
      },
      {
        path: "roles",
        element: (
          <RequirePerm anyOf={["rbac.role.read", "rbac.role.create", "rbac.role.update", "rbac.role.delete", "*"]}>
            <Roles />
          </RequirePerm>
        ),
      },
      {
        path: "registries",
        element: (
          <RequirePerm anyOf={["marketplace.registry.read", "marketplace.registry.write", "*"]}>
            <Registries />
          </RequirePerm>
        ),
      },
      {
        path: "catalogs",
        element: (
          <RequirePerm anyOf={["marketplace.catalog.read", "marketplace.catalog.write", "*"]}>
            <Catalogs />
          </RequirePerm>
        ),
      },
      {
        path: "authentication",
        element: (
          <RequirePerm anyOf={["auth.provider.read", "auth.provider.write", "*"]}>
            <Authentication />
          </RequirePerm>
        ),
      },
      {
        path: "settings",
        element: (
          <RequirePerm anyOf={["settings.read", "settings.update", "*"]}>
            <Settings />
          </RequirePerm>
        ),
      },
      { path: "profile", element: <Profile /> },
      // API tokens are self-service: any authenticated user manages their own.
      { path: "api-tokens", element: <ApiTokens /> },
      { path: "404", element: <NotFound /> },
    ],
  },
  { path: "*", element: <Navigate to="/404" replace /> },
]);
