// ui/src/views/Replication.tsx
//
// Cross-hypervisor VM REPLICATION (disaster recovery). It continuously/periodically
// replicates a VM from one hypervisor to a DIFFERENT one (e.g. KVM -> ESXi) on a
// schedule (the RPO target), and offers a one-click failover that powers on the
// replica on the target.
//
//   - a table of policies: source -> target, RPO target vs. measured RPO, last sync,
//     status badge, replica id;
//   - a create-policy wizard (source provider + VM, target provider + host, interval);
//   - per-policy actions: Run now, Failover (confirm dialog), and a history drawer.
//
// It mirrors Migration.tsx and reuses the SAME hypervisor-provider/VM hooks. The
// server schedules/runs the cycles (reusing the V2V engine) — this view only drives
// the policy CRUD + the run/failover actions and renders the live DR state.
//
// WHAT THIS VIEW MAY AND MAY NOT CLAIM (V1, 2026-08-09)
//
// The engine used to mark a policy idle with a fresh RPO after a V2V pass that moved
// no bytes, and Failover then powered that empty replica on (audit finding §3). This
// view amplified it: "Run now" toasted "Replication cycle complete" on any HTTP 200
// without looking at the returned cycle, and Failover toasted "Replica of X is now
// live". server/internal/replication/replication.go now refuses a cycle that cannot
// account for transferred bytes and refuses a failover onto a replica holding no
// verified data. Accordingly:
//
//   - a cycle is reported as complete only when the returned Cycle says ok=true;
//   - Failover is gated on state.replicaDataBytes > 0 — the same condition the server
//     enforces — so the operator meets the refusal before the click, not after;
//   - state.warnings / cycle.warning are rendered verbatim. They carry the truths the
//     status badge cannot: a Retain value the engine never applies, a consistency
//     snapshot that was skipped or could not be cleaned up;
//   - the "Retain (cycles)" input is gone. Nothing prunes replicas, so asking the
//     operator to size a retention was collecting a preference no code reads.

import { useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  useVMProviders,
  useVMs,
  useReplicationPolicies,
} from "../lib/hooks";
import { api } from "../lib/api";
import { useAuth } from "../lib/auth";
import { canAny } from "../lib/rbac";
import { PageHeader } from "../components/PageHeader";
import { DataTable, type Column } from "../components/DataTable";
import { SelectField, TextField } from "../components/Field";
import { ActionButton } from "../components/ActionButton";
import { LoadingFill } from "../components/Spinner";
import { StatusDot } from "../components/StatusDot";
import { ConfirmDestructiveDialog } from "../components/ConfirmDestructiveDialog";
import { Modal } from "../components/Modal";
import { IconRefresh, IconMigrate, IconAlert, IconCheck } from "../components/icons";
import { toast, toastError } from "../lib/toast";
import { timeAgo } from "../lib/format";
import type {
  ReplicationCycle,
  ReplicationPolicyView,
  ReplicationState,
  ReplicationStatus,
  VMHost,
} from "../lib/types";

const WRITE_PERMS = ["replication.write", "*"];

// The V1 replication engine added three fields that ui/src/lib/types.ts does not
// declare yet (that file belongs to another owner):
//   State.ReplicaDataBytes -> replicaDataBytes  (replication.go:117-120)
//   State.Warnings         -> warnings          (replication.go:128-130)
//   Cycle.Warning          -> warning           (replication.go:101-104)
// They are narrowed locally rather than reached through `any`, so the day types.ts
// carries them these two aliases collapse to their base types and can be deleted.
type ReplState = ReplicationState & {
  replicaDataBytes?: number;
  warnings?: string[];
};
type ReplCycle = ReplicationCycle & { warning?: string };

// replState is the single accessor for the extended state. Returning undefined for a
// policy the engine does not know keeps every caller on the same nullable shape.
function replState(p: ReplicationPolicyView | undefined): ReplState | undefined {
  return p?.state as ReplState | undefined;
}

// replicaHasData reports whether the LAST successful cycle is known to have written
// the source's data into the replica. This is the exact precondition Failover
// enforces server-side (replication.go:529-534): a replica id alone proves only that
// a VM was created on the target, not that it contains anything.
function replicaHasData(p: ReplicationPolicyView): boolean {
  return (replState(p)?.replicaDataBytes ?? 0) > 0;
}

function statusColor(s: ReplicationStatus | string): string {
  switch (s) {
    case "idle":
      return "var(--success)";
    case "syncing":
      return "var(--accent)";
    case "degraded":
      return "var(--warning)";
    case "error":
      return "var(--danger)";
    case "failed_over":
      return "var(--accent)";
    default:
      return "var(--muted)";
  }
}

function statusLabel(s: ReplicationStatus | string): string {
  return s === "failed_over" ? "failed over" : s;
}

// rpoText renders measured vs. target RPO, flagging a breach.
function rpoText(p: ReplicationPolicyView): { text: string; breach: boolean } {
  const target = p.intervalSeconds;
  const measured = p.state?.measuredRpoSeconds;
  if (measured == null || p.state?.lastSyncAt == null) {
    return { text: `target ${fmtSecs(target)} · never synced`, breach: false };
  }
  return {
    text: `${fmtSecs(measured)} / ${fmtSecs(target)}`,
    breach: measured > target && target > 0,
  };
}

function fmtSecs(s: number): string {
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.round(s / 60)}m`;
  return `${(s / 3600).toFixed(1)}h`;
}

function fmtBytes(n: number): string {
  if (!n) return "—";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(1)} ${u[i]}`;
}

export function Replication() {
  const queryClient = useQueryClient();
  const { permissions } = useAuth();
  const canWrite = canAny(permissions, WRITE_PERMS);

  const policiesQ = useReplicationPolicies();
  const policies = policiesQ.data ?? [];

  const [creating, setCreating] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [failoverTarget, setFailoverTarget] = useState<ReplicationPolicyView | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<ReplicationPolicyView | null>(null);
  const [historyTarget, setHistoryTarget] = useState<ReplicationPolicyView | null>(null);

  const invalidate = () =>
    queryClient.invalidateQueries({ queryKey: ["replication", "policies"] });

  const runNow = async (p: ReplicationPolicyView) => {
    setBusyId(p.id);
    try {
      // A refused cycle comes back as a 4xx and lands in the catch. Defensively, a
      // 200 carrying a cycle with ok=false is a FAILED cycle and is reported as one:
      // the toast must never outrank the record the History drawer will show. Same
      // guard as the backup path in useVMActions.tsx.
      const cyc = (await api.replicationRun(p.id)) as ReplCycle;
      if (cyc && cyc.ok === false) {
        toast.error("Replication cycle failed", cyc.error || p.name);
      } else if (cyc?.warning) {
        toast.warning("Replication cycle complete, with a warning", cyc.warning);
      } else {
        toast.success("Replication cycle complete", `${p.name} synced.`);
      }
      invalidate();
    } catch (err) {
      toastError("Run failed", err);
    } finally {
      setBusyId(null);
    }
  };

  const doFailover = async () => {
    if (!failoverTarget) return;
    try {
      // Report what the engine returned, not what the click intended. The engine
      // only powers the replica on when the target advertises CapPowerStart
      // (replication.go:538-545); with the policy marked failed-over either way,
      // "the replica is now live" was a claim this view could not make.
      const st = (await api.replicationFailover(failoverTarget.id)) as ReplState;
      toast.warning(
        "Failover executed",
        st?.replicaVmId
          ? `Policy ${failoverTarget.name} is failed over onto ${st.replicaVmId}; replication is paused. Confirm the replica is running on the target.`
          : `Policy ${failoverTarget.name} is failed over; replication is paused. Confirm the replica is running on the target.`,
      );
      invalidate();
    } catch (err) {
      toastError("Failover failed", err);
    }
  };

  const doDelete = async () => {
    if (!deleteTarget) return;
    try {
      await api.replicationDelete(deleteTarget.id);
      toast.success("Policy deleted", deleteTarget.name);
      invalidate();
    } catch (err) {
      toastError("Delete failed", err);
    }
  };

  const columns: Column<ReplicationPolicyView>[] = [
    {
      key: "name",
      header: "Policy",
      sortValue: (p) => p.name,
      cell: (p) => (
        <div className="col" style={{ gap: 2 }}>
          <span style={{ fontWeight: 600 }}>{p.name}</span>
          <span className="mono text-xs muted">{p.sourceVmId}</span>
        </div>
      ),
    },
    {
      key: "route",
      header: "Source → Target",
      cell: (p) => (
        <span className="chip chip-mono text-xs">
          {p.sourceProviderId} → {p.targetProviderId}
          {p.targetHostId ? `/${p.targetHostId}` : ""}
        </span>
      ),
    },
    {
      key: "rpo",
      header: "RPO (measured / target)",
      cell: (p) => {
        const { text, breach } = rpoText(p);
        return (
          <span className={`text-xs mono ${breach ? "" : "muted"}`} style={breach ? { color: "var(--warning)" } : undefined}>
            {text}
          </span>
        );
      },
    },
    {
      key: "lastSync",
      header: "Last sync",
      sortValue: (p) => p.lastSyncAt ?? 0,
      cell: (p) =>
        p.lastSyncAt ? (
          <span className="text-xs muted nowrap">{timeAgo(new Date(p.lastSyncAt * 1000).toISOString())}</span>
        ) : (
          <span className="text-xs muted">never</span>
        ),
    },
    {
      key: "status",
      header: "Status",
      sortValue: (p) => p.status,
      // The badge alone cannot say WHY a policy is in error, and "idle" cannot say
      // that its retention is not applied or its consistency snapshot was skipped.
      // Both the engine's lastError and its warnings are rendered here verbatim.
      cell: (p) => {
        const state = replState(p);
        const st = state?.status ?? (p.status as ReplicationStatus);
        const lastError = state?.lastError ?? p.lastError;
        const warnings = state?.warnings ?? [];
        return (
          <div className="col" style={{ gap: 2 }}>
            <span className="row" style={{ gap: "var(--sp-2)" }}>
              <StatusDot color={statusColor(st)} pulse={st === "syncing"} />
              {statusLabel(st)}
              {warnings.length ? (
                <span style={{ color: "var(--warning)" }} title={warnings.join("\n")}>
                  <IconAlert size={13} />
                </span>
              ) : null}
            </span>
            {lastError ? (
              <span className="text-xs" style={{ color: "var(--danger)" }} title={lastError}>
                {lastError.length > 90 ? `${lastError.slice(0, 90)}…` : lastError}
              </span>
            ) : null}
          </div>
        );
      },
    },
    {
      key: "replica",
      header: "Replica",
      // A replica id is not a replica: it proves a VM exists on the target, not that
      // it holds the source's data. replicaDataBytes is what the last successful
      // cycle actually wrote, and it is the figure Failover is decided on.
      cell: (p) => {
        const state = replState(p);
        const id = p.replicaVmId ?? state?.replicaVmId;
        if (!id) return <span className="text-xs muted">—</span>;
        return (
          <div className="col" style={{ gap: 2 }}>
            <span className="mono text-xs muted">{id}</span>
            {replicaHasData(p) ? (
              <span className="text-xs muted">{fmtBytes(state?.replicaDataBytes ?? 0)} of data</span>
            ) : (
              <span className="text-xs" style={{ color: "var(--warning)" }}>
                no data accounted for
              </span>
            )}
          </div>
        );
      },
    },
    {
      key: "actions",
      header: "",
      width: "260px",
      cell: (p) => {
        const state = replState(p);
        const failedOver = (state?.status ?? p.status) === "failed_over";
        const hasReplica = !!(p.replicaVmId ?? state?.replicaVmId);
        // The server refuses a failover onto a replica with 0 accounted bytes. Mirror
        // that condition here so the button greys out with the reason instead of
        // inviting a click that can only end in an error toast.
        const canFailover = hasReplica && replicaHasData(p);
        const failoverReason = failedOver
          ? "Already failed over"
          : !hasReplica
            ? "No replica has been created on the target yet"
            : !canFailover
              ? "The replica holds no verified data (0 bytes accounted for) — failing over would present an empty VM as the recovered workload"
              : "Power on the replica on the target";
        return (
          <div className="row" style={{ gap: "var(--sp-2)", justifyContent: "flex-end" }}>
            <ActionButton
              variant="ghost"
              loading={busyId === p.id}
              disabled={!canWrite || failedOver}
              tooltip={failedOver ? "Policy is failed over" : "Trigger a replication cycle now"}
              onClick={() => runNow(p)}
            >
              Run now
            </ActionButton>
            <ActionButton
              variant="ghost"
              disabled={!canWrite || failedOver || !canFailover}
              tooltip={failoverReason}
              onClick={() => setFailoverTarget(p)}
            >
              Failover
            </ActionButton>
            <ActionButton variant="ghost" onClick={() => setHistoryTarget(p)} tooltip="View cycle history">
              History
            </ActionButton>
            <ActionButton
              variant="ghost"
              disabled={!canWrite}
              tooltip="Delete policy"
              onClick={() => setDeleteTarget(p)}
            >
              Delete
            </ActionButton>
          </div>
        );
      },
    },
  ];

  return (
    <div className="page">
      <PageHeader
        title="Replication (DR)"
        subtitle="Continuously replicate a VM to a DIFFERENT hypervisor for disaster recovery, with RPO tracking and one-click failover."
        actions={
          <div className="row" style={{ gap: "var(--sp-2)" }}>
            <ActionButton variant="ghost" iconOnly tooltip="Refresh" aria-label="Refresh" onClick={() => policiesQ.refetch()}>
              <IconRefresh size={16} />
            </ActionButton>
            <ActionButton variant="primary" disabled={!canWrite} onClick={() => setCreating(true)}>
              <IconMigrate size={15} />
              New policy
            </ActionButton>
          </div>
        }
      />

      <div className="card">
        <div className="card-header">
          <span className="card-title">Replication policies</span>
          <span className="text-xs muted">{policies.length}</span>
        </div>
        <div className="card-body" style={{ padding: 0 }}>
          {policiesQ.isLoading ? (
            <LoadingFill label="Loading policies…" />
          ) : (
            <DataTable
              columns={columns}
              rows={policies}
              rowKey={(p) => p.id}
              defaultSortKey="name"
              defaultSortDir="asc"
              emptyIcon={<IconRefresh size={32} />}
              emptyTitle="No replication policies yet"
              emptyMessage="Create a policy to replicate a VM to another hypervisor for DR."
            />
          )}
        </div>
      </div>

      {creating ? (
        <CreatePolicyModal
          onClose={() => setCreating(false)}
          onCreated={() => {
            setCreating(false);
            invalidate();
          }}
        />
      ) : null}

      <ConfirmDestructiveDialog
        open={!!failoverTarget}
        title="Fail over to replica?"
        variant="primary"
        confirmLabel="Fail over"
        description={
          <div className="col" style={{ gap: "var(--sp-3)" }}>
            <span>
              This marks <strong>{failoverTarget?.name}</strong> as failed over and PAUSES further
              replication. Use it when the source is lost. The replica is powered on where the target
              hypervisor supports it — confirm on the target that it is running and that the data is
              the data you expect.
            </span>
            <span className="text-xs muted">
              Last verified replica contents:{" "}
              {failoverTarget && replicaHasData(failoverTarget)
                ? fmtBytes(replState(failoverTarget)?.replicaDataBytes ?? 0)
                : "none"}
              .
            </span>
          </div>
        }
        onConfirm={doFailover}
        onClose={() => setFailoverTarget(null)}
      />

      <ConfirmDestructiveDialog
        open={!!deleteTarget}
        title="Delete replication policy?"
        confirmLabel="Delete"
        description={
          <span>
            This removes the policy <strong>{deleteTarget?.name}</strong> and stops its schedule. The existing replica
            VM on the target is NOT deleted.
          </span>
        }
        onConfirm={doDelete}
        onClose={() => setDeleteTarget(null)}
      />

      {historyTarget ? (
        <HistoryModal policy={historyTarget} onClose={() => setHistoryTarget(null)} />
      ) : null}
    </div>
  );
}

/* ============================ create wizard ============================ */

function CreatePolicyModal({ onClose, onCreated }: { onClose: () => void; onCreated: () => void }) {
  const providersQ = useVMProviders();
  const providers = providersQ.data ?? [];

  const [name, setName] = useState("");
  const [sourceProviderId, setSourceProviderId] = useState("");
  const [sourceVmId, setSourceVmId] = useState("");
  const [targetProviderId, setTargetProviderId] = useState("");
  const [targetHostId, setTargetHostId] = useState("");
  const [intervalSeconds, setIntervalSeconds] = useState("300");
  const [enabled, setEnabled] = useState(true);
  const [busy, setBusy] = useState(false);

  const sourceVmsQ = useVMs(sourceProviderId, !!sourceProviderId);
  const sourceVms = sourceVmsQ.data ?? [];

  const targetHostsQ = useQuery<VMHost[]>({
    queryKey: ["vm", "hosts", targetProviderId],
    queryFn: () => api.vmHosts(targetProviderId),
    enabled: !!targetProviderId,
  });
  const targetHosts = targetHostsQ.data ?? [];

  const valid = useMemo(
    () =>
      name.trim() !== "" &&
      sourceProviderId !== "" &&
      sourceVmId !== "" &&
      targetProviderId !== "" &&
      targetProviderId !== sourceProviderId &&
      Number(intervalSeconds) > 0,
    [name, sourceProviderId, sourceVmId, targetProviderId, intervalSeconds],
  );

  const submit = async () => {
    if (!valid) return;
    setBusy(true);
    try {
      await api.replicationCreate({
        name: name.trim(),
        sourceProviderId,
        sourceVmId,
        targetProviderId,
        targetHostId: targetHostId || undefined,
        intervalSeconds: Number(intervalSeconds),
        // retain is DEAD SURFACE: the engine never prunes a replica, and grepping
        // server/internal/replication for "Retain" finds only the field declaration
        // and the warning it raises about itself (replication.go:74-85, :243-251).
        // The "Retain (cycles)" input that used to sit next to the interval is gone,
        // so no operator preference is being discarded here; 0 is sent because
        // ReplicationPolicyInput.retain is a required property in ui/src/lib/types.ts
        // (a file this change does not own). The store still coerces it to its own
        // default of 5 (store/replication.go:92), which is why every policy carries
        // the engine's "retain is NOT applied" warning until the field is deleted
        // from api/replication.go:24,41,67, store/replication.go:24,92 and types.ts.
        retain: 0,
        enabled,
      });
      toast.success("Policy created", name.trim());
      onCreated();
    } catch (err) {
      toastError("Create failed", err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal open title="New replication policy" onClose={onClose} wide>
      <div className="col" style={{ gap: "var(--sp-4)" }}>
        <TextField label="Policy name" placeholder="e.g. payroll-db DR" value={name} onChange={(e) => setName(e.target.value)} />

        <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
          <div style={{ flex: "1 1 220px" }}>
            <SelectField
              label="Source hypervisor"
              value={sourceProviderId}
              onChange={(e) => {
                setSourceProviderId(e.target.value);
                setSourceVmId("");
              }}
            >
              <option value="">Select a provider…</option>
              {providers.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.id} ({p.kind})
                </option>
              ))}
            </SelectField>
          </div>
          <div style={{ flex: "1 1 220px" }}>
            <SelectField
              label="Source VM"
              value={sourceVmId}
              disabled={!sourceProviderId || sourceVmsQ.isLoading}
              onChange={(e) => setSourceVmId(e.target.value)}
            >
              <option value="">{sourceVmsQ.isLoading ? "Loading…" : "Select a VM…"}</option>
              {sourceVms.map((v) => (
                <option key={v.id} value={v.id}>
                  {v.name}
                </option>
              ))}
            </SelectField>
          </div>
        </div>

        <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
          <div style={{ flex: "1 1 220px" }}>
            <SelectField
              label="Target hypervisor (must differ)"
              value={targetProviderId}
              onChange={(e) => {
                setTargetProviderId(e.target.value);
                setTargetHostId("");
              }}
            >
              <option value="">Select a provider…</option>
              {providers
                .filter((p) => p.id !== sourceProviderId)
                .map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.id} ({p.kind})
                  </option>
                ))}
            </SelectField>
          </div>
          <div style={{ flex: "1 1 220px" }}>
            <SelectField
              label="Target host (optional)"
              value={targetHostId}
              disabled={!targetProviderId || targetHostsQ.isLoading}
              onChange={(e) => setTargetHostId(e.target.value)}
            >
              <option value="">Auto / any host</option>
              {targetHosts.map((h) => (
                <option key={h.id} value={h.id}>
                  {h.name}
                </option>
              ))}
            </SelectField>
          </div>
        </div>

        <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-end" }}>
          <div style={{ flex: "1 1 180px" }}>
            <TextField
              label="Interval / RPO target (seconds)"
              type="number"
              value={intervalSeconds}
              onChange={(e) => setIntervalSeconds(e.target.value)}
            />
          </div>
          {/* "Retain (cycles)" used to sit here. Removed 2026-08-09: nothing prunes a
              replica, so the input collected a retention guarantee no code enforces
              (audit finding §9). See the comment on `retain: 0` in submit(). */}
          <label className="checkbox-row" style={{ paddingBottom: 8 }}>
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            <span>Enabled (schedule immediately)</span>
          </label>
        </div>

        <div className="row" style={{ gap: "var(--sp-2)", justifyContent: "flex-end" }}>
          <ActionButton variant="ghost" onClick={onClose}>
            Cancel
          </ActionButton>
          <ActionButton variant="primary" loading={busy} disabled={!valid} onClick={submit}>
            Create policy
          </ActionButton>
        </div>
      </div>
    </Modal>
  );
}

/* ============================ history drawer ============================ */

function HistoryModal({ policy, onClose }: { policy: ReplicationPolicyView; onClose: () => void }) {
  // The list endpoint already embeds the live state (incl. history); re-read the
  // single policy for the freshest history while open.
  const q = useQuery<ReplicationPolicyView>({
    queryKey: ["replication", "policy", policy.id],
    queryFn: () => api.replicationPolicy(policy.id),
    refetchInterval: 5000,
    initialData: policy,
  });
  const state = replState(q.data);
  const history = ([...(state?.history ?? [])] as ReplCycle[]).reverse();
  const warnings = state?.warnings ?? [];

  return (
    <Modal open title={`History — ${policy.name}`} onClose={onClose} wide>
      <div className="col" style={{ gap: "var(--sp-3)" }}>
        <div className="row-wrap" style={{ gap: "var(--sp-2)" }}>
          <span className="chip text-xs">cycles: {state?.cycleCount ?? 0}</span>
          <span className="chip text-xs">RPO target: {fmtSecs(policy.intervalSeconds)}</span>
          {state?.measuredRpoSeconds != null && state?.lastSyncAt != null ? (
            <span className="chip text-xs">measured RPO: {fmtSecs(state.measuredRpoSeconds)}</span>
          ) : null}
          <span className="chip text-xs">transferred: {fmtBytes(state?.bytesTransferred ?? 0)}</span>
          <span className="chip text-xs">in replica: {fmtBytes(state?.replicaDataBytes ?? 0)}</span>
        </div>

        {/* Policy-level truths that are not cycle failures — today: a Retain value
            the engine accepts and never applies. Server-authored text, rendered
            verbatim so it stays correct when the engine's list changes. */}
        {warnings.length ? (
          <div className="banner warning">
            <span style={{ color: "var(--warning)" }}>
              <IconAlert size={16} />
            </span>
            <div className="col" style={{ gap: 2, flex: 1 }}>
              {warnings.map((w, i) => (
                <span key={i} className="text-sm">
                  {w}
                </span>
              ))}
            </div>
          </div>
        ) : null}

        {state?.lastError ? (
          <div className="banner danger">
            <span style={{ color: "var(--danger)" }}>
              <IconAlert size={16} />
            </span>
            <span className="text-sm">{state.lastError}</span>
          </div>
        ) : null}

        {history.length === 0 ? (
          <span className="text-sm muted">No cycles have run yet.</span>
        ) : (
          <div className="col" style={{ gap: "var(--sp-2)" }}>
            {history.map((c, i) => (
              <div key={i} className="col" style={{ gap: 2, padding: "6px 0", borderBottom: "1px solid var(--border)" }}>
                <div className="row" style={{ gap: "var(--sp-3)", alignItems: "center" }}>
                  <span style={{ color: c.ok ? "var(--success)" : "var(--danger)" }}>
                    {c.ok ? <IconCheck size={15} /> : <IconAlert size={15} />}
                  </span>
                  <span className="text-xs muted nowrap" style={{ width: 120 }}>
                    {c.startedAt ? timeAgo(c.startedAt) : "—"}
                  </span>
                  <span className="chip text-xs">{c.firstCycle ? "initial" : "resync"}</span>
                  <span className="text-xs muted">{(c.durationMs / 1000).toFixed(1)}s</span>
                  <span className="text-xs muted">{fmtBytes(c.bytesTransferred)}</span>
                </div>
                {c.error ? (
                  <span className="text-xs" style={{ color: "var(--danger)" }}>
                    {c.error}
                  </span>
                ) : null}
                {/* A cycle can succeed and still have left the source in a state the
                    operator must know about (skipped or unremovable consistency
                    snapshot), so this renders independently of c.ok / c.error. */}
                {c.warning ? (
                  <span className="text-xs" style={{ color: "var(--warning)" }}>
                    {c.warning}
                  </span>
                ) : null}
              </div>
            ))}
          </div>
        )}
      </div>
    </Modal>
  );
}
