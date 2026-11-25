// ui/src/components/ProviderName.tsx
//
// Renders a hypervisor provider by its connection NAME instead of its raw id
// (a UUID). Resolves through useVMCapabilityLookup (GET /vm/providers `name`,
// else the matching hypervisor connection); falls back to the id only when the
// provider is unknown. Returns plain text, so it is safe inside <option>.

import { useVMCapabilityLookup, useVMObjectNames } from "../lib/hooks";
import { transferRoleBlock } from "../lib/vmNames";
import type { VMProvider } from "../lib/types";

export function ProviderName({ id, withKind = false }: { id: string | undefined; withKind?: boolean }) {
  const { providerLabel, providerName } = useVMCapabilityLookup();
  return <>{withKind ? providerLabel(id) : providerName(id)}</>;
}

/** A host / cluster / storage pool / network of a provider, by name (id when unknown). */
export function ObjectName({
  kind,
  providerId,
  id,
}: {
  kind: "host" | "cluster" | "storage" | "network" | "vm";
  providerId: string | undefined;
  id: string | undefined;
}) {
  const names = useVMObjectNames();
  return <>{names[kind](providerId, id)}</>;
}

/**
 * <option>s for a hypervisor <select>, labelled by connection name. With a
 * transfer `role`, a provider that lacks the capability the operation needs is
 * shown DISABLED with the reason, instead of being offered and failing later.
 */
export function ProviderOptions({
  providers,
  role = "any",
  excludeId,
}: {
  providers: VMProvider[];
  role?: "source" | "target" | "any";
  excludeId?: string;
}) {
  const { providerLabel } = useVMCapabilityLookup();
  const rows = providers
    .filter((p) => p.id !== excludeId)
    .map((p) => ({ p, label: providerLabel(p.id), block: transferRoleBlock(p.capabilities, role) }))
    .sort((a, b) => a.label.localeCompare(b.label));
  return (
    <>
      {rows.map(({ p, label, block }) => (
        <option key={p.id} value={p.id} disabled={!!block}>
          {block ? `${label} — ${block}` : label}
        </option>
      ))}
    </>
  );
}

/** "vm-name on provider-name" for a (providerId, vmId) pair; ids only when unknown. */
export function VMRef({ providerId, vmId }: { providerId?: string; vmId?: string }) {
  const names = useVMObjectNames();
  const { providerName } = useVMCapabilityLookup();
  if (!providerId && !vmId) return <span className="muted">—</span>;
  const title = [providerId, vmId].filter(Boolean).join(" / ");
  return (
    <span className="text-xs truncate" style={{ maxWidth: 260, display: "inline-block" }} title={title}>
      {vmId ? names.vm(providerId, vmId) : "—"}
      {providerId ? <span className="muted"> on {providerName(providerId)}</span> : null}
    </span>
  );
}
