// ui/src/views/VMNetworks.tsx
//
// Virtual networks per hypervisor provider: a DataTable of the provider's
// networks (name, type, vlan) with a "Create network" modal and per-row delete.
// Create/delete are greyed-out-before-click on the provider's "network_write"
// capability + the vm.network.write permission (gateVMNetworkWrite). Mirrors the
// container Networks.tsx layout, but the resource lives under a VM provider
// (selected from a dropdown) rather than a container host.

import { useEffect, useMemo, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { api } from "../lib/api";
import { useAuth } from "../lib/auth";
import { useVMNetworks, useVMCapabilityLookup } from "../lib/hooks";
import { gateVMNetworkWrite } from "../lib/rbac";
import { PageHeader } from "../components/PageHeader";
import { DataTable, type Column } from "../components/DataTable";
import { LoadingFill } from "../components/Spinner";
import { EmptyState } from "../components/EmptyState";
import { ActionButton } from "../components/ActionButton";
import { CapabilityGate } from "../components/CapabilityGate";
import { Modal } from "../components/Modal";
import { ConfirmDestructiveDialog } from "../components/ConfirmDestructiveDialog";
import { TextField, SelectField } from "../components/Field";
import { IconNetworks, IconPlus, IconTrash, IconRefresh, IconSearch } from "../components/icons";
import { toast, toastError } from "../lib/toast";
import { shortId } from "../lib/format";
import type { VMNetwork, VMNetworkType } from "../lib/types";
import { ProviderOptions } from "../components/ProviderName";
import { kindLabel, networkTypesForKind } from "../lib/vmNames";
import { networkCreateBody, networkFormRules, validateNetworkForm } from "../lib/vmForms";
import { QueryError } from "../components/QueryError";

const EMPTY: VMNetwork[] = [];


export function VMNetworks() {
  const queryClient = useQueryClient();
  const { permissions } = useAuth();
  const { providers, providerName } = useVMCapabilityLookup();

  const [provider, setProvider] = useState("");
  // Default the provider selection to the first one once providers load.
  useEffect(() => {
    if (!provider && providers.length > 0) setProvider(providers[0]!.id);
  }, [providers, provider]);

  const caps = providers.find((p) => p.id === provider)?.capabilities;
  const writeGate = gateVMNetworkWrite(caps, permissions);

  const query = useVMNetworks(provider, !!provider);
  const networks = query.data ?? EMPTY;

  const [search, setSearch] = useState("");
  const [createOpen, setCreateOpen] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<VMNetwork | null>(null);

  const invalidate = () => queryClient.invalidateQueries({ queryKey: ["vm", "networks", provider] });

  const filtered = useMemo(() => {
    const s = search.trim().toLowerCase();
    if (!s) return networks;
    return networks.filter((n) => `${n.name} ${n.type ?? ""} ${n.id}`.toLowerCase().includes(s));
  }, [networks, search]);

  const columns: Column<VMNetwork>[] = [
    {
      key: "name",
      header: "Name",
      sortValue: (n) => n.name,
      cell: (n) => (
        <div className="col" style={{ gap: 2 }}>
          <span style={{ fontWeight: 600 }}>{n.name}</span>
          <span className="mono text-xs muted">{shortId(n.id)}</span>
        </div>
      ),
    },
    {
      key: "type",
      header: "Type",
      sortValue: (n) => n.type ?? "",
      cell: (n) => (n.type ? <span className="chip">{n.type}</span> : <span className="muted">—</span>),
    },
    {
      key: "vlan",
      header: "VLAN",
      align: "right",
      sortValue: (n) => n.vlan ?? 0,
      cell: (n) =>
        n.vlan !== undefined && n.vlan !== null ? (
          <span className="mono text-xs">{n.vlan}</span>
        ) : (
          <span className="muted">—</span>
        ),
    },
    {
      key: "actions",
      header: "",
      align: "right",
      width: "60px",
      cell: (n) => (
        <CapabilityGate gate={writeGate}>
          {(allowed, reason) => (
            <ActionButton
              size="sm"
              iconOnly
              variant="ghost"
              disabled={!allowed}
              tooltip={allowed ? "Remove network" : reason}
              aria-label="Remove network"
              onClick={() => setDeleteTarget(n)}
              style={allowed ? { color: "var(--danger)" } : undefined}
            >
              <IconTrash size={15} />
            </ActionButton>
          )}
        </CapabilityGate>
      ),
    },
  ];

  return (
    <div className="page">
      <PageHeader
        title="VM Networks"
        subtitle="Virtual networks and port-groups on a hypervisor provider."
        actions={
          <div className="row">
            <CapabilityGate gate={writeGate}>
              {(allowed, reason) => (
                <ActionButton
                  variant="primary"
                  disabled={!allowed || !provider}
                  tooltip={!provider ? "Select a provider" : allowed ? undefined : reason}
                  onClick={() => setCreateOpen(true)}
                >
                  <IconPlus size={15} />
                  Create network
                </ActionButton>
              )}
            </CapabilityGate>
            <ActionButton variant="ghost" iconOnly tooltip="Refresh" aria-label="Refresh" onClick={() => query.refetch()}>
              <IconRefresh size={16} />
            </ActionButton>
          </div>
        }
      />

      <div className="card card-pad">
        <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
          <SelectField label="Provider" value={provider} onChange={(e) => setProvider(e.target.value)}>
            {providers.length === 0 ? <option value="">No providers</option> : null}
            <ProviderOptions providers={providers} role="any" />
          </SelectField>
          <div className="row" style={{ flex: "1 1 240px", minWidth: 200, alignSelf: "flex-end" }}>
            <span className="muted">
              <IconSearch size={16} />
            </span>
            <input className="input" placeholder="Search networks…" value={search} onChange={(e) => setSearch(e.target.value)} />
          </div>
          <span className="spacer" />
          <span className="text-sm muted" style={{ alignSelf: "flex-end" }}>
            {filtered.length} of {networks.length}
          </span>
        </div>
      </div>

      {!provider ? (
        <div className="card card-pad">
          <EmptyState icon={<IconNetworks size={40} />} title="No hypervisor provider" message="Connect a hypervisor to manage its virtual networks." />
        </div>
      ) : (
        <>
          {query.isError ? (
            <QueryError what={`the networks of ${providerName(provider)}`} error={query.error} onRetry={() => query.refetch()}>
              {query.data ? " Showing the last list that loaded." : null}
            </QueryError>
          ) : null}
          {query.isLoading ? (
            <LoadingFill label="Loading networks…" />
          ) : query.data ? (
            <DataTable
              columns={columns}
              rows={filtered}
              rowKey={(n) => n.id}
              defaultSortKey="name"
              emptyIcon={<IconNetworks size={40} />}
              emptyTitle={networks.length === 0 ? "No virtual networks" : "No network matches the search"}
              emptyMessage={
                networks.length === 0 ? "This hypervisor reports no virtual network." : "Clear the search to see every network."
              }
            />
          ) : null}
        </>
      )}

      {createOpen ? (
        <CreateNetworkModal
          pid={provider}
          kind={providers.find((p) => p.id === provider)?.kind}
          onClose={() => setCreateOpen(false)}
          onDone={invalidate}
        />
      ) : null}

      <ConfirmDestructiveDialog
        open={!!deleteTarget}
        title="Remove virtual network"
        variant="danger"
        confirmLabel="Remove"
        description={
          <>
            Remove network <strong className="mono">{deleteTarget?.name}</strong>? Virtual machines attached to it will lose
            connectivity.
          </>
        }
        onConfirm={async () => {
          if (!deleteTarget) return;
          try {
            // Rejects on an HTTP error AND when the returned hypervisor task failed.
            await api.vmNetworkDelete(provider, deleteTarget.id);
            toast.success("Network removed", deleteTarget.name);
            invalidate();
          } catch (err) {
            toastError(`Network ${deleteTarget.name} was not removed`, err);
            invalidate(); // the list may have changed even though the task failed
            throw err;
          }
        }}
        onClose={() => setDeleteTarget(null)}
      />
    </div>
  );
}

/* ----------------------------- create form ------------------------------ */

function CreateNetworkModal({
  pid,
  kind,
  onClose,
  onDone,
}: {
  pid: string;
  kind: string | undefined;
  onClose: () => void;
  onDone: () => void;
}) {
  const [name, setName] = useState("");
  // Only the network types this hypervisor kind can create are offered.
  const typeOptions = networkTypesForKind(kind);
  const [type, setType] = useState<VMNetworkType>((typeOptions[0]?.value ?? "bridge") as VMNetworkType);
  const [bridge, setBridge] = useState("");
  const [vlan, setVlan] = useState("");
  const [cidr, setCidr] = useState("");
  const [busy, setBusy] = useState(false);

  // Which fields this hypervisor kind needs for this network type (mirrors the
  // provider-side validation, so a request that is always rejected is not offered).
  const rules = networkFormRules(kind, type);
  const values = { name, type, bridge, vlan, cidr };
  const errors = validateNetworkForm(kind, values);
  const valid = Object.keys(errors).length === 0;

  const submit = async () => {
    if (!valid) return;
    setBusy(true);
    try {
      const body = networkCreateBody(kind, values);
      // Rejects on an HTTP error AND when the returned hypervisor task failed.
      await api.vmNetworkCreate(pid, { ...body, type });
      toast.success("Network created", body.name);
      onDone();
      onClose();
    } catch (err) {
      toastError("The network was not created", err);
      onDone(); // refresh: a failed task may still have left something behind
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Create virtual network"
      busy={busy}
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <ActionButton variant="primary" loading={busy} disabled={!valid} onClick={submit}>
            Create
          </ActionButton>
        </>
      }
    >
      <div className="col" style={{ gap: "var(--sp-3)" }}>
        <div className="row-wrap" style={{ gap: "var(--sp-3)" }}>
          <TextField
            label="Name"
            autoFocus
            value={name}
            onChange={(e) => setName(e.target.value)}
            style={{ minWidth: 200 }}
            error={name.trim() !== "" ? errors.name : undefined}
            hint={rules.nameHint || undefined}
          />
          <SelectField label="Type" value={type} onChange={(e) => setType(e.target.value as VMNetworkType)}>
            {typeOptions.map((t) => (
              <option key={t.value} value={t.value}>
                {t.label}
              </option>
            ))}
          </SelectField>
        </div>

        {rules.bridge !== "hidden" ? (
          <TextField
            label={rules.bridge === "required" ? "Host bridge" : "Host bridge (optional)"}
            mono
            placeholder={type === "vlan" ? "ovsbr0" : "br0"}
            value={bridge}
            onChange={(e) => setBridge(e.target.value)}
            error={bridge.trim() !== "" ? errors.bridge : undefined}
            hint={rules.bridgeHint || undefined}
          />
        ) : null}

        {rules.vlan !== "hidden" ? (
          <TextField
            label="VLAN ID"
            type="number"
            min={1}
            max={4094}
            step={1}
            value={vlan}
            onChange={(e) => setVlan(e.target.value)}
            error={vlan.trim() !== "" ? errors.vlan : undefined}
            hint={rules.vlanHint || undefined}
          />
        ) : null}

        {rules.cidr !== "hidden" ? (
          <TextField
            label="CIDR (optional)"
            mono
            placeholder="10.0.0.0/24"
            value={cidr}
            onChange={(e) => setCidr(e.target.value)}
            error={errors.cidr}
            hint={rules.cidrHint || undefined}
          />
        ) : null}

        {rules.bridge === "hidden" && rules.vlan === "hidden" && rules.cidr === "hidden" ? (
          <span className="field-hint">
            {type === "private"
              ? `A private ${kindLabel(kind)} switch connects virtual machines to each other only.`
              : type === "internal"
                ? `An internal ${kindLabel(kind)} switch connects virtual machines to each other and to the hypervisor host.`
                : "This network type takes a name only."}
          </span>
        ) : null}
      </div>
    </Modal>
  );
}
