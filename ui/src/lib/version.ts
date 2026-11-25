// ui/src/lib/version.ts
// The UI build's own version (package.json). The footer shows the SERVER's
// version (GET /healthz) when it is known and falls back to this one — see
// versionLabel() in ./engine and useHealthz() in ./hooks.
import pkg from "../../package.json";

const UI_VERSION = (pkg as { version?: string }).version ?? "";

export const version = {
  ui: UI_VERSION,
  short: UI_VERSION ? `v${UI_VERSION}` : "",
};
