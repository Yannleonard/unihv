// ui/src/components/TopBar.tsx
//
// Top bar: section / page breadcrumb, health indicators, live WebSocket status,
// theme toggle, container-host switcher and the user menu (profile / logout).
//
// Health indicators are deliberately specific. A hypervisor connection in error
// is flagged; a container host that is degraded is flagged; but an instance
// with NO reachable container engine at all is not an incident for a
// hypervisor console, so it is shown neutrally on the host switcher instead.

import { useEffect, useRef, useState } from "react";
import { useLocation, useNavigate } from "react-router-dom";
import { useAuth } from "../lib/auth";
import { api } from "../lib/api";
import { useHosts, useHvConnections } from "../lib/hooks";
import { useHostStore } from "../lib/hostStore";
import { hostNeedsAttention } from "../lib/engine";
import { wsClient } from "../lib/ws";
import { toast, toastError } from "../lib/toast";
import { StatusDot } from "./StatusDot";
import { navMatch } from "./Sidebar";
import { useTheme } from "./theme";
import {
  IconChevronDown,
  IconHosts,
  IconProfile,
  IconLogout,
  IconAlert,
  IconCheck,
  IconSun,
  IconMoon,
} from "./icons";

/** Routes that are not nav entries themselves (detail / create / account pages). */
function crumbsFor(pathname: string): { group?: string; title: string } {
  if (pathname === "/profile") return { group: "Account", title: "Profile & security" };
  if (pathname === "/vms/new") return { group: "Virtual Machines", title: "New virtual machine" };
  if (pathname.startsWith("/vms/")) return { group: "Virtual Machines", title: "Details" };
  if (pathname.startsWith("/workloads/")) return { group: "Workloads", title: "Details" };
  if (pathname === "/stacks/new") return { group: "Stacks", title: "New stack" };
  if (pathname.startsWith("/stacks/")) return { group: "Stacks", title: "Details" };
  const m = navMatch(pathname);
  if (m) return { group: m.group, title: m.label };
  return { title: "Page not found" };
}

export function TopBar() {
  const location = useLocation();
  const navigate = useNavigate();
  const { user, clear, can } = useAuth();
  const { data: hosts } = useHosts();
  const hvQ = useHvConnections({ enabled: can("vm.read") });
  const { selectedHostId, setSelectedHost } = useHostStore();
  const { theme, toggle: toggleTheme } = useTheme();

  const [hostMenu, setHostMenu] = useState(false);
  const [userMenu, setUserMenu] = useState(false);
  const [wsOpen, setWsOpen] = useState(wsClient.isOpen());
  const hostRef = useRef<HTMLDivElement>(null);
  const userRef = useRef<HTMLDivElement>(null);

  useEffect(() => wsClient.onStateChange(setWsOpen), []);

  useEffect(() => {
    const onDoc = (e: MouseEvent) => {
      if (hostRef.current && !hostRef.current.contains(e.target as Node)) setHostMenu(false);
      if (userRef.current && !userRef.current.contains(e.target as Node)) setUserMenu(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        setHostMenu(false);
        setUserMenu(false);
      }
    };
    document.addEventListener("mousedown", onDoc);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("mousedown", onDoc);
      document.removeEventListener("keydown", onKey);
    };
  }, []);

  // Keep the document title in step with the page.
  const crumbs = crumbsFor(location.pathname);
  useEffect(() => {
    document.title = `${crumbs.title} · UniHV`;
  }, [crumbs.title]);

  const hostList = hosts ?? [];
  const currentHost = hostList.find((h) => h.id === selectedHostId);
  const anyEngine = hostList.some((h) => h.status === "connected");
  // Only meaningful when at least one engine IS reachable: then a degraded or
  // unreachable sibling is a real partial outage.
  // A host that simply has no container engine ("not_connected") is not one.
  const hostsDegraded = anyEngine && hostList.some(hostNeedsAttention);
  const hvErrors = (hvQ.data ?? []).filter((c) => c.enabled && c.status === "error").length;

  const logout = async () => {
    try {
      await api.logout();
    } catch (err) {
      toastError("Logout", err);
    } finally {
      clear();
      toast.info("Signed out");
      navigate("/login", { replace: true });
    }
  };

  const initials = (user?.username ?? "?").slice(0, 2).toUpperCase();

  return (
    <header className="topbar">
      <nav className="crumbs" aria-label="Breadcrumb">
        {crumbs.group ? (
          <>
            <span className="crumb-group">{crumbs.group}</span>
            <span className="sep" aria-hidden>
              /
            </span>
          </>
        ) : null}
        <span className="current truncate" aria-current="page">
          {crumbs.title}
        </span>
      </nav>

      <span className="spacer" />

      {hvErrors > 0 ? (
        <button
          type="button"
          className="status-pill warn"
          onClick={() => navigate("/vm/connections")}
          title="Open hypervisor connections"
        >
          <IconAlert size={13} />
          <span className="status-pill-text">
            {hvErrors} hypervisor{hvErrors === 1 ? "" : "s"} unreachable
          </span>
        </button>
      ) : null}

      {hostsDegraded ? (
        <button
          type="button"
          className="status-pill warn"
          onClick={() => navigate("/hosts")}
          title="One or more container hosts are degraded or unreachable"
        >
          <IconAlert size={13} />
          <span className="status-pill-text">Container host degraded</span>
        </button>
      ) : null}

      <span
        className="ws-pill"
        role="status"
        title={wsOpen ? "Live updates connected" : "Live updates offline — data refreshes by polling"}
      >
        <StatusDot color={wsOpen ? "var(--success)" : "var(--state-stopped)"} pulse={wsOpen} />
        <span>{wsOpen ? "Live" : "Offline"}</span>
      </span>

      <button
        type="button"
        className="btn btn-ghost btn-icon"
        onClick={toggleTheme}
        aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
        title={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
      >
        {theme === "dark" ? <IconSun size={17} /> : <IconMoon size={17} />}
      </button>

      {/* container-host switcher */}
      <div className="host-switcher" ref={hostRef}>
        <button
          type="button"
          className="host-btn"
          onClick={() => setHostMenu((v) => !v)}
          aria-haspopup="menu"
          aria-expanded={hostMenu}
          aria-label={`Container host: ${currentHost?.name ?? selectedHostId}`}
          title="Container host used by the Containers and Orchestrators pages"
        >
          <IconHosts size={15} />
          <span className="truncate host-btn-name">{currentHost?.name ?? selectedHostId}</span>
          {currentHost ? (
            anyEngine ? (
              <StatusDot hostStatus={currentHost.status} />
            ) : (
              <StatusDot color="var(--state-stopped)" pulse={false} title="No container engine connected" />
            )
          ) : null}
          <IconChevronDown size={14} />
        </button>
        {hostMenu ? (
          <div className="menu-pop" role="menu" aria-label="Container hosts">
            <div className="menu-header text-xs muted">Container hosts</div>
            {hostList.map((h) => (
              <button
                type="button"
                key={h.id}
                className={`menu-item${h.id === selectedHostId ? " active" : ""}`}
                onClick={() => {
                  setSelectedHost(h.id);
                  setHostMenu(false);
                }}
                role="menuitemradio"
                aria-checked={h.id === selectedHostId}
              >
                <StatusDot hostStatus={h.status} pulse={false} />
                <span className="truncate" style={{ flex: 1 }}>
                  {h.name}
                </span>
                {h.status !== "connected" ? <span className="text-xs muted">not connected</span> : null}
                {h.id === selectedHostId ? <IconCheck size={14} /> : null}
              </button>
            ))}
            {hostList.length === 0 ? <div className="menu-empty">No container hosts</div> : null}
          </div>
        ) : null}
      </div>

      {/* user menu */}
      <div className="host-switcher" ref={userRef}>
        <button
          type="button"
          className="user-btn"
          onClick={() => setUserMenu((v) => !v)}
          aria-haspopup="menu"
          aria-expanded={userMenu}
          aria-label={`Account menu for ${user?.username ?? "user"}`}
        >
          <span className="avatar" aria-hidden>
            {initials}
          </span>
          <span className="truncate user-btn-name">{user?.username}</span>
          <IconChevronDown size={14} />
        </button>
        {userMenu ? (
          <div className="menu-pop" role="menu" aria-label="Account">
            <div className="menu-header">
              <div className="text-sm truncate" style={{ fontWeight: 600 }}>
                {user?.username}
              </div>
              {user?.email ? <div className="text-xs muted truncate">{user.email}</div> : null}
            </div>
            <div className="menu-divider" />
            <button
              type="button"
              className="menu-item"
              role="menuitem"
              onClick={() => {
                setUserMenu(false);
                navigate("/profile");
              }}
            >
              <IconProfile size={16} />
              Profile &amp; security
            </button>
            <button type="button" className="menu-item is-danger" role="menuitem" onClick={logout}>
              <IconLogout size={16} />
              Sign out
            </button>
          </div>
        ) : null}
      </div>
    </header>
  );
}
