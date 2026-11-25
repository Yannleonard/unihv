// ui/src/components/EngineGate.tsx
// Route-level gate for the container / Swarm / Kubernetes / Helm pages. UniHV is
// often installed with NO container engine at all (hypervisors only). In that
// case the page must say so calmly and must not mount the real view: its queries
// would poll endpoints that can only answer "empty" (Docker), 404 (Kubernetes,
// Helm) or 500 (Swarm secrets/configs), and its write buttons would all fail.

import type { ReactNode } from "react";
import { useContainerEngine } from "../lib/hooks";
import { MSG_NO_KUBERNETES } from "../lib/engine";
import { PageHeader } from "./PageHeader";
import { EmptyState } from "./EmptyState";
import { LoadingFill } from "./Spinner";
import { QueryError } from "./QueryError";
import { ActionButton } from "./ActionButton";
import { IconAlert, IconHosts, IconRefresh } from "./icons";

interface Props {
  /** What the page needs: a container engine, a Kubernetes cluster, or either
   *  one ("workloads": the unified list also carries Kubernetes pods). */
  need: "engine" | "kubernetes" | "workloads";
  /** Page title shown above the "not connected" state. */
  title: string;
  children: ReactNode;
}

export function RequireEngine({ need, title, children }: Props) {
  const eng = useContainerEngine();

  if (eng.isLoading) return <LoadingFill label="Checking the container engine…" />;

  const refresh = (
    <ActionButton variant="ghost" iconOnly tooltip="Check again" aria-label="Check again" onClick={eng.refetch}>
      <IconRefresh size={16} />
    </ActionButton>
  );

  if (eng.error) {
    return (
      <div className="page">
        <PageHeader title={title} actions={refresh} />
        <QueryError what="the host status" error={eng.error} onRetry={eng.refetch} />
      </div>
    );
  }

  if (need === "kubernetes") {
    if (eng.kubernetes) return <>{children}</>;
    return (
      <div className="page">
        <PageHeader title={title} actions={refresh} />
        <EmptyState
          icon={<IconHosts size={40} />}
          title="No Kubernetes cluster connected"
          message={MSG_NO_KUBERNETES}
        />
      </div>
    );
  }

  if (eng.state.connected) return <>{children}</>;
  if (need === "workloads" && eng.kubernetes) return <>{children}</>;

  // The engine answered before and stopped: the server still serves the last
  // known state, so keep the page usable and say what is going on.
  if (eng.state.kind === "down") {
    return (
      <>
        <div className="engine-notice">
          <div className="banner warning" role="status">
            <IconAlert size={16} />
            <span>{eng.state.message}</span>
          </div>
        </div>
        {children}
      </>
    );
  }

  return (
    <div className="page">
      <PageHeader title={title} actions={refresh} />
      <EmptyState
        icon={<IconHosts size={40} />}
        title={eng.state.kind === "not_connected" ? "No container engine connected" : eng.state.label}
        message={eng.state.message || undefined}
      />
    </div>
  );
}
