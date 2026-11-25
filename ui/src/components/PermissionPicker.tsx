// ui/src/components/PermissionPicker.tsx
//
// Groups the flat permission catalog by domain (vm / docker / k8s / rbac / …,
// see lib/validation.ts groupPermissions) into sections with checkboxes. The "*" superuser
// permission is handled specially (selecting it disables the rest visually).

import { useMemo } from "react";
import { IconCheck } from "./icons";
import { groupPermissions, SUPERUSER_GROUP } from "../lib/validation";

interface Props {
  catalog: string[];
  selected: Set<string>;
  onToggle: (perm: string) => void;
  disabled?: boolean;
}

export function PermissionPicker({ catalog, selected, onToggle, disabled }: Props) {
  // Deduplicated + grouped by the catalog's real domains (pure, unit-tested).
  const groups = useMemo(() => groupPermissions(catalog), [catalog]);

  const hasWildcard = selected.has("*");

  return (
    <div className="col" style={{ gap: "var(--sp-4)" }}>
      {groups.map(({ group, perms }) => {
        const isSuper = group === SUPERUSER_GROUP;
        const groupDisabled = disabled || (hasWildcard && !isSuper);
        return (
          <div key={group} className="col" style={{ gap: "var(--sp-2)" }}>
            <div className="row" style={{ justifyContent: "space-between" }}>
              <span className="text-sm" style={{ fontWeight: 600, color: "var(--text-secondary)" }}>
                {group}
              </span>
              {!isSuper && !disabled ? (
                <span className="text-xs muted">
                  {perms.filter((p) => selected.has(p)).length}/{perms.length}
                </span>
              ) : null}
            </div>
            <div style={{ display: "grid", gridTemplateColumns: "repeat(auto-fill, minmax(220px, 1fr))", gap: "var(--sp-1)" }}>
              {perms.map((p) => {
                const checked = selected.has(p) || (hasWildcard && !isSuper);
                return (
                  <label
                    key={p}
                    className="checkbox-row"
                    style={{
                      padding: "4px 6px",
                      borderRadius: "var(--radius-sm)",
                      opacity: groupDisabled ? 0.55 : 1,
                      cursor: groupDisabled ? "not-allowed" : "pointer",
                    }}
                  >
                    <input
                      type="checkbox"
                      checked={checked}
                      disabled={groupDisabled}
                      onChange={() => onToggle(p)}
                    />
                    <span className="mono text-xs">{p}</span>
                    {isSuper && checked ? (
                      <span style={{ color: "var(--warm)", marginLeft: "auto" }}>
                        <IconCheck size={12} />
                      </span>
                    ) : null}
                  </label>
                );
              })}
            </div>
          </div>
        );
      })}
      {hasWildcard ? (
        <div className="banner info">
          <IconCheck size={14} />
          <span>The <span className="mono">*</span> superuser permission grants everything; individual toggles are implied.</span>
        </div>
      ) : null}
    </div>
  );
}
