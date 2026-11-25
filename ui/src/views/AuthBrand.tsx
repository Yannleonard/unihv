// ui/src/views/AuthBrand.tsx — shared brand header for the auth screens
// (login, first-run bootstrap, TOTP challenge): the UniHV lockup, then the
// screen's own heading and an optional one-line explanation.
import "../components/theme";
import { Logo } from "../components/icons";

export function AuthBrand({ title, subtitle }: { title?: string; subtitle?: string }) {
  return (
    <div className="auth-brand">
      <Logo size={32} />
      {title ? (
        <div>
          <h1 className="auth-title">{title}</h1>
          {subtitle ? <p className="auth-subtitle">{subtitle}</p> : null}
        </div>
      ) : null}
    </div>
  );
}
