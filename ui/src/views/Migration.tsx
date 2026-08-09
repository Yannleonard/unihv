// ui/src/views/Migration.tsx
//
// V2V cross-hypervisor migration wizard:
//   1. pick source provider + VM and a target provider (+ optional name/power-on)
//   2. run POST /v2v/preflight -> show ok / blocking issues + the disk-format
//      conversion (sourceFormat -> targetFormat, sourceKind -> targetKind)
//   3. POST /v2v/migrate -> enqueue, then poll GET /v2v/jobs/{id} and render a
//      progress bar (phase + percent + message) until it reaches a terminal phase.
// A recent-jobs table (GET /v2v/jobs) sits below, polled live.
//
// WHAT THIS VIEW MAY AND MAY NOT CLAIM (V1, 2026-08-09)
//
// The engine no longer fabricates a completed migration. It used to pipe the
// converted disk into io.Discard, size an empty VM from the byte count and report
// phase "done" at 100 % — and this view rendered "Migration complete" over it
// (audit finding §1). server/internal/migrate/migrate.go now refuses in Preflight
// and in Run, because no provider exposes a disk-import seam, so:
//
//   - Preflight returns ok=false with a blocking issue naming the target provider.
//     "Start migration" is therefore gated on a PASSING preflight, not merely on
//     "no preflight has contradicted me yet" — an ungated button meant the operator
//     met the refusal only after enqueuing a job.
//   - phase "done" is currently unreachable. The completion block below is kept for
//     the day the import seam lands, but it only claims a migration produced
//     something when the server NAMES what it produced (targetVmId). A "done" with
//     no target id is rendered as the anomaly it is.
//   - a failed job always renders its server-supplied error; a failure with no
//     message says so rather than showing an idle progress bar.

import { useMemo, useState } from "react";
import { useVMProviders, useVMs, useV2VJobs } from "../lib/hooks";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../lib/api";
import { PageHeader } from "../components/PageHeader";
import { DataTable, type Column } from "../components/DataTable";
import { SelectField, TextField } from "../components/Field";
import { ActionButton } from "../components/ActionButton";
import { LoadingFill } from "../components/Spinner";
import { EmptyState } from "../components/EmptyState";
import { StatusDot } from "../components/StatusDot";
import { IconMigrate, IconRefresh, IconCheck, IconAlert } from "../components/icons";
import { toastError } from "../lib/toast";
import { timeAgo } from "../lib/format";
import type { V2VPreflightResult, V2VProgress } from "../lib/types";

// Terminal phases: stop polling the single-job query once reached.
function isTerminal(phase: string): boolean {
  return phase === "done" || phase === "failed";
}

function phaseColor(phase: string): string {
  if (phase === "done") return "var(--success)";
  if (phase === "failed") return "var(--danger)";
  return "var(--accent)";
}

export function Migration() {
  const queryClient = useQueryClient();
  const providersQ = useVMProviders();
  const providers = providersQ.data ?? [];

  const [sourceProviderId, setSourceProviderId] = useState("");
  const [sourceVmId, setSourceVmId] = useState("");
  const [targetProviderId, setTargetProviderId] = useState("");
  const [targetName, setTargetName] = useState("");
  const [powerOn, setPowerOn] = useState(false);

  const [preflight, setPreflight] = useState<V2VPreflightResult | null>(null);
  const [preflightBusy, setPreflightBusy] = useState(false);
  const [migrateBusy, setMigrateBusy] = useState(false);
  const [activeJobId, setActiveJobId] = useState<string | null>(null);

  const sourceVmsQ = useVMs(sourceProviderId, !!sourceProviderId);
  const sourceVms = sourceVmsQ.data ?? [];

  const jobsQ = useV2VJobs(true);

  // Poll the active job until terminal.
  const activeJobQ = useQuery<V2VProgress>({
    queryKey: ["v2v", "job", activeJobId],
    queryFn: () => api.v2vJob(activeJobId as string),
    enabled: !!activeJobId,
    refetchInterval: (q) => (q.state.data && isTerminal(q.state.data.phase) ? false : 2000),
  });

  const request = useMemo(
    () => ({
      sourceProviderId,
      sourceVmId,
      targetProviderId,
      targetName: targetName.trim() || undefined,
      powerOnAfter: powerOn,
    }),
    [sourceProviderId, sourceVmId, targetProviderId, targetName, powerOn],
  );

  const formValid = !!sourceProviderId && !!sourceVmId && !!targetProviderId;

  const runPreflight = async () => {
    if (!formValid) return;
    setPreflightBusy(true);
    setPreflight(null);
    try {
      const res = await api.v2vPreflight(request);
      setPreflight(res);
    } catch (err) {
      toastError("Preflight failed", err);
    } finally {
      setPreflightBusy(false);
    }
  };

  const runMigrate = async () => {
    if (!formValid) return;
    setMigrateBusy(true);
    try {
      const res = await api.v2vMigrate(request);
      setActiveJobId(res.id);
      queryClient.invalidateQueries({ queryKey: ["v2v", "jobs"] });
    } catch (err) {
      toastError("Migration failed", err);
    } finally {
      setMigrateBusy(false);
    }
  };

  // Reset preflight/job when the selection changes.
  const onSourceProvider = (id: string) => {
    setSourceProviderId(id);
    setSourceVmId("");
    setPreflight(null);
  };

  const jobColumns: Column<V2VProgress>[] = [
    {
      key: "id",
      header: "Job",
      sortValue: (j) => j.id,
      cell: (j) => <span className="mono text-xs">{j.id}</span>,
    },
    {
      key: "source",
      header: "Source",
      cell: (j) => <span className="mono text-xs muted truncate" style={{ maxWidth: 220, display: "inline-block" }}>{j.sourceProviderId ? `${j.sourceProviderId}/${j.sourceVmId ?? ""}` : j.sourceVmId ?? "—"}</span>,
    },
    {
      key: "target",
      header: "Target",
      cell: (j) => <span className="mono text-xs muted truncate" style={{ maxWidth: 220, display: "inline-block" }}>{j.targetProviderId ? `${j.targetProviderId}/${j.targetVmId ?? ""}` : j.targetVmId ?? "—"}</span>,
    },
    {
      key: "phase",
      header: "Phase",
      sortValue: (j) => j.phase,
      cell: (j) => (
        <span className="row" style={{ gap: "var(--sp-2)" }}>
          <StatusDot color={phaseColor(j.phase)} pulse={!isTerminal(j.phase)} />
          {j.phase}
        </span>
      ),
    },
    {
      key: "percent",
      header: "Progress",
      width: "180px",
      cell: (j) => <ProgressBar percent={j.percent} color={phaseColor(j.phase)} />,
    },
    {
      key: "updated",
      header: "Updated",
      sortValue: (j) => j.updatedAt ?? "",
      cell: (j) => <span className="text-xs muted nowrap">{j.updatedAt ? timeAgo(j.updatedAt) : "—"}</span>,
    },
  ];

  return (
    <div className="page">
      <PageHeader
        title="Migration (V2V)"
        subtitle="Move a VM between hypervisors — export, convert, transfer, import."
        actions={
          <ActionButton variant="ghost" iconOnly tooltip="Refresh jobs" aria-label="Refresh jobs" onClick={() => jobsQ.refetch()}>
            <IconRefresh size={16} />
          </ActionButton>
        }
      />

      {/* ---- wizard ---- */}
      <div className="card">
        <div className="card-header">
          <span className="card-title">New migration</span>
        </div>
        <div className="card-body col" style={{ gap: "var(--sp-4)" }}>
          <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
            <div style={{ flex: "1 1 240px" }}>
              <SelectField label="Source hypervisor" value={sourceProviderId} onChange={(e) => onSourceProvider(e.target.value)}>
                <option value="">Select a provider…</option>
                {providers.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.id} ({p.kind})
                  </option>
                ))}
              </SelectField>
            </div>
            <div style={{ flex: "1 1 240px" }}>
              <SelectField
                label="Source VM"
                value={sourceVmId}
                disabled={!sourceProviderId || sourceVmsQ.isLoading}
                onChange={(e) => {
                  setSourceVmId(e.target.value);
                  setPreflight(null);
                }}
              >
                <option value="">{sourceVmsQ.isLoading ? "Loading…" : "Select a VM…"}</option>
                {sourceVms.map((v) => (
                  <option key={v.id} value={v.id}>
                    {v.name}
                  </option>
                ))}
              </SelectField>
            </div>
            <div style={{ flex: "1 1 240px" }}>
              <SelectField
                label="Target hypervisor"
                value={targetProviderId}
                onChange={(e) => {
                  setTargetProviderId(e.target.value);
                  setPreflight(null);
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
          </div>

          <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-end" }}>
            <div style={{ flex: "1 1 240px" }}>
              <TextField
                label="Target VM name (optional)"
                placeholder="Defaults to the source name"
                value={targetName}
                onChange={(e) => setTargetName(e.target.value)}
              />
            </div>
            <label className="checkbox-row" style={{ paddingBottom: 8 }}>
              <input type="checkbox" checked={powerOn} onChange={(e) => setPowerOn(e.target.checked)} />
              <span>Power on after import</span>
            </label>
            <span className="spacer" />
            <div className="row" style={{ gap: "var(--sp-2)" }}>
              <ActionButton variant="ghost" loading={preflightBusy} disabled={!formValid} onClick={runPreflight}>
                Run preflight
              </ActionButton>
              {/* Gated on a preflight that PASSED. Before V1 this button was enabled
                  whenever no preflight had run, so the operator learned that the
                  target has no disk-import path only after a job had been enqueued.
                  Preflight is the only surface that carries the server's reason. */}
              <ActionButton
                variant="primary"
                loading={migrateBusy}
                disabled={!formValid || !preflight?.ok}
                tooltip={
                  !preflight
                    ? "Run preflight first — it reports what the target hypervisor can and cannot do"
                    : !preflight.ok
                      ? "Resolve the preflight issues first"
                      : undefined
                }
                onClick={runMigrate}
              >
                <IconMigrate size={15} />
                Start migration
              </ActionButton>
            </div>
          </div>

          {preflight ? <PreflightResult result={preflight} /> : null}
        </div>
      </div>

      {/* ---- active job progress ---- */}
      {activeJobId && activeJobQ.data ? <ActiveJobCard job={activeJobQ.data} /> : null}

      {/* ---- recent jobs ---- */}
      <div className="card">
        <div className="card-header">
          <span className="card-title">Recent jobs</span>
          <span className="text-xs muted">{(jobsQ.data ?? []).length}</span>
        </div>
        <div className="card-body" style={{ padding: 0 }}>
          {jobsQ.isLoading ? (
            <LoadingFill label="Loading jobs…" />
          ) : (
            <DataTable
              columns={jobColumns}
              rows={jobsQ.data ?? []}
              rowKey={(j) => j.id}
              defaultSortKey="updated"
              defaultSortDir="desc"
              onRowClick={(j) => setActiveJobId(j.id)}
              emptyIcon={<IconMigrate size={32} />}
              emptyTitle="No migration jobs yet"
              emptyMessage="Run a migration above to see its progress here."
            />
          )}
        </div>
      </div>
    </div>
  );
}

/* ============================ building blocks ============================ */

function PreflightResult({ result }: { result: V2VPreflightResult }) {
  return (
    <div className={`banner ${result.ok ? "success" : "warning"}`}>
      <span style={{ color: result.ok ? "var(--success)" : "var(--warning)" }}>
        {result.ok ? <IconCheck size={16} /> : <IconAlert size={16} />}
      </span>
      <div className="col" style={{ gap: "var(--sp-2)", flex: 1 }}>
        <span>
          {result.ok ? "Preflight passed — ready to migrate." : "Preflight found blocking issues."}
        </span>
        <div className="row-wrap" style={{ gap: "var(--sp-2)" }}>
          <span className="chip chip-mono text-xs">
            {result.sourceKind || "?"} → {result.targetKind || "?"}
          </span>
          <span className="chip chip-mono text-xs">
            {result.sourceFormat || "?"} → {result.targetFormat || "?"}
          </span>
        </div>
        {result.issues.length ? (
          <ul style={{ margin: 0, paddingLeft: "var(--sp-4)" }}>
            {result.issues.map((issue, i) => (
              <li key={i} className="text-sm">
                {issue}
              </li>
            ))}
          </ul>
        ) : null}
      </div>
    </div>
  );
}

function ActiveJobCard({ job }: { job: V2VProgress }) {
  return (
    <div className="card">
      <div className="card-header">
        <span className="card-title">
          <span className="row" style={{ gap: "var(--sp-2)" }}>
            <StatusDot color={phaseColor(job.phase)} pulse={!isTerminal(job.phase)} />
            Migration {job.id}
          </span>
        </span>
        <span className="chip">{job.phase}</span>
      </div>
      <div className="card-body col" style={{ gap: "var(--sp-3)" }}>
        <ProgressBar percent={job.percent} color={phaseColor(job.phase)} showLabel />
        {job.message ? <span className="text-sm secondary">{job.message}</span> : null}
        {/* The server's own error text, verbatim. A job that reaches "failed" without
            one is still reported as a failure — never as a stalled progress bar. */}
        {job.error || job.phase === "failed" ? (
          <div className="banner danger">
            <span style={{ color: "var(--danger)" }}>
              <IconAlert size={16} />
            </span>
            <span>{job.error || "The migration failed and the server returned no message."}</span>
          </div>
        ) : null}
        {job.phase === "done" ? (
          job.targetVmId ? (
            <EmptyState
              icon={<IconCheck size={28} />}
              title="Migration finished"
              message={`The target hypervisor reports the VM as ${job.targetVmId}. Verify it boots before deleting the source.`}
            />
          ) : (
            /* "done" with nothing to point at. Announcing a completion here is the
               exact shape of audit finding §1, so it is reported as an anomaly. */
            <div className="banner warning">
              <span style={{ color: "var(--warning)" }}>
                <IconAlert size={16} />
              </span>
              <span>
                The job reports phase &quot;done&quot; but names no VM on the target, so nothing can be
                shown to have been migrated. Check the target hypervisor before trusting this job.
              </span>
            </div>
          )
        ) : null}
      </div>
    </div>
  );
}

function ProgressBar({ percent, color, showLabel }: { percent: number; color: string; showLabel?: boolean }) {
  const pct = Math.max(0, Math.min(100, percent ?? 0));
  return (
    <div className="col" style={{ gap: 4, width: "100%" }}>
      <div
        style={{
          height: showLabel ? 10 : 8,
          borderRadius: 999,
          background: "rgba(110,138,166,0.16)",
          overflow: "hidden",
        }}
      >
        <span
          style={{
            display: "block",
            height: "100%",
            width: `${pct}%`,
            background: color,
            borderRadius: 999,
            transition: "width 240ms",
          }}
        />
      </div>
      {showLabel ? <span className="text-xs muted mono">{pct.toFixed(0)}%</span> : null}
    </div>
  );
}
