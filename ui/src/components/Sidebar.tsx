// ui/src/components/Sidebar.tsx
//
// Left navigation. Compact brand row at the top, then the nav grouped
// hypervisor-first: Overview / Virtualization / Containers / Orchestrators /
// Administration. Items respect the user's permissions: a link hides when the
// user lacks every listed permission. Groups can be folded, and the whole
// sidebar collapses to an icon rail (by the user, or automatically on narrow
// windows) so the content keeps its room.

import { NavLink, useLocation } from "react-router-dom";
import { useEffect, useState, type ReactNode } from "react";
import { useAuth } from "../lib/auth";
import { canAny } from "../lib/rbac";
import {
  IconDashboard,
  IconHosts,
  IconWorkloads,
  IconVM,
  IconMigrate,
  IconRefresh,
  IconMarketplace,
  IconStacks,
  IconScale,
  IconImages,
  IconNetworks,
  IconVolumes,
  IconDownload,
  IconSwarm,
  IconKube,
  IconAudit,
  IconUsers,
  IconRoles,
  IconShield,
  IconSettings,
  IconStats,
  IconAlert,
  IconHelp,
  IconLock,
  IconDisk,
  IconNic,
  IconChevronDown,
  IconSidebar,
  LogoMark,
} from "./icons";
import { BrandLock } from "./BrandLock";

export interface NavEntry {
  to: string;
  label: string;
  icon: ReactNode;
  /** show only if the user has any of these perms; empty = always */
  perms?: string[];
}

export interface NavGroup {
  label: string;
  items: NavEntry[];
}

const I = 17; // nav icon size

export const NAV_GROUPS: NavGroup[] = [
  {
    label: "Overview",
    items: [
      { to: "/", label: "Dashboard", icon: <IconDashboard size={I} /> },
      { to: "/alarms", label: "Alarms", icon: <IconAlert size={I} />, perms: ["alarms.read"] },
      { to: "/insights", label: "Insights", icon: <IconHelp size={I} />, perms: ["insights.read"] },
      { to: "/finops", label: "Cost (FinOps)", icon: <IconStats size={I} />, perms: ["finops.read"] },
    ],
  },
  {
    label: "Virtualization",
    items: [
      { to: "/vms", label: "Virtual Machines", icon: <IconVM size={I} />, perms: ["vm.read"] },
      { to: "/vm/connections", label: "Hypervisors", icon: <IconHosts size={I} />, perms: ["vm.read"] },
      { to: "/vm-clusters", label: "VM Clusters", icon: <IconNetworks size={I} />, perms: ["vm.cluster.read", "vm.read"] },
      { to: "/resource-pools", label: "Resource Pools", icon: <IconScale size={I} />, perms: ["vm.read"] },
      { to: "/vm-networks", label: "VM Networks", icon: <IconNic size={I} />, perms: ["vm.network.read", "vm.network.write", "vm.read"] },
      { to: "/vm-storage", label: "VM Storage", icon: <IconDisk size={I} />, perms: ["vm.storage.read", "vm.storage.write", "vm.read"] },
      { to: "/storage-backends", label: "Storage Backends", icon: <IconVolumes size={I} />, perms: ["storage.backend.read", "storage.backend.write"] },
      { to: "/migration", label: "Migration (V2V)", icon: <IconMigrate size={I} />, perms: ["v2v.read"] },
      { to: "/replication", label: "Replication (DR)", icon: <IconRefresh size={I} />, perms: ["replication.read"] },
      { to: "/vm-backups", label: "VM Backups", icon: <IconDownload size={I} />, perms: ["vm.backup"] },
    ],
  },
  {
    label: "Containers",
    items: [
      { to: "/hosts", label: "Hosts", icon: <IconHosts size={I} /> },
      { to: "/workloads", label: "Workloads", icon: <IconWorkloads size={I} /> },
      { to: "/marketplace", label: "Marketplace", icon: <IconMarketplace size={I} /> },
      { to: "/stacks", label: "Stacks", icon: <IconStacks size={I} />, perms: ["docker.container.read"] },
      { to: "/images", label: "Images", icon: <IconImages size={I} />, perms: ["docker.image.read"] },
      { to: "/networks", label: "Networks", icon: <IconNetworks size={I} />, perms: ["docker.network.read"] },
      { to: "/volumes", label: "Volumes", icon: <IconVolumes size={I} />, perms: ["docker.volume.read"] },
      { to: "/backups", label: "Backups", icon: <IconDownload size={I} />, perms: ["docker.volume.read"] },
    ],
  },
  {
    label: "Orchestrators",
    items: [
      { to: "/swarm", label: "Swarm", icon: <IconSwarm size={I} />, perms: ["swarm.service.read"] },
      { to: "/k8s", label: "Kubernetes", icon: <IconKube size={I} />, perms: ["k8s.pod.read"] },
      { to: "/k8s-storage", label: "Storage", icon: <IconVolumes size={I} />, perms: ["k8s.storage.read"] },
      {
        to: "/k8s-cluster",
        label: "Cluster",
        icon: <IconNetworks size={I} />,
        perms: ["k8s.namespace.read", "k8s.service.read", "k8s.hpa.read", "k8s.config.read", "k8s.ingress.read", "k8s.metrics.read"],
      },
      { to: "/helm", label: "Helm", icon: <IconStacks size={I} />, perms: ["helm.release.read"] },
    ],
  },
  {
    label: "Administration",
    items: [
      { to: "/audit", label: "Audit", icon: <IconAudit size={I} />, perms: ["audit.read"] },
      { to: "/users", label: "Users", icon: <IconUsers size={I} />, perms: ["rbac.user.read", "rbac.user.create"] },
      { to: "/roles", label: "Roles", icon: <IconRoles size={I} />, perms: ["rbac.role.read", "rbac.role.create"] },
      {
        to: "/authentication",
        label: "Authentication",
        icon: <IconShield size={I} />,
        perms: ["auth.provider.read", "auth.provider.write"],
      },
      // API tokens are self-service: shown to every authenticated user (no perm gate).
      { to: "/api-tokens", label: "API Tokens", icon: <IconLock size={I} /> },
      {
        to: "/registries",
        label: "Registries",
        icon: <IconImages size={I} />,
        perms: ["marketplace.registry.read", "marketplace.registry.write"],
      },
      {
        to: "/catalogs",
        label: "Catalogs",
        icon: <IconMarketplace size={I} />,
        perms: ["marketplace.catalog.read", "marketplace.catalog.write"],
      },
      { to: "/settings", label: "Settings", icon: <IconSettings size={I} />, perms: ["settings.read"] },
    ],
  },
];

/** True when `pathname` is this entry's route or one of its sub-routes. */
function matches(to: string, pathname: string): boolean {
  return to === "/" ? pathname === "/" : pathname === to || pathname.startsWith(`${to}/`);
}

/** Resolve the nav group + entry owning a pathname (longest route wins). */
export function navMatch(pathname: string): { group: string; label: string } | null {
  let best: { group: string; label: string; len: number } | null = null;
  for (const g of NAV_GROUPS) {
    for (const it of g.items) {
      if (matches(it.to, pathname) && (!best || it.to.length > best.len)) {
        best = { group: g.label, label: it.label, len: it.to.length };
      }
    }
  }
  return best ? { group: best.group, label: best.label } : null;
}

const RAIL_KEY = "unihv.sidebar.rail";
const FOLDED_KEY = "unihv.sidebar.folded";
const NARROW_QUERY = "(max-width: 1080px)";

function readFolded(): string[] {
  try {
    const v: unknown = JSON.parse(localStorage.getItem(FOLDED_KEY) ?? "[]");
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}

/** Tracks a media query; false where matchMedia is unavailable (tests). */
function useMediaQuery(query: string): boolean {
  const supported = typeof window !== "undefined" && typeof window.matchMedia === "function";
  const [hit, setHit] = useState(() => (supported ? window.matchMedia(query).matches : false));
  useEffect(() => {
    if (!supported) return;
    const mq = window.matchMedia(query);
    const on = () => setHit(mq.matches);
    on();
    mq.addEventListener("change", on);
    return () => mq.removeEventListener("change", on);
  }, [query, supported]);
  return hit;
}

export function Sidebar() {
  const { permissions } = useAuth();
  const { pathname } = useLocation();
  const narrow = useMediaQuery(NARROW_QUERY);
  const [railPref, setRailPref] = useState<boolean>(() => localStorage.getItem(RAIL_KEY) === "1");
  const [folded, setFolded] = useState<string[]>(readFolded);
  const rail = railPref || narrow;

  const toggleRail = () =>
    setRailPref((v) => {
      localStorage.setItem(RAIL_KEY, v ? "0" : "1");
      return !v;
    });
  const toggleGroup = (label: string) =>
    setFolded((cur) => {
      const next = cur.includes(label) ? cur.filter((l) => l !== label) : [...cur, label];
      localStorage.setItem(FOLDED_KEY, JSON.stringify(next));
      return next;
    });

  return (
    <aside className={`sidebar${rail ? " is-rail" : ""}`}>
      <div className="sidebar-brand">
        <NavLink to="/" className="sidebar-logo" aria-label="UniHV, go to dashboard" title="UniHV">
          <LogoMark size={26} />
          <span className="logo-word" aria-hidden>
            Uni<b>HV</b>
          </span>
        </NavLink>
        {narrow ? null : (
          <button
            type="button"
            className="sidebar-toggle"
            onClick={toggleRail}
            aria-label={rail ? "Expand navigation" : "Collapse navigation"}
            aria-pressed={rail}
            title={rail ? "Expand navigation" : "Collapse navigation"}
          >
            <IconSidebar size={16} />
          </button>
        )}
      </div>

      <nav className="sidebar-nav" aria-label="Main">
        {NAV_GROUPS.map((group) => {
          const items = group.items.filter((it) => !it.perms || canAny(permissions, it.perms));
          if (items.length === 0) return null;
          const isFolded = !rail && folded.includes(group.label);
          const hasActive = items.some((it) => matches(it.to, pathname));
          const groupId = `nav-${group.label.toLowerCase()}`;
          return (
            <div key={group.label} className="nav-section">
              <button
                type="button"
                className={`nav-group-label${isFolded && hasActive ? " has-active" : ""}`}
                onClick={() => toggleGroup(group.label)}
                aria-expanded={!isFolded}
                aria-controls={groupId}
                tabIndex={rail ? -1 : 0}
              >
                <span>{group.label}</span>
                <IconChevronDown size={12} className="nav-group-chev" aria-hidden />
              </button>
              {isFolded ? null : (
                <div className="nav-group" id={groupId}>
                  {items.map((it) => (
                    <NavLink
                      key={it.to}
                      to={it.to}
                      end={it.to === "/"}
                      className={({ isActive }) => `nav-item${isActive ? " active" : ""}`}
                      title={rail ? it.label : undefined}
                      aria-label={rail ? it.label : undefined}
                    >
                      <span className="nav-icon">{it.icon}</span>
                      <span className="nav-label">{it.label}</span>
                    </NavLink>
                  ))}
                </div>
              )}
            </div>
          );
        })}
      </nav>

      <BrandLock />
    </aside>
  );
}
