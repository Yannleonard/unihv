// ui/src/components/RecentTasksBar.tsx
//
// Lot 1 — a slim, collapsible bottom bar (vSphere "Recent Tasks / Alarms"), mounted
// in AppShell. Two tabs:
//   • Recent Tasks — recent api.audit() rows (action humanized, target, actor, time,
//     status), refreshed live by the existing events WS (parent invalidates the
//     ["audit","recent"] query on each event).
//   • Alarms — degraded/disconnected hosts+providers and recent error/denied audit
//     rows (the same single source as the TopBar "Degraded" pill).
//
// Reuses existing chrome only: StatusDot, the icon set, surfaces/tokens. No new deps.

import { useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { onMutation, api } from "../lib/api";
import { useHosts, useActiveAlarms } from "../lib/hooks";
import { StatusDot } from "./StatusDot";
import { Spinner } from "./Spinner";
import { humanizeAction, timeAgo } from "../lib/format";
import {
  IconCheck,
  IconAlert,
  IconRefresh,
  IconChevronDown,
} from "./icons";
import type { AuditEntry } from "../lib/types";
import { useVMCapabilityLookup, useVMObjectNames } from "../lib/hooks";
import { hostNeedsAttention } from "../lib/engine";

const COLLAPSE_KEY = "castor.tasksbar.collapsed";

type TaskFilter = "all" | "running" | "failed";

function statusGlyph(result: string) {
  if (result === "success") return <span style={{ color: "var(--success)" }}><IconCheck size={14} /></span>;
  if (result === "error" || result === "denied") return <span style={{ color: "var(--danger)" }}><IconAlert size={14} /></span>;
  return <span style={{ color: "var(--text-muted)" }}><IconRefresh size={14} /></span>;
}

export function RecentTasksBar() {
  // Audit rows name their target when the backend knows it; otherwise resolve the
  // raw id (a hypervisor connection UUID, a Xen OpaqueRef, …) to a human name.
  const objNames = useVMObjectNames();
  const { providerName } = useVMCapabilityLookup();
  const taskTarget = (r: { targetName: string; targetId: string; targetType: string; scopeId: string | null }) => {
    if (r.targetName) return r.targetName;
    if (!r.targetId) return r.targetType;
    const viaVm = objNames.vm(r.scopeId ?? undefined, r.targetId);
    if (viaVm !== r.targetId) return viaVm;
    return providerName(r.targetId);
  };
  const navigate = useNavigate();
  const [collapsed, setCollapsed] = useState<boolean>(() => localStorage.getItem(COLLAPSE_KEY) === "1");
  const [tab, setTab] = useState<"tasks" | "alarms">("tasks");
  const [filter, setFilter] = useState<TaskFilter>("all");

  // Recent tasks from the audit log. The events WS in AppShell invalidates this
  // key, so the bar reflects in-flight actions within ~1s. Cheap, no new backend.
  const auditQ = useQuery({
    queryKey: ["audit", "recent"],
    queryFn: () => api.audit({ limit: 25 }),
    refetchInterval: 15_000,
  });
  // A mutation that just succeeded has written its audit row: show it now rather
  // than at the next 15 s poll (twice, as a long task's row can land a bit later).
  const refetchAudit = auditQ.refetch;
  useEffect(() => {
    const timers = new Set<number>();
    const off = onMutation(() => {
      for (const ms of [400, 2500]) {
        const t = window.setTimeout(() => {
          timers.delete(t);
          void refetchAudit();
        }, ms);
        timers.add(t);
      }
    });
    return () => {
      off();
      timers.forEach((t) => window.clearTimeout(t));
    };
  }, [refetchAudit]);
  const { data: hosts } = useHosts();
  // Real vSphere-style alarms (engine-evaluated threshold rules). The Alarms tab
  // surfaces these firing instances alongside degraded hosts + recent failures.
  const { data: activeAlarms } = useActiveAlarms();

  const rows: AuditEntry[] = (auditQ.data?.items ?? []).filter((r) => r.targetType !== "auth");
  const tasks = rows.filter((r) => {
    if (filter === "failed") return r.result === "error" || r.result === "denied";
    if (filter === "running") return false; // audit rows are completed; in-flight surfaced via WS refresh
    return true;
  });

  // Alarms: REAL engine alarms (firing instances) + degraded/disconnected hosts +
  // recent error/denied audit rows.
  const firingAlarms = activeAlarms ?? [];
  // A host with NO container engine ("not_connected") is a normal install, not
  // an alarm: only a lost engine ("down") or a degraded one counts.
  const hostAlarms = (hosts ?? []).filter(hostNeedsAttention);
  const auditAlarms = rows.filter((r) => r.result === "error" || r.result === "denied").slice(0, 12);
  const criticalCount =
    firingAlarms.filter((a) => a.severity === "critical").length +
    hostAlarms.filter((h) => h.status !== "connected").length;
  const alarmTotal = firingAlarms.length + hostAlarms.length + auditAlarms.length;

  const toggle = () => {
    setCollapsed((v) => {
      const next = !v;
      localStorage.setItem(COLLAPSE_KEY, next ? "1" : "0");
      return next;
    });
  };

  const jumpToTask = (r: AuditEntry) => {
    if (r.targetType === "vm" && r.targetId.includes(":")) {
      const [pid, id] = r.targetId.split(":");
      navigate(`/vms/${encodeURIComponent(pid!)}/${encodeURIComponent(id!)}`);
    }
  };

  return (
    <div className={`tasksbar${collapsed ? " collapsed" : ""}`}>
      <div className="tasksbar-head">
        <button className={`tasksbar-tab${tab === "tasks" ? " active" : ""}`} onClick={() => { setTab("tasks"); setCollapsed(false); }}>
          {tab === "tasks" && auditQ.isFetching ? <Spinner /> : <IconRefresh size={13} />}
          Recent Tasks
          {tasks.length ? <span className="tasksbar-count">{tasks.length}</span> : null}
        </button>
        <button className={`tasksbar-tab${tab === "alarms" ? " active" : ""}`} onClick={() => { setTab("alarms"); setCollapsed(false); }}>
          <IconAlert size={13} style={{ color: alarmTotal ? "var(--warning)" : undefined }} />
          Alarms
          {alarmTotal ? (
            <span className={`tasksbar-count ${criticalCount ? "danger" : "warn"}`}>{alarmTotal}</span>
          ) : null}
        </button>
        <span className="tasksbar-spacer" />
        <button className="tasksbar-toggle" onClick={toggle} aria-label={collapsed ? "Expand tasks" : "Collapse tasks"} title={collapsed ? "Expand" : "Collapse"}>
          <IconChevronDown size={16} style={{ transform: collapsed ? "rotate(0deg)" : "rotate(180deg)" }} />
        </button>
      </div>

      {!collapsed ? (
        tab === "tasks" ? (
          <div className="tasksbar-body">
            <div className="tasksbar-chips">
              {(["all", "running", "failed"] as TaskFilter[]).map((f) => (
                <button key={f} className={`tasksbar-chip${filter === f ? " active" : ""}`} onClick={() => setFilter(f)}>
                  {f === "all" ? "All" : f === "running" ? "Running" : "Failed"}
                </button>
              ))}
            </div>
            {auditQ.isLoading ? (
              <div className="tasksbar-empty"><Spinner /> Loading tasks…</div>
            ) : tasks.length === 0 ? (
              <div className="tasksbar-empty">No recent tasks.</div>
            ) : (
              tasks.map((r) => (
                <button
                  key={r.id}
                  className="task-row"
                  onClick={() => jumpToTask(r)}
                  title={r.result === "success" ? "Open object" : `${r.result}${r.httpStatus ? ` (HTTP ${r.httpStatus})` : ""}${r.requestId ? ` · request ${r.requestId}` : ""}`}
                >
                  {statusGlyph(r.result)}
                  <span className="task-name">{humanizeAction(r.action)}</span>
                  <span className="task-target truncate" title={r.targetId || undefined}>
                    {taskTarget(r)}
                  </span>
                  <span className="task-actor">{r.actorName}</span>
                  <span className="task-time">{timeAgo(r.tsEpoch || r.ts)}</span>
                </button>
              ))
            )}
          </div>
        ) : (
          <div className="tasksbar-body">
            {alarmTotal === 0 ? (
              <div className="tasksbar-empty">No active alarms.</div>
            ) : (
              <>
                {firingAlarms.map((a) => {
                  const critical = a.severity === "critical";
                  const valueText =
                    a.metric === "state"
                      ? `state = ${a.stateRaw}`
                      : a.metric === "storage_pct" || a.metric === "cpu" || a.metric === "memory"
                        ? `${a.metric} ${a.value.toFixed(0)}%`
                        : `${a.metric} ${a.value.toFixed(0)}`;
                  return (
                    <div key={`alarm-${a.id}`} className="task-row">
                      <span style={{ color: critical ? "var(--danger)" : "var(--warning)" }}><IconAlert size={14} /></span>
                      <span className="task-name">{a.definitionName}</span>
                      <span className="task-target truncate">
                        {a.objectType} {a.objectName} — {valueText}
                      </span>
                      <span className="task-actor">{a.severity}</span>
                      <span className="task-time">{timeAgo(a.raisedAt)}</span>
                    </div>
                  );
                })}
                {hostAlarms.map((h) => {
                  const critical = h.status === "down";
                  return (
                    <div key={`host-${h.id}`} className="task-row">
                      <span style={{ color: critical ? "var(--danger)" : "var(--warning)" }}><IconAlert size={14} /></span>
                      <span className="task-name">{h.name}</span>
                      <span className="task-target">
                        {critical ? "Container engine not responding" : "Provider degraded"}
                      </span>
                      <span className="task-actor"><StatusDot hostStatus={h.status} /></span>
                      <span className="task-time">{critical ? "critical" : "warning"}</span>
                    </div>
                  );
                })}
                {auditAlarms.map((r) => (
                  <div key={`audit-${r.id}`} className="task-row">
                    <span style={{ color: "var(--danger)" }}><IconAlert size={14} /></span>
                    <span className="task-name">{humanizeAction(r.action)}</span>
                    <span className="task-target truncate">
                      {(r.targetName || r.targetId || r.targetType)} — {r.result}
                    </span>
                    <span className="task-actor">{r.actorName}</span>
                    <span className="task-time">{timeAgo(r.tsEpoch || r.ts)}</span>
                  </div>
                ))}
              </>
            )}
          </div>
        )
      ) : null}
    </div>
  );
}
