// ui/src/views/FinOps.tsx
//
// UniHV's unified FinOps cost dashboard. It prices every VM AND container across
// every hypervisor AND orchestrator from one rate card, then surfaces estimated
// spend, by-hypervisor / by-cluster breakdowns, the top spenders, and rightsizing
// recommendations with projected savings.
//
// States: the dashboard is only drawn from a real /finops/summary answer. While
// it loads → LoadingFill; when it failed with nothing cached → QueryError; a
// failed background refresh keeps the last figures under the banner. Container
// figures read "not applicable" when no container engine is connected (a
// hypervisor-only install), never a misleading zero.

import { useMemo, useState } from "react";
import {
  ResponsiveContainer,
  BarChart,
  Bar,
  XAxis,
  YAxis,
  CartesianGrid,
  Tooltip,
  PieChart,
  Pie,
  Cell,
} from "recharts";
import { useAuth } from "../lib/auth";
import { useFinOpsSummary, useFinOpsRightsizing, useRateCard, useContainerEngine, qk } from "../lib/hooks";
import { useQueryClient } from "@tanstack/react-query";
import { api } from "../lib/api";
import { toast, toastError } from "../lib/toast";
import { PageHeader } from "../components/PageHeader";
import { StatCard } from "../components/StatCard";
import { DataTable, type Column } from "../components/DataTable";
import { LoadingFill } from "../components/Spinner";
import { QueryError } from "../components/QueryError";
import { EmptyState } from "../components/EmptyState";
import { Modal } from "../components/Modal";
import { IconStats, IconVM, IconWorkloads, IconScale, IconSettings, IconCheck } from "../components/icons";
import type { EntityCost, GroupCost, Recommendation, RateCard } from "../lib/types";

function money(v: number | undefined, currency: string, digits = 2): string {
  if (v === undefined || Number.isNaN(v)) return "—";
  try {
    return new Intl.NumberFormat(undefined, {
      style: "currency",
      currency: currency || "USD",
      maximumFractionDigits: digits,
      minimumFractionDigits: digits,
    }).format(v);
  } catch {
    return `${(currency || "USD")} ${v.toFixed(digits)}`;
  }
}

// Billing month used by the server to turn hourly rates into monthly figures
// (finops.HoursPerMonth).
const HOURS_PER_MONTH = 730;

const PALETTE = ["#2496ED", "#13A688", "#7C6BD0", "#E08A00", "#8B5E3C", "#326CE5"];

export function FinOps() {
  const { can } = useAuth();
  const summaryQ = useFinOpsSummary();
  const rsQ = useFinOpsRightsizing();
  const [showRateCard, setShowRateCard] = useState(false);

  const engine = useContainerEngine();

  const s = summaryQ.data;
  const canEdit = can("settings.update");

  const header = (
    <PageHeader
      title="Cost (FinOps)"
      subtitle="Estimated spend, breakdowns and rightsizing across hypervisors and orchestrators"
      actions={
        canEdit ? (
          <button className="btn" onClick={() => setShowRateCard(true)}>
            <IconSettings size={16} /> Rate card
          </button>
        ) : null
      }
    />
  );

  // No summary yet: loading or failed. Never draw the dashboard from fallbacks.
  if (!s) {
    return (
      <div className="page">
        {header}
        {summaryQ.error ? (
          <QueryError what="the cost data" error={summaryQ.error} onRetry={() => summaryQ.refetch()} />
        ) : (
          <LoadingFill label="Loading cost data…" />
        )}
        {showRateCard ? <RateCardModal onClose={() => setShowRateCard(false)} /> : null}
      </div>
    );
  }

  const cur = s.currency;
  const rs = rsQ.data;
  const recs = rs?.recommendations ?? [];

  // Container figures: with no container engine connected AND nothing priced on
  // the container side, "0" would read as "containers cost nothing" — the truth
  // is "not applicable". (A Kubernetes provider can still price workloads, so
  // a non-zero figure is always shown as-is.)
  const containerCount = (s.byDomain ?? []).find((g) => g.key === "container")?.count ?? 0;
  const containersNotApplicable = !engine.isLoading && !engine.state.connected && containerCount === 0;

  return (
    <div className="page">
      {header}

      {summaryQ.error ? (
        <QueryError what="the latest cost data (showing the last loaded figures)" error={summaryQ.error} onRetry={() => summaryQ.refetch()} />
      ) : null}

      {/* ---- headline KPIs ---- */}
      <div
        style={{
          display: "grid",
          gridTemplateColumns: "repeat(auto-fit, minmax(200px, 1fr))",
          gap: "var(--sp-4)",
        }}
      >
        <StatCard
          label="Projected monthly spend"
          icon={<IconStats size={18} />}
          accent="var(--accent)"
          value={money(s.totalMonthly, cur, 0)}
          sub={`${money(s.totalHourly, cur, 3)} / hour`}
        />
        <StatCard
          label="VM spend / month"
          icon={<IconVM size={18} />}
          accent="var(--chart-1)"
          value={money(s.vmHourly * HOURS_PER_MONTH, cur, 0)}
          sub="across all hypervisors"
        />
        <StatCard
          label="Container spend / month"
          icon={<IconWorkloads size={18} />}
          accent="var(--success)"
          value={containersNotApplicable ? "—" : money(s.containerHourly * HOURS_PER_MONTH, cur, 0)}
          sub={containersNotApplicable ? "not applicable: no container engine connected" : "across all orchestrators"}
        />
        <StatCard
          label="Potential savings / month"
          icon={<IconScale size={18} />}
          accent="var(--warning)"
          value={money(s.potentialMonthlySavings, cur, 0)}
          sub={`${s.recommendations} rightsizing ${s.recommendations === 1 ? "action" : "actions"}`}
        />
        <StatCard
          label="Priced entities"
          icon={<IconStats size={18} />}
          value={s.entities}
          sub={`${s.runningEntities} running`}
        />
      </div>

      {/* ---- breakdown charts ---- */}
      <div className="dash-charts" style={{ marginTop: "var(--sp-4)" }}>
        <div className="dash-card">
          <div className="dash-card-head">
            <span className="dash-card-title">Spend by hypervisor / orchestrator</span>
            <span className="dash-card-hint">{cur}/mo</span>
          </div>
          <div className="dash-card-body">
            <GroupBars groups={s.byHypervisor ?? []} currency={cur} />
          </div>
        </div>

        <div className="dash-card">
          <div className="dash-card-head">
            <span className="dash-card-title">VMs vs containers</span>
            <span className="dash-card-hint">share of spend</span>
          </div>
          <div className="dash-card-body">
            <DomainDonut groups={s.byDomain ?? []} currency={cur} />
          </div>
        </div>

        <div className="dash-card">
          <div className="dash-card-head">
            <span className="dash-card-title">Spend by cluster</span>
            <span className="dash-card-hint">{cur}/mo</span>
          </div>
          <div className="dash-card-body">
            <GroupBars groups={s.byCluster ?? []} currency={cur} emptyTitle="No clustered entities" />
          </div>
        </div>
      </div>

      {/* ---- top spenders ---- */}
      <div className="card" style={{ marginTop: "var(--sp-4)" }}>
        <div className="dash-card-head">
          <span className="dash-card-title">Top spenders</span>
          <span className="dash-card-hint">monthly cost, descending</span>
        </div>
        <TopSpenders rows={s.topSpenders ?? []} currency={cur} />
      </div>

      {/* ---- rightsizing recommendations ---- */}
      <div className="card" style={{ marginTop: "var(--sp-4)" }}>
        <div className="dash-card-head">
          <span className="dash-card-title">Rightsizing recommendations</span>
          <span className="dash-card-hint">
            {!rs
              ? rsQ.error
                ? "unavailable"
                : "analyzing…"
              : recs.length > 0
                ? `${money(rs.potentialMonthlySavings, rs.currency || cur, 0)} / month reclaimable`
                : "none found"}
          </span>
        </div>
        {/* Exactly one of: loading · error · (stale) data. */}
        {rsQ.error ? (
          <div style={{ padding: "var(--sp-3)" }}>
            <QueryError what="the rightsizing recommendations" error={rsQ.error} onRetry={() => rsQ.refetch()} />
          </div>
        ) : null}
        {rs ? (
          <RightsizingTable rows={recs} currency={rs.currency || cur} />
        ) : rsQ.error ? null : (
          <LoadingFill label="Analyzing utilization…" />
        )}
      </div>

      {showRateCard ? <RateCardModal onClose={() => setShowRateCard(false)} /> : null}
    </div>
  );
}

/* ----------------------------- breakdown charts ----------------------------- */

function GroupBars({ groups, currency, emptyTitle = "No cost data" }: { groups: GroupCost[]; currency: string; emptyTitle?: string }) {
  const rows = useMemo(
    () =>
      groups
        .slice(0, 8)
        .map((g) => ({ name: g.label || g.key || "—", value: g.monthlyCost, count: g.count })),
    [groups],
  );
  if (rows.length === 0) {
    return <EmptyState icon={<IconStats size={28} />} title={emptyTitle} />;
  }
  return (
    <div className="dash-chart-frame" style={{ height: Math.max(160, rows.length * 38 + 24) }}>
      <ResponsiveContainer width="100%" height="100%">
        <BarChart data={rows} layout="vertical" margin={{ top: 4, right: 16, bottom: 4, left: 4 }}>
          <CartesianGrid horizontal={false} stroke="var(--chart-grid)" />
          <XAxis
            type="number"
            tick={{ fill: "var(--chart-axis)", fontSize: 11 }}
            tickLine={false}
            tickFormatter={(v: number) => money(v, currency, 0)}
          />
          <YAxis
            type="category"
            dataKey="name"
            width={120}
            tick={{ fill: "var(--chart-axis)", fontSize: 11 }}
            tickLine={false}
          />
          <Tooltip
            formatter={(v: number) => money(v, currency, 0)}
            contentStyle={{ background: "var(--bg-surface)", border: "1px solid var(--border)", borderRadius: 8 }}
          />
          <Bar dataKey="value" fill="#2496ED" radius={[0, 4, 4, 0]} maxBarSize={22} />
        </BarChart>
      </ResponsiveContainer>
    </div>
  );
}

function DomainDonut({ groups, currency }: { groups: GroupCost[]; currency: string }) {
  const data = groups.filter((g) => g.monthlyCost > 0).map((g) => ({ name: g.label || g.key, value: g.monthlyCost }));
  if (data.length === 0) {
    return <EmptyState icon={<IconStats size={28} />} title="No cost data" />;
  }
  return (
    <div className="dash-chart-frame" style={{ height: 220 }}>
      <ResponsiveContainer width="100%" height="100%">
        <PieChart>
          <Pie data={data} dataKey="value" nameKey="name" cx="50%" cy="50%" innerRadius="55%" outerRadius="90%" paddingAngle={2}>
            {data.map((_, i) => (
              <Cell key={i} fill={PALETTE[i % PALETTE.length]} />
            ))}
          </Pie>
          <Tooltip
            formatter={(v: number) => money(v, currency, 0)}
            contentStyle={{ background: "var(--bg-surface)", border: "1px solid var(--border)", borderRadius: 8 }}
          />
        </PieChart>
      </ResponsiveContainer>
    </div>
  );
}

/* ----------------------------- tables ----------------------------- */

function TopSpenders({ rows, currency }: { rows: EntityCost[]; currency: string }) {
  const columns: Column<EntityCost>[] = [
    {
      key: "name",
      header: "Entity",
      cell: (r) => (
        <span className="row" style={{ gap: "var(--sp-2)" }}>
          {r.domain === "vm" ? <IconVM size={16} /> : <IconWorkloads size={16} />}
          <span className="truncate" style={{ fontWeight: 600 }}>{r.name || r.id}</span>
        </span>
      ),
      sortValue: (r) => r.name,
    },
    { key: "kind", header: "Platform", cell: (r) => <span className="badge">{r.kind || "—"}</span>, sortValue: (r) => r.kind },
    {
      key: "alloc",
      header: "Allocation",
      cell: (r) => (
        <span className="text-xs muted">
          {r.vcpus} vCPU · {r.memoryGb.toFixed(1)} GiB{r.storageGb > 0 ? ` · ${r.storageGb.toFixed(0)} GiB disk` : ""}
        </span>
      ),
    },
    {
      key: "state",
      header: "State",
      cell: (r) => (
        <span className={`badge ${r.running ? "ok" : ""}`}>{r.running ? "running" : "stopped"}</span>
      ),
      sortValue: (r) => (r.running ? 1 : 0),
    },
    {
      key: "monthly",
      header: `${currency}/mo`,
      align: "right",
      cell: (r) => <strong>{money(r.monthlyCost, currency, 0)}</strong>,
      sortValue: (r) => r.monthlyCost,
    },
  ];
  return (
    <DataTable
      columns={columns}
      rows={rows}
      rowKey={(r) => `${r.providerId}:${r.domain}:${r.id}`}
      defaultSortKey="monthly"
      defaultSortDir="desc"
      emptyIcon={<IconStats size={32} />}
      emptyTitle="No priced entities"
    />
  );
}

function RightsizingTable({ rows, currency }: { rows: Recommendation[]; currency: string }) {
  const columns: Column<Recommendation>[] = [
    {
      key: "name",
      header: "Entity",
      cell: (r) => (
        <span className="row" style={{ gap: "var(--sp-2)" }}>
          {r.domain === "vm" ? <IconVM size={16} /> : <IconWorkloads size={16} />}
          <span className="truncate" style={{ fontWeight: 600 }}>{r.name || r.entityId}</span>
        </span>
      ),
      sortValue: (r) => r.name,
    },
    {
      key: "kind",
      header: "Finding",
      cell: (r) => (
        <span className={`badge ${r.recommendation === "idle" ? "warn" : ""}`}>
          {r.recommendation === "idle" ? "Idle — reclaim" : "Oversized — downsize"}
        </span>
      ),
      sortValue: (r) => r.recommendation,
    },
    {
      key: "change",
      header: "Suggested change",
      cell: (r) =>
        r.recommendation === "idle" ? (
          <span className="text-xs muted">Power off / decommission</span>
        ) : (
          <span className="text-xs muted">
            {r.currentVcpus}→{r.suggestedVcpus} vCPU · {r.currentMemGb.toFixed(1)}→{r.suggestedMemGb.toFixed(1)} GiB
          </span>
        ),
    },
    {
      key: "util",
      header: "Peak CPU / mem",
      cell: (r) => (
        <span className="text-xs muted">
          {r.utilization.peakCpuPercent.toFixed(0)}% / {r.utilization.peakMemPercent.toFixed(0)}%
        </span>
      ),
      sortValue: (r) => r.utilization.peakCpuPercent,
    },
    {
      key: "savings",
      header: `Savings ${currency}/mo`,
      align: "right",
      cell: (r) => <strong style={{ color: "var(--success)" }}>{money(r.monthlySavings, currency, 0)}</strong>,
      sortValue: (r) => r.monthlySavings,
    },
  ];
  return (
    <DataTable
      columns={columns}
      rows={rows}
      rowKey={(r) => `${r.providerId}:${r.entityId}`}
      defaultSortKey="savings"
      defaultSortDir="desc"
      emptyIcon={<IconCheck size={32} />}
      emptyTitle="No rightsizing opportunities"
      emptyMessage="No idle or oversized VM was found among the running VMs that report metrics. VMs without metrics and containers are not evaluated."
    />
  );
}

/* ----------------------------- rate card editor ----------------------------- */

function RateCardModal({ onClose }: { onClose: () => void }) {
  const rcQ = useRateCard();
  const qc = useQueryClient();
  const [form, setForm] = useState<RateCard | null>(null);
  const [saving, setSaving] = useState(false);

  const rc = form ?? rcQ.data ?? null;
  // Every rate must be a number ≥ 0 and the currency a non-empty code; the
  // server would otherwise silently clamp / default them.
  const rates: (keyof RateCard)[] = ["vcpuHour", "gbRamHour", "gbStorageMonth", "containerVcpuHour", "containerGbRamHour"];
  const formValid =
    !!rc && rc.currency.trim() !== "" && rates.every((k) => typeof rc[k] === "number" && Number.isFinite(rc[k]) && (rc[k] as number) >= 0);

  const setField = (k: keyof RateCard, v: string) => {
    if (!rc) return;
    setForm({ ...rc, [k]: k === "currency" ? v : v.trim() === "" ? Number.NaN : Number(v) });
  };

  const save = async () => {
    if (!rc || !formValid) return;
    setSaving(true);
    try {
      await api.finopsRateCardUpdate({ ...rc, currency: rc.currency.trim() });
      await qc.invalidateQueries({ queryKey: qk.finopsRateCard });
      await qc.invalidateQueries({ queryKey: qk.finopsSummary });
      await qc.invalidateQueries({ queryKey: qk.finopsRightsizing });
      toast.success("Rate card updated");
      onClose();
    } catch (e) {
      toastError("Rate card update failed", e);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal open title="Cost rate card" onClose={onClose} busy={saving}>
      {!rc ? (
        rcQ.error ? (
          <QueryError what="the rate card" error={rcQ.error} onRetry={() => rcQ.refetch()} />
        ) : (
          <LoadingFill label="Loading rate card…" />
        )
      ) : (
        <div style={{ display: "flex", flexDirection: "column", gap: "var(--sp-3)", minWidth: 360 }}>
          <p className="text-sm muted">
            Prices used to estimate spend. Compute is billed per hour; storage per GiB per month. A container rate
            of 0 uses the matching VM rate.
          </p>
          <Num label={`Currency`} value={rc.currency} onChange={(v) => setField("currency", v)} text />
          <Num label="VM vCPU / hour" value={rc.vcpuHour} onChange={(v) => setField("vcpuHour", v)} />
          <Num label="VM GiB RAM / hour" value={rc.gbRamHour} onChange={(v) => setField("gbRamHour", v)} />
          <Num label="Storage GiB / month" value={rc.gbStorageMonth} onChange={(v) => setField("gbStorageMonth", v)} />
          <Num label="Container vCPU / hour" value={rc.containerVcpuHour} onChange={(v) => setField("containerVcpuHour", v)} />
          <Num label="Container GiB RAM / hour" value={rc.containerGbRamHour} onChange={(v) => setField("containerGbRamHour", v)} />
          <div className="row" style={{ justifyContent: "flex-end", gap: "var(--sp-2)", marginTop: "var(--sp-2)" }}>
            <button className="btn" onClick={onClose} disabled={saving}>Cancel</button>
            <button className="btn primary" onClick={save} disabled={saving || !formValid}>
              {saving ? "Saving…" : "Save rate card"}
            </button>
          </div>
          {!formValid ? (
            <span className="field-error" role="alert">
              Enter a currency code and a rate of 0 or more in every field.
            </span>
          ) : null}
        </div>
      )}
    </Modal>
  );
}

function Num({
  label,
  value,
  onChange,
  text,
}: {
  label: string;
  value: string | number;
  onChange: (v: string) => void;
  text?: boolean;
}) {
  return (
    <label style={{ display: "flex", flexDirection: "column", gap: "var(--sp-1)" }}>
      <span className="text-sm">{label}</span>
      <input
        className="input"
        type={text ? "text" : "number"}
        step={text ? undefined : "0.0001"}
        min={text ? undefined : "0"}
        value={typeof value === "number" && Number.isNaN(value) ? "" : value}
        onChange={(e) => onChange(e.target.value)}
      />
    </label>
  );
}
