// ui/src/components/StatCard.tsx — metric tile (label, big figure, one-line detail).
import type { KeyboardEvent, ReactNode } from "react";

interface Props {
  label: string;
  value: ReactNode;
  sub?: ReactNode;
  icon?: ReactNode;
  accent?: string; // CSS color for the icon accent
  onClick?: () => void;
}

export function StatCard({ label, value, sub, icon, accent, onClick }: Props) {
  const onKeyDown = onClick
    ? (e: KeyboardEvent<HTMLDivElement>) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          onClick();
        }
      }
    : undefined;
  return (
    <div
      className={`stat-card${onClick ? " is-click" : ""}`}
      onClick={onClick}
      onKeyDown={onKeyDown}
      role={onClick ? "button" : undefined}
      tabIndex={onClick ? 0 : undefined}
    >
      <div className="stat-card-top">
        <span className="stat-card-label">{label}</span>
        {icon ? (
          <span className="stat-card-icon" style={accent ? { color: accent } : undefined} aria-hidden>
            {icon}
          </span>
        ) : null}
      </div>
      <div className="stat-card-value">{value}</div>
      {sub ? <div className="stat-card-sub">{sub}</div> : null}
    </div>
  );
}
