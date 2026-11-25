// ui/src/views/TotpChallenge.tsx
//
// Second factor step. The session already exists at amr=pwd (loaded from
// /auth/me by the login screen or by AuthProvider on a page reload). The user
// submits a 6-digit TOTP code or a recovery code; on success the session
// upgrades to pwd+totp and we route to the original destination.

import { useState, type FormEvent } from "react";
import { useNavigate, useLocation, Navigate } from "react-router-dom";
import { api, ApiError } from "../lib/api";
import { useAuth } from "../lib/auth";
import { AuthBrand } from "./AuthBrand";
import { TextField } from "../components/Field";
import { ActionButton } from "../components/ActionButton";
import { LoadingFill } from "../components/Spinner";
import { errorLine } from "../lib/vmNames";

interface LocationState {
  from?: { pathname: string };
}

export function TotpChallenge() {
  const navigate = useNavigate();
  const location = useLocation();
  const auth = useAuth();

  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [useRecovery, setUseRecovery] = useState(false);

  const from = (location.state as LocationState | null)?.from?.pathname ?? "/";

  // Session still being read (page reload on /totp).
  if (auth.status === "loading") {
    return (
      <div className="auth-screen">
        <LoadingFill label="Loading session…" />
      </div>
    );
  }
  // If there is no pending pwd session, bounce to login.
  if (auth.status === "unauthenticated") {
    return <Navigate to="/login" replace />;
  }
  // No second factor pending (already verified, no TOTP on the account, or an
  // SSO session) → nothing to do here.
  if (!auth.needsTotp) {
    return <Navigate to={from} replace />;
  }

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setError("");
    setBusy(true);
    try {
      // The verify response has no role bindings: apply it (amr → pwd+totp),
      // then re-read /auth/me for the complete session. If that read fails the
      // upgraded session applied above still stands.
      const res = await api.totpVerify(code.trim());
      auth.applySession({
        csrfToken: res.csrfToken,
        user: res.user,
        amr: res.amr,
        permissions: res.permissions,
      });
      try {
        auth.applySession(await api.me({ noAuthRedirect: true }));
      } catch {
        /* keep the session from the verify response */
      }
      navigate(from, { replace: true });
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        setError(useRecovery ? "Invalid recovery code." : "Invalid authentication code.");
      } else if (err instanceof ApiError) {
        setError(errorLine(err));
      } else {
        setError("Unable to reach the server.");
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="auth-screen">
      <div className="auth-card">
        <AuthBrand title="Two-factor authentication" subtitle="Confirm it is you to finish signing in." />
        <form className="auth-form" onSubmit={submit}>
          <TextField
            name="code"
            label={useRecovery ? "Recovery code" : "Authentication code"}
            inputMode={useRecovery ? "text" : "numeric"}
            autoComplete="one-time-code"
            autoFocus
            mono
            placeholder={useRecovery ? "xxxx-xxxx-xx" : "123456"}
            value={code}
            onChange={(e) => setCode(e.target.value)}
            hint={
              useRecovery
                ? "Enter one of your saved single-use recovery codes."
                : "Open your authenticator app and enter the 6-digit code."
            }
            required
          />
          {error ? (
            <div className="banner danger" role="alert">
              {error}
            </div>
          ) : null}
          <ActionButton
            type="submit"
            variant="primary"
            size="lg"
            className="btn-block"
            loading={busy}
            disabled={!code}
          >
            Verify
          </ActionButton>
        </form>
        <div className="auth-footnote">
          <button
            className="btn btn-ghost btn-sm"
            type="button"
            onClick={() => {
              setUseRecovery((v) => !v);
              setCode("");
              setError("");
            }}
          >
            {useRecovery ? "Use authenticator app instead" : "Use a recovery code"}
          </button>
        </div>
      </div>
    </div>
  );
}
