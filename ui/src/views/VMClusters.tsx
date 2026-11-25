// ui/src/views/VMClusters.tsx
//
// Hypervisor clusters across every VM provider (from the unified inventory), with
// a per-cluster topology drill-in (GET .../clusters/{cid}/topology) showing each
// node (host) state + the VMs placed on it. Reuses DataTable for both the cluster
// list and each node's VM placement table.

import { useMemo, useState } from "react";
import { useNavigate } from "react-router-dom";
import { useQueryClient } from "@tanstack/react-query";
import { useInventory, useVMClusterTopology, useVMCapabilityLookup } from "../lib/hooks";
import { useAuth } from "../lib/auth";
import { PageHeader } from "../components/PageHeader";
import { DataTable, type Column } from "../components/DataTable";
import { VMStateBadge } from "../components/VMStateBadge";
import { LoadingFill } from "../components/Spinner";
import { EmptyState } from "../components/EmptyState";
import { ActionButton } from "../components/ActionButton";
import { Modal } from "../components/Modal";
import { StatusDot } from "../components/StatusDot";
import { IconRefresh, IconNetworks, IconChevronDown, IconVM } from "../components/icons";
import { gateVMMaintenance } from "../lib/rbac";
import { api } from "../lib/api";
import { toast, toastError } from "../lib/toast";
import { formatBytes } from "../lib/format";
import type { VM, VMCluster, VMCapability } from "../lib/types";
import { ProviderName, ObjectName } from "../components/ProviderName";
import { useVMObjectNames } from "../lib/hooks";
import { degradedProviderIds } from "../lib/vmNames";
import { nodeTone, type NodeTone } from "../lib/vmForms";
import { QueryError } from "../components/QueryError";

// Dot colour per node tone. The server sends up | down | maintenance | degraded | unknown.
const NODE_COLOR: Record<NodeTone, string> = {
  ok: "var(--success)",
  warn: "var(--warning)",
  down: "var(--danger)",
  unknown: "var(--state-pending)",
};

export function VMClusters() {
  const inventoryQ = useInventory();
  const clusters = inventoryQ.data?.clusters ?? [];
  const allVms = inventoryQ.data?.vms ?? [];

  const [expanded, setExpanded] = useState<string | null>(null);
  const { providerLabel } = useVMCapabilityLookup();
  const degradedIds = degradedProviderIds(inventoryQ.data);

  return (
    <div className="page">
      <PageHeader
        title="Clusters"
        subtitle="Hypervisor clusters and their node placement."
        actions={
          <ActionButton variant="ghost" iconOnly tooltip="Refresh" aria-label="Refresh" onClick={() => inventoryQ.refetch()}>
            <IconRefresh size={16} />
          </ActionButton>
        }
      />

      {inventoryQ.isError ? (
        <QueryError what="the inventory" error={inventoryQ.error} onRetry={() => inventoryQ.refetch()}>
          {inventoryQ.data ? " Showing the last snapshot that loaded." : null}
        </QueryError>
      ) : null}
      {degradedIds.map((id) => (
        <div key={id} className="banner warning" role="status">
          <span>
            <strong>{providerLabel(id)}</strong> did not answer the last refresh: its clusters may be missing or out of
            date below.
          </span>
        </div>
      ))}

      {inventoryQ.isLoading ? (
        <LoadingFill label="Loading clusters…" />
      ) : !inventoryQ.data ? null : clusters.length === 0 ? (
        <EmptyState icon={<IconNetworks size={40} />} title="No clusters" message="No hypervisor clusters are reported by any connected provider." />
      ) : (
        <div className="col" style={{ gap: "var(--sp-4)" }}>
          {clusters.map((c) => (
            <ClusterCard
              key={`${c.providerId}:${c.id}`}
              cluster={c}
              vms={allVms}
              open={expanded === `${c.providerId}:${c.id}`}
              onToggle={() =>
                setExpanded((cur) => (cur === `${c.providerId}:${c.id}` ? null : `${c.providerId}:${c.id}`))
              }
            />
          ))}
        </div>
      )}
    </div>
  );
}

function ClusterCard({
  cluster,
  vms,
  open,
  onToggle,
}: {
  cluster: VMCluster;
  vms: VM[];
  open: boolean;
  onToggle: () => void;
}) {
  const hostCount = cluster.hostIds?.length ?? 0;
  const vmCount = vms.filter((v) => v.providerId === cluster.providerId && v.clusterId === cluster.id).length;
  return (
    <div className="card">
      <div
        className="card-header"
        style={{ cursor: "pointer" }}
        onClick={onToggle}
        role="button"
        aria-expanded={open}
      >
        <div className="row" style={{ gap: "var(--sp-3)" }}>
          <span className="muted" style={{ transform: open ? "rotate(0deg)" : "rotate(-90deg)", transition: "transform 120ms" }}>
            <IconChevronDown size={16} />
          </span>
          <div className="col" style={{ gap: 0 }}>
            <span className="card-title" title={cluster.id}>
              <ObjectName kind="cluster" providerId={cluster.providerId} id={cluster.id} />
            </span>
            <span className="text-xs muted" title={cluster.providerId}>
              <ProviderName id={cluster.providerId} withKind />
            </span>
          </div>
        </div>
        <div className="row-wrap" style={{ gap: "var(--sp-2)" }}>
          {cluster.haEnabled ? <span className="chip">HA</span> : null}
          {cluster.drsEnabled ? <span className="chip">DRS</span> : null}
          <span className="chip">{hostCount} hosts</span>
          <span className="chip">{vmCount} VMs</span>
        </div>
      </div>
      {open ? (
        <div className="card-body" style={{ padding: 0 }}>
          <ClusterTopology pid={cluster.providerId} cid={cluster.id} vms={vms} />
        </div>
      ) : null}
    </div>
  );
}

function ClusterTopology({ pid, cid, vms }: { pid: string; cid: string; vms: VM[] }) {
  const topoQ = useVMClusterTopology(pid, cid, true);

  // The backend Topology carries node states + a vmId->nodeId placement map.
  // Build per-node VM lists from the inventory VMs using that placement (falling
  // back to the VM's hostId when a node has no explicit placement entry).
  const vmsByNode = useMemo(() => {
    const placement = topoQ.data?.placement ?? {};
    const byNode = new Map<string, VM[]>();
    for (const v of vms) {
      if (v.providerId !== pid) continue;
      const nodeId = placement[v.id] ?? v.hostId;
      if (!nodeId) continue;
      const list = byNode.get(nodeId) ?? [];
      list.push(v);
      byNode.set(nodeId, list);
    }
    return byNode;
  }, [topoQ.data, vms, pid]);

  if (topoQ.isLoading) return <LoadingFill label="Loading topology…" />;
  if (!topoQ.data) {
    return (
      <div style={{ padding: "var(--sp-4)" }}>
        {topoQ.isError ? (
          <QueryError what="the topology of this cluster" error={topoQ.error} onRetry={() => topoQ.refetch()} />
        ) : (
          <EmptyState
            icon={<IconNetworks size={28} />}
            title="Topology unavailable"
            message="The hypervisor returned no topology for this cluster."
          />
        )}
      </div>
    );
  }

  const nodes = topoQ.data.nodes ?? [];
  if (nodes.length === 0) {
    return (
      <div style={{ padding: "var(--sp-4)" }}>
        <EmptyState icon={<IconNetworks size={28} />} title="No nodes in this cluster" />
      </div>
    );
  }

  return (
    <div className="col" style={{ gap: "var(--sp-4)", padding: "var(--sp-4)" }}>
      {topoQ.isError ? (
        <QueryError what="the topology of this cluster" error={topoQ.error} onRetry={() => topoQ.refetch()}>
          {" Showing the last topology that loaded."}
        </QueryError>
      ) : null}
      {nodes.map((node) => (
        <NodePanel key={node.nodeId} pid={pid} node={node} vms={vmsByNode.get(node.nodeId) ?? []} />
      ))}
    </div>
  );
}

function NodePanel({ pid, node, vms }: { pid: string; node: import("../lib/types").VMClusterNode; vms: VM[] }) {
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { permissions } = useAuth();
  const { capsForProvider } = useVMCapabilityLookup();
  const caps = capsForProvider(pid) as VMCapability[] | undefined;

  const inMaintenance = node.state === "maintenance";
  const maintGate = gateVMMaintenance(caps, permissions);
  const names = useVMObjectNames();

  const [maintModalOpen, setMaintModalOpen] = useState(false);
  const [evacuate, setEvacuate] = useState(true);
  const [busy, setBusy] = useState(false);

  // Maintenance changes the node state (topology) AND, with an evacuation, where
  // the VMs run and the host state — both come from the inventory.
  const refreshAfterMaintenance = () => {
    queryClient.invalidateQueries({ queryKey: ["vm", "topology", pid] });
    queryClient.invalidateQueries({ queryKey: ["inventory"] });
    queryClient.invalidateQueries({ queryKey: ["vm", "hosts", pid] });
  };
  const hostName = names.host(pid, node.nodeId);

  const enterMaintenance = async () => {
    setBusy(true);
    try {
      // Rejects on an HTTP error AND when the returned hypervisor task failed.
      const task = await api.vmHostEnterMaintenance(pid, node.nodeId, evacuate);
      toast.success(
        task?.state === "succeeded" ? `${hostName} is in maintenance` : `${hostName}: maintenance requested`,
        task?.message,
      );
      setMaintModalOpen(false);
    } catch (err) {
      toastError(`${hostName} did not enter maintenance`, err);
    } finally {
      setBusy(false);
      refreshAfterMaintenance();
    }
  };

  const exitMaintenance = async () => {
    setBusy(true);
    try {
      const task = await api.vmHostExitMaintenance(pid, node.nodeId);
      toast.success(
        task?.state === "succeeded" ? `${hostName} is back in service` : `${hostName}: exit from maintenance requested`,
        task?.message,
      );
    } catch (err) {
      toastError(`${hostName} did not leave maintenance`, err);
    } finally {
      setBusy(false);
      refreshAfterMaintenance();
    }
  };

  const vmColumns: Column<VM>[] = [
    { key: "name", header: "VM", sortValue: (v) => v.name, cell: (v) => <span style={{ fontWeight: 600 }} className="truncate">{v.name}</span> },
    { key: "state", header: "State", sortValue: (v) => v.state, cell: (v) => <VMStateBadge state={v.state} raw={v.stateRaw} /> },
    { key: "vcpus", header: "vCPU", align: "right", sortValue: (v) => v.vcpus, cell: (v) => <span className="mono text-xs">{v.vcpus}</span> },
    { key: "memory", header: "RAM", align: "right", sortValue: (v) => v.memoryMb, cell: (v) => <span className="mono text-xs nowrap">{formatBytes(v.memoryMb * 1024 * 1024, 0)}</span> },
    { key: "guestOs", header: "Guest OS", sortValue: (v) => v.guestOs ?? "", cell: (v) => <span className="text-xs muted">{v.guestOs || "—"}</span> },
  ];

  const tone = nodeTone(node.state);

  return (
    <div className="card" style={{ background: "var(--bg-elevated, var(--bg-surface))" }}>
      <div className="card-header">
        <div className="row" style={{ gap: "var(--sp-3)" }}>
          <StatusDot color={NODE_COLOR[tone]} />
          <div className="col" style={{ gap: 0 }}>
            <span className="card-title" title={node.nodeId}>{hostName}</span>
            {node.message ? <span className="text-xs muted">{node.message}</span> : null}
          </div>
        </div>
        <div className="row-wrap" style={{ gap: "var(--sp-2)", alignItems: "center" }}>
          {node.state ? <span className="chip">{node.state}</span> : null}
          <span className="chip">{node.vmCount ?? vms.length} VMs</span>
          {inMaintenance ? (
            <ActionButton
              size="sm"
              variant="ghost"
              loading={busy}
              disabled={busy || !maintGate.allowed}
              tooltip={maintGate.allowed ? "Return this host to service" : maintGate.reason}
              onClick={exitMaintenance}
            >
              Exit Maintenance
            </ActionButton>
          ) : (
            <ActionButton
              size="sm"
              variant="ghost"
              disabled={busy || !maintGate.allowed}
              tooltip={maintGate.allowed ? "Put this host into maintenance" : maintGate.reason}
              onClick={() => setMaintModalOpen(true)}
            >
              Enter Maintenance
            </ActionButton>
          )}
        </div>
      </div>
      <div className="card-body" style={{ padding: 0 }}>
        <DataTable
          columns={vmColumns}
          rows={vms}
          rowKey={(v) => `${v.providerId}:${v.id}`}
          defaultSortKey="name"
          onRowClick={(v) => navigate(`/vms/${encodeURIComponent(v.providerId)}/${encodeURIComponent(v.id)}`)}
          emptyIcon={<IconVM size={28} />}
          emptyTitle="No VMs on this node"
        />
      </div>

      {maintModalOpen ? (
        <Modal
          open
          title={`Enter maintenance — ${hostName}`}
          busy={busy}
          onClose={() => setMaintModalOpen(false)}
          footer={
            <>
              <button className="btn" onClick={() => setMaintModalOpen(false)} disabled={busy}>
                Cancel
              </button>
              <ActionButton variant="primary" loading={busy} onClick={enterMaintenance}>
                Enter Maintenance
              </ActionButton>
            </>
          }
        >
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            <p className="text-sm muted">
              Marking <strong>{hostName}</strong> for maintenance drains it from scheduling. Optionally evacuate its running VMs
              to another host first via live migration.
            </p>
            <label className="checkbox-row">
              <input type="checkbox" checked={evacuate} onChange={(e) => setEvacuate(e.target.checked)} />
              <span>Evacuate running VMs (live-migrate to another host where available)</span>
            </label>
            <div className="banner info">
              <span>
                On a single-host hypervisor there is nowhere to evacuate to — the host is still marked maintenance and the VMs stay
                in place (the result message will say so).
              </span>
            </div>
          </div>
        </Modal>
      ) : null}
    </div>
  );
}
