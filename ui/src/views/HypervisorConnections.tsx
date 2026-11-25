// ui/src/views/HypervisorConnections.tsx
//
// Hypervisor connections admin: register a REAL hypervisor (KVM/libvirt, Hyper-V,
// VMware/ESXi, Xen) so UniHV connects to it and exposes its VMs as a live
// provider. List connections (with the reason when one is in error), add one
// (with a live "Test" probe before saving), reconnect a failed one, and delete
// (which deregisters the live provider). Secrets are sealed
// server-side and NEVER rendered — the API only reports whether one is stored
// (hasSecret); the UI shows a "•••• set" pill.
//
// Gated by vm.create (create/delete; credential management) — viewing requires
// vm.read. The backend re-checks every call.

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { api } from "../lib/api";
import { useAuth } from "../lib/auth";
import { useHvConnections } from "../lib/hooks";
import { PageHeader } from "../components/PageHeader";
import { DataTable, type Column } from "../components/DataTable";
import { LoadingFill } from "../components/Spinner";
import { ActionButton } from "../components/ActionButton";
import { Modal } from "../components/Modal";
import { ConfirmDestructiveDialog } from "../components/ConfirmDestructiveDialog";
import { TextField, SelectField } from "../components/Field";
import { StatusDot } from "../components/StatusDot";
import { IconVM, IconPlus, IconTrash, IconRefresh } from "../components/icons";
import { toast, toastError } from "../lib/toast";
import { describeError, errorLine } from "../lib/vmNames";
import { timeAgo } from "../lib/format";
import type { HvConn, HvConnInput, HvConnKind, HvConnStatus } from "../lib/types";

const EMPTY: HvConn[] = [];

const KIND_OPTIONS: { value: HvConnKind; label: string }[] = [
  { value: "kvm", label: "KVM / libvirt" },
  { value: "vmware", label: "VMware / ESXi" },
  { value: "xen", label: "Xen / XenServer" },
  { value: "hyperv", label: "Microsoft Hyper-V" },
];

const KIND_LABEL: Record<string, string> = Object.fromEntries(KIND_OPTIONS.map((k) => [k.value, k.label]));

// Status pill tint: connected = green, error = red, pending = grey.
const STATUS: Record<HvConnStatus, { label: string; color: string }> = {
  connected: { label: "Connected", color: "var(--success)" },
  error: { label: "Error", color: "var(--danger)" },
  pending: { label: "Pending", color: "var(--state-stopped)" },
};

// kvm uses a libvirt URI/socket and needs no credentials; vmware/xen need an
// endpoint URL + username + password; hyperv talks to a computer name and only
// works when UniHV itself runs on Windows.
function needsCreds(kind: HvConnKind): boolean {
  return kind === "vmware" || kind === "xen";
}

function endpointHint(kind: HvConnKind): string {
  switch (kind) {
    case "kvm":
      return "A libvirt URI or socket, e.g. tcp://host:16509 or /var/run/libvirt/libvirt-sock. No credentials needed.";
    case "hyperv":
      return "A computer name to manage remotely — leave blank for the local host. Only works when UniHV runs on Windows.";
    case "vmware":
      return "The vCenter / ESXi URL, e.g. https://vcenter.example.com.";
    case "xen":
      return "The XenServer / XCP-ng pool master URL, e.g. https://xen.example.com.";
  }
}

function endpointPlaceholder(kind: HvConnKind): string {
  switch (kind) {
    case "kvm":
      return "tcp://host:16509";
    case "hyperv":
      return "(local)";
    case "vmware":
      return "https://vcenter.example.com";
    case "xen":
      return "https://xen.example.com";
  }
}

export function HypervisorConnections() {
  const queryClient = useQueryClient();
  const { can } = useAuth();
  const connectionsQ = useHvConnections();

  // Creating/deleting connections is credential management — gate on vm.create.
  const canWrite = can("vm.create");

  const [createOpen, setCreateOpen] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<HvConn | null>(null);

  // A connection change also changes the provider list, their names and the
  // inventory, so refresh those too.
  const invalidate = () => {
    queryClient.invalidateQueries({ queryKey: ["hvConnections"] });
    queryClient.invalidateQueries({ queryKey: ["vmProviders"] });
    queryClient.invalidateQueries({ queryKey: ["inventory"] });
  };

  // Reconnect (re-dial) one connection. The endpoint answers 200 with the refreshed
  // view whether or not the hypervisor could be reached, so the outcome is read
  // from `status` — an "error" status is reported as a failure, never a success.
  const [reconnectingId, setReconnectingId] = useState<string | null>(null);
  const reconnect = async (c: HvConn) => {
    setReconnectingId(c.id);
    try {
      const fresh = await api.vmConnectionReconnect(c.id);
      queryClient.setQueryData<HvConn[]>(["hvConnections"], (cur) =>
        cur ? cur.map((x) => (x.id === fresh.id ? fresh : x)) : cur,
      );
      if (fresh.status === "connected") {
        toast.success("Reconnected", fresh.name);
      } else {
        toast.error(`Could not reconnect to ${fresh.name}`, fresh.lastError || `Status: ${fresh.status}`);
      }
      invalidate();
    } catch (err) {
      toastError(`Reconnect to ${c.name} failed`, err);
    } finally {
      setReconnectingId(null);
    }
  };

  const connections = connectionsQ.data ?? EMPTY;

  const columns: Column<HvConn>[] = [
    {
      key: "name",
      header: "Name",
      sortValue: (c) => c.name,
      cell: (c) => (
        <div className="col" style={{ gap: 2 }}>
          <span style={{ fontWeight: 600 }}>{c.name}</span>
          {c.username ? <span className="mono text-xs muted">{c.username}</span> : null}
        </div>
      ),
    },
    {
      key: "kind",
      header: "Type",
      sortValue: (c) => c.kind,
      cell: (c) => <span className="chip">{KIND_LABEL[c.kind] ?? c.kind}</span>,
    },
    {
      key: "endpoint",
      header: "Endpoint",
      sortValue: (c) => c.endpoint,
      cell: (c) =>
        c.endpoint ? (
          <span className="mono text-xs muted truncate" style={{ maxWidth: 320, display: "inline-block" }} title={c.endpoint}>
            {c.endpoint}
          </span>
        ) : (
          <span className="muted text-sm">{c.kind === "hyperv" ? "local" : "—"}</span>
        ),
    },
    {
      key: "status",
      header: "Status",
      sortValue: (c) => c.status,
      cell: (c) => {
        const s = STATUS[c.status] ?? STATUS.pending;
        return (
          <div className="col" style={{ gap: 2, maxWidth: 360 }}>
            <span
              className="pill"
              style={{ background: "transparent", color: s.color, borderColor: "transparent", alignSelf: "flex-start" }}
            >
              <StatusDot color={s.color} pulse={c.status === "connected"} />
              {c.enabled ? s.label : `${s.label} (disabled)`}
            </span>
            {c.status === "error" ? (
              <span className="text-xs" style={{ color: "var(--danger)", overflowWrap: "anywhere" }} role="alert">
                {c.lastError || "The hypervisor reported no error detail."}
              </span>
            ) : null}
            {c.enabled && c.status === "error" ? (
              <span className="text-xs muted">
                {c.registered
                  ? "Still registered: its last known VMs remain listed while UniHV retries."
                  : "Not registered: its VMs are not listed until it reconnects."}
              </span>
            ) : null}
            {c.enabled && c.status === "pending" ? (
              <span className="text-xs muted">Connection attempt in progress…</span>
            ) : null}
            {c.status !== "connected" && c.lastSeenAt ? (
              <span className="text-xs muted">Last reachable {timeAgo(c.lastSeenAt)}</span>
            ) : null}
          </div>
        );
      },
    },
    {
      key: "secret",
      header: "Credential",
      sortValue: (c) => (c.hasSecret ? 1 : 0),
      cell: (c) =>
        c.hasSecret ? (
          <span className="pill" style={{ color: "var(--success)", background: "var(--success-bg)", borderColor: "transparent" }}>
            •••• set
          </span>
        ) : (
          <span className="text-xs muted">none</span>
        ),
    },
    {
      key: "created",
      header: "Added",
      sortValue: (c) => c.createdAt,
      cell: (c) => <span className="text-xs muted nowrap">{timeAgo(c.createdAt)}</span>,
    },
    {
      key: "actions",
      header: "",
      align: "right",
      width: "110px",
      cell: (c) => (
        <div className="dt-actions">
          <ActionButton
            size="sm"
            variant="ghost"
            iconOnly
            loading={reconnectingId === c.id}
            disabled={!canWrite || reconnectingId !== null}
            tooltip={
              !canWrite
                ? "Requires vm.create"
                : c.status === "connected"
                  ? "Reconnect (re-dial this hypervisor)"
                  : "Reconnect — retry this connection"
            }
            aria-label={`Reconnect ${c.name}`}
            onClick={() => reconnect(c)}
            style={canWrite && c.status === "error" ? { color: "var(--warning)" } : undefined}
          >
            <IconRefresh size={15} />
          </ActionButton>
          <ActionButton
            size="sm"
            variant="ghost"
            iconOnly
            disabled={!canWrite || reconnectingId === c.id}
            tooltip={canWrite ? "Delete connection" : "Requires vm.create"}
            aria-label="Delete connection"
            onClick={() => setDeleteTarget(c)}
            style={canWrite ? { color: "var(--danger)" } : undefined}
          >
            <IconTrash size={15} />
          </ActionButton>
        </div>
      ),
    },
  ];

  return (
    <div className="page">
      <PageHeader
        title="Connections"
        subtitle="Register a hypervisor (KVM/libvirt, VMware/ESXi, Xen, Hyper-V) so UniHV connects to it and manages its virtual machines."
        actions={
          <div className="row">
            <ActionButton
              variant="primary"
              disabled={!canWrite}
              tooltip={canWrite ? undefined : "Requires vm.create"}
              onClick={() => setCreateOpen(true)}
            >
              <IconPlus size={15} />
              Add connection
            </ActionButton>
            <ActionButton variant="ghost" iconOnly tooltip="Refresh" aria-label="Refresh" onClick={() => connectionsQ.refetch()}>
              <IconRefresh size={16} />
            </ActionButton>
          </div>
        }
      />

      {connectionsQ.isError ? (
        <div className="banner danger" role="alert">
          <span>
            Could not load the connections: {errorLine(connectionsQ.error)}
            {connectionsQ.data ? " — showing the last successful list." : ""}
          </span>
        </div>
      ) : null}

      {connectionsQ.isLoading ? (
        <LoadingFill label="Loading connections…" />
      ) : connectionsQ.isError && !connectionsQ.data ? null : (
        <DataTable
          columns={columns}
          rows={connections}
          rowKey={(c) => c.id}
          defaultSortKey="name"
          emptyIcon={<IconVM size={40} />}
          emptyTitle="No hypervisor connections"
          emptyMessage="Add a connection to a KVM, VMware/ESXi, Xen, or Hyper-V hypervisor to manage its virtual machines from here."
        />
      )}

      {createOpen ? <ConnectionModal onClose={() => setCreateOpen(false)} onDone={invalidate} /> : null}

      <ConfirmDestructiveDialog
        open={!!deleteTarget}
        title="Delete connection"
        variant="danger"
        confirmLabel="Delete"
        description={
          <>
            Delete connection <strong>{deleteTarget?.name}</strong> and its stored credential? UniHV will disconnect from this hypervisor and its
            virtual machines will no longer be manageable until it is re-added.
          </>
        }
        onConfirm={async () => {
          if (!deleteTarget) return;
          try {
            await api.vmConnectionDelete(deleteTarget.id);
            toast.success("Connection deleted", deleteTarget.name);
            invalidate();
          } catch (err) {
            toastError("Delete failed", err);
            throw err;
          }
        }}
        onClose={() => setDeleteTarget(null)}
      />
    </div>
  );
}

/* ----------------------------- create form ------------------------------ */

type TestState = { ok: true } | { ok: false; message: string } | null;

function ConnectionModal({ onClose, onDone }: { onClose: () => void; onDone: () => void }) {
  const [name, setName] = useState("");
  const [kind, setKind] = useState<HvConnKind>("kvm");
  const [endpoint, setEndpoint] = useState("");
  const [username, setUsername] = useState("");
  const [secret, setSecret] = useState("");
  const [insecureTls, setInsecureTls] = useState(false);
  const [enabled, setEnabled] = useState(true);

  const [busy, setBusy] = useState(false);
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<TestState>(null);
  const [saveError, setSaveError] = useState<string | null>(null);

  const creds = needsCreds(kind);
  // hyperv targets a computer name and may be blank (local); every other kind
  // requires an endpoint. vmware/xen additionally require a username + password.
  const valid =
    name.trim().length > 0 &&
    (kind === "hyperv" || endpoint.trim().length > 0) &&
    (!creds || (username.trim().length > 0 && secret.length > 0));

  // Changing kind clears creds/test that no longer apply, so a stale result
  // isn't shown against a different target.
  const onKindChange = (k: HvConnKind) => {
    setKind(k);
    setTestResult(null);
    if (!needsCreds(k)) {
      setUsername("");
      setSecret("");
    }
  };

  const buildBody = (withEnabled: boolean): HvConnInput => ({
    name: name.trim(),
    kind,
    endpoint: endpoint.trim(),
    username: creds ? username.trim() : "",
    secret: creds ? secret : "",
    insecureTls,
    ...(withEnabled ? { enabled } : {}),
  });

  const runTest = async () => {
    if (!valid) return;
    setTesting(true);
    setTestResult(null);
    try {
      await api.vmConnectionTest(buildBody(false));
      setTestResult({ ok: true });
    } catch (err) {
      // A failed test comes back as a 422 with error.message; surface it inline
      // rather than as a toast so the operator can fix the form in place.
      setTestResult({ ok: false, message: errorLine(err) });
    } finally {
      setTesting(false);
    }
  };

  const submit = async () => {
    if (!valid) return;
    setBusy(true);
    setSaveError(null);
    try {
      const created = await api.vmConnectionCreate(buildBody(true));
      // The row is saved even when the first dial fails: say so instead of
      // announcing a plain success.
      if (created.status === "error") {
        toast.warning(`${created.name} was saved but could not connect`, created.lastError || undefined);
      } else {
        toast.success("Connection added", created.name);
      }
      onDone();
      onClose();
    } catch (err) {
      const e = describeError(err);
      setSaveError(errorLine(err));
      toast.error("Create failed", e.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Add hypervisor connection"
      busy={busy}
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <ActionButton variant="ghost" loading={testing} disabled={!valid || busy || testing} onClick={runTest}>
            Test
          </ActionButton>
          <ActionButton variant="primary" loading={busy} disabled={!valid || busy || testing} onClick={submit}>
            Save
          </ActionButton>
        </>
      }
    >
      <div className="col" style={{ gap: "var(--sp-3)" }}>
        <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
          <TextField label="Name" autoFocus value={name} onChange={(e) => setName(e.target.value)} hint="A label for this hypervisor." />
          <SelectField label="Type" value={kind} onChange={(e) => onKindChange(e.target.value as HvConnKind)}>
            {KIND_OPTIONS.map((k) => (
              <option key={k.value} value={k.value}>
                {k.label}
              </option>
            ))}
          </SelectField>
        </div>

        <TextField
          label={kind === "hyperv" ? "Computer name (optional)" : "Endpoint"}
          value={endpoint}
          mono
          onChange={(e) => {
            setEndpoint(e.target.value);
            setTestResult(null);
          }}
          placeholder={endpointPlaceholder(kind)}
          hint={endpointHint(kind)}
        />

        {creds ? (
          <>
            <TextField
              label="Username"
              value={username}
              onChange={(e) => {
                setUsername(e.target.value);
                setTestResult(null);
              }}
              autoComplete="off"
              placeholder={kind === "vmware" ? "administrator@vsphere.local" : "root"}
            />
            <TextField
              label="Password"
              type="password"
              value={secret}
              onChange={(e) => {
                setSecret(e.target.value);
                setTestResult(null);
              }}
              autoComplete="new-password"
              hint="Stored encrypted; never displayed again."
            />
            <label className="checkbox-row">
              <input
                type="checkbox"
                checked={insecureTls}
                onChange={(e) => {
                  setInsecureTls(e.target.checked);
                  setTestResult(null);
                }}
              />
              <span>Skip TLS certificate verification (self-signed — lab only)</span>
            </label>
          </>
        ) : null}

        <label className="checkbox-row">
          <input type="checkbox" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
          <span>Enabled (connect and register this hypervisor on save)</span>
        </label>

        {testResult ? (
          testResult.ok ? (
            <div
              className="banner"
              role="status"
              style={{
                fontSize: "0.85em",
                background: "var(--success-bg)",
                borderColor: "var(--success)",
                color: "var(--text-primary)",
              }}
            >
              Connection test succeeded.
            </div>
          ) : (
            <div className="banner danger" role="alert" style={{ fontSize: "0.85em" }}>
              <span>Connection test failed: {testResult.message}</span>
            </div>
          )
        ) : null}

        {saveError ? (
          <div className="banner danger" role="alert" style={{ fontSize: "0.85em" }}>
            <span>The connection was not saved: {saveError}</span>
          </div>
        ) : null}
      </div>
    </Modal>
  );
}
