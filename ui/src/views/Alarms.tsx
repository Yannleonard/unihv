// ui/src/views/Alarms.tsx
//
// vSphere-style ALARMS — threshold-driven, stateful health rules over the unified
// VM/host/datastore inventory + metrics. Three sections:
//   • Active alarms — the alarms currently FIRING (object, severity, metric/value,
//     when raised), polled live (the engine evaluates server-side on a ticker);
//   • Alarm definitions — user rules (target + metric + comparator + threshold +
//     duration + severity + channel), with enable/disable + delete;
//   • Notification channels — webhook / email-stub destinations, with a Test button.
//
// Mirrors Insights.tsx / Replication.tsx and reuses existing chrome only
// (PageHeader, StatCard, DataTable, Modal, Field, ActionButton, badges, tokens).

import { useMemo, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useActiveAlarms, useAlarmDefinitions, useAlarmChannels } from "../lib/hooks";
import { api } from "../lib/api";
import { useAuth } from "../lib/auth";
import { canAny } from "../lib/rbac";
import { PageHeader } from "../components/PageHeader";
import { StatCard } from "../components/StatCard";
import { DataTable, type Column } from "../components/DataTable";
import { SelectField, TextField } from "../components/Field";
import { ActionButton } from "../components/ActionButton";
import { LoadingFill } from "../components/Spinner";
import { QueryError } from "../components/QueryError";
import { Modal } from "../components/Modal";
import { ConfirmDestructiveDialog } from "../components/ConfirmDestructiveDialog";
import { IconAlert, IconCheck, IconShield, IconRefresh } from "../components/icons";
import { toast, toastError } from "../lib/toast";
import { timeAgo } from "../lib/format";
import type {
  AlarmSeverity,
  AlarmTarget,
  AlarmMetric,
  AlarmComparator,
  AlarmChannelType,
  AlarmDefinition,
  AlarmDefinitionInput,
  AlarmInstance,
  AlarmChannel,
} from "../lib/types";

const WRITE_PERMS = ["alarms.write", "*"];

const SEV_COLOR: Record<AlarmSeverity, string> = {
  critical: "var(--danger)",
  warning: "var(--warning)",
  info: "var(--accent)",
};
const SEV_LABEL: Record<AlarmSeverity, string> = {
  critical: "Critical",
  warning: "Warning",
  info: "Info",
};

const METRIC_LABEL: Record<AlarmMetric, string> = {
  cpu: "CPU %",
  memory: "Memory %",
  disk: "Disk I/O (bytes/s)",
  storage_pct: "Datastore used %",
  state: "State",
};
const CMP_LABEL: Record<AlarmComparator, string> = { gt: ">", lt: "<", eq: "=" };
// Sort rank: most severe first (an alphabetical sort would put "info" before "warning").
const SEV_RANK: Record<AlarmSeverity, number> = { critical: 0, warning: 1, info: 2 };

/** The body of one list card: exactly one of loading · error · data. When a
 *  background refetch fails but rows are already loaded, the rows stay visible
 *  under the error banner (never an "empty"/"all clear" state on a failed read). */
function ListBody({
  query,
  what,
  loadingLabel,
  children,
}: {
  query: { data: unknown; error: unknown; refetch: () => unknown };
  what: string;
  loadingLabel: string;
  children: ReactNode;
}) {
  const hasData = query.data !== undefined;
  return (
    <>
      {query.error ? (
        <div style={{ padding: "var(--sp-3)" }}>
          <QueryError what={what} error={query.error} onRetry={() => query.refetch()} />
        </div>
      ) : null}
      {hasData ? children : query.error ? null : <LoadingFill label={loadingLabel} />}
    </>
  );
}

function metricValueText(a: AlarmInstance): string {
  if (a.metric === "state") return `state = ${a.stateRaw ?? "?"}`;
  if (a.metric === "cpu" || a.metric === "memory" || a.metric === "storage_pct")
    return `${METRIC_LABEL[a.metric]}: ${a.value.toFixed(1)}%`;
  return `${METRIC_LABEL[a.metric]}: ${a.value.toFixed(0)}`;
}

function SevBadge({ sev }: { sev: AlarmSeverity }) {
  return (
    <span className="badge" style={{ background: SEV_COLOR[sev], color: "#fff" }}>
      {SEV_LABEL[sev]}
    </span>
  );
}

// channelDestination renders a human-friendly destination. For smtp the config is
// JSON (host/port/from/to — never the password); show host:port -> to.
function channelDestination(c: AlarmChannel): string {
  if (c.type !== "smtp") return c.config;
  try {
    const cfg = JSON.parse(c.config) as { host?: string; port?: number; to?: string };
    return `${cfg.host ?? "?"}:${cfg.port ?? 587} → ${cfg.to ?? "?"}`;
  } catch {
    return c.config;
  }
}

export function Alarms() {
  const queryClient = useQueryClient();
  const { permissions } = useAuth();
  const canWrite = canAny(permissions, WRITE_PERMS);

  const activeQ = useActiveAlarms();
  const defsQ = useAlarmDefinitions();
  const channelsQ = useAlarmChannels();

  const active = activeQ.data ?? [];
  const defs = defsQ.data ?? [];
  const channels = channelsQ.data ?? [];

  const [creatingDef, setCreatingDef] = useState(false);
  const [creatingCh, setCreatingCh] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [deleteDef, setDeleteDef] = useState<AlarmDefinition | null>(null);
  const [deleteCh, setDeleteCh] = useState<AlarmChannel | null>(null);

  const invalidateAll = () => {
    queryClient.invalidateQueries({ queryKey: ["alarms"] });
  };

  const counts = useMemo(() => {
    const c: Record<AlarmSeverity, number> = { critical: 0, warning: 0, info: 0 };
    for (const a of active) if (a.severity in c) c[a.severity]++;
    return c;
  }, [active]);
  // A count is only shown when its list was actually read; otherwise "—" (an
  // unread list is unknown, not zero).
  const activeKnown = activeQ.data !== undefined;
  const defsKnown = defsQ.data !== undefined;
  const firingSub = activeKnown ? "firing now" : activeQ.error ? "unavailable" : "loading…";

  const channelName = (id: string) => channels.find((c) => c.id === id)?.name ?? id;

  const toggleEnabled = async (d: AlarmDefinition) => {
    setBusyId(d.id);
    try {
      await api.alarmDefinitionUpdate(d.id, defToInput({ ...d, enabled: !d.enabled }));
      toast.success(d.enabled ? "Alarm disabled" : "Alarm enabled", d.name);
      invalidateAll();
    } catch (err) {
      toastError("Update failed", err);
    } finally {
      setBusyId(null);
    }
  };

  const doDeleteDef = async () => {
    if (!deleteDef) return;
    try {
      await api.alarmDefinitionDelete(deleteDef.id);
      toast.success("Definition deleted", deleteDef.name);
      invalidateAll();
    } catch (err) {
      toastError("Delete failed", err);
      throw err; // keep the confirmation open: nothing was deleted
    }
  };

  const doDeleteCh = async () => {
    if (!deleteCh) return;
    try {
      await api.alarmChannelDelete(deleteCh.id);
      toast.success("Channel deleted", deleteCh.name);
      invalidateAll();
    } catch (err) {
      toastError("Delete failed", err);
      throw err; // keep the confirmation open: nothing was deleted
    }
  };

  const testChannel = async (c: AlarmChannel) => {
    setBusyId(c.id);
    try {
      await api.alarmChannelTest(c.id);
      // The server answered OK: the webhook endpoint / SMTP server accepted the
      // test. An email-stub channel only writes to the server log.
      if (c.type === "email-stub") {
        toast.success("Test notification logged", "This channel is a stub: the message is written to the server log, no email is sent.");
      } else {
        toast.success(
          "Test notification sent",
          c.type === "webhook" ? "The webhook endpoint accepted the request." : "The SMTP server accepted the message.",
        );
      }
    } catch (err) {
      toastError("Test failed", err);
    } finally {
      setBusyId(null);
    }
  };

  /* ---------- active alarms table ---------- */
  const activeCols: Column<AlarmInstance>[] = [
    {
      key: "object",
      header: "Object",
      sortValue: (a) => a.objectName,
      cell: (a) => (
        <div className="col" style={{ gap: 2 }}>
          <span style={{ fontWeight: 600 }}>{a.objectName}</span>
          <span className="text-xs muted">{a.objectType}</span>
        </div>
      ),
    },
    {
      key: "severity",
      header: "Severity",
      sortValue: (a) => SEV_RANK[a.severity] ?? 99,
      cell: (a) => <SevBadge sev={a.severity} />,
    },
    { key: "definition", header: "Alarm", sortValue: (a) => a.definitionName, cell: (a) => a.definitionName },
    {
      key: "value",
      header: "Metric / value",
      cell: (a) => <span className="mono text-xs">{metricValueText(a)}</span>,
    },
    {
      key: "raised",
      header: "Raised",
      sortValue: (a) => a.raisedAt,
      cell: (a) => <span className="text-xs muted nowrap">{timeAgo(a.raisedAt)}</span>,
    },
  ];

  /* ---------- definitions table ---------- */
  const defCols: Column<AlarmDefinition>[] = [
    {
      key: "name",
      header: "Definition",
      sortValue: (d) => d.name,
      cell: (d) => (
        <div className="col" style={{ gap: 2 }}>
          <span style={{ fontWeight: 600 }}>{d.name}</span>
          <span className="text-xs muted">{d.target}</span>
        </div>
      ),
    },
    {
      key: "rule",
      header: "Rule",
      cell: (d) => (
        <span className="chip chip-mono text-xs">
          {d.metric === "state"
            ? `state = ${d.stateValue}`
            : `${METRIC_LABEL[d.metric]} ${CMP_LABEL[d.comparator]} ${d.threshold}`}
          {d.durationSec > 0 ? ` for ${d.durationSec}s` : ""}
        </span>
      ),
    },
    { key: "severity", header: "Severity", sortValue: (d) => SEV_RANK[d.severity] ?? 99, cell: (d) => <SevBadge sev={d.severity} /> },
    {
      key: "channels",
      header: "Notify",
      cell: (d) =>
        (d.notifyChannelIds ?? []).length === 0 ? (
          <span className="text-xs muted">—</span>
        ) : (
          <span className="text-xs">{(d.notifyChannelIds ?? []).map(channelName).join(", ")}</span>
        ),
    },
    {
      key: "enabled",
      header: "Enabled",
      sortValue: (d) => (d.enabled ? 1 : 0),
      cell: (d) =>
        d.enabled ? (
          <span className="badge" style={{ background: "var(--success)", color: "#fff" }}>On</span>
        ) : (
          <span className="badge">Off</span>
        ),
    },
    {
      key: "actions",
      header: "",
      width: "220px",
      cell: (d) => (
        <div className="row" style={{ gap: "var(--sp-2)", justifyContent: "flex-end" }}>
          <ActionButton variant="ghost" loading={busyId === d.id} disabled={!canWrite} onClick={() => toggleEnabled(d)}>
            {d.enabled ? "Disable" : "Enable"}
          </ActionButton>
          <ActionButton variant="ghost" disabled={!canWrite} tooltip="Delete definition" onClick={() => setDeleteDef(d)}>
            Delete
          </ActionButton>
        </div>
      ),
    },
  ];

  /* ---------- channels table ---------- */
  const chCols: Column<AlarmChannel>[] = [
    { key: "name", header: "Channel", sortValue: (c) => c.name, cell: (c) => <span style={{ fontWeight: 600 }}>{c.name}</span> },
    { key: "type", header: "Type", sortValue: (c) => c.type, cell: (c) => <span className="chip text-xs">{c.type}</span> },
    { key: "config", header: "Destination", cell: (c) => <span className="mono text-xs truncate">{channelDestination(c)}</span> },
    {
      key: "actions",
      header: "",
      width: "180px",
      cell: (c) => (
        <div className="row" style={{ gap: "var(--sp-2)", justifyContent: "flex-end" }}>
          <ActionButton variant="ghost" loading={busyId === c.id} disabled={!canWrite} onClick={() => testChannel(c)}>
            Test
          </ActionButton>
          <ActionButton variant="ghost" disabled={!canWrite} tooltip="Delete channel" onClick={() => setDeleteCh(c)}>
            Delete
          </ActionButton>
        </div>
      ),
    },
  ];

  return (
    <div className="page">
      <PageHeader
        title="Alarms"
        subtitle="Threshold-driven, stateful health alarms across VMs, hosts and datastores — with notification channels."
        actions={
          <div className="row" style={{ gap: "var(--sp-2)" }}>
            <ActionButton variant="ghost" iconOnly tooltip="Refresh" aria-label="Refresh" onClick={() => { void activeQ.refetch(); void defsQ.refetch(); void channelsQ.refetch(); }}>
              <IconRefresh size={16} />
            </ActionButton>
            <ActionButton variant="primary" disabled={!canWrite} onClick={() => setCreatingDef(true)}>
              <IconAlert size={15} /> New definition
            </ActionButton>
          </div>
        }
      />

      {/* severity KPIs */}
      <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(180px, 1fr))", gap: "var(--sp-4)" }}>
        <StatCard label="Critical" icon={<IconAlert size={18} />} accent="var(--danger)" value={activeKnown ? counts.critical : "—"} sub={firingSub} />
        <StatCard label="Warnings" icon={<IconShield size={18} />} accent="var(--warning)" value={activeKnown ? counts.warning : "—"} sub={firingSub} />
        <StatCard label="Info" icon={<IconCheck size={18} />} accent="var(--accent)" value={activeKnown ? counts.info : "—"} sub={firingSub} />
        <StatCard label="Definitions" icon={<IconShield size={18} />} value={defsKnown ? defs.length : "—"} sub={defsKnown ? `${defs.filter((d) => d.enabled).length} enabled` : defsQ.error ? "unavailable" : "loading…"} />
      </div>

      {/* active alarms */}
      <div className="card" style={{ marginTop: "var(--sp-4)" }}>
        <div className="card-header">
          <span className="card-title">Active alarms</span>
          {activeKnown ? <span className="text-xs muted">{active.length}</span> : null}
        </div>
        <div className="card-body" style={{ padding: 0 }}>
          <ListBody query={activeQ} what="the active alarms" loadingLabel="Loading active alarms…">
            <DataTable
              columns={activeCols}
              rows={active}
              rowKey={(a) => a.id}
              defaultSortKey="severity"
              defaultSortDir="asc"
              emptyIcon={<IconCheck size={32} />}
              emptyTitle="All clear"
              emptyMessage={
                defsKnown && defs.filter((d) => d.enabled).length === 0
                  ? "No alarms are firing — and no alarm definition is enabled, so nothing is being watched."
                  : "No alarms are currently firing."
              }
            />
          </ListBody>
        </div>
      </div>

      {/* definitions */}
      <div className="card" style={{ marginTop: "var(--sp-4)" }}>
        <div className="card-header">
          <span className="card-title">Alarm definitions</span>
          {defsKnown ? <span className="text-xs muted">{defs.length}</span> : null}
        </div>
        <div className="card-body" style={{ padding: 0 }}>
          <ListBody query={defsQ} what="the alarm definitions" loadingLabel="Loading definitions…">
            <DataTable
              columns={defCols}
              rows={defs}
              rowKey={(d) => d.id}
              defaultSortKey="name"
              defaultSortDir="asc"
              emptyIcon={<IconAlert size={32} />}
              emptyTitle="No alarm definitions yet"
              emptyMessage="Create a definition to start watching a metric/state threshold."
            />
          </ListBody>
        </div>
      </div>

      {/* channels */}
      <div className="card" style={{ marginTop: "var(--sp-4)" }}>
        <div className="card-header">
          <span className="card-title">Notification channels</span>
          <div className="row" style={{ gap: "var(--sp-2)" }}>
            {channelsQ.data !== undefined ? <span className="text-xs muted">{channels.length}</span> : null}
            <ActionButton variant="ghost" disabled={!canWrite} onClick={() => setCreatingCh(true)}>
              New channel
            </ActionButton>
          </div>
        </div>
        <div className="card-body" style={{ padding: 0 }}>
          <ListBody query={channelsQ} what="the notification channels" loadingLabel="Loading channels…">
            <DataTable
              columns={chCols}
              rows={channels}
              rowKey={(c) => c.id}
              defaultSortKey="name"
              defaultSortDir="asc"
              emptyIcon={<IconRefresh size={32} />}
              emptyTitle="No channels yet"
              emptyMessage="Add a webhook or SMTP channel to be notified when an alarm fires or clears."
            />
          </ListBody>
        </div>
      </div>

      {creatingDef ? (
        <CreateDefinitionModal
          channels={channels}
          channelsError={channelsQ.data === undefined ? channelsQ.error : null}
          onClose={() => setCreatingDef(false)}
          onCreated={() => {
            setCreatingDef(false);
            invalidateAll();
          }}
        />
      ) : null}

      {creatingCh ? (
        <CreateChannelModal
          onClose={() => setCreatingCh(false)}
          onCreated={() => {
            setCreatingCh(false);
            invalidateAll();
          }}
        />
      ) : null}

      <ConfirmDestructiveDialog
        open={!!deleteDef}
        title="Delete alarm definition?"
        confirmLabel="Delete"
        description={<span>This removes <strong>{deleteDef?.name}</strong> and clears any alarms it raised.</span>}
        onConfirm={doDeleteDef}
        onClose={() => setDeleteDef(null)}
      />
      <ConfirmDestructiveDialog
        open={!!deleteCh}
        title="Delete notification channel?"
        confirmLabel="Delete"
        description={<span>This removes <strong>{deleteCh?.name}</strong>. Definitions still referencing it simply skip it.</span>}
        onConfirm={doDeleteCh}
        onClose={() => setDeleteCh(null)}
      />
    </div>
  );
}

function defToInput(d: AlarmDefinition): AlarmDefinitionInput {
  return {
    name: d.name,
    target: d.target,
    metric: d.metric,
    comparator: d.comparator,
    threshold: d.threshold,
    stateValue: d.stateValue,
    durationSec: d.durationSec,
    severity: d.severity,
    enabled: d.enabled,
    notifyChannelIds: d.notifyChannelIds,
  };
}

/* ============================ create definition ============================ */

function CreateDefinitionModal({
  channels,
  channelsError,
  onClose,
  onCreated,
}: {
  channels: AlarmChannel[];
  /** Set when the channel list could not be read (≠ "no channels"). */
  channelsError: unknown;
  onClose: () => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState("");
  const [target, setTarget] = useState<AlarmTarget>("vm");
  const [metric, setMetric] = useState<AlarmMetric>("cpu");
  const [comparator, setComparator] = useState<AlarmComparator>("gt");
  const [threshold, setThreshold] = useState("90");
  const [stateValue, setStateValue] = useState("error");
  const [durationSec, setDurationSec] = useState("0");
  const [severity, setSeverity] = useState<AlarmSeverity>("warning");
  const [enabled, setEnabled] = useState(true);
  const [channelIds, setChannelIds] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);

  const isState = metric === "state";

  // Metric options depend on the target.
  const metricOptions: AlarmMetric[] =
    target === "datastore" ? ["storage_pct"] : target === "host" ? ["cpu", "memory", "state"] : ["cpu", "memory", "disk", "state"];

  // Mirrors the server's validation: a name, a state value or a numeric
  // threshold, and a non-negative whole duration.
  const thresholdNum = Number(threshold);
  const durationNum = durationSec.trim() === "" ? 0 : Number(durationSec);
  const thresholdOk = threshold.trim() !== "" && Number.isFinite(thresholdNum);
  const durationOk = Number.isInteger(durationNum) && durationNum >= 0;
  const valid = name.trim() !== "" && (isState ? stateValue.trim() !== "" : thresholdOk) && durationOk;

  const submit = async () => {
    if (!valid) return;
    setBusy(true);
    try {
      await api.alarmDefinitionCreate({
        name: name.trim(),
        target,
        metric,
        comparator,
        threshold: isState ? 0 : thresholdNum,
        stateValue: isState ? stateValue.trim() : undefined,
        durationSec: durationNum,
        severity,
        enabled,
        notifyChannelIds: channelIds,
      });
      toast.success("Definition created", name.trim());
      onCreated();
    } catch (err) {
      toastError("Create failed", err);
    } finally {
      setBusy(false);
    }
  };

  const toggleChannel = (id: string) =>
    setChannelIds((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));

  return (
    <Modal open title="New alarm definition" onClose={onClose} wide>
      <div className="col" style={{ gap: "var(--sp-4)" }}>
        <TextField label="Name" placeholder="e.g. VM CPU saturated" value={name} onChange={(e) => setName(e.target.value)} />

        <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
          <div style={{ flex: "1 1 180px" }}>
            <SelectField
              label="Target"
              value={target}
              onChange={(e) => {
                const t = e.target.value as AlarmTarget;
                setTarget(t);
                setMetric(t === "datastore" ? "storage_pct" : "cpu");
              }}
            >
              <option value="vm">VM</option>
              <option value="host">Host</option>
              <option value="datastore">Datastore</option>
            </SelectField>
          </div>
          <div style={{ flex: "1 1 180px" }}>
            <SelectField label="Metric" value={metric} onChange={(e) => setMetric(e.target.value as AlarmMetric)}>
              {metricOptions.map((m) => (
                <option key={m} value={m}>
                  {METRIC_LABEL[m]}
                </option>
              ))}
            </SelectField>
          </div>
        </div>

        {isState ? (
          <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
            <div style={{ flex: "1 1 200px" }}>
              <TextField
                label="State equals"
                placeholder="error"
                value={stateValue}
                onChange={(e) => setStateValue(e.target.value)}
              />
            </div>
          </div>
        ) : (
          <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
            <div style={{ flex: "1 1 120px" }}>
              <SelectField label="Comparator" value={comparator} onChange={(e) => setComparator(e.target.value as AlarmComparator)}>
                <option value="gt">greater than</option>
                <option value="lt">less than</option>
                <option value="eq">equals</option>
              </SelectField>
            </div>
            <div style={{ flex: "1 1 140px" }}>
              <TextField label="Threshold" type="number" value={threshold} onChange={(e) => setThreshold(e.target.value)} />
            </div>
          </div>
        )}

        <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-end" }}>
          <div style={{ flex: "1 1 160px" }}>
            <TextField
              label="Duration (seconds)"
              type="number"
              min={0}
              value={durationSec}
              onChange={(e) => setDurationSec(e.target.value)}
              error={durationOk ? undefined : "Enter a whole number of seconds, 0 or more."}
              hint="How long the condition must hold before the alarm fires. 0 = immediately."
            />
          </div>
          <div style={{ flex: "1 1 160px" }}>
            <SelectField label="Severity" value={severity} onChange={(e) => setSeverity(e.target.value as AlarmSeverity)}>
              <option value="info">Info</option>
              <option value="warning">Warning</option>
              <option value="critical">Critical</option>
            </SelectField>
          </div>
          <label className="checkbox-row" style={{ paddingBottom: 8 }}>
            <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            <span>Enabled</span>
          </label>
        </div>

        {channelsError ? (
          <QueryError what="the notification channels" error={channelsError} />
        ) : channels.length > 0 ? (
          <div className="col" style={{ gap: "var(--sp-2)" }}>
            <span className="text-sm" style={{ fontWeight: 600 }}>Notify channels</span>
            <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
              {channels.map((c) => (
                <label key={c.id} className="checkbox-row">
                  <input type="checkbox" checked={channelIds.includes(c.id)} onChange={() => toggleChannel(c.id)} />
                  <span>{c.name} <span className="text-xs muted">({c.type})</span></span>
                </label>
              ))}
            </div>
          </div>
        ) : (
          <span className="text-xs muted">No notification channel exists yet. The alarm will still be raised and listed here; add a channel on the Alarms page to be notified.</span>
        )}

        <div className="row" style={{ gap: "var(--sp-2)", justifyContent: "flex-end" }}>
          <ActionButton variant="ghost" onClick={onClose}>Cancel</ActionButton>
          <ActionButton variant="primary" loading={busy} disabled={!valid} onClick={submit}>
            Create definition
          </ActionButton>
        </div>
      </div>
    </Modal>
  );
}

/* ============================ create channel ============================ */

function CreateChannelModal({ onClose, onCreated }: { onClose: () => void; onCreated: () => void }) {
  const [name, setName] = useState("");
  const [type, setType] = useState<AlarmChannelType>("webhook");
  const [config, setConfig] = useState("");

  // SMTP fields (only used when type === "smtp").
  const [smtpHost, setSmtpHost] = useState("");
  const [smtpPort, setSmtpPort] = useState("587");
  const [smtpUser, setSmtpUser] = useState("");
  const [smtpPass, setSmtpPass] = useState("");
  const [smtpFrom, setSmtpFrom] = useState("");
  const [smtpTo, setSmtpTo] = useState("");
  const [smtpTls, setSmtpTls] = useState<"none" | "starttls" | "tls">("none");
  const [busy, setBusy] = useState(false);

  const isSmtp = type === "smtp";

  const valid =
    name.trim() !== "" &&
    (type === "webhook" || type === "email-stub"
      ? config.trim() !== ""
      : smtpHost.trim() !== "" && smtpFrom.trim() !== "" && smtpTo.trim() !== "");

  const submit = async () => {
    if (!valid) return;
    setBusy(true);
    try {
      if (isSmtp) {
        await api.alarmChannelCreate({
          name: name.trim(),
          type,
          smtp: {
            host: smtpHost.trim(),
            port: Number(smtpPort) || 587,
            username: smtpUser.trim() || undefined,
            password: smtpPass || undefined,
            from: smtpFrom.trim(),
            to: smtpTo.trim(),
            useTLS: smtpTls === "tls",
            startTLS: smtpTls === "starttls",
          },
        });
      } else {
        await api.alarmChannelCreate({ name: name.trim(), type, config: config.trim() });
      }
      toast.success("Channel created", name.trim());
      onCreated();
    } catch (err) {
      toastError("Create failed", err);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal open title="New notification channel" onClose={onClose} wide={isSmtp}>
      <div className="col" style={{ gap: "var(--sp-4)" }}>
        <TextField label="Name" placeholder="e.g. ops-webhook" value={name} onChange={(e) => setName(e.target.value)} />
        <SelectField label="Type" value={type} onChange={(e) => setType(e.target.value as AlarmChannelType)}>
          <option value="webhook">Webhook (HTTP POST)</option>
          <option value="smtp">Email (SMTP — real send)</option>
          <option value="email-stub">Email (stub / logged — CI/offline)</option>
        </SelectField>

        {isSmtp ? (
          <>
            <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
              <div style={{ flex: "2 1 220px" }}>
                <TextField label="SMTP host" placeholder="smtp.example.com" value={smtpHost} onChange={(e) => setSmtpHost(e.target.value)} />
              </div>
              <div style={{ flex: "1 1 100px" }}>
                <TextField label="Port" type="number" value={smtpPort} onChange={(e) => setSmtpPort(e.target.value)} />
              </div>
            </div>
            <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
              <div style={{ flex: "1 1 200px" }}>
                <TextField label="Username (optional)" placeholder="apikey / user" value={smtpUser} onChange={(e) => setSmtpUser(e.target.value)} />
              </div>
              <div style={{ flex: "1 1 200px" }}>
                <TextField
                  label="Password (optional)"
                  type="password"
                  placeholder="•••••• (sealed, never returned)"
                  value={smtpPass}
                  onChange={(e) => setSmtpPass(e.target.value)}
                />
              </div>
            </div>
            <div className="row-wrap" style={{ gap: "var(--sp-4)", alignItems: "flex-start" }}>
              <div style={{ flex: "1 1 200px" }}>
                <TextField label="From" placeholder="alarms@example.com" value={smtpFrom} onChange={(e) => setSmtpFrom(e.target.value)} />
              </div>
              <div style={{ flex: "1 1 200px" }}>
                <TextField label="To" placeholder="ops@example.com, oncall@example.com" value={smtpTo} onChange={(e) => setSmtpTo(e.target.value)} />
              </div>
            </div>
            <SelectField label="Encryption" value={smtpTls} onChange={(e) => setSmtpTls(e.target.value as "none" | "starttls" | "tls")}>
              <option value="none">None (plain — e.g. local relay / MailHog)</option>
              <option value="starttls">STARTTLS (typically port 587)</option>
              <option value="tls">Implicit TLS / SMTPS (typically port 465)</option>
            </SelectField>
          </>
        ) : (
          <TextField
            label={type === "webhook" ? "Webhook URL" : "Email address"}
            placeholder={type === "webhook" ? "https://hooks.example.com/alarms" : "ops@example.com"}
            value={config}
            onChange={(e) => setConfig(e.target.value)}
          />
        )}

        <div className="row" style={{ gap: "var(--sp-2)", justifyContent: "flex-end" }}>
          <ActionButton variant="ghost" onClick={onClose}>Cancel</ActionButton>
          <ActionButton variant="primary" loading={busy} disabled={!valid} onClick={submit}>
            Create channel
          </ActionButton>
        </div>
      </div>
    </Modal>
  );
}
