// ui/src/views/Dashboard.tsx
//
// Hypervisor-first overview. Top to bottom:
//   1. headline tiles — VMs, hypervisors, hosts, clusters, datastores
//   2. VM power states + aggregate capacity (host memory, datastores, vCPU)
//   3. per-hypervisor summary table, then the hypervisor hosts
//   4. containers — only if a container engine is reachable; otherwise one calm
//      "no container engine connected" line (not an incident for this product)
//   5. recent activity (audit), when the caller may read it
//
// Every figure is derived from live API data: GET /inventory (useInventory),
// GET /vm/connections (useHvConnections), GET /hosts (useHosts),
// GET /hosts/{id}/dashboard/metrics (useDashboardMetrics) and GET /audit.
// Nothing is estimated: a value the hypervisors do not report is shown as
// "not reported", never filled in.

import { useMemo, type ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { useAuth } from "../lib/auth";
import { api } from "../lib/api";
import { useDashboardMetrics, useHosts, useHvConnections, useInventory } from "../lib/hooks";
import { useSelectedHost } from "../lib/hostStore";
import { PageHeader } from "../components/PageHeader";
import { StatCard } from "../components/StatCard";
import { StatusDot } from "../components/StatusDot";
import { LoadingFill } from "../components/Spinner";
import { QueryError } from "../components/QueryError";
import { EmptyState } from "../components/EmptyState";
import { DataTable, type Column } from "../components/DataTable";
import { ResourceGauge } from "../components/ResourceGauge";
import { ActionButton } from "../components/ActionButton";
import {
  IconAlert,
  IconAudit,
  IconCpu,
  IconDisk,
  IconHosts,
  IconMemory,
  IconNetworks,
  IconPlus,
  IconVM,
  IconVolumes,
  IconWorkloads,
} from "../components/icons";
import { formatBytes, formatPct, humanizeAction, timeAgo } from "../lib/format";
import type {
  AuditResult,
  DashboardTopContainer,
  HvConn,
  VMHost,
  VMState,
} from "../lib/types";

const RESULT_COLOR: Record<AuditResult, string> = {
  success: "var(--success)",
  denied: "var(--warning)",
  error: "var(--danger)",
};

const MB = 1024 * 1024;
const GB = 1024 * MB;

/* VM power states, in display order, with their token colour. */
const VM_STATES: { state: VMState; label: string; color: string }[] = [
  { state: "running", label: "Running", color: "var(--state-running)" },
  { state: "paused", label: "Paused", color: "var(--state-paused)" },
  { state: "suspended", label: "Suspended", color: "var(--state-pending)" },
  { state: "stopped", label: "Stopped", color: "var(--state-stopped)" },
  { state: "unknown", label: "Unknown", color: "var(--border-strong)" },
];

/* Human names for the hypervisor kind tokens the API uses. Unknown tokens are
   shown verbatim. */
const KIND_LABEL: Record<string, string> = {
  kvm: "KVM",
  libvirt: "KVM",
  hyperv: "Hyper-V",
  "hyper-v": "Hyper-V",
  vmware: "VMware",
  vsphere: "VMware",
  esxi: "VMware",
  xen: "Xen",
  xcpng: "Xen",
  proxmox: "Proxmox",
};
const kindLabel = (kind: string | undefined) => (kind ? (KIND_LABEL[kind.toLowerCase()] ?? kind) : "—");

/** GET /inventory `degraded` is a list of "hypervisor:<id>" / "container-host:<id>"
 *  strings; tolerate the object shape the TS type declares as well. */
function degradedIds(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const out: string[] = [];
  for (const d of raw) {
    if (typeof d === "string") out.push(d);
    else if (d && typeof d === "object" && typeof (d as { id?: unknown }).id === "string") {
      out.push((d as { id: string }).id);
    }
  }
  return out;
}

interface HvRow {
  id: string;
  name: string;
  kind?: string;
  endpoint?: string;
  conn?: HvConn;
  /** provider is live in the inventory (it answered this poll) */
  live: boolean;
  /** provider answered, but at least one of its reads failed */
  partial: boolean;
  hosts: number;
  vms: number;
  vmsRunning: number;
}

function HvStatus({ row }: { row: HvRow }) {
  const c = row.conn;
  if (c && !c.enabled) return <span className="pill neutral">Disabled</span>;
  if (c?.status === "error") {
    return (
      <span className="pill err" title={c.lastError || "Connection failed"}>
        <StatusDot color="var(--danger)" pulse={false} />
        Unreachable
      </span>
    );
  }
  if (row.partial) {
    return (
      <span className="pill warn" title="Some inventory reads failed on the last poll; figures may be incomplete.">
        <StatusDot color="var(--warning)" pulse={false} />
        Partial data
      </span>
    );
  }
  if (c?.status === "pending" && !row.live) {
    return (
      <span className="pill neutral">
        <StatusDot color="var(--state-pending)" pulse />
        Connecting
      </span>
    );
  }
  if (row.live || c?.status === "connected") {
    return (
      <span className="pill ok">
        <StatusDot color="var(--success)" pulse={false} />
        Connected
      </span>
    );
  }
  return <span className="pill neutral">Unknown</span>;
}

export function Dashboard() {
  const navigate = useNavigate();
  const hostId = useSelectedHost();
  const { can } = useAuth();

  const canInventory = can("inventory.read");
  const canVm = can("vm.read");
  const canVmCreate = can("vm.create");
  const canAudit = can("audit.read");

  const inventoryQ = useInventory({ enabled: canInventory });
  const hvQ = useHvConnections({ enabled: canVm });
  const hostsQ = useHosts();

  const containerHosts = hostsQ.data ?? [];
  const connectedEngines = containerHosts.filter((h) => h.status === "connected");
  const selectedEngine = containerHosts.find((h) => h.id === hostId);
  const engineReady = selectedEngine?.status === "connected";
  // Only ask for container metrics when the selected engine is actually reachable.
  const metricsQ = useDashboardMetrics(hostId, { enabled: engineReady });

  const auditQ = useQuery({
    queryKey: ["audit", "recent"],
    queryFn: () => api.audit({ limit: 8 }),
    enabled: canAudit,
    refetchInterval: 15000,
  });

  const inv = inventoryQ.data;
  const conns = hvQ.data;

  /* ---- derived figures (all from the live inventory snapshot) ---- */
  const d = useMemo(() => {
    const vms = inv?.vms ?? [];
    const hosts = inv?.hosts ?? [];
    const storage = inv?.storage ?? [];
    const degraded = degradedIds(inv?.degraded);
    const hvDegraded = new Set(
      degraded.filter((x) => x.startsWith("hypervisor:")).map((x) => x.slice("hypervisor:".length)),
    );

    const byState = new Map<VMState, number>();
    for (const vm of vms) byState.set(vm.state, (byState.get(vm.state) ?? 0) + 1);

    // capacity sums — only over objects that actually report the value.
    let memTotalMb = 0;
    let memUsedMb = 0;
    let memHosts = 0;
    let cores = 0;
    let coreHosts = 0;
    for (const h of hosts) {
      if (h.memoryMb && h.memoryMb > 0 && h.memUsedMb !== undefined && h.memUsedMb !== null) {
        memTotalMb += h.memoryMb;
        memUsedMb += h.memUsedMb;
        memHosts++;
      }
      if (h.cpuCores && h.cpuCores > 0) {
        cores += h.cpuCores;
        coreHosts++;
      }
    }
    let capGb = 0;
    let freeGb = 0;
    let stores = 0;
    for (const s of storage) {
      if (s.capacityGb && s.capacityGb > 0 && s.freeGb !== undefined && s.freeGb !== null) {
        capGb += s.capacityGb;
        freeGb += s.freeGb;
        stores++;
      }
    }
    let runningVcpus = 0;
    for (const vm of vms) if (vm.state === "running") runningVcpus += vm.vcpus || 0;

    // per-hypervisor rollup: registered connections ∪ providers seen in the inventory.
    const rows = new Map<string, HvRow>();
    const row = (id: string): HvRow => {
      let r = rows.get(id);
      if (!r) {
        r = { id, name: id, live: false, partial: hvDegraded.has(id), hosts: 0, vms: 0, vmsRunning: 0 };
        rows.set(id, r);
      }
      return r;
    };
    for (const c of conns ?? []) {
      const r = row(c.id);
      r.name = c.name || c.id;
      r.kind = c.kind;
      r.endpoint = c.endpoint;
      r.conn = c;
    }
    for (const h of hosts) {
      const r = row(h.providerId);
      r.live = true;
      r.hosts++;
      r.kind ??= h.kind;
    }
    for (const vm of vms) {
      const r = row(vm.providerId);
      r.live = true;
      r.vms++;
      if (vm.state === "running") r.vmsRunning++;
      r.kind ??= vm.kind;
    }
    for (const id of hvDegraded) row(id).live = true;

    const hvRows = [...rows.values()].sort((a, b) => a.name.localeCompare(b.name));
    return {
      vms,
      hosts,
      storage,
      byState,
      hvRows,
      hvPartial: hvDegraded.size,
      mem: memHosts > 0 ? { used: memUsedMb * MB, total: memTotalMb * MB, n: memHosts } : null,
      disk: stores > 0 ? { used: (capGb - freeGb) * GB, total: capGb * GB, n: stores } : null,
      cpu: coreHosts > 0 ? { cores, vcpus: runningVcpus, n: coreHosts } : null,
    };
  }, [inv, conns]);

  const counts = inv?.counts;
  const hvTotal = d.hvRows.length;
  const hvErrors = d.hvRows.filter((r) => r.conn?.enabled && r.conn.status === "error").length;
  const hvConnected = d.hvRows.filter((r) => r.live || r.conn?.status === "connected").length;
  const providerName = (id: string) => d.hvRows.find((r) => r.id === id)?.name ?? id;

  if (canInventory && inventoryQ.isLoading && !inv) {
    return <LoadingFill label="Loading overview…" />;
  }

  const noHypervisors = canInventory && !!inv && hvTotal === 0 && (!canVm || hvQ.isSuccess);

  const subtitle = !canInventory
    ? "Your role does not include the infrastructure inventory."
    : inv
      ? `${hvTotal} hypervisor${hvTotal === 1 ? "" : "s"} · ${d.hosts.length} host${d.hosts.length === 1 ? "" : "s"} · ${d.vms.length} virtual machine${d.vms.length === 1 ? "" : "s"} · updated ${timeAgo(inv.generatedAt)}`
      : "Virtual infrastructure at a glance.";

  const hvColumns: Column<HvRow>[] = [
    {
      key: "name",
      header: "Hypervisor",
      sortValue: (r) => r.name,
      cell: (r) => (
        <div className="col" style={{ gap: 2 }}>
          <span className="truncate" style={{ fontWeight: 500 }}>
            {r.name}
          </span>
          {r.endpoint ? <span className="text-xs muted mono truncate">{r.endpoint}</span> : null}
        </div>
      ),
    },
    { key: "kind", header: "Type", sortValue: (r) => kindLabel(r.kind), cell: (r) => <span className="badge">{kindLabel(r.kind)}</span> },
    { key: "status", header: "Status", cell: (r) => <HvStatus row={r} /> },
    { key: "hosts", header: "Hosts", align: "right", sortValue: (r) => r.hosts, cell: (r) => <span className="tnum">{r.live ? r.hosts : "—"}</span> },
    {
      key: "vms",
      header: "VMs",
      align: "right",
      sortValue: (r) => r.vms,
      cell: (r) => <span className="tnum">{r.live ? r.vms : "—"}</span>,
    },
    {
      key: "running",
      header: "Running",
      align: "right",
      sortValue: (r) => r.vmsRunning,
      cell: (r) => <span className="tnum">{r.live ? r.vmsRunning : "—"}</span>,
    },
  ];

  const hostColumns: Column<VMHost>[] = [
    {
      key: "name",
      header: "Host",
      sortValue: (h) => h.name,
      cell: (h) => (
        <div className="col" style={{ gap: 2 }}>
          <span className="truncate" style={{ fontWeight: 500 }}>
            {h.name}
          </span>
          {h.version ? <span className="text-xs muted truncate">{h.version}</span> : null}
        </div>
      ),
    },
    { key: "provider", header: "Hypervisor", sortValue: (h) => providerName(h.providerId), cell: (h) => <span className="truncate">{providerName(h.providerId)}</span> },
    { key: "state", header: "State", sortValue: (h) => h.state ?? "", cell: (h) => (h.state ? <span className="badge">{h.state}</span> : <span className="muted">—</span>) },
    { key: "cpu", header: "CPU cores", align: "right", sortValue: (h) => h.cpuCores ?? -1, cell: (h) => <span className="tnum">{h.cpuCores ?? "—"}</span> },
    {
      key: "mem",
      header: "Memory",
      width: "220px",
      sortValue: (h) => (h.memoryMb && h.memUsedMb !== undefined ? h.memUsedMb / h.memoryMb : -1),
      cell: (h) => <MemCell host={h} />,
    },
    { key: "vms", header: "VMs", align: "right", sortValue: (h) => h.vmCount ?? -1, cell: (h) => <span className="tnum">{h.vmCount ?? "—"}</span> },
  ];

  return (
    <div className="page">
      <PageHeader
        title="Overview"
        subtitle={subtitle}
        actions={
          canVmCreate ? (
            <>
              <ActionButton onClick={() => navigate("/vm/connections")}>
                <IconHosts size={15} />
                Hypervisors
              </ActionButton>
              <ActionButton variant="primary" onClick={() => navigate("/vms/new")} disabled={hvConnected === 0} tooltip={hvConnected === 0 ? "Connect a hypervisor first" : undefined}>
                <IconPlus size={15} />
                New VM
              </ActionButton>
            </>
          ) : undefined
        }
      />

      {inventoryQ.isError ? (
        <div className="banner danger" role="alert">
          <IconAlert size={16} />
          <span style={{ flex: 1 }}>
            The infrastructure inventory could not be loaded
            {inventoryQ.error instanceof Error ? `: ${inventoryQ.error.message}` : "."}
          </span>
          <button type="button" className="btn btn-sm" onClick={() => inventoryQ.refetch()}>
            Retry
          </button>
        </div>
      ) : null}

      {hvErrors > 0 ? (
        <div className="banner warning" role="status">
          <IconAlert size={16} />
          <span style={{ flex: 1 }}>
            {hvErrors} hypervisor connection{hvErrors === 1 ? " is" : "s are"} unreachable. Their virtual machines are
            not included below.
          </span>
          <button type="button" className="btn btn-sm" onClick={() => navigate("/vm/connections")}>
            Review connections
          </button>
        </div>
      ) : null}

      {canInventory ? (
        <>
          {/* ---- headline tiles ---- */}
          <div className="dash-tiles">
            <StatCard
              label="Virtual machines"
              icon={<IconVM size={17} />}
              value={counts ? counts.vms : "—"}
              sub={counts ? `${counts.vmsRunning} running` : undefined}
              onClick={canVm ? () => navigate("/vms") : undefined}
            />
            <StatCard
              label="Hypervisors"
              icon={<IconHosts size={17} />}
              value={inv ? hvTotal : "—"}
              sub={inv ? (hvErrors > 0 ? `${hvConnected} connected · ${hvErrors} unreachable` : `${hvConnected} connected`) : undefined}
              onClick={canVm ? () => navigate("/vm/connections") : undefined}
            />
            <StatCard
              label="Hosts"
              icon={<IconCpu size={17} />}
              value={counts ? counts.hosts : "—"}
              sub={d.cpu ? `${d.cpu.cores} CPU cores` : inv ? "physical nodes" : undefined}
            />
            <StatCard
              label="Clusters"
              icon={<IconNetworks size={17} />}
              value={counts ? counts.clusters : "—"}
              sub={inv ? "HA / DRS domains" : undefined}
              onClick={canVm ? () => navigate("/vm-clusters") : undefined}
            />
            <StatCard
              label="Datastores"
              icon={<IconDisk size={17} />}
              value={inv ? d.storage.length : "—"}
              sub={d.disk ? `${formatBytes(d.disk.total - d.disk.used, 0)} free` : inv ? "storage pools" : undefined}
              onClick={canVm ? () => navigate("/vm-storage") : undefined}
            />
          </div>

          {noHypervisors ? (
            <div className="card">
              <EmptyState
                icon={<IconHosts size={22} />}
                title="No hypervisor connected yet"
                message="Connect a KVM, Hyper-V, VMware or Xen host to see its virtual machines, hosts and storage here."
                action={
                  canVmCreate ? (
                    <ActionButton variant="primary" onClick={() => navigate("/vm/connections")}>
                      <IconPlus size={15} />
                      Connect a hypervisor
                    </ActionButton>
                  ) : undefined
                }
              />
            </div>
          ) : (
            <>
              {/* ---- VM states + capacity ---- */}
              <div className="dash-two">
                <Card title="Virtual machines by state" hint={inv ? `${d.vms.length} total` : undefined}>
                  {d.vms.length === 0 ? (
                    <EmptyState icon={<IconVM size={22} />} title="No virtual machines" message="The connected hypervisors report no virtual machines." />
                  ) : (
                    <StateBreakdown byState={d.byState} total={d.vms.length} />
                  )}
                </Card>

                <Card title="Capacity" hint="as reported by the hypervisors">
                  <div className="gauge-stack">
                    {d.mem ? (
                      <ResourceGauge
                        label="Host memory"
                        icon={<IconMemory size={15} />}
                        percent={d.mem.total > 0 ? (d.mem.used / d.mem.total) * 100 : 0}
                        usedLabel={`${formatBytes(d.mem.used)} used`}
                        capacityLabel={`${formatBytes(d.mem.total)} on ${d.mem.n} host${d.mem.n === 1 ? "" : "s"}`}
                      />
                    ) : (
                      <NotReported label="Host memory" icon={<IconMemory size={15} />} />
                    )}
                    {d.disk ? (
                      <ResourceGauge
                        label="Datastores"
                        icon={<IconDisk size={15} />}
                        percent={d.disk.total > 0 ? (d.disk.used / d.disk.total) * 100 : 0}
                        usedLabel={`${formatBytes(d.disk.used)} used`}
                        capacityLabel={`${formatBytes(d.disk.total)} on ${d.disk.n} datastore${d.disk.n === 1 ? "" : "s"}`}
                      />
                    ) : (
                      <NotReported label="Datastores" icon={<IconDisk size={15} />} />
                    )}
                    {d.cpu ? (
                      <div className="gauge">
                        <div className="gauge-top">
                          <span className="gauge-label">
                            <IconCpu size={15} />
                            vCPU allocation
                          </span>
                          <span className="gauge-pct">
                            {d.cpu.vcpus} : {d.cpu.cores}
                          </span>
                        </div>
                        <div className="gauge-foot">
                          <span>{d.cpu.vcpus} vCPUs on running VMs</span>
                          <span>
                            {d.cpu.cores} physical core{d.cpu.cores === 1 ? "" : "s"}
                          </span>
                        </div>
                      </div>
                    ) : (
                      <NotReported label="vCPU allocation" icon={<IconCpu size={15} />} />
                    )}
                  </div>
                </Card>
              </div>

              {/* ---- per-hypervisor summary ---- */}
              <section className="dash-section" aria-labelledby="dash-hv">
                <SectionHead
                  id="dash-hv"
                  title="Hypervisors"
                  hint={d.hvPartial > 0 ? `${d.hvPartial} returned partial data on the last poll` : undefined}
                  link={canVm ? { label: "Manage connections", to: "/vm/connections" } : undefined}
                />
                <DataTable
                  columns={hvColumns}
                  rows={d.hvRows}
                  rowKey={(r) => r.id}
                  onRowClick={canVm ? () => navigate("/vm/connections") : undefined}
                  defaultSortKey="name"
                  emptyTitle="No hypervisors"
                />
              </section>

              {d.hosts.length > 0 ? (
                <section className="dash-section" aria-labelledby="dash-hosts">
                  <SectionHead id="dash-hosts" title="Hosts" hint={`${d.hosts.length} physical node${d.hosts.length === 1 ? "" : "s"}`} />
                  <DataTable columns={hostColumns} rows={d.hosts} rowKey={(h) => `${h.providerId}/${h.id}`} defaultSortKey="name" />
                </section>
              ) : null}
            </>
          )}
        </>
      ) : null}

      {/* ---- containers ---- */}
      <section className="dash-section" aria-labelledby="dash-containers">
        <SectionHead
          id="dash-containers"
          title="Containers"
          hint={
            engineReady && metricsQ.data?.engine.version
              ? `${selectedEngine?.name ?? hostId} · Docker ${metricsQ.data.engine.version}`
              : undefined
          }
          link={connectedEngines.length > 0 ? { label: "Workloads", to: "/workloads" } : undefined}
        />
        {hostsQ.isLoading ? (
          <div className="card">
            <LoadingFill label="Checking container engines…" />
          </div>
        ) : hostsQ.isError && !hostsQ.data ? (
          <QueryError what="the container hosts" error={hostsQ.error} onRetry={() => hostsQ.refetch()} />
        ) : connectedEngines.length === 0 ? (
          <div className="dash-quiet">
            <span className="dash-quiet-icon" aria-hidden>
              <IconWorkloads size={18} />
            </span>
            <div className="dash-quiet-text">
              <strong>No container engine connected</strong>
              <span>
                {selectedEngine?.engineMessage ||
                  "Container workloads, images and volumes appear here once a Docker engine is reachable from this server. Virtual machine management is not affected."}
              </span>
            </div>
            <button type="button" className="btn btn-sm" onClick={() => navigate("/hosts")}>
              Container hosts
            </button>
          </div>
        ) : !engineReady ? (
          <div className="dash-quiet">
            <span className="dash-quiet-icon" aria-hidden>
              <IconWorkloads size={18} />
            </span>
            <div className="dash-quiet-text">
              <strong>{selectedEngine?.name ?? hostId} is not connected</strong>
              <span>Pick another container host in the top bar to see its figures.</span>
            </div>
          </div>
        ) : metricsQ.isLoading ? (
          <div className="card">
            <LoadingFill label="Loading container metrics…" />
          </div>
        ) : metricsQ.isError || !metricsQ.data ? (
          <div className="banner neutral">
            <IconAlert size={16} />
            <span>
              Container metrics are unavailable for {selectedEngine?.name ?? hostId}
              {metricsQ.error instanceof Error ? `: ${metricsQ.error.message}` : "."}
            </span>
          </div>
        ) : (
          <ContainerPanel m={metricsQ.data} onOpen={(to) => navigate(to)} />
        )}
      </section>

      {/* ---- recent activity ---- */}
      {canAudit ? (
        <Card
          title="Recent activity"
          action={
            <a
              href="/audit"
              className="text-sm"
              onClick={(e) => {
                e.preventDefault();
                navigate("/audit");
              }}
            >
              View audit log
            </a>
          }
        >
          {auditQ.isLoading ? (
            <LoadingFill />
          ) : auditQ.isError ? (
            <span className="muted text-sm">The audit log could not be loaded.</span>
          ) : (auditQ.data?.items ?? []).length === 0 ? (
            <EmptyState icon={<IconAudit size={22} />} title="No activity yet" />
          ) : (
            <ul className="dash-activity">
              {(auditQ.data?.items ?? []).map((a) => (
                <li key={a.id} className="dash-activity-row">
                  <StatusDot color={RESULT_COLOR[a.result]} pulse={false} title={a.result} />
                  <span className="dash-activity-main" title={a.action}>
                    <strong>{a.actorName || a.actorId || "system"}</strong> {humanizeAction(a.action)}
                    {a.targetName ? <span className="muted"> · {a.targetName}</span> : null}
                  </span>
                  {a.result !== "success" ? <span className={`badge ${a.result === "error" ? "err" : "warn"}`}>{a.result}</span> : null}
                  <span className="dash-activity-time">{timeAgo(a.tsEpoch)}</span>
                </li>
              ))}
            </ul>
          )}
        </Card>
      ) : null}
    </div>
  );
}

/* ============================ building blocks ============================ */

function Card({
  title,
  hint,
  action,
  children,
}: {
  title: string;
  hint?: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="dash-card">
      <div className="dash-card-head">
        <h2 className="dash-card-title">{title}</h2>
        {action ?? (hint ? <span className="dash-card-hint">{hint}</span> : null)}
      </div>
      <div className="dash-card-body">{children}</div>
    </div>
  );
}

function SectionHead({
  id,
  title,
  hint,
  link,
}: {
  id: string;
  title: string;
  hint?: string;
  link?: { label: string; to: string };
}) {
  const navigate = useNavigate();
  return (
    <div className="dash-section-head">
      <h2 className="dash-section-title" id={id}>
        {title}
      </h2>
      {hint ? <span className="dash-card-hint truncate">{hint}</span> : null}
      <span className="spacer" />
      {link ? (
        <a
          href={link.to}
          className="text-sm nowrap"
          onClick={(e) => {
            e.preventDefault();
            navigate(link.to);
          }}
        >
          {link.label}
        </a>
      ) : null}
    </div>
  );
}

/** One segmented bar + legend: the share of VMs in each power state. */
function StateBreakdown({ byState, total }: { byState: Map<VMState, number>; total: number }) {
  const known = new Set<string>(VM_STATES.map((s) => s.state));
  // Any state token the UI does not know is counted with "unknown", never dropped.
  let extra = 0;
  for (const [state, n] of byState) if (!known.has(state)) extra += n;
  const rows = VM_STATES.map((s) => ({
    ...s,
    count: (byState.get(s.state) ?? 0) + (s.state === "unknown" ? extra : 0),
  }));
  const summary = rows
    .filter((r) => r.count > 0)
    .map((r) => `${r.count} ${r.label.toLowerCase()}`)
    .join(", ");
  return (
    <div className="seg">
      <div className="seg-bar" role="img" aria-label={`Virtual machines by state: ${summary}`}>
        {rows
          .filter((r) => r.count > 0)
          .map((r) => (
            <span key={r.state} className="seg-part" style={{ flexGrow: r.count, background: r.color }} title={`${r.label}: ${r.count}`} />
          ))}
      </div>
      <dl className="seg-legend">
        {rows.map((r) => (
          <div key={r.state} className={`seg-legend-item${r.count === 0 ? " is-zero" : ""}`}>
            <dt>
              <span className="seg-swatch" style={{ background: r.color }} aria-hidden />
              {r.label}
            </dt>
            <dd>
              <span className="seg-count">{r.count}</span>
              <span className="seg-pct">{total > 0 ? `${Math.round((r.count / total) * 100)}%` : "—"}</span>
            </dd>
          </div>
        ))}
      </dl>
    </div>
  );
}

function NotReported({ label, icon }: { label: string; icon: ReactNode }) {
  return (
    <div className="gauge">
      <div className="gauge-top">
        <span className="gauge-label">
          {icon}
          {label}
        </span>
        <span className="text-xs muted">not reported</span>
      </div>
    </div>
  );
}

function MemCell({ host }: { host: VMHost }) {
  if (!host.memoryMb || host.memoryMb <= 0) return <span className="muted">—</span>;
  const total = host.memoryMb * MB;
  if (host.memUsedMb === undefined || host.memUsedMb === null) {
    return <span className="tnum">{formatBytes(total, 0)}</span>;
  }
  const pct = Math.max(0, Math.min(100, (host.memUsedMb / host.memoryMb) * 100));
  const color = pct >= 90 ? "var(--danger)" : pct >= 75 ? "var(--warning)" : "var(--accent)";
  return (
    <div className="mini-meter" title={`${formatBytes(host.memUsedMb * MB)} of ${formatBytes(total)} used`}>
      <div className="mini-meter-track" role="meter" aria-valuenow={Math.round(pct)} aria-valuemin={0} aria-valuemax={100} aria-label={`Memory used on ${host.name}`}>
        <span style={{ width: `${pct}%`, background: color }} />
      </div>
      <span className="mini-meter-text tnum">
        {Math.round(pct)}% of {formatBytes(total, 0)}
      </span>
    </div>
  );
}

/* ---- containers (shown only when an engine is connected) ---- */

function ContainerPanel({
  m,
  onOpen,
}: {
  m: NonNullable<ReturnType<typeof useDashboardMetrics>["data"]>;
  onOpen: (to: string) => void;
}) {
  const c = m.containers;
  const cores = m.cpu.cores || m.engine.ncpu || 0;
  return (
    <>
      <div className="dash-tiles">
        <StatCard
          label="Containers"
          icon={<IconWorkloads size={17} />}
          value={c.total}
          sub={`${c.running} running · ${c.stopped} stopped`}
          onClick={() => onOpen("/workloads")}
        />
        <StatCard
          label="CPU"
          icon={<IconCpu size={17} />}
          value={formatPct(m.cpu.usedPercent)}
          sub={cores > 0 ? `across ${cores} core${cores === 1 ? "" : "s"}` : undefined}
        />
        <StatCard
          label="Memory"
          icon={<IconMemory size={17} />}
          value={formatBytes(m.memory.usedBytes)}
          sub={m.memory.totalBytes > 0 ? `${formatPct(m.memory.usedPercent)} of ${formatBytes(m.memory.totalBytes)}` : "capacity not reported"}
        />
        <StatCard label="Images" icon={<IconVolumes size={17} />} value={m.images} onClick={() => onOpen("/images")} />
        <StatCard label="Volumes" icon={<IconDisk size={17} />} value={m.volumes} onClick={() => onOpen("/volumes")} />
        <StatCard label="Networks" icon={<IconNetworks size={17} />} value={m.networks} onClick={() => onOpen("/networks")} />
      </div>
      {m.topByCpu.length > 0 || m.topByMem.length > 0 ? (
        <div className="dash-two">
          <Card title="Top containers by CPU" hint="live sample">
            <TopList data={m.topByCpu} metric="cpu" />
          </Card>
          <Card title="Top containers by memory" hint="live sample">
            <TopList data={m.topByMem} metric="mem" />
          </Card>
        </div>
      ) : null}
    </>
  );
}

function TopList({ data, metric }: { data: DashboardTopContainer[]; metric: "cpu" | "mem" }) {
  if (data.length === 0) return <span className="muted text-sm">No live samples.</span>;
  const value = (r: DashboardTopContainer) => (metric === "cpu" ? r.cpuPercent : r.memBytes);
  const max = Math.max(...data.map(value), 0);
  return (
    <ul className="bar-list">
      {data.map((r) => (
        <li key={r.name} className="bar-list-row">
          <span className="bar-list-name truncate" title={r.name}>
            {r.name}
          </span>
          <span className="bar-list-track" aria-hidden>
            <span style={{ width: `${max > 0 ? (value(r) / max) * 100 : 0}%` }} />
          </span>
          <span className="bar-list-val tnum">{metric === "cpu" ? formatPct(r.cpuPercent) : formatBytes(r.memBytes)}</span>
        </li>
      ))}
    </ul>
  );
}
