// ui/src/views/Insights.tsx
//
// UniHV's cross-domain insights feed — actionable drift / health / best-practice
// findings spanning VMs (every hypervisor) AND containers (every orchestrator),
// each with a severity and a concrete next step. Rendered as severity-grouped
// cards with a filterable severity/category bar.
//
// States: loading → LoadingFill; failed with nothing cached → QueryError (never
// the green "All clear"); a failed rescan keeps the last feed under the banner.
// A container host whose engine is simply NOT CONNECTED (hypervisor-only
// install) is reported by the server as a critical "provider degraded" finding;
// that one is shown as a neutral "not applicable" note instead of an alarm.

import { useMemo, useState } from "react";
import { useInsights, useContainerEngine, DEFAULT_HOST } from "../lib/hooks";
import { PageHeader } from "../components/PageHeader";
import { StatCard } from "../components/StatCard";
import { LoadingFill } from "../components/Spinner";
import { QueryError } from "../components/QueryError";
import { EmptyState } from "../components/EmptyState";
import { timeAgo } from "../lib/format";
import { IconAlert, IconCheck, IconShield, IconRefresh } from "../components/icons";
import type { Insight, InsightSeverity, InsightCategory } from "../lib/types";

const SEV_COLOR: Record<InsightSeverity, string> = {
  critical: "var(--danger)",
  warn: "var(--warning)",
  info: "var(--accent)",
};

const SEV_LABEL: Record<InsightSeverity, string> = {
  critical: "Critical",
  warn: "Warning",
  info: "Info",
};

const CAT_LABEL: Record<InsightCategory, string> = {
  resilience: "Resilience",
  reclaim: "Reclaim",
  housekeeping: "Housekeeping",
  health: "Health",
};

export function Insights() {
  const q = useInsights();
  const [sevFilter, setSevFilter] = useState<InsightSeverity | "all">("all");
  const [catFilter, setCatFilter] = useState<InsightCategory | "all">("all");

  const engine = useContainerEngine();
  const feed = q.data;

  // The local container host with no engine connected is not a fault: drop the
  // server's "provider degraded" finding for it and say so calmly instead.
  const engineNotConnected = engine.state.kind === "not_connected";
  const notApplicableId = `provider.degraded:container-host:${DEFAULT_HOST}`;
  const items = useMemo(
    () => (feed?.insights ?? []).filter((i) => !(engineNotConnected && i.id === notApplicableId)),
    [feed, engineNotConnected, notApplicableId],
  );
  const containerChecksSkipped = engineNotConnected && (feed?.insights ?? []).length !== items.length;

  // Counted from the findings actually listed, so tiles and feed always agree.
  const counts = useMemo(() => {
    const c: Record<InsightSeverity, number> = { critical: 0, warn: 0, info: 0 };
    for (const i of items) if (i.severity in c) c[i.severity]++;
    return c;
  }, [items]);

  const filtered = useMemo(
    () =>
      items.filter(
        (i) =>
          (sevFilter === "all" || i.severity === sevFilter) &&
          (catFilter === "all" || i.category === catFilter),
      ),
    [items, sevFilter, catFilter],
  );

  const header = (
    <PageHeader
      title="Insights"
      subtitle="Drift, health and best-practice findings across VMs and containers"
      actions={
        <button className="btn" onClick={() => q.refetch()} disabled={q.isFetching}>
          <IconRefresh size={16} /> {q.isFetching ? "Scanning…" : "Rescan"}
        </button>
      }
    />
  );

  // No feed yet: loading or failed. Nothing is known, so nothing is "clear".
  if (!feed) {
    return (
      <div className="page">
        {header}
        {q.error ? (
          <QueryError what="the insights" error={q.error} onRetry={() => q.refetch()} />
        ) : (
          <LoadingFill label="Scanning the inventory…" />
        )}
      </div>
    );
  }

  const total = items.length;

  return (
    <div className="page">
      {header}

      {q.error ? (
        <QueryError what="the latest insights (showing the last scan)" error={q.error} onRetry={() => q.refetch()} />
      ) : null}
      {containerChecksSkipped ? (
        <div className="banner neutral" role="status">
          <span>
            No container engine is connected on this host, so container checks are not applicable. Virtual machine and
            hypervisor findings are complete.
          </span>
        </div>
      ) : null}

      {/* ---- severity KPIs (also act as filters) ---- */}
      <div
        style={{
          display: "grid",
          gridTemplateColumns: "repeat(auto-fit, minmax(180px, 1fr))",
          gap: "var(--sp-4)",
        }}
      >
        <StatCard
          label="Critical"
          icon={<IconAlert size={18} />}
          accent="var(--danger)"
          value={counts.critical}
          sub="act now"
          onClick={() => setSevFilter(sevFilter === "critical" ? "all" : "critical")}
        />
        <StatCard
          label="Warnings"
          icon={<IconShield size={18} />}
          accent="var(--warning)"
          value={counts.warn}
          sub="should review"
          onClick={() => setSevFilter(sevFilter === "warn" ? "all" : "warn")}
        />
        <StatCard
          label="Info"
          icon={<IconCheck size={18} />}
          accent="var(--accent)"
          value={counts.info}
          sub="opportunities"
          onClick={() => setSevFilter(sevFilter === "info" ? "all" : "info")}
        />
        <StatCard
          label="Total findings"
          icon={<IconShield size={18} />}
          value={total}
          sub={`scanned ${timeAgo(feed.generatedAt)}`}
        />
      </div>

      {/* ---- filter bar ---- */}
      <div className="row" style={{ gap: "var(--sp-2)", marginTop: "var(--sp-4)", flexWrap: "wrap" }}>
        <FilterPill active={sevFilter === "all"} onClick={() => setSevFilter("all")} label="All severities" />
        {(["critical", "warn", "info"] as InsightSeverity[]).map((s) => (
          <FilterPill key={s} active={sevFilter === s} onClick={() => setSevFilter(s)} label={SEV_LABEL[s]} color={SEV_COLOR[s]} />
        ))}
        <span style={{ width: 1, height: 20, background: "var(--border)", margin: "0 var(--sp-1)" }} />
        <FilterPill active={catFilter === "all"} onClick={() => setCatFilter("all")} label="All categories" />
        {(Object.keys(CAT_LABEL) as InsightCategory[]).map((c) => (
          <FilterPill key={c} active={catFilter === c} onClick={() => setCatFilter(c)} label={CAT_LABEL[c]} />
        ))}
      </div>

      {/* ---- feed ---- */}
      <div style={{ display: "flex", flexDirection: "column", gap: "var(--sp-3)", marginTop: "var(--sp-4)" }}>
        {filtered.length === 0 ? (
          <EmptyState
            icon={<IconCheck size={36} />}
            title={total === 0 ? "All clear" : "No findings match the filter"}
            message={total === 0 ? "The last scan found no drift, health or best-practice issue in the connected inventory." : undefined}
          />
        ) : (
          filtered.map((i) => <InsightCard key={i.id} insight={i} />)
        )}
      </div>
    </div>
  );
}

function FilterPill({
  active,
  onClick,
  label,
  color,
}: {
  active: boolean;
  onClick: () => void;
  label: string;
  color?: string;
}) {
  return (
    <button
      className={active ? "btn primary btn-sm" : "btn btn-sm"}
      onClick={onClick}
      style={color && active ? { background: color, borderColor: color } : undefined}
    >
      {label}
    </button>
  );
}

function InsightCard({ insight }: { insight: Insight }) {
  const color = SEV_COLOR[insight.severity] ?? "var(--text-muted)";
  return (
    <div
      className="card card-pad"
      style={{
        display: "flex",
        gap: "var(--sp-3)",
        borderLeft: `4px solid ${color}`,
      }}
    >
      <span style={{ color, marginTop: 2 }}>
        <IconAlert size={20} />
      </span>
      <div style={{ flex: 1, minWidth: 0 }}>
        <div className="row" style={{ justifyContent: "space-between", gap: "var(--sp-2)" }}>
          <span style={{ fontWeight: 700 }}>{insight.title}</span>
          <span className="row" style={{ gap: "var(--sp-1)" }}>
            <span className="badge" style={{ background: color, color: "#fff" }}>
              {SEV_LABEL[insight.severity] ?? insight.severity}
            </span>
            <span className="badge">{CAT_LABEL[insight.category] ?? insight.category}</span>
          </span>
        </div>
        <div className="text-sm" style={{ marginTop: "var(--sp-1)" }}>{insight.detail}</div>
        <div
          className="text-sm"
          style={{
            marginTop: "var(--sp-2)",
            padding: "var(--sp-2)",
            background: "var(--accent-soft)",
            borderRadius: 6,
          }}
        >
          <strong>Suggested action:</strong> {insight.suggestion}
        </div>
        <div className="row text-xs muted" style={{ gap: "var(--sp-2)", marginTop: "var(--sp-2)", flexWrap: "wrap" }}>
          {insight.entityName ? <span>Entity: <span className="mono">{insight.entityName}</span></span> : null}
          {insight.entityType ? <span>· {insight.entityType}</span> : null}
          {insight.kind ? <span>· {insight.kind}</span> : null}
          {insight.providerId ? <span>· {insight.providerId}</span> : null}
          <span>· rule <span className="mono">{insight.rule}</span></span>
        </div>
      </div>
    </div>
  );
}
