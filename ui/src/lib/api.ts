// ui/src/lib/api.ts
// Typed fetch wrapper for the Castor REST contract.
// - credentials: 'include' (session cookie castor_session is HttpOnly).
// - mutations (POST/PUT/PATCH/DELETE) send X-Castor-CSRF: <csrfToken>.
// - 401 unauthenticated → redirect to /login (unless already on an auth page).
// - 409 bootstrap_required → redirect to /bootstrap.
// All response/body field names match the locked contract verbatim.

import type {
  ActionResult,
  ApiErrorEnvelope,
  AuditPage,
  AuditQuery,
  AuthProvider,
  AuthProviderInput,
  Backup,
  BootstrapResponse,
  BootstrapStatus,
  BuilderRequest,
  BuilderResponse,
  CreateGroupRoleMappingInput,
  CreateStackRequest,
  CreateBackupRequest,
  DashboardMetrics,
  DeployRequest,
  DeployResponse,
  DockerImage,
  DockerNetwork,
  DockerVolume,
  GroupRoleMapping,
  HealthzResponse,
  HostDetail,
  HostSummaryEntry,
  K8sApplyInput,
  K8sApplyResponse,
  K8sDeployment,
  K8sNode,
  K8sScaleInput,
  K8sSetResourcesInput,
  HPAInfo,
  HPACreateRequest,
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
  PVCCreateRequest,
  StorageClassInfo,
  HelmRepo,
  HelmChart,
  HelmRelease,
  HelmReleaseRevision,
  HelmRepoRequest,
  HelmInstallRequest,
  HelmUpgradeRequest,
  HelmRollbackRequest,
  LoginResponse,
  MeResponse,
  TotpVerifyResponse,
  RoleBindingRecord,
  SessionUser,
  CatalogInput,
  ProviderInfo,
  ProviderTestResult,
  PublicAuthProvider,
  Registry,
  RegistryInput,
  RegistryTestResult,
  RemoteCatalog,
  RemoteTemplate,
  RestoreBackupRequest,
  RoleRecord,
  SettingsPatch,
  SettingsResponse,
  Stack,
  StackDetail,
  StackValidateResponse,
  StatSample,
  SwarmNode,
  SwarmScaleInput,
  SwarmService,
  SwarmServiceCreateInput,
  SwarmServiceUpdateInput,
  SwarmSecretInfo,
  SwarmSecretCreateInput,
  SwarmConfigInfo,
  SwarmConfigDetail,
  SwarmConfigCreateInput,
  Template,
  TemplateWriteRequest,
  TotpConfirmResponse,
  TotpEnrollResponse,
  UserRecord,
  ValidateStackRequest,
  Workload,
  WorkloadDetail,
  Inventory,
  VM,
  VMDetail,
  VMProvider,
  HvConn,
  HvConnInput,
  StorageBackend,
  StorageBackendInput,
  VMSnapshot,
  VMHost,
  VMCluster,
  VMClusterTopology,
  VMStorage,
  VMNetwork,
  VMMetricsResponse,
  VMTask,
  VMSnapshotCreateRequest,
  VMCloneRequest,
  VMMigrateRequest,
  VMReconfigureRequest,
  VMDiskResizeRequest,
  ResourceSpec,
  DiskQoS,
  VMStorageMigrateRequest,
  ResourcePool,
  ResourcePoolInput,
  GuestInfo,
  VMSpec,
  VMSpecDisk,
  VMSpecNic,
  VMNetworkCreateRequest,
  Volume,
  VolumeCreateRequest,
  Listing,
  LogsResponse,
  ConsoleEndpoint,
  VMPowerOp,
  V2VRequest,
  V2VPreflightResult,
  V2VMigrateResponse,
  V2VProgress,
  ReplicationPolicyInput,
  ReplicationPolicyView,
  ReplicationCycle,
  ReplicationState,
  VMBackup,
  VMBackupRunInput,
  VMBackupRestoreInput,
  VMBackupPolicy,
  VMBackupPolicyInput,
  FinOpsSummary,
  RightsizingResponse,
  RateCard,
  InsightsFeed,
  AlarmDefinition,
  AlarmDefinitionInput,
  AlarmInstance,
  AlarmChannel,
  AlarmChannelInput,
  VMBulkRequest,
  VMBulkResponse,
  ApiTokenRecord,
  ApiTokenCreateRequest,
  ApiTokenCreateResponse,
} from "./types";

export const API_BASE = "/api/v1";

/** ApiError carries the parsed error envelope plus HTTP status. */
export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly requestId: string;
  constructor(status: number, code: string, message: string, requestId: string) {
    super(message || code || `HTTP ${status}`);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
    this.requestId = requestId;
  }
}

// --- CSRF token store (the value comes from GET /auth/me / login response) ---
let csrfToken = "";
export function setCsrfToken(token: string): void {
  csrfToken = token || "";
}
export function getCsrfToken(): string {
  return csrfToken;
}

const MUTATING = new Set(["POST", "PUT", "PATCH", "DELETE"]);

// --- mutation listeners ---
// Every successful mutating request is audited server-side, i.e. it produces a
// row of the Recent Tasks bar. Listeners (that bar) are told so they can refresh
// right away instead of waiting for their next poll.
const mutationListeners = new Set<() => void>();
/** Subscribe to "a mutating request just succeeded". Returns the unsubscribe. */
export function onMutation(cb: () => void): () => void {
  mutationListeners.add(cb);
  return () => {
    mutationListeners.delete(cb);
  };
}
function notifyMutation(): void {
  for (const cb of Array.from(mutationListeners)) {
    try {
      cb();
    } catch {
      /* a listener must never break a request */
    }
  }
}

function isAuthRoute(): boolean {
  const p = window.location.pathname;
  return p.startsWith("/login") || p.startsWith("/bootstrap") || p.startsWith("/totp");
}

function redirect(to: string): void {
  if (window.location.pathname !== to) {
    window.location.assign(to);
  }
}

interface RequestOpts {
  method?: string;
  body?: unknown;
  // when true, do NOT auto-redirect on 401/409 (used by bootstrap/login probes)
  noAuthRedirect?: boolean;
  signal?: AbortSignal;
  // override Accept (e.g. text/plain for raw logs)
  accept?: string;
  rawText?: boolean;
  // out-param: filled with selected response headers of a successful response.
  meta?: { unavailableReason?: string };
}

// Response header set on list reads the provider cannot serve (the body is []).
export const UNAVAILABLE_HEADER = "X-UniHV-Unavailable";

async function request<T>(path: string, opts: RequestOpts = {}): Promise<T> {
  const method = (opts.method || "GET").toUpperCase();
  const headers: Record<string, string> = {
    Accept: opts.accept || "application/json",
  };

  let bodyInit: BodyInit | undefined;
  if (opts.body !== undefined && opts.body !== null) {
    headers["Content-Type"] = "application/json";
    bodyInit = JSON.stringify(opts.body);
  }

  if (MUTATING.has(method)) {
    headers["X-Castor-CSRF"] = csrfToken;
  }

  let res: Response;
  try {
    res = await fetch(`${API_BASE}${path}`, {
      method,
      headers,
      body: bodyInit,
      credentials: "include",
      signal: opts.signal,
      cache: "no-store",
    });
  } catch (err) {
    if ((err as DOMException)?.name === "AbortError") throw err;
    throw new ApiError(0, "network_error", "Network request failed.", "");
  }

  if (res.ok && MUTATING.has(method)) notifyMutation();

  // 204 No Content
  if (res.status === 204) {
    return undefined as unknown as T;
  }

  const contentType = res.headers.get("content-type") || "";

  if (res.ok) {
    if (opts.meta) {
      const reason = (res.headers.get(UNAVAILABLE_HEADER) || "").trim();
      if (reason) opts.meta.unavailableReason = reason;
    }
    if (opts.rawText || (!contentType.includes("application/json"))) {
      return (await res.text()) as unknown as T;
    }
    return (await res.json()) as T;
  }

  // ---- error path ----
  let code = `http_${res.status}`;
  let message = res.statusText || "Request failed";
  let requestId = res.headers.get("x-request-id") || "";

  if (contentType.includes("application/json")) {
    try {
      const env = (await res.json()) as ApiErrorEnvelope;
      if (env?.error) {
        code = env.error.code || code;
        message = env.error.message || message;
        requestId = env.error.requestId || requestId;
      }
    } catch {
      /* keep defaults */
    }
  }

  if (!opts.noAuthRedirect) {
    if (res.status === 401 && !isAuthRoute()) {
      redirect("/login");
    } else if (res.status === 409 && code === "bootstrap_required" && !isAuthRoute()) {
      redirect("/bootstrap");
    }
  }

  throw new ApiError(res.status, code, message, requestId);
}

// Convenience verb helpers.
const get = <T>(p: string, o?: RequestOpts) => request<T>(p, { ...o, method: "GET" });
const post = <T>(p: string, body?: unknown, o?: RequestOpts) =>
  request<T>(p, { ...o, method: "POST", body });
const patch = <T>(p: string, body?: unknown, o?: RequestOpts) =>
  request<T>(p, { ...o, method: "PATCH", body });
const put = <T>(p: string, body?: unknown, o?: RequestOpts) =>
  request<T>(p, { ...o, method: "PUT", body });
const del = <T>(p: string, o?: RequestOpts) => request<T>(p, { ...o, method: "DELETE" });

// Hypervisor mutations answer 2xx with a Task. A task that already FAILED (or was
// cancelled) is a failed mutation: raise it as an ApiError (code "task_failed",
// status 0) so every caller's error path reports it instead of a false success.
function rejectFailedTask<T>(t: T): T {
  const task = t as unknown as VMTask | undefined | null;
  if (task && typeof task === "object") {
    const state = String(task.state ?? "").toLowerCase();
    if (state === "failed" || state === "error" || state === "cancelled") {
      throw new ApiError(0, "task_failed", task.error || task.message || `The hypervisor task ${state}.`, "");
    }
  }
  return t;
}
// A list read that may be answered "200 [] + X-UniHV-Unavailable: <reason>".
// Returns the rows together with that reason so a view can say WHY the list is
// empty instead of showing a bare empty table.
async function getListing<T>(p: string): Promise<Listing<T>> {
  const meta: { unavailableReason?: string } = {};
  const body = await request<T[] | null>(p, { method: "GET", meta });
  return toListing(body, meta.unavailableReason);
}

/** Normalize a list body + unavailable reason into a Listing (pure). */
export function toListing<T>(body: T[] | null | undefined, reason?: string | null): Listing<T> {
  const items = Array.isArray(body) ? body : [];
  const r = (reason ?? "").trim();
  return r ? { items, unavailableReason: r } : { items };
}

const postTask = (p: string, body?: unknown) => post<VMTask>(p, body).then(rejectFailedTask);
const delTask = (p: string) => del<VMTask>(p).then(rejectFailedTask);

function qs(params: Record<string, unknown>): string {
  const u = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === null || v === "") continue;
    u.set(k, String(v));
  }
  const s = u.toString();
  return s ? `?${s}` : "";
}

// Workload ids may contain '/', encode the final path segment. A literal ':' is
// kept as-is: it is legal in a path segment (RFC 3986 pchar) and the backend
// router matches the raw segment, so "OpaqueRef%3A…" (every Xen object id) was
// answered 404 while "OpaqueRef:…" resolves.
export const encodePathSegment = (id: string) => encodeURIComponent(id).replace(/%3A/gi, ":");
const encId = encodePathSegment;

// Parse a "filename=..." out of a Content-Disposition header (best effort).
function filenameFromDisposition(header: string | null, fallback: string): string {
  if (!header) return fallback;
  const m = /filename\*?=(?:UTF-8'')?"?([^";]+)"?/i.exec(header);
  return m?.[1] ? decodeURIComponent(m[1]) : fallback;
}

// downloadFile fetches an attachment endpoint with the session cookie, then
// triggers a browser save via a transient object-URL anchor. Used for binary
// responses (e.g. backup archives) that bypass the JSON request() path. On a
// non-2xx it parses the JSON error envelope and throws an ApiError so callers
// can toast it.
async function downloadFile(path: string, fallbackName: string): Promise<void> {
  let res: Response;
  try {
    res = await fetch(`${API_BASE}${path}`, {
      method: "GET",
      headers: { Accept: "application/gzip, application/octet-stream" },
      credentials: "include",
      cache: "no-store",
    });
  } catch (err) {
    if ((err as DOMException)?.name === "AbortError") throw err;
    throw new ApiError(0, "network_error", "Network request failed.", "");
  }

  if (!res.ok) {
    let code = `http_${res.status}`;
    let message = res.statusText || "Download failed";
    let requestId = res.headers.get("x-request-id") || "";
    if ((res.headers.get("content-type") || "").includes("application/json")) {
      try {
        const env = (await res.json()) as ApiErrorEnvelope;
        if (env?.error) {
          code = env.error.code || code;
          message = env.error.message || message;
          requestId = env.error.requestId || requestId;
        }
      } catch {
        /* keep defaults */
      }
    }
    if (res.status === 401 && !isAuthRoute()) redirect("/login");
    throw new ApiError(res.status, code, message, requestId);
  }

  const blob = await res.blob();
  const name = filenameFromDisposition(res.headers.get("content-disposition"), fallbackName);
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  // Revoke after the click has a chance to start the download.
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

// uploadIso PUTs/POSTs a raw binary body (an ISO image) with the session cookie
// + CSRF header, reporting upload progress through onProgress. It uses
// XMLHttpRequest (fetch cannot report request-upload progress) and parses a JSON
// error envelope into an ApiError on a non-2xx, mirroring request()/downloadFile.
function uploadIso(
  path: string,
  file: File | Blob,
  onProgress?: (fraction: number) => void,
): Promise<Volume> {
  return new Promise<Volume>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `${API_BASE}${path}`, true);
    xhr.withCredentials = true;
    xhr.responseType = "text";
    xhr.setRequestHeader("Accept", "application/json");
    xhr.setRequestHeader("Content-Type", "application/octet-stream");
    xhr.setRequestHeader("X-Castor-CSRF", csrfToken);

    if (onProgress && xhr.upload) {
      xhr.upload.onprogress = (e) => {
        if (e.lengthComputable) onProgress(e.total > 0 ? e.loaded / e.total : 0);
      };
    }

    xhr.onerror = () => reject(new ApiError(0, "network_error", "Network request failed.", ""));
    xhr.onload = () => {
      const status = xhr.status;
      const requestId = xhr.getResponseHeader("x-request-id") || "";
      const text = xhr.responseText || "";
      if (status >= 200 && status < 300) {
        try {
          resolve(text ? (JSON.parse(text) as Volume) : ({} as Volume));
        } catch {
          reject(new ApiError(status, "bad_response", "Malformed upload response.", requestId));
        }
        return;
      }
      let code = `http_${status}`;
      let message = xhr.statusText || "Upload failed";
      let reqId = requestId;
      try {
        const env = JSON.parse(text) as ApiErrorEnvelope;
        if (env?.error) {
          code = env.error.code || code;
          message = env.error.message || message;
          reqId = env.error.requestId || reqId;
        }
      } catch {
        /* keep defaults */
      }
      if (status === 401 && !isAuthRoute()) redirect("/login");
      reject(new ApiError(status, code, message, reqId));
    };

    xhr.send(file);
  });
}

/* ============================ API surface ============================ */

export const api = {
  raw: request,
  setCsrfToken,
  getCsrfToken,

  /* ---- public ---- */
  healthz: () => get<HealthzResponse>("/healthz", { noAuthRedirect: true }),
  bootstrapStatus: () => get<BootstrapStatus>("/bootstrap/status", { noAuthRedirect: true }),
  bootstrap: (body: { username: string; password: string; email?: string; bootstrapToken?: string }) =>
    post<BootstrapResponse>("/bootstrap", body, { noAuthRedirect: true }),

  /* ---- auth ---- */
  login: (body: { username: string; password: string }) =>
    post<LoginResponse>("/auth/login", body, { noAuthRedirect: true }),
  // LDAP/LDAPS directory login (PUBLIC). Returns the SAME shape as local login
  // (requiresTotp is always false for external identities). `provider` is the
  // provider id; omit it when a single LDAP provider is configured.
  ldapLogin: (body: { username: string; password: string; provider?: string }) =>
    post<LoginResponse>("/auth/ldap/login", body, { noAuthRedirect: true }),
  logout: () => post<void>("/auth/logout"),
  me: (o?: RequestOpts) => get<MeResponse>("/auth/me", o),
  totpVerify: (code: string) => post<TotpVerifyResponse>("/auth/totp/verify", { code }, { noAuthRedirect: true }),
  totpEnroll: () => post<TotpEnrollResponse>("/auth/totp/enroll"),
  // The three calls below answer 401 for a WRONG code / password on a perfectly
  // valid session: never bounce the user to /login for it (noAuthRedirect) — the
  // view shows the server message instead.
  totpConfirm: (code: string) =>
    post<TotpConfirmResponse>("/auth/totp/confirm", { code }, { noAuthRedirect: true }),
  totpDisable: (password: string) => post<void>("/auth/totp/disable", { password }, { noAuthRedirect: true }),
  changePassword: (currentPassword: string, newPassword: string) =>
    post<void>("/auth/password", { currentPassword, newPassword }, { noAuthRedirect: true }),

  /* ---- enterprise SSO: enabled providers for the login screen (PUBLIC) ---- */
  // Lists ENABLED external providers ({id,name,kind}) so the login page can
  // render "Sign in with <name>" / a directory form. Pre-auth, never errors on
  // 401; returns [] when none are configured.
  authProviders: () => get<PublicAuthProvider[]>("/auth/providers", { noAuthRedirect: true }),

  /* ---- providers / hosts ---- */
  providers: () => get<ProviderInfo[]>("/providers"),
  hosts: () => get<HostSummaryEntry[]>("/hosts"),
  host: (hostId: string) => get<HostDetail>(`/hosts/${encId(hostId)}`),
  // Aggregated BI-dashboard metrics for a host (snapshot counts + a bounded live
  // CPU/RAM sample of running containers).
  dashboardMetrics: (hostId: string) =>
    get<DashboardMetrics>(`/hosts/${encId(hostId)}/dashboard/metrics`),

  /* ---- workloads ---- */
  workloads: (
    hostId: string,
    params: { all?: boolean; kind?: string; group?: string; namespace?: string; labelSelector?: string } = {},
  ) => get<Workload[]>(`/hosts/${encId(hostId)}/workloads${qs(params)}`),
  workload: (hostId: string, id: string) =>
    get<WorkloadDetail>(`/hosts/${encId(hostId)}/workloads/${encId(id)}`),
  workloadStart: (hostId: string, id: string) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/workloads/${encId(id)}/start`),
  workloadStop: (hostId: string, id: string, timeoutSeconds?: number) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/workloads/${encId(id)}/stop`, { timeoutSeconds }),
  workloadRestart: (hostId: string, id: string, timeoutSeconds?: number) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/workloads/${encId(id)}/restart`, { timeoutSeconds }),
  workloadRemove: (
    hostId: string,
    id: string,
    opts: { force?: boolean; volumes?: boolean; confirm?: boolean; reason?: string } = {},
  ) => {
    const { force, volumes, confirm, reason } = opts;
    const body = confirm ? { confirm, reason } : undefined;
    return request<ActionResult | void>(
      `/hosts/${encId(hostId)}/workloads/${encId(id)}${qs({ force, volumes })}`,
      { method: "DELETE", body },
    );
  },

  /* ---- logs / stats (one-shot REST) ---- */
  logsOnce: (
    hostId: string,
    id: string,
    params: { tail?: number; since?: string; timestamps?: boolean; container?: string } = {},
  ) =>
    // The server always answers JSON: {"lines":[{stream,line,ts?}]}.
    get<LogsResponse>(`/hosts/${encId(hostId)}/workloads/${encId(id)}/logs${qs({ ...params, follow: false })}`),
  statsOnce: (hostId: string, id: string) =>
    get<StatSample>(`/hosts/${encId(hostId)}/workloads/${encId(id)}/stats`),

  /* ---- docker resources ---- */
  images: (hostId: string) => get<DockerImage[]>(`/hosts/${encId(hostId)}/images`),
  imagePull: (hostId: string, ref: string) =>
    post<{ ok?: boolean }>(`/hosts/${encId(hostId)}/images/pull`, { ref }),
  imageDelete: (hostId: string, id: string, force = false) =>
    del<void>(`/hosts/${encId(hostId)}/images/${encId(id)}${qs({ force })}`),
  networks: (hostId: string) => get<DockerNetwork[]>(`/hosts/${encId(hostId)}/networks`),
  networkDelete: (hostId: string, id: string) =>
    del<void>(`/hosts/${encId(hostId)}/networks/${encId(id)}`),
  volumes: (hostId: string) => get<DockerVolume[]>(`/hosts/${encId(hostId)}/volumes`),
  volumeRemove: (hostId: string, name: string) =>
    del<void>(`/hosts/${encId(hostId)}/volumes/${encId(name)}`),

  /* ---- backups (volume tar archives) ---- */
  backups: (hostId: string) => get<Backup[]>(`/hosts/${encId(hostId)}/backups`),
  backupCreate: (hostId: string, body: CreateBackupRequest) =>
    post<Backup>(`/hosts/${encId(hostId)}/backups`, { kind: "volume", ...body }),
  backupRestore: (hostId: string, id: string, body: RestoreBackupRequest = {}) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/backups/${encId(id)}/restore`, body),
  backupDelete: (hostId: string, id: string) =>
    del<void>(`/hosts/${encId(hostId)}/backups/${encId(id)}`),
  // Streams the archive to a browser download (cookie-authenticated fetch → blob).
  backupDownload: (hostId: string, id: string, fallbackName: string) =>
    downloadFile(`/hosts/${encId(hostId)}/backups/${encId(id)}/download`, fallbackName),

  /* ---- marketplace: app templates + one-click deploy ---- */
  templates: () => get<Template[]>("/templates"),
  templateCreate: (body: TemplateWriteRequest) => post<Template>("/templates", body),
  templateUpdate: (id: string, body: TemplateWriteRequest) => put<Template>(`/templates/${encId(id)}`, body),
  templateDelete: (id: string) => del<void>(`/templates/${encId(id)}`),
  templateDeploy: (hostId: string, body: DeployRequest) =>
    post<DeployResponse>(`/hosts/${encId(hostId)}/templates/deploy`, body),

  /* ---- marketplace config: image registries (admin) ---- */
  registries: () => get<Registry[]>("/registries"),
  registryCreate: (body: RegistryInput) => post<Registry>("/registries", body),
  registryUpdate: (id: string, body: RegistryInput) => put<Registry>(`/registries/${encId(id)}`, body),
  registryDelete: (id: string) => del<void>(`/registries/${encId(id)}`),
  registryTest: (id: string) => post<RegistryTestResult>(`/registries/${encId(id)}/test`),

  /* ---- marketplace config: remote template catalogs (admin) ---- */
  catalogs: () => get<RemoteCatalog[]>("/catalogs"),
  catalogCreate: (body: CatalogInput) => post<RemoteCatalog>("/catalogs", body),
  catalogUpdate: (id: string, body: CatalogInput) => put<RemoteCatalog>(`/catalogs/${encId(id)}`, body),
  catalogDelete: (id: string) => del<void>(`/catalogs/${encId(id)}`),
  catalogRefresh: (id: string) => post<RemoteCatalog>(`/catalogs/${encId(id)}/refresh`),
  catalogTemplates: (id: string) => get<RemoteTemplate[]>(`/catalogs/${encId(id)}/templates`),

  /* ---- enterprise SSO config: auth providers (admin, superuser) ---- */
  // CRUD over LDAP/OIDC providers. Secrets are sealed server-side on write and
  // never returned (only hasBindPassword / hasClientSecret). The /test probe runs
  // a live connect+bind (LDAP) or discovery (OIDC) and reports ok:false on a
  // config problem rather than throwing.
  authProvidersAdmin: () => get<AuthProvider[]>("/admin/auth/providers"),
  authProvider: (id: string) => get<AuthProvider>(`/admin/auth/providers/${encId(id)}`),
  authProviderCreate: (body: AuthProviderInput) => post<AuthProvider>("/admin/auth/providers", body),
  authProviderUpdate: (id: string, body: AuthProviderInput) =>
    put<AuthProvider>(`/admin/auth/providers/${encId(id)}`, body),
  authProviderDelete: (id: string) => del<void>(`/admin/auth/providers/${encId(id)}`),
  authProviderTest: (id: string) => post<ProviderTestResult>(`/admin/auth/providers/${encId(id)}/test`),

  /* ---- enterprise SSO config: group -> role mappings (admin, superuser) ---- */
  authProviderMappings: (id: string) =>
    get<GroupRoleMapping[]>(`/admin/auth/providers/${encId(id)}/mappings`),
  authProviderMappingCreate: (id: string, body: CreateGroupRoleMappingInput) =>
    post<GroupRoleMapping>(`/admin/auth/providers/${encId(id)}/mappings`, body),
  authProviderMappingDelete: (id: string, mappingId: string) =>
    del<void>(`/admin/auth/providers/${encId(id)}/mappings/${encId(mappingId)}`),

  /* ---- swarm (read + gated service/node lifecycle) ---- */
  swarmServices: (hostId: string) => get<SwarmService[]>(`/hosts/${encId(hostId)}/swarm/services`),
  swarmTasks: (hostId: string) => get<Workload[]>(`/hosts/${encId(hostId)}/swarm/tasks`),
  swarmNodes: (hostId: string) => get<SwarmNode[]>(`/hosts/${encId(hostId)}/swarm/nodes`),
  // Create returns {ok, id}; the remaining writes return a {ok:true} envelope.
  swarmServiceCreate: (hostId: string, body: SwarmServiceCreateInput) =>
    post<{ ok: boolean; id: string }>(`/hosts/${encId(hostId)}/swarm/services`, body),
  swarmServiceScale: (hostId: string, id: string, body: SwarmScaleInput) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/services/${encId(id)}/scale`, body),
  swarmServiceUpdate: (hostId: string, id: string, body: SwarmServiceUpdateInput) =>
    put<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/services/${encId(id)}`, body),
  swarmServiceRestart: (hostId: string, id: string) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/services/${encId(id)}/restart`),
  swarmServiceRemove: (hostId: string, id: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/services/${encId(id)}`),
  swarmNodeAvailability: (hostId: string, id: string, availability: "active" | "pause" | "drain") =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/nodes/${encId(id)}/availability`, { availability }),

  /* ---- swarm secrets & configs (read metadata / write = create+delete) ---- */
  // SECURITY: secrets list returns id/name/timestamps only (values are write-only).
  swarmSecrets: (hostId: string) => get<SwarmSecretInfo[]>(`/hosts/${encId(hostId)}/swarm/secrets`),
  swarmSecretCreate: (hostId: string, body: SwarmSecretCreateInput) =>
    post<{ ok: boolean; id: string }>(`/hosts/${encId(hostId)}/swarm/secrets`, body),
  swarmSecretRemove: (hostId: string, id: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/secrets/${encId(id)}`),
  // Configs list = metadata; a single config GET also returns its (non-secret) data.
  swarmConfigs: (hostId: string) => get<SwarmConfigInfo[]>(`/hosts/${encId(hostId)}/swarm/configs`),
  swarmConfig: (hostId: string, id: string) =>
    get<SwarmConfigDetail>(`/hosts/${encId(hostId)}/swarm/configs/${encId(id)}`),
  swarmConfigCreate: (hostId: string, body: SwarmConfigCreateInput) =>
    post<{ ok: boolean; id: string }>(`/hosts/${encId(hostId)}/swarm/configs`, body),
  swarmConfigRemove: (hostId: string, id: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/swarm/configs/${encId(id)}`),

  /* ---- kubernetes (read + gated deployment/pod/manifest writes) ---- */
  k8sPods: (hostId: string, namespace?: string) =>
    get<Workload[]>(`/hosts/${encId(hostId)}/k8s/pods${qs({ namespace })}`),
  k8sDeployments: (hostId: string, namespace?: string) =>
    get<K8sDeployment[]>(`/hosts/${encId(hostId)}/k8s/deployments${qs({ namespace })}`),
  k8sNodes: (hostId: string) => get<K8sNode[]>(`/hosts/${encId(hostId)}/k8s/nodes`),
  // {ns}/{name} are distinct path segments (a Deployment/Pod name is a DNS label).
  k8sScaleDeployment: (hostId: string, ns: string, name: string, body: K8sScaleInput) =>
    post<ActionResult | void>(
      `/hosts/${encId(hostId)}/k8s/deployments/${encId(ns)}/${encId(name)}/scale`,
      body,
    ),
  k8sRestartDeployment: (hostId: string, ns: string, name: string) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/deployments/${encId(ns)}/${encId(name)}/restart`),
  k8sSetDeploymentResources: (hostId: string, ns: string, name: string, body: K8sSetResourcesInput) =>
    post<ActionResult | void>(
      `/hosts/${encId(hostId)}/k8s/deployments/${encId(ns)}/${encId(name)}/resources`,
      body,
    ),
  k8sDeleteDeployment: (hostId: string, ns: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/deployments/${encId(ns)}/${encId(name)}`),
  k8sDeletePod: (hostId: string, ns: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/pods/${encId(ns)}/${encId(name)}`),
  k8sApply: (hostId: string, body: K8sApplyInput) =>
    post<K8sApplyResponse>(`/hosts/${encId(hostId)}/k8s/apply`, body),

  /* ---- kubernetes autoscaling + core cluster objects (Wave 3) ---- */
  // HPAs (list optionally by namespace; create scopes the target ns via the
  // ?namespace= query, matching the read filter).
  k8sHPAs: (hostId: string, namespace?: string) =>
    get<HPAInfo[]>(`/hosts/${encId(hostId)}/k8s/hpas${qs({ namespace })}`),
  k8sCreateHPA: (hostId: string, namespace: string, body: HPACreateRequest) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/hpas${qs({ namespace })}`, body),
  // {ns}/{name} are distinct path segments (an HPA namespace + name are DNS labels).
  k8sDeleteHPA: (hostId: string, ns: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/hpas/${encId(ns)}/${encId(name)}`),
  // Namespaces (create/delete are admin-only server-side).
  k8sNamespaces: (hostId: string) =>
    get<NamespaceInfo[]>(`/hosts/${encId(hostId)}/k8s/namespaces`),
  k8sCreateNamespace: (hostId: string, name: string) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/namespaces`, { name }),
  k8sDeleteNamespace: (hostId: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/namespaces/${encId(name)}`),
  // Read-only cluster objects (optionally filtered by namespace).
  k8sServices: (hostId: string, namespace?: string) =>
    get<ServiceInfoK8s[]>(`/hosts/${encId(hostId)}/k8s/services${qs({ namespace })}`),
  k8sConfigMaps: (hostId: string, namespace?: string) =>
    get<ConfigMapInfo[]>(`/hosts/${encId(hostId)}/k8s/configmaps${qs({ namespace })}`),
  k8sSecrets: (hostId: string, namespace?: string) =>
    get<SecretInfo[]>(`/hosts/${encId(hostId)}/k8s/secrets${qs({ namespace })}`),
  k8sEvents: (hostId: string, namespace?: string) =>
    get<EventInfo[]>(`/hosts/${encId(hostId)}/k8s/events${qs({ namespace })}`),
  // Ingresses (list optionally by namespace + delete). Create/update is the
  // manifest-apply path (api.k8sApply). {ns}/{name} are distinct path segments.
  k8sIngresses: (hostId: string, namespace?: string) =>
    get<IngressInfo[]>(`/hosts/${encId(hostId)}/k8s/ingresses${qs({ namespace })}`),
  k8sDeleteIngress: (hostId: string, ns: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/ingresses/${encId(ns)}/${encId(name)}`),

  /* ---- kubernetes live metrics (metrics-server) ---- */
  // available:false (items:[]) when metrics-server is not installed — callers
  // render a hint rather than treating it as an error.
  k8sNodeMetrics: (hostId: string) =>
    get<NodeMetricsResponse>(`/hosts/${encId(hostId)}/k8s/metrics/nodes`),
  k8sPodMetrics: (hostId: string, namespace?: string) =>
    get<PodMetricsResponse>(`/hosts/${encId(hostId)}/k8s/metrics/pods${qs({ namespace })}`),

  /* ---- kubernetes storage (read PV/PVC/StorageClass + PVC create/delete) ---- */
  k8sPVs: (hostId: string) => get<PVInfo[]>(`/hosts/${encId(hostId)}/k8s/pvs`),
  k8sPVCs: (hostId: string, namespace?: string) =>
    get<PVCInfo[]>(`/hosts/${encId(hostId)}/k8s/pvcs${qs({ namespace })}`),
  k8sStorageClasses: (hostId: string) =>
    get<StorageClassInfo[]>(`/hosts/${encId(hostId)}/k8s/storageclasses`),
  k8sCreatePVC: (hostId: string, body: PVCCreateRequest) =>
    post<PVCInfo>(`/hosts/${encId(hostId)}/k8s/pvcs`, body),
  // {ns}/{name} are distinct path segments (a PVC namespace + name are DNS labels).
  k8sDeletePVC: (hostId: string, ns: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/k8s/pvcs/${encId(ns)}/${encId(name)}`),

  /* ---- helm (chart repositories + release lifecycle) ---- */
  // Repositories: list / add (downloads index) / refresh all indexes / remove.
  helmRepos: (hostId: string) => get<HelmRepo[]>(`/hosts/${encId(hostId)}/helm/repos`),
  helmAddRepo: (hostId: string, body: HelmRepoRequest) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/helm/repos`, body),
  helmUpdateRepos: (hostId: string) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/helm/repos/update`),
  helmRemoveRepo: (hostId: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/helm/repos/${encId(name)}`),
  // Chart search across cached repo indexes (empty q lists every chart's latest).
  helmCharts: (hostId: string, q?: string) =>
    // The server answers JSON null (not []) when nothing matches.
    get<HelmChart[] | null>(`/hosts/${encId(hostId)}/helm/charts${qs({ q })}`).then((r) => r ?? []),
  // Releases: list (all namespaces) + install. install returns the new release.
  helmReleases: (hostId: string) => get<HelmRelease[]>(`/hosts/${encId(hostId)}/helm/releases`),
  helmInstall: (hostId: string, body: HelmInstallRequest) =>
    post<HelmRelease>(`/hosts/${encId(hostId)}/helm/releases`, body),
  // {ns}/{name} are distinct path segments (a release name + namespace are DNS labels).
  helmUpgrade: (hostId: string, ns: string, name: string, body: HelmUpgradeRequest) =>
    post<HelmRelease>(`/hosts/${encId(hostId)}/helm/releases/${encId(ns)}/${encId(name)}/upgrade`, body),
  helmRollback: (hostId: string, ns: string, name: string, body: HelmRollbackRequest) =>
    post<ActionResult | void>(`/hosts/${encId(hostId)}/helm/releases/${encId(ns)}/${encId(name)}/rollback`, body),
  helmUninstall: (hostId: string, ns: string, name: string) =>
    del<ActionResult | void>(`/hosts/${encId(hostId)}/helm/releases/${encId(ns)}/${encId(name)}`),
  helmReleaseHistory: (hostId: string, ns: string, name: string) =>
    get<HelmReleaseRevision[]>(`/hosts/${encId(hostId)}/helm/releases/${encId(ns)}/${encId(name)}/history`),
  // Release user-supplied values (overrides only). Opaque object.
  helmReleaseValues: (hostId: string, ns: string, name: string) =>
    get<Record<string, unknown>>(`/hosts/${encId(hostId)}/helm/releases/${encId(ns)}/${encId(name)}/values`),

  /* ---- audit ---- */
  audit: (q: AuditQuery = {}) => get<AuditPage>(`/audit${qs({ ...q })}`),

  /* ---- rbac: users ---- */
  users: () => get<UserRecord[]>("/users"),
  userCreate: (body: { username: string; password: string; email?: string; mustChangePassword?: boolean }) =>
    post<SessionUser>("/users", body),
  userUpdate: (id: string, body: { email?: string; isActive?: boolean }) =>
    patch<SessionUser>(`/users/${encId(id)}`, body),
  userDelete: (id: string) => del<void>(`/users/${encId(id)}`),
  userAddRole: (id: string, body: { roleId: string; scopeType: string; scopeId?: string }) =>
    post<RoleBindingRecord>(`/users/${encId(id)}/roles`, body),
  userRemoveRole: (id: string, bindingId: string) =>
    del<void>(`/users/${encId(id)}/roles/${encId(bindingId)}`),

  /* ---- rbac: roles ---- */
  roles: () => get<RoleRecord[]>("/roles"),
  roleCreate: (body: { name: string; description?: string; permissions: string[] }) =>
    post<RoleRecord>("/roles", body),
  // The server does not support renaming a role: sending `name` is a 422.
  roleUpdate: (id: string, body: { description?: string; permissions?: string[] }) =>
    patch<RoleRecord>(`/roles/${encId(id)}`, body),
  roleDelete: (id: string) => del<void>(`/roles/${encId(id)}`),
  permissions: () => get<string[]>("/permissions"),

  /* ---- compose stacks ---- */
  stacks: (hostId: string) => get<Stack[]>(`/hosts/${encId(hostId)}/stacks`),
  stackDetail: (hostId: string, id: string) =>
    get<StackDetail>(`/hosts/${encId(hostId)}/stacks/${encId(id)}`),
  stackValidate: (hostId: string, body: ValidateStackRequest) =>
    post<StackValidateResponse>(`/hosts/${encId(hostId)}/stacks/validate`, body),
  stackCreate: (hostId: string, body: CreateStackRequest) =>
    post<Stack>(`/hosts/${encId(hostId)}/stacks`, body),
  stackDelete: (hostId: string, id: string) =>
    del<void>(`/hosts/${encId(hostId)}/stacks/${encId(id)}`),
  stackBuilderGenerate: (body: BuilderRequest) =>
    post<BuilderResponse>("/stacks/builder/generate", body),
  /* ---- unified inventory (single pane of glass) ---- */
  // Aggregated VM + container snapshot: vms/hosts/clusters/storage/networks/
  // workloads + counts + degraded[]. Drives the unified dashboard + VM lists.
  listInventory: () => get<Inventory>("/inventory"),

  /* ---- virtual machines / hypervisors ---- */
  // Hypervisor providers + their capability lists (mirrors /providers for VMs).
  vmProviders: () => get<VMProvider[]>("/vm/providers"),
  // Hypervisor connections (registered credentials → live providers). The list
  // projection carries hasSecret but never the secret. Test runs a live connect
  // (a failed test is a 422 with error.message, surfaced as an ApiError). Create
  // seals the secret + connects/registers when enabled; delete deregisters the
  // live provider and deletes the row.
  vmConnections: () => get<HvConn[]>("/vm/connections"),
  vmConnectionTest: (body: HvConnInput) => post<{ ok: boolean }>("/vm/connections/test", body),
  vmConnectionCreate: (body: HvConnInput) => post<HvConn>("/vm/connections", body),
  vmConnectionDelete: (id: string) => del<void>(`/vm/connections/${encId(id)}`),
  // Re-dial a registered connection (e.g. one stuck in "error"). Returns the
  // refreshed connection view: status "connected", or "error" with lastError.
  vmConnectionReconnect: (id: string) => post<HvConn>(`/vm/connections/${encId(id)}/reconnect`),

  // Pluggable storage backends (SAN/NAS + cloud object stores). Secrets are
  // sealed server-side; reads only ever carry hasSecret.
  storageBackends: () => get<StorageBackend[]>("/storage/backends"),
  storageBackendTest: (body: StorageBackendInput) => post<{ ok: boolean }>("/storage/backends/test", body),
  storageBackendCreate: (body: StorageBackendInput) => post<StorageBackend>("/storage/backends", body),
  storageBackendDelete: (id: string) => del<void>(`/storage/backends/${encId(id)}`),
  // All VMs for one provider.
  vms: (pid: string) => get<VM[]>(`/vm/providers/${encId(pid)}/vms`),
  // One VM (normalized + hypervisor-native raw).
  vm: (pid: string, vmId: string) =>
    get<VMDetail>(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}`),
  vmSnapshots: (pid: string, vmId: string) =>
    getListing<VMSnapshot>(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/snapshots`),
  vmMetrics: (pid: string, vmId: string) =>
    get<VMMetricsResponse>(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/metrics`),
  // Hypervisor infrastructure (per provider).
  vmHosts: (pid: string) => get<VMHost[]>(`/vm/providers/${encId(pid)}/hosts`),
  vmClusters: (pid: string) => getListing<VMCluster>(`/vm/providers/${encId(pid)}/clusters`),
  vmClusterTopology: (pid: string, cid: string) =>
    get<VMClusterTopology>(`/vm/providers/${encId(pid)}/clusters/${encId(cid)}/topology`),
  vmStorage: (pid: string) => get<VMStorage[]>(`/vm/providers/${encId(pid)}/storage`),
  vmNetworks: (pid: string) => get<VMNetwork[]>(`/vm/providers/${encId(pid)}/networks`),
  // Power lifecycle (op: start|stop|reset|suspend|resume). Returns a Task.
  vmPower: (pid: string, vmId: string, op: VMPowerOp) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/power/${encId(op)}`),
  // Snapshot create / revert.
  vmSnapshotCreate: (pid: string, vmId: string, body: VMSnapshotCreateRequest) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/snapshots`, body),
  vmSnapshotRevert: (pid: string, vmId: string, snapId: string) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/snapshots/${encId(snapId)}/revert`),
  // Delete a single snapshot (the snapshot tree node). Gated on vm.snapshot.
  vmSnapshotDelete: (pid: string, vmId: string, snapId: string) =>
    delTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/snapshots/${encId(snapId)}`),
  // Clone / intra-hypervisor migrate / reconfigure.
  vmClone: (pid: string, vmId: string, body: VMCloneRequest) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/clone`, body),
  vmMigrate: (pid: string, vmId: string, body: VMMigrateRequest) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/migrate`, body),
  vmReconfigure: (pid: string, vmId: string, body: VMReconfigureRequest) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/reconfigure`, body),

  /* ---- VM templates (Lot 4A) ---- */
  // Mark/unmark a VM as a golden-image TEMPLATE (admin; "templates" cap). The VM
  // must be shut off. List the provider's templates (reuses the VM list shape).
  // Deploy-from-template is the existing vmClone (it yields a non-template VM).
  vmMarkTemplate: (pid: string, vmId: string, isTemplate: boolean) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/template`, { isTemplate }),
  vmTemplates: (pid: string) => getListing<VM>(`/vm/providers/${encId(pid)}/templates`),

  /* ---- host maintenance mode + evacuation (Lot 4B) ---- */
  // Enter maintenance (optionally evacuate the host's running VMs to another host
  // via live-migrate); exit clears the mark. Both return a Task whose message
  // describes the evacuation outcome. Gated on the "maintenance" cap +
  // vm.host.maintenance (admin).
  vmHostEnterMaintenance: (pid: string, hostId: string, evacuate: boolean) =>
    postTask(`/vm/providers/${encId(pid)}/hosts/${encId(hostId)}/maintenance`, { evacuate }),
  vmHostExitMaintenance: (pid: string, hostId: string) =>
    delTask(`/vm/providers/${encId(pid)}/hosts/${encId(hostId)}/maintenance`),

  /* ---- bulk operations (multi-select fan-out, Lot 4B) ---- */
  // Fan a single action (power|snapshot|delete) across many VMs (possibly across
  // providers). Each target is re-gated server-side by the SAME permission the
  // single action needs; the response carries a per-target result.
  vmBulk: (body: VMBulkRequest) => post<VMBulkResponse>("/vm/bulk", body),
  // Create (admin) / delete.
  vmCreate: (pid: string, body: VMSpec) => postTask(`/vm/providers/${encId(pid)}/vms`, body),
  vmDelete: (pid: string, vmId: string, opts: { force?: boolean; deleteDisks?: boolean } = {}) => {
    const { force, deleteDisks } = opts;
    return delTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}${qs({ force, deleteDisks })}`);
  },

  /* ---- virtual networks (per provider) ---- */
  // List networks; create returns a Task (the new network materializes async);
  // delete deregisters it. Create/delete are gated on the "network_write" cap.
  vmNetworkCreate: (pid: string, body: VMNetworkCreateRequest) =>
    postTask(`/vm/providers/${encId(pid)}/networks`, body),
  vmNetworkDelete: (pid: string, networkId: string) =>
    delTask(`/vm/providers/${encId(pid)}/networks/${encId(networkId)}`),

  /* ---- storage pools + volumes + ISO library (per provider) ---- */
  // Volumes of one pool; create a disk (Task); delete a disk. ISO upload streams
  // the file as the raw request body to /iso?name=<name> and returns the Volume.
  vmVolumes: (pid: string, storageId: string) =>
    getListing<Volume>(`/vm/providers/${encId(pid)}/storage/${encId(storageId)}/volumes`),
  vmVolumeCreate: (pid: string, storageId: string, body: VolumeCreateRequest) =>
    postTask(`/vm/providers/${encId(pid)}/storage/${encId(storageId)}/volumes`, body),
  vmVolumeDelete: (pid: string, storageId: string, volumeId: string) =>
    delTask(`/vm/providers/${encId(pid)}/storage/${encId(storageId)}/volumes/${encId(volumeId)}`),
  // ISO upload bypasses request() (raw binary body + upload progress). onProgress
  // is invoked with a 0..1 fraction when the browser can report it.
  vmIsoUpload: (
    pid: string,
    storageId: string,
    name: string,
    file: File | Blob,
    onProgress?: (fraction: number) => void,
  ) => uploadIso(`/vm/providers/${encId(pid)}/storage/${encId(storageId)}/iso?name=${encodeURIComponent(name)}`, file, onProgress),

  /* ---- hot-plug device management (live, no reboot) ---- */
  // Attach/detach a disk or NIC and mount/eject an ISO on a RUNNING VM. Gated on
  // the "hotplug" cap + vm.hotplug perm. Each returns a Task.
  vmDiskAttach: (pid: string, vmId: string, body: VMSpecDisk) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/disks`, body),
  vmDiskDetach: (pid: string, vmId: string, diskId: string) =>
    delTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/disks/${encId(diskId)}`),
  vmNicAttach: (pid: string, vmId: string, body: VMSpecNic) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/nics`, body),
  vmNicDetach: (pid: string, vmId: string, nicId: string) =>
    delTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/nics/${encId(nicId)}`),
  vmIsoMount: (pid: string, vmId: string, isoPath: string) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/iso`, { isoPath }),
  vmIsoUnmount: (pid: string, vmId: string) =>
    delTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/iso`),
  // Online disk resize (grow only). Gated on the "disk_resize" cap + vm.disk.resize.
  vmDiskResize: (pid: string, vmId: string, diskId: string, body: VMDiskResizeRequest) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/disks/${encId(diskId)}/resize`, body),

  /* ---- Lot 5A: CPU/mem resource control + per-disk QoS + live storage migration ---- */
  // Apply CPU/memory reservation/limit/shares (<cputune>/<memtune>). Gated on the
  // "resource_control" cap + vm.resource. Returns a Task.
  vmSetResources: (pid: string, vmId: string, body: ResourceSpec) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/resources`, body),
  // Set per-disk IOPS/bandwidth throttle (<iotune>) on an existing disk (no reboot).
  // Gated on the "disk_qos" cap + vm.disk.qos.
  vmDiskQoS: (pid: string, vmId: string, diskId: string, body: DiskQoS) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/disks/${encId(diskId)}/qos`, body),
  // Live-migrate a running VM's disk to another storage pool (no downtime). Gated on
  // the "storage_migrate" cap + vm.storage.migrate.
  vmStorageMigrate: (pid: string, vmId: string, diskId: string, body: VMStorageMigrateRequest) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/disks/${encId(diskId)}/migrate`, body),

  /* ---- Lot 5A: resource pools (persisted, assignable, reported) ---- */
  // List pools (optionally one provider); create/update/delete manage the budget;
  // assign sets/clears a VM's unihv.pool label via a reconfigure. List is read-grade;
  // mutations are gated on vm.resource.
  vmPools: (providerId?: string) =>
    get<ResourcePool[]>(`/vm/pools${providerId ? qs({ providerId }) : ""}`),
  vmPoolCreate: (body: ResourcePoolInput) => post<ResourcePool>("/vm/pools", body),
  vmPoolUpdate: (poolId: string, body: ResourcePoolInput) =>
    put<ResourcePool>(`/vm/pools/${encId(poolId)}`, body),
  vmPoolDelete: (poolId: string) => del<void>(`/vm/pools/${encId(poolId)}`),
  vmPoolAssign: (pid: string, vmId: string, poolId: string) =>
    postTask(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/pool`, { poolId }),

  /* ---- guest agent (IP / hostname / OS) ---- */
  // GuestInfo reported by the in-guest agent. Always 200: available:false (+
  // unavailableReason) when guest information does not exist for this VM right
  // now; agentConnected:false when the agent did not answer. Never an error.
  vmGuest: (pid: string, vmId: string) =>
    get<GuestInfo>(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/guest`),

  /* ---- graphical console ---- */
  // Resolve a one-shot console endpoint (vnc/spice/rdp). Gated on the "console"
  // cap; the returned password (when present) is single-use.
  vmConsole: (pid: string, vmId: string) =>
    get<ConsoleEndpoint>(`/vm/providers/${encId(pid)}/vms/${encId(vmId)}/console`),

  /* ---- V2V cross-hypervisor migration ---- */
  // Preflight validates a migration (ok:false + issues[] is a normal result,
  // not an HTTP error); migrate enqueues the job and returns its id.
  v2vPreflight: (body: V2VRequest) => post<V2VPreflightResult>("/v2v/preflight", body),
  v2vMigrate: (body: V2VRequest) => post<V2VMigrateResponse>("/v2v/migrate", body),
  v2vJobs: () => get<V2VProgress[]>("/v2v/jobs"),
  v2vJob: (id: string) => get<V2VProgress>(`/v2v/jobs/${encId(id)}`),

  /* ---- Cross-hypervisor VM replication (DR) ---- */
  // Replicate a VM from one hypervisor to a DIFFERENT one on a schedule (RPO),
  // with a one-click failover. Reads return the policy + its live DR state
  // (status, measured RPO, cycle history); run/failover are operator-grade.
  replicationPolicies: () => get<ReplicationPolicyView[]>("/replication/policies"),
  replicationPolicy: (id: string) => get<ReplicationPolicyView>(`/replication/policies/${encId(id)}`),
  replicationCreate: (body: ReplicationPolicyInput) =>
    post<ReplicationPolicyView>("/replication/policies", body),
  replicationDelete: (id: string) => del<void>(`/replication/policies/${encId(id)}`),
  replicationRun: (id: string) => post<ReplicationCycle>(`/replication/policies/${encId(id)}/run`, {}),
  replicationFailover: (id: string) =>
    post<ReplicationState>(`/replication/policies/${encId(id)}/failover`, {}),

  /* ---- Scheduled VM backups (Lot 5B) ---- */
  // Back up a VM (snapshot -> export -> store to a storage backend) on demand or on
  // a schedule, with retention. List/run/delete + policy CRUD use vm.backup;
  // restore (imports a NEW VM) is admin-grade (vm.backup.restore).
  vmBackups: (vmId?: string) =>
    get<VMBackup[]>(`/vm-backups${vmId ? `?vmId=${encodeURIComponent(vmId)}` : ""}`),
  vmBackupRun: (body: VMBackupRunInput) => post<VMBackup>("/vm-backups/run", body),
  vmBackupDelete: (id: string) => del<void>(`/vm-backups/${encId(id)}`),
  vmBackupRestore: (id: string, body: VMBackupRestoreInput) =>
    post<{ vmId: string }>(`/vm-backups/${encId(id)}/restore`, body),
  vmBackupPolicies: () => get<VMBackupPolicy[]>("/vm-backup-policies"),
  vmBackupPolicyCreate: (body: VMBackupPolicyInput) =>
    post<VMBackupPolicy>("/vm-backup-policies", body),
  vmBackupPolicyRun: (id: string) => post<{ ok: boolean }>(`/vm-backup-policies/${encId(id)}/run`, {}),
  vmBackupPolicyDelete: (id: string) => del<void>(`/vm-backup-policies/${encId(id)}`),

  /* ---- FinOps (unified cost & rightsizing) ---- */
  // Cost overview (totals, by-domain/hypervisor/cluster/host breakdowns, top
  // spenders, headline savings) computed across VMs AND containers in one pass.
  finopsSummary: () => get<FinOpsSummary>("/finops/summary"),
  // Rightsizing recommendations (idle / oversized) with projected $ savings.
  finopsRightsizing: () => get<RightsizingResponse>("/finops/rightsizing"),
  // Rate card read/update. Update requires settings.update (admin) + AAL.
  finopsRateCard: () => get<RateCard>("/finops/ratecard"),
  finopsRateCardUpdate: (body: RateCard) => put<RateCard>("/finops/ratecard", body),

  /* ---- Insights (drift / health / best-practice feed) ---- */
  insights: () => get<InsightsFeed>("/insights"),

  /* ---- Alarms (vSphere-style threshold rules + notifications) ---- */
  // Definitions are user rules; active returns the current firing instances; a
  // channel POSTs notifications (webhook) on raise/clear. Writes are admin-grade.
  alarmDefinitions: () => get<AlarmDefinition[]>("/alarms/definitions"),
  alarmDefinitionCreate: (body: AlarmDefinitionInput) =>
    post<AlarmDefinition>("/alarms/definitions", body),
  alarmDefinitionUpdate: (id: string, body: AlarmDefinitionInput) =>
    put<AlarmDefinition>(`/alarms/definitions/${encId(id)}`, body),
  alarmDefinitionDelete: (id: string) => del<void>(`/alarms/definitions/${encId(id)}`),
  alarmsActive: () => get<AlarmInstance[]>("/alarms/active"),
  alarmChannels: () => get<AlarmChannel[]>("/alarms/channels"),
  alarmChannelCreate: (body: AlarmChannelInput) => post<AlarmChannel>("/alarms/channels", body),
  alarmChannelDelete: (id: string) => del<void>(`/alarms/channels/${encId(id)}`),
  alarmChannelTest: (id: string) => post<ActionResult>(`/alarms/channels/${encId(id)}/test`, {}),

  /* ---- API tokens (scoped personal access tokens, Lot 4B) ---- */
  // List the caller's active tokens (metadata only; the raw value is shown ONCE
  // at create and never retrievable again). Create returns the record + the raw
  // token exactly once. Delete revokes by id.
  apiTokens: () => get<ApiTokenRecord[]>("/tokens"),
  apiTokenCreate: (body: ApiTokenCreateRequest) => post<ApiTokenCreateResponse>("/tokens", body),
  apiTokenDelete: (id: string) => del<void>(`/tokens/${encId(id)}`),

  /* ---- settings ---- */
  settings: () => get<SettingsResponse>("/settings"),
  settingsUpdate: (body: SettingsPatch) => put<SettingsResponse>("/settings", body),
};

export type Api = typeof api;
