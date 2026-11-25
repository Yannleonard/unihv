// ui/src/lib/hooks.ts
// TanStack Query hooks wrapping the API client + small shared lookups.
// Centralizes query keys and stale times so views stay declarative.

import { useMemo } from "react";
import { useQuery, useQueryClient, type UseQueryOptions } from "@tanstack/react-query";
import { api } from "./api";
import { useAuth } from "./auth";
import { engineState, kubernetesAvailable, type EngineState } from "./engine";
import { buildObjectNames, buildProviderNames, mergeInventory, type ObjectNames, type ProviderNames } from "./vmNames";
import type {
  AuthProvider,
  Backup,
  Capability,
  DashboardMetrics,
  GroupRoleMapping,
  K8sDeployment,
  K8sNode,
  HPAInfo,
  NamespaceInfo,
  ServiceInfoK8s,
  ConfigMapInfo,
  SecretInfo,
  EventInfo,
  IngressInfo,
  NodeMetricsResponse,
  PodMetricsResponse,
  PVInfo,
  PVCInfo,
  StorageClassInfo,
  HelmRepo,
  HelmChart,
  HelmRelease,
  HelmReleaseRevision,
  ProviderInfo,
  Registry,
  RemoteCatalog,
  RoleRecord,
  SettingsResponse,
  SwarmNode,
  SwarmService,
  SwarmSecretInfo,
  SwarmConfigInfo,
  Stack,
  StackDetail,
  Template,
  UserRecord,
  Workload,
  WorkloadDetail,
  Inventory,
  VM,
  VMDetail,
  VMProvider,
  ResourcePool,
  HvConn,
  StorageBackend,
  VMCapability,
  VMHost,
  VMSnapshot,
  GuestInfo,
  VMCluster,
  VMClusterTopology,
  VMMetricsResponse,
  VMNetwork,
  VMStorage,
  Volume,
  Listing,
  HealthzResponse,
  V2VProgress,
  ReplicationPolicyView,
  VMBackup,
  VMBackupPolicy,
  FinOpsSummary,
  RightsizingResponse,
  RateCard,
  InsightsFeed,
  AlarmDefinition,
  AlarmInstance,
  AlarmChannel,
} from "./types";

export const DEFAULT_HOST = "local";

export const qk = {
  healthz: ["healthz"] as const,
  providers: ["providers"] as const,
  hosts: ["hosts"] as const,
  host: (id: string) => ["host", id] as const,
  dashboardMetrics: (id: string) => ["dashboard", "metrics", id] as const,
  workloads: (host: string, params: Record<string, unknown>) =>
    ["workloads", host, params] as const,
  workload: (host: string, id: string) => ["workload", host, id] as const,
  images: (host: string) => ["images", host] as const,
  networks: (host: string) => ["networks", host] as const,
  volumes: (host: string) => ["volumes", host] as const,
  swarmServices: (host: string) => ["swarm", "services", host] as const,
  swarmTasks: (host: string) => ["swarm", "tasks", host] as const,
  swarmNodes: (host: string) => ["swarm", "nodes", host] as const,
  swarmSecrets: (host: string) => ["swarm", "secrets", host] as const,
  swarmConfigs: (host: string) => ["swarm", "configs", host] as const,
  k8sPods: (host: string, ns: string) => ["k8s", "pods", host, ns] as const,
  k8sDeployments: (host: string, ns: string) => ["k8s", "deployments", host, ns] as const,
  k8sNodes: (host: string) => ["k8s", "nodes", host] as const,
  k8sHPAs: (host: string, ns: string) => ["k8s", "hpas", host, ns] as const,
  k8sNamespaces: (host: string) => ["k8s", "namespaces", host] as const,
  k8sServices: (host: string, ns: string) => ["k8s", "services", host, ns] as const,
  k8sConfigMaps: (host: string, ns: string) => ["k8s", "configmaps", host, ns] as const,
  k8sSecrets: (host: string, ns: string) => ["k8s", "secrets", host, ns] as const,
  k8sEvents: (host: string, ns: string) => ["k8s", "events", host, ns] as const,
  k8sIngresses: (host: string, ns: string) => ["k8s", "ingresses", host, ns] as const,
  k8sNodeMetrics: (host: string) => ["k8s", "metrics", "nodes", host] as const,
  k8sPodMetrics: (host: string, ns: string) => ["k8s", "metrics", "pods", host, ns] as const,
  k8sPVs: (host: string) => ["k8s", "pvs", host] as const,
  k8sPVCs: (host: string, ns: string) => ["k8s", "pvcs", host, ns] as const,
  k8sStorageClasses: (host: string) => ["k8s", "storageclasses", host] as const,
  helmRepos: (host: string) => ["helm", "repos", host] as const,
  helmCharts: (host: string, q: string) => ["helm", "charts", host, q] as const,
  helmReleases: (host: string) => ["helm", "releases", host] as const,
  helmReleaseHistory: (host: string, ns: string, name: string) =>
    ["helm", "release", "history", host, ns, name] as const,
  helmReleaseValues: (host: string, ns: string, name: string) =>
    ["helm", "release", "values", host, ns, name] as const,
  users: ["users"] as const,
  roles: ["roles"] as const,
  permissions: ["permissions"] as const,
  settings: ["settings"] as const,
  templates: ["templates"] as const,
  stacks: (host: string) => ["stacks", host] as const,
  stack: (host: string, id: string) => ["stack", host, id] as const,
  backups: (host: string) => ["backups", host] as const,
  registries: ["registries"] as const,
  catalogs: ["catalogs"] as const,
  authProviders: ["authProviders"] as const,
  authProviderMappings: (id: string) => ["authProviderMappings", id] as const,
  inventory: ["inventory"] as const,
  vmProviders: ["vmProviders"] as const,
  hvConnections: ["hvConnections"] as const,
  storageBackends: ["storageBackends"] as const,
  vms: (pid: string) => ["vms", pid] as const,
  vm: (pid: string, id: string) => ["vm", pid, id] as const,
  vmSnapshots: (pid: string, id: string) => ["vm", "snapshots", pid, id] as const,
  vmGuest: (pid: string, id: string) => ["vm", "guest", pid, id] as const,
  vmMetrics: (pid: string, id: string) => ["vm", "metrics", pid, id] as const,
  vmClusters: (pid: string) => ["vm", "clusters", pid] as const,
  vmClusterTopology: (pid: string, cid: string) => ["vm", "topology", pid, cid] as const,
  vmNetworks: (pid: string) => ["vm", "networks", pid] as const,
  vmStorage: (pid: string) => ["vm", "storage", pid] as const,
  vmVolumes: (pid: string, sid: string) => ["vm", "volumes", pid, sid] as const,
  v2vJobs: ["v2v", "jobs"] as const,
  v2vJob: (id: string) => ["v2v", "job", id] as const,
  replicationPolicies: ["replication", "policies"] as const,
  replicationPolicy: (id: string) => ["replication", "policy", id] as const,
  vmPools: (providerId?: string) => ["vm-pools", providerId ?? "all"] as const,
  vmBackups: (vmId?: string) => ["vm-backups", vmId ?? "all"] as const,
  vmBackupPolicies: ["vm-backup-policies"] as const,
  finopsSummary: ["finops", "summary"] as const,
  finopsRightsizing: ["finops", "rightsizing"] as const,
  finopsRateCard: ["finops", "ratecard"] as const,
  insights: ["insights"] as const,
  alarmDefinitions: ["alarms", "definitions"] as const,
  alarmsActive: ["alarms", "active"] as const,
  alarmChannels: ["alarms", "channels"] as const,
};

const POLL = 8000; // background refresh cadence for live-ish lists

export function useProviders(opts?: Partial<UseQueryOptions<ProviderInfo[]>>) {
  return useQuery({
    queryKey: qk.providers,
    queryFn: () => api.providers(),
    staleTime: 60_000,
    ...opts,
  });
}

/** Build a lookup providerId -> capabilities, plus kind -> capabilities. */
export function useCapabilityLookup() {
  const { data } = useProviders();
  const byProvider = new Map<string, Capability[]>();
  const byKind = new Map<string, Capability[]>();
  for (const p of data ?? []) {
    byProvider.set(p.id, p.capabilities);
    byKind.set(p.kind, p.capabilities);
  }
  return {
    providers: data ?? [],
    capsForProvider: (id: string | undefined): Capability[] | undefined =>
      id ? byProvider.get(id) : undefined,
    capsForKind: (kind: string | undefined): Capability[] | undefined =>
      kind ? byKind.get(kind) : undefined,
  };
}

export function useHosts() {
  return useQuery({
    queryKey: qk.hosts,
    queryFn: () => api.hosts(),
    refetchInterval: POLL,
  });
}

/** Server build info (GET /healthz, public). Fetched once: it only changes on a
 *  server upgrade. Failures are silent — callers fall back to the UI's version. */
export function useHealthz() {
  return useQuery<HealthzResponse>({
    queryKey: qk.healthz,
    queryFn: () => api.healthz(),
    staleTime: 10 * 60_000,
    retry: false,
  });
}

export interface ContainerEngine {
  /** Engine state of the selected host (calm "not_connected" vs faulty "down"). */
  state: EngineState;
  /** A Kubernetes provider is registered on the server. */
  kubernetes: boolean;
  isLoading: boolean;
  /** Set when the host list itself could not be read. */
  error: unknown;
  refetch: () => void;
}

/** The container engine of a host (default: the local one) + whether Kubernetes
 *  is available. Shares the cached /hosts and /providers queries. */
export function useContainerEngine(hostId: string = DEFAULT_HOST): ContainerEngine {
  const hostsQ = useHosts();
  const providersQ = useProviders();
  const host = (hostsQ.data ?? []).find((h) => h.id === hostId);
  return {
    state: engineState(host),
    kubernetes: kubernetesAvailable(providersQ.data),
    isLoading: hostsQ.isLoading || providersQ.isLoading,
    error: hostsQ.data ? null : hostsQ.error ?? null,
    refetch: () => {
      void hostsQ.refetch();
      void providersQ.refetch();
    },
  };
}

export function useHost(hostId: string) {
  return useQuery({
    queryKey: qk.host(hostId),
    queryFn: () => api.host(hostId),
    refetchInterval: POLL,
  });
}

/** Aggregated BI-dashboard metrics for a host (live-ish; refetches every 5s). */
export function useDashboardMetrics(
  hostId: string,
  opts?: Partial<UseQueryOptions<DashboardMetrics>>,
) {
  return useQuery<DashboardMetrics>({
    queryKey: qk.dashboardMetrics(hostId),
    queryFn: () => api.dashboardMetrics(hostId),
    refetchInterval: 5000,
    ...opts,
  });
}

export function useWorkloads(
  hostId: string,
  params: { all?: boolean; kind?: string; group?: string; namespace?: string; labelSelector?: string } = {},
  opts?: Partial<UseQueryOptions<Workload[]>>,
) {
  return useQuery({
    queryKey: qk.workloads(hostId, params),
    queryFn: () => api.workloads(hostId, params),
    refetchInterval: POLL,
    ...opts,
  });
}

export function useWorkload(hostId: string, id: string, opts?: Partial<UseQueryOptions<WorkloadDetail>>) {
  return useQuery({
    queryKey: qk.workload(hostId, id),
    queryFn: () => api.workload(hostId, id),
    ...opts,
  });
}

export function useImages(hostId: string) {
  return useQuery({ queryKey: qk.images(hostId), queryFn: () => api.images(hostId), refetchInterval: POLL });
}
export function useNetworks(hostId: string) {
  return useQuery({ queryKey: qk.networks(hostId), queryFn: () => api.networks(hostId), refetchInterval: POLL });
}
export function useVolumes(hostId: string) {
  return useQuery({ queryKey: qk.volumes(hostId), queryFn: () => api.volumes(hostId), refetchInterval: POLL });
}
export function useBackups(hostId: string) {
  return useQuery<Backup[]>({ queryKey: qk.backups(hostId), queryFn: () => api.backups(hostId), refetchInterval: POLL });
}

export function useSwarmServices(hostId: string, enabled = true) {
  return useQuery<SwarmService[]>({
    queryKey: qk.swarmServices(hostId),
    queryFn: () => api.swarmServices(hostId),
    enabled,
    refetchInterval: POLL,
  });
}
export function useSwarmTasks(hostId: string, enabled = true) {
  return useQuery<Workload[]>({
    queryKey: qk.swarmTasks(hostId),
    queryFn: () => api.swarmTasks(hostId),
    enabled,
    refetchInterval: POLL,
  });
}
export function useSwarmNodes(hostId: string, enabled = true) {
  return useQuery<SwarmNode[]>({
    queryKey: qk.swarmNodes(hostId),
    queryFn: () => api.swarmNodes(hostId),
    enabled,
    refetchInterval: POLL,
  });
}
export function useSwarmSecrets(hostId: string, enabled = true) {
  return useQuery<SwarmSecretInfo[]>({
    queryKey: qk.swarmSecrets(hostId),
    queryFn: () => api.swarmSecrets(hostId),
    enabled,
    refetchInterval: POLL,
  });
}
export function useSwarmConfigs(hostId: string, enabled = true) {
  return useQuery<SwarmConfigInfo[]>({
    queryKey: qk.swarmConfigs(hostId),
    queryFn: () => api.swarmConfigs(hostId),
    enabled,
    refetchInterval: POLL,
  });
}

export function useK8sPods(hostId: string, namespace: string, enabled = true) {
  return useQuery<Workload[]>({
    queryKey: qk.k8sPods(hostId, namespace),
    queryFn: () => api.k8sPods(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sDeployments(hostId: string, namespace: string, enabled = true) {
  return useQuery<K8sDeployment[]>({
    queryKey: qk.k8sDeployments(hostId, namespace),
    queryFn: () => api.k8sDeployments(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sNodes(hostId: string, enabled = true) {
  return useQuery<K8sNode[]>({
    queryKey: qk.k8sNodes(hostId),
    queryFn: () => api.k8sNodes(hostId),
    enabled,
    refetchInterval: POLL,
  });
}

/* ----- Kubernetes autoscaling + core cluster objects (Wave 3) ----- */

export function useK8sHPAs(hostId: string, namespace: string, enabled = true) {
  return useQuery<HPAInfo[]>({
    queryKey: qk.k8sHPAs(hostId, namespace),
    queryFn: () => api.k8sHPAs(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sNamespaces(hostId: string, enabled = true) {
  return useQuery<NamespaceInfo[]>({
    queryKey: qk.k8sNamespaces(hostId),
    queryFn: () => api.k8sNamespaces(hostId),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sServices(hostId: string, namespace: string, enabled = true) {
  return useQuery<ServiceInfoK8s[]>({
    queryKey: qk.k8sServices(hostId, namespace),
    queryFn: () => api.k8sServices(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sConfigMaps(hostId: string, namespace: string, enabled = true) {
  return useQuery<ConfigMapInfo[]>({
    queryKey: qk.k8sConfigMaps(hostId, namespace),
    queryFn: () => api.k8sConfigMaps(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sSecrets(hostId: string, namespace: string, enabled = true) {
  return useQuery<SecretInfo[]>({
    queryKey: qk.k8sSecrets(hostId, namespace),
    queryFn: () => api.k8sSecrets(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sEvents(hostId: string, namespace: string, enabled = true) {
  return useQuery<EventInfo[]>({
    queryKey: qk.k8sEvents(hostId, namespace),
    queryFn: () => api.k8sEvents(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sIngresses(hostId: string, namespace: string, enabled = true) {
  return useQuery<IngressInfo[]>({
    queryKey: qk.k8sIngresses(hostId, namespace),
    queryFn: () => api.k8sIngresses(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}

/* ----- Kubernetes live metrics (metrics-server) ----- */
// Refetch a touch faster than the lists (usage is the volatile signal); the
// response carries available:false when metrics-server is not installed.

export function useK8sNodeMetrics(hostId: string, enabled = true) {
  return useQuery<NodeMetricsResponse>({
    queryKey: qk.k8sNodeMetrics(hostId),
    queryFn: () => api.k8sNodeMetrics(hostId),
    enabled,
    refetchInterval: 5000,
  });
}
export function useK8sPodMetrics(hostId: string, namespace: string, enabled = true) {
  return useQuery<PodMetricsResponse>({
    queryKey: qk.k8sPodMetrics(hostId, namespace),
    queryFn: () => api.k8sPodMetrics(hostId, namespace || undefined),
    enabled,
    refetchInterval: 5000,
  });
}

export function useK8sPVs(hostId: string, enabled = true) {
  return useQuery<PVInfo[]>({
    queryKey: qk.k8sPVs(hostId),
    queryFn: () => api.k8sPVs(hostId),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sPVCs(hostId: string, namespace: string, enabled = true) {
  return useQuery<PVCInfo[]>({
    queryKey: qk.k8sPVCs(hostId, namespace),
    queryFn: () => api.k8sPVCs(hostId, namespace || undefined),
    enabled,
    refetchInterval: POLL,
  });
}
export function useK8sStorageClasses(hostId: string, enabled = true) {
  return useQuery<StorageClassInfo[]>({
    queryKey: qk.k8sStorageClasses(hostId),
    queryFn: () => api.k8sStorageClasses(hostId),
    enabled,
    refetchInterval: POLL,
  });
}

/* ---- helm (chart repositories + release lifecycle) ---- */

export function useHelmRepos(hostId: string, enabled = true) {
  return useQuery<HelmRepo[]>({
    queryKey: qk.helmRepos(hostId),
    queryFn: () => api.helmRepos(hostId),
    enabled,
    refetchInterval: POLL,
  });
}

/** Chart search over cached repo indexes (empty query lists every chart). */
export function useHelmCharts(hostId: string, query: string, enabled = true) {
  return useQuery<HelmChart[]>({
    queryKey: qk.helmCharts(hostId, query),
    queryFn: () => api.helmCharts(hostId, query || undefined),
    enabled,
    staleTime: 30_000,
  });
}

export function useHelmReleases(hostId: string, enabled = true) {
  return useQuery<HelmRelease[]>({
    queryKey: qk.helmReleases(hostId),
    queryFn: () => api.helmReleases(hostId),
    enabled,
    refetchInterval: POLL,
  });
}

export function useHelmReleaseHistory(hostId: string, ns: string, name: string, enabled = true) {
  return useQuery<HelmReleaseRevision[]>({
    queryKey: qk.helmReleaseHistory(hostId, ns, name),
    queryFn: () => api.helmReleaseHistory(hostId, ns, name),
    enabled: enabled && !!ns && !!name,
  });
}

/** A release's user-supplied values (overrides only). Opaque object. */
export function useHelmReleaseValues(hostId: string, ns: string, name: string, enabled = true) {
  return useQuery<Record<string, unknown>>({
    queryKey: qk.helmReleaseValues(hostId, ns, name),
    queryFn: () => api.helmReleaseValues(hostId, ns, name),
    enabled: enabled && !!ns && !!name,
  });
}

export function useUsers() {
  return useQuery<UserRecord[]>({ queryKey: qk.users, queryFn: () => api.users() });
}
export function useRoles() {
  return useQuery<RoleRecord[]>({ queryKey: qk.roles, queryFn: () => api.roles() });
}
export function usePermissions() {
  return useQuery<string[]>({ queryKey: qk.permissions, queryFn: () => api.permissions(), staleTime: 300_000 });
}
export function useSettings() {
  return useQuery<SettingsResponse>({ queryKey: qk.settings, queryFn: () => api.settings() });
}

/** Marketplace catalog (built-in + custom templates), merged + source-tagged. */
export function useTemplates(opts?: Partial<UseQueryOptions<Template[]>>) {
  return useQuery<Template[]>({
    queryKey: qk.templates,
    queryFn: () => api.templates(),
    staleTime: 60_000,
    ...opts,
  });
}

/** Compose stacks registered for a host (list). */
export function useStacks(hostId: string, opts?: Partial<UseQueryOptions<Stack[]>>) {
  return useQuery<Stack[]>({
    queryKey: qk.stacks(hostId),
    queryFn: () => api.stacks(hostId),
    refetchInterval: POLL,
    ...opts,
  });
}

/** One stack plus its live containers (detail). */
export function useStackDetail(hostId: string, id: string, opts?: Partial<UseQueryOptions<StackDetail>>) {
  return useQuery<StackDetail>({
    queryKey: qk.stack(hostId, id),
    queryFn: () => api.stackDetail(hostId, id),
    ...opts,
  });
}

/** Image registry credentials (admin; secrets never present). */
export function useRegistries(opts?: Partial<UseQueryOptions<Registry[]>>) {
  return useQuery<Registry[]>({ queryKey: qk.registries, queryFn: () => api.registries(), ...opts });
}

/** Remote template catalog sources (admin). */
export function useCatalogs(opts?: Partial<UseQueryOptions<RemoteCatalog[]>>) {
  return useQuery<RemoteCatalog[]>({ queryKey: qk.catalogs, queryFn: () => api.catalogs(), ...opts });
}

/** External auth providers (admin, superuser; secrets never present). */
export function useAuthProviders(opts?: Partial<UseQueryOptions<AuthProvider[]>>) {
  return useQuery<AuthProvider[]>({
    queryKey: qk.authProviders,
    queryFn: () => api.authProvidersAdmin(),
    ...opts,
  });
}

/** A provider's group->role mappings (admin, superuser). */
export function useProviderMappings(providerId: string, opts?: Partial<UseQueryOptions<GroupRoleMapping[]>>) {
  return useQuery<GroupRoleMapping[]>({
    queryKey: qk.authProviderMappings(providerId),
    queryFn: () => api.authProviderMappings(providerId),
    ...opts,
  });
}

/* ===================== Virtual machines / hypervisors ===================== */

/** Unified single-pane inventory (VMs + containers aggregate). Live-ish. */
export function useInventory(opts?: Partial<UseQueryOptions<Inventory>>) {
  const queryClient = useQueryClient();
  return useQuery<Inventory>({
    queryKey: qk.inventory,
    // A provider that fails a read is dropped from the snapshot by the backend
    // (listed in `degraded`). Carry its last-known rows forward (flagged in
    // `staleProviders`) so one slow hypervisor does not make its VMs flicker.
    queryFn: async () =>
      mergeInventory(queryClient.getQueryData<Inventory>(qk.inventory), await api.listInventory()),
    refetchInterval: POLL,
    ...opts,
  });
}

/** Hypervisor providers + their capability lists. */
export function useVMProviders(opts?: Partial<UseQueryOptions<VMProvider[]>>) {
  return useQuery<VMProvider[]>({
    queryKey: qk.vmProviders,
    queryFn: () => api.vmProviders(),
    staleTime: 60_000,
    ...opts,
  });
}

/** Resource pools (Lot 5A) — persisted CPU/mem allocation groupings + live members. */
export function useVMPools(providerId?: string, opts?: Partial<UseQueryOptions<ResourcePool[]>>) {
  return useQuery<ResourcePool[]>({
    queryKey: qk.vmPools(providerId),
    queryFn: () => api.vmPools(providerId),
    refetchInterval: POLL,
    ...opts,
  });
}

/** Registered hypervisor connections (admin; secrets never present). Live-ish so
 *  the connect/register status settles in the list shortly after a create. */
export function useHvConnections(opts?: Partial<UseQueryOptions<HvConn[]>>) {
  return useQuery<HvConn[]>({
    queryKey: qk.hvConnections,
    queryFn: () => api.vmConnections(),
    refetchInterval: POLL,
    ...opts,
  });
}

/** Registered pluggable storage backends (admin; secrets never present). Live-ish
 *  so the connect/probe status settles in the list shortly after a create. */
export function useStorageBackends(opts?: Partial<UseQueryOptions<StorageBackend[]>>) {
  return useQuery<StorageBackend[]>({
    queryKey: qk.storageBackends,
    queryFn: () => api.storageBackends(),
    refetchInterval: POLL,
    ...opts,
  });
}

/** Build providerId -> capabilities for the VM domain (grey-out-before-click),
 *  plus the provider's human name. Names come from /vm/providers (`name`), else
 *  from the hypervisor connection with the same id, else the id. */
export function useVMCapabilityLookup() {
  const { data } = useVMProviders();
  // Same permission as /vm/providers (vm.read). Not polled here: names are stable.
  const { can } = useAuth();
  const { data: conns } = useHvConnections({ refetchInterval: false, staleTime: 60_000, enabled: can("vm.read") });
  return useMemo(() => {
    const byProvider = new Map<string, VMCapability[]>();
    for (const p of data ?? []) byProvider.set(p.id, p.capabilities);
    const names: ProviderNames = buildProviderNames(data, conns);
    return {
      providers: data ?? [],
      capsForProvider: (id: string | undefined): VMCapability[] | undefined =>
        id ? byProvider.get(id) : undefined,
      /** Connection name (falls back to the id only when unknown). */
      providerName: names.name,
      /** "name (Kind)". */
      providerLabel: names.label,
      providerKind: names.kind,
    };
  }, [data, conns]);
}

/** Resolve host / cluster / storage-pool / network ids to names (per provider)
 *  from the unified inventory. Unknown ids are returned unchanged. */
export function useVMObjectNames(): ObjectNames {
  const { data } = useInventory();
  return useMemo(
    () =>
      buildObjectNames({
        hosts: data?.hosts,
        clusters: data?.clusters,
        storage: data?.storage,
        networks: data?.networks,
        vms: data?.vms,
      }),
    [data?.hosts, data?.clusters, data?.storage, data?.networks, data?.vms],
  );
}

/** Hosts of one VM provider (pickers: create wizard, intra-hypervisor migrate). */
export function useVMHosts(pid: string, enabled = true) {
  return useQuery<VMHost[]>({
    queryKey: ["vm", "hosts", pid],
    queryFn: () => api.vmHosts(pid),
    enabled: enabled && !!pid,
    staleTime: 30_000,
  });
}

export function useVMs(pid: string, enabled = true, opts?: Partial<UseQueryOptions<VM[]>>) {
  return useQuery<VM[]>({
    queryKey: qk.vms(pid),
    queryFn: () => api.vms(pid),
    enabled: enabled && !!pid,
    refetchInterval: POLL,
    ...opts,
  });
}

export function useVM(pid: string, id: string, opts?: Partial<UseQueryOptions<VMDetail>>) {
  return useQuery<VMDetail>({
    queryKey: qk.vm(pid, id),
    queryFn: () => api.vm(pid, id),
    enabled: !!pid && !!id,
    ...opts,
  });
}

/** Flatten a Listing query: `data` stays the row array (as every caller
 *  expects) and `unavailableReason` carries the server's "cannot serve this list"
 *  explanation (X-UniHV-Unavailable) so a view shows it instead of "empty". */
function flattenListing<T, Q extends { data: Listing<T> | undefined }>(q: Q) {
  return { ...q, data: q.data?.items, unavailableReason: q.data?.unavailableReason };
}

export function useVMSnapshots(pid: string, id: string, enabled = true) {
  return flattenListing<VMSnapshot, ReturnType<typeof useQuery<Listing<VMSnapshot>>>>(
    useQuery<Listing<VMSnapshot>>({
      queryKey: qk.vmSnapshots(pid, id),
      queryFn: () => api.vmSnapshots(pid, id),
      enabled: enabled && !!pid && !!id,
    }),
  );
}

/** Guest-agent reported info (hostname / IPs / OS). The server always answers
 *  200: available:false (+ unavailableReason) or agentConnected:false are normal
 *  states the view explains. Polled gently so a freshly-booted agent surfaces
 *  without a manual refresh. */
export function useVMGuest(pid: string, id: string, enabled = true) {
  return useQuery<GuestInfo>({
    queryKey: qk.vmGuest(pid, id),
    queryFn: () => api.vmGuest(pid, id),
    enabled: enabled && !!pid && !!id,
    staleTime: 15_000,
    refetchInterval: 30_000,
  });
}

export function useVMMetrics(pid: string, id: string, enabled = true) {
  return useQuery<VMMetricsResponse>({
    queryKey: qk.vmMetrics(pid, id),
    queryFn: () => api.vmMetrics(pid, id),
    enabled: enabled && !!pid && !!id,
    refetchInterval: 10_000,
  });
}

export function useVMClusters(pid: string, enabled = true) {
  return flattenListing<VMCluster, ReturnType<typeof useQuery<Listing<VMCluster>>>>(
    useQuery<Listing<VMCluster>>({
      queryKey: qk.vmClusters(pid),
      queryFn: () => api.vmClusters(pid),
      enabled: enabled && !!pid,
      refetchInterval: POLL,
    }),
  );
}

export function useVMClusterTopology(pid: string, cid: string, enabled = true) {
  return useQuery<VMClusterTopology>({
    queryKey: qk.vmClusterTopology(pid, cid),
    queryFn: () => api.vmClusterTopology(pid, cid),
    enabled: enabled && !!pid && !!cid,
  });
}

/** Virtual networks exposed by one VM provider. */
export function useVMNetworks(pid: string, enabled = true) {
  return useQuery<VMNetwork[]>({
    queryKey: qk.vmNetworks(pid),
    queryFn: () => api.vmNetworks(pid),
    enabled: enabled && !!pid,
    refetchInterval: POLL,
  });
}

/** Storage pools / datastores exposed by one VM provider. */
export function useVMStorage(pid: string, enabled = true) {
  return useQuery<VMStorage[]>({
    queryKey: qk.vmStorage(pid),
    queryFn: () => api.vmStorage(pid),
    enabled: enabled && !!pid,
    refetchInterval: POLL,
  });
}

/** Volumes (disks + ISOs) inside one storage pool of a VM provider. */
export function useVMVolumes(pid: string, storageId: string, enabled = true) {
  return flattenListing<Volume, ReturnType<typeof useQuery<Listing<Volume>>>>(
    useQuery<Listing<Volume>>({
      queryKey: qk.vmVolumes(pid, storageId),
      queryFn: () => api.vmVolumes(pid, storageId),
      enabled: enabled && !!pid && !!storageId,
      refetchInterval: POLL,
    }),
  );
}

/** Recent V2V migration jobs (polled while the migration view is open). */
export function useV2VJobs(enabled = true, opts?: Partial<UseQueryOptions<V2VProgress[]>>) {
  return useQuery<V2VProgress[]>({
    queryKey: qk.v2vJobs,
    queryFn: () => api.v2vJobs(),
    enabled,
    refetchInterval: 4000,
    ...opts,
  });
}

/** Cross-hypervisor replication (DR) policies + their live state. Polled. */
export function useReplicationPolicies(
  enabled = true,
  opts?: Partial<UseQueryOptions<ReplicationPolicyView[]>>,
) {
  return useQuery<ReplicationPolicyView[]>({
    queryKey: qk.replicationPolicies,
    queryFn: () => api.replicationPolicies(),
    enabled,
    refetchInterval: 5000,
    ...opts,
  });
}

/** One replication policy with status + cycle history (polled while open). */
export function useReplicationPolicy(
  id: string,
  enabled = true,
  opts?: Partial<UseQueryOptions<ReplicationPolicyView>>,
) {
  return useQuery<ReplicationPolicyView>({
    queryKey: qk.replicationPolicy(id),
    queryFn: () => api.replicationPolicy(id),
    enabled: enabled && !!id,
    refetchInterval: 5000,
    ...opts,
  });
}

/* ===================== Scheduled VM backups (Lot 5B) ===================== */

/** VM backups (optionally filtered by vmId). Polled so pending -> completed
 *  settles in the list shortly after a "Back up now". */
export function useVMBackups(vmId?: string, opts?: Partial<UseQueryOptions<VMBackup[]>>) {
  return useQuery<VMBackup[]>({
    queryKey: qk.vmBackups(vmId),
    queryFn: () => api.vmBackups(vmId),
    refetchInterval: 5000,
    ...opts,
  });
}

/** Scheduled-backup policies + their last-run summary. Polled. */
export function useVMBackupPolicies(opts?: Partial<UseQueryOptions<VMBackupPolicy[]>>) {
  return useQuery<VMBackupPolicy[]>({
    queryKey: qk.vmBackupPolicies,
    queryFn: () => api.vmBackupPolicies(),
    refetchInterval: 5000,
    ...opts,
  });
}

/* ===================== FinOps + Insights ===================== */

/** Unified cost overview (totals, breakdowns, top spenders, savings). Live-ish. */
export function useFinOpsSummary(opts?: Partial<UseQueryOptions<FinOpsSummary>>) {
  return useQuery<FinOpsSummary>({
    queryKey: qk.finopsSummary,
    queryFn: () => api.finopsSummary(),
    refetchInterval: 30_000,
    staleTime: 15_000,
    ...opts,
  });
}

/** Rightsizing recommendations with projected savings. */
export function useFinOpsRightsizing(opts?: Partial<UseQueryOptions<RightsizingResponse>>) {
  return useQuery<RightsizingResponse>({
    queryKey: qk.finopsRightsizing,
    queryFn: () => api.finopsRightsizing(),
    refetchInterval: 30_000,
    staleTime: 15_000,
    ...opts,
  });
}

/** The current rate card (for the editor). */
export function useRateCard(opts?: Partial<UseQueryOptions<RateCard>>) {
  return useQuery<RateCard>({
    queryKey: qk.finopsRateCard,
    queryFn: () => api.finopsRateCard(),
    staleTime: 60_000,
    ...opts,
  });
}

/** The cross-domain insights feed. Live-ish. */
export function useInsights(opts?: Partial<UseQueryOptions<InsightsFeed>>) {
  return useQuery<InsightsFeed>({
    queryKey: qk.insights,
    queryFn: () => api.insights(),
    refetchInterval: 30_000,
    staleTime: 15_000,
    ...opts,
  });
}

/* ===================== Alarms (threshold rules + notifications) ===================== */

/** All alarm definitions (user rules). */
export function useAlarmDefinitions(opts?: Partial<UseQueryOptions<AlarmDefinition[]>>) {
  return useQuery<AlarmDefinition[]>({
    queryKey: qk.alarmDefinitions,
    queryFn: () => api.alarmDefinitions(),
    ...opts,
  });
}

/** Currently-firing alarm instances. Polled (the engine ticks server-side). */
export function useActiveAlarms(
  enabled = true,
  opts?: Partial<UseQueryOptions<AlarmInstance[]>>,
) {
  return useQuery<AlarmInstance[]>({
    queryKey: qk.alarmsActive,
    queryFn: () => api.alarmsActive(),
    enabled,
    refetchInterval: 15_000,
    staleTime: 5_000,
    ...opts,
  });
}

/** Notification channels. */
export function useAlarmChannels(opts?: Partial<UseQueryOptions<AlarmChannel[]>>) {
  return useQuery<AlarmChannel[]>({
    queryKey: qk.alarmChannels,
    queryFn: () => api.alarmChannels(),
    ...opts,
  });
}
