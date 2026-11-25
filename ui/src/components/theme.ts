// ui/src/components/theme.ts
//
// Light / dark theme switch. The resolved theme is written to
// <html data-theme="light|dark">, which tokens.css keys its colour overrides on.
// Preference: an explicit choice stored in localStorage wins; otherwise the OS
// `prefers-color-scheme` is followed live.
//
// Applied at module load (before React's first render) so there is no flash of
// the wrong theme. No inline <script> is used: the server CSP forbids it.

import { useSyncExternalStore } from "react";

export type Theme = "light" | "dark";

const KEY = "unihv.theme";
const listeners = new Set<() => void>();

function stored(): Theme | null {
  try {
    const v = localStorage.getItem(KEY);
    return v === "light" || v === "dark" ? v : null;
  } catch {
    return null;
  }
}

function systemQuery(): MediaQueryList | null {
  return typeof window !== "undefined" && typeof window.matchMedia === "function"
    ? window.matchMedia("(prefers-color-scheme: dark)")
    : null;
}

function resolve(): Theme {
  return stored() ?? (systemQuery()?.matches ? "dark" : "light");
}

let current: Theme = "light";

function apply() {
  current = resolve();
  if (typeof document !== "undefined") {
    document.documentElement.dataset.theme = current;
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute("content", current === "dark" ? "#151921" : "#FFFFFF");
  }
  listeners.forEach((l) => l());
}

apply();
// Follow the OS setting while the user has not made an explicit choice.
systemQuery()?.addEventListener?.("change", () => {
  if (!stored()) apply();
});

export function setTheme(theme: Theme) {
  try {
    localStorage.setItem(KEY, theme);
  } catch {
    /* storage unavailable: the choice lasts for this page only */
  }
  apply();
  if (current !== theme) {
    // storage was unavailable; still honour the click for this page.
    current = theme;
    document.documentElement.dataset.theme = theme;
    listeners.forEach((l) => l());
  }
}

function subscribe(cb: () => void) {
  listeners.add(cb);
  return () => {
    listeners.delete(cb);
  };
}

/** Current resolved theme + a toggle. Re-renders on change. */
export function useTheme(): { theme: Theme; toggle: () => void } {
  const theme = useSyncExternalStore(subscribe, () => current, () => current);
  return { theme, toggle: () => setTheme(theme === "dark" ? "light" : "dark") };
}
