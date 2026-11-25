// ui/src/lib/validation.ts
// Pure client-side mirrors of server rules, so a form refuses what the server
// would refuse (and nothing more):
//   - username / password policy  → server/internal/api/validate.go
//   - permission catalog grouping → server/internal/api/permissions.go

/** Server: `^[A-Za-z0-9._-]{3,32}$` (validate.go usernamePattern). */
export const USERNAME_PATTERN = /^[A-Za-z0-9._-]{3,32}$/;
export const USERNAME_HINT = "3-32 characters: letters, digits, '.', '-' or '_'.";

/** Server: 12 ≤ len(password) ≤ 1024, counted in BYTES (Go `len` on a string). */
export const PASSWORD_MIN = 12;
export const PASSWORD_MAX = 1024;
export const PASSWORD_HINT = `At least ${PASSWORD_MIN} characters.`;

function utf8Length(s: string): number {
  return new TextEncoder().encode(s).length;
}

/** "" when the username satisfies the server policy, else the reason. The value
 *  is checked as sent (callers trim first). */
export function usernameError(username: string): string {
  return USERNAME_PATTERN.test(username) ? "" : `Username must be ${USERNAME_HINT}`;
}

/** "" when the password satisfies the server policy, else the reason. */
export function passwordError(password: string): string {
  const n = utf8Length(password);
  if (n < PASSWORD_MIN) return `Password must be at least ${PASSWORD_MIN} characters.`;
  if (n > PASSWORD_MAX) return "Password is too long.";
  return "";
}

/* ---------------- permission catalog grouping ---------------- */

export const SUPERUSER_GROUP = "Superuser";
const OTHER_GROUP = "Other";

// Top-level permission domain → section label, in display order. Derived from
// the server catalog (permissions.go); an unknown domain lands in "Other".
const PERMISSION_GROUPS: [prefix: string, label: string][] = [
  ["vm", "Virtual machines"],
  ["inventory", "Inventory"],
  ["v2v", "V2V migration"],
  ["replication", "Replication"],
  ["storage", "Storage backends"],
  ["docker", "Docker"],
  ["swarm", "Swarm"],
  ["k8s", "Kubernetes"],
  ["helm", "Helm"],
  ["marketplace", "Marketplace"],
  ["finops", "FinOps"],
  ["insights", "Insights"],
  ["alarms", "Alarms"],
  ["rbac", "Users & roles"],
  ["auth", "Authentication providers"],
  ["audit", "Audit"],
  ["settings", "Settings"],
];

const GROUP_LABEL = new Map(PERMISSION_GROUPS);
const GROUP_ORDER = [SUPERUSER_GROUP, ...PERMISSION_GROUPS.map(([, label]) => label), OTHER_GROUP];

/** Section label of one permission string. */
export function permissionGroupOf(perm: string): string {
  if (perm === "*") return SUPERUSER_GROUP;
  return GROUP_LABEL.get(perm.split(".")[0] ?? "") ?? OTHER_GROUP;
}

export interface PermissionGroup {
  group: string;
  perms: string[];
}

/**
 * Group a flat permission catalog into ordered sections. Duplicates (the server
 * catalog lists "vm.storage.read" twice) and blank entries are dropped; each
 * section's permissions are sorted.
 */
export function groupPermissions(catalog: readonly string[] | null | undefined): PermissionGroup[] {
  const map = new Map<string, Set<string>>();
  for (const raw of catalog ?? []) {
    const p = typeof raw === "string" ? raw.trim() : "";
    if (!p) continue;
    const g = permissionGroupOf(p);
    if (!map.has(g)) map.set(g, new Set());
    map.get(g)!.add(p);
  }
  return GROUP_ORDER.filter((g) => map.has(g)).map((g) => ({
    group: g,
    perms: Array.from(map.get(g)!).sort(),
  }));
}
