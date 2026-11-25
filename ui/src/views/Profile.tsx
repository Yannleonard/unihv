// ui/src/views/Profile.tsx
//
// Self-service profile: change password (revokes other sessions), enroll TOTP
// (QR + secret → confirm → one-time recovery codes), and disable TOTP. The
// enrollment flow follows the contract:
//   enroll → {secret, otpauthUrl, qrPngBase64}
//   confirm(code) → {recoveryCodes:[...x10]} (shown once)
//   disable(password)

import { useEffect, useState } from "react";
import { api, ApiError } from "../lib/api";
import { useAuth } from "../lib/auth";
import { PageHeader } from "../components/PageHeader";
import { ActionButton } from "../components/ActionButton";
import { Modal } from "../components/Modal";
import { TextField } from "../components/Field";
import { IconShield, IconCopy, IconCheck, IconDownload } from "../components/icons";
import { toast, toastError } from "../lib/toast";
import { errorLine } from "../lib/vmNames";
import { PASSWORD_HINT, passwordError } from "../lib/validation";
import type { TotpEnrollResponse } from "../lib/types";

export function Profile() {
  const { user, refresh, amr } = useAuth();
  // Sessions opened through an external identity provider: the account has no
  // usable local password, and the second factor belongs to the provider.
  const isSso = amr === "ldap" || amr === "oidc";

  return (
    <div className="page">
      <PageHeader title="Profile & security" subtitle="Manage your password and two-factor authentication." />

      <div className="card">
        <div className="card-header">
          <span className="card-title">Account</span>
        </div>
        <div className="card-body">
          <dl className="dl">
            <dt>Username</dt>
            <dd>{user?.username}</dd>
            <dt>Email</dt>
            <dd>{user?.email || "—"}</dd>
            <dt>Assurance level</dt>
            <dd>
              <span className="pill" style={{ color: "var(--accent)", borderColor: "var(--accent)", background: "transparent" }}>
                {amr ?? "unknown"}
              </span>
            </dd>
            <dt>Two-factor</dt>
            <dd>
              {user?.totpEnabled ? (
                <span className="pill" style={{ color: "var(--success)", background: "var(--success-bg)", borderColor: "transparent" }}>
                  <IconShield size={12} /> enabled
                </span>
              ) : (
                <span className="text-sm muted">not configured</span>
              )}
            </dd>
          </dl>
        </div>
      </div>

      {isSso ? (
        <div className="card">
          <div className="card-header">
            <span className="card-title">Password & two-factor authentication</span>
          </div>
          <div className="card-body">
            <span className="text-sm secondary">
              You are signed in through single sign-on ({amr === "ldap" ? "LDAP directory" : "OpenID Connect"}). Your password and
              second factor are managed by that identity provider and cannot be changed here.
            </span>
          </div>
        </div>
      ) : (
        <>
          <ChangePasswordCard onChanged={refresh} />
          <TotpCard enabled={!!user?.totpEnabled} onChanged={refresh} />
        </>
      )}
    </div>
  );
}

function ChangePasswordCard({ onChanged }: { onChanged: () => Promise<unknown> }) {
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  // Same policy as the server (validate.go validatePassword).
  const policyError = passwordError(next);
  const valid = current.length > 0 && !policyError && next === confirm;

  const submit = async () => {
    if (!valid) return;
    setError("");
    setBusy(true);
    try {
      await api.changePassword(current, next);
      toast.success("Password changed", "Other sessions were signed out.");
      setCurrent("");
      setNext("");
      setConfirm("");
      void onChanged();
    } catch (err) {
      // Shown inline with the server's own message. The server answers 401 when
      // the CURRENT password does not match (the session itself is still valid).
      if (err instanceof ApiError && err.status === 401) setError(`The current password was not accepted: ${errorLine(err)}`);
      else setError(errorLine(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="card">
      <div className="card-header">
        <span className="card-title">Change password</span>
      </div>
      <div className="card-body col" style={{ gap: "var(--sp-3)", maxWidth: 440 }}>
        <TextField label="Current password" type="password" autoComplete="current-password" value={current} onChange={(e) => setCurrent(e.target.value)} />
        <TextField label="New password" type="password" autoComplete="new-password" value={next} onChange={(e) => setNext(e.target.value)} hint={PASSWORD_HINT} error={next && policyError ? policyError : undefined} />
        <TextField
          label="Confirm new password"
          type="password"
          autoComplete="new-password"
          value={confirm}
          onChange={(e) => setConfirm(e.target.value)}
          error={confirm && next !== confirm ? "Passwords do not match." : undefined}
        />
        {error ? (
          <div className="banner danger" role="alert">
            {error}
          </div>
        ) : null}
        <div className="row">
          <ActionButton variant="primary" loading={busy} disabled={!valid} onClick={submit}>
            Update password
          </ActionButton>
        </div>
      </div>
    </div>
  );
}

function TotpCard({ enabled, onChanged }: { enabled: boolean; onChanged: () => Promise<unknown> }) {
  const [enrollOpen, setEnrollOpen] = useState(false);
  const [disableOpen, setDisableOpen] = useState(false);

  return (
    <div className="card">
      <div className="card-header">
        <span className="card-title">Two-factor authentication</span>
        {enabled ? (
          <span className="pill" style={{ color: "var(--success)", background: "var(--success-bg)", borderColor: "transparent" }}>
            <IconShield size={12} /> active
          </span>
        ) : null}
      </div>
      <div className="card-body col" style={{ gap: "var(--sp-3)", maxWidth: 540 }}>
        <span className="text-sm secondary">
          {enabled
            ? "An authenticator app is protecting your account. You can disable it if you no longer need it."
            : "Add a time-based one-time password (TOTP) from an authenticator app for stronger protection."}
        </span>
        <div className="row">
          {enabled ? (
            <ActionButton variant="danger" onClick={() => setDisableOpen(true)}>
              Disable 2FA
            </ActionButton>
          ) : (
            <ActionButton variant="primary" onClick={() => setEnrollOpen(true)}>
              <IconShield size={15} />
              Enable 2FA
            </ActionButton>
          )}
        </div>
      </div>

      {enrollOpen ? <EnrollModal onClose={() => setEnrollOpen(false)} onDone={onChanged} /> : null}
      {disableOpen ? <DisableModal onClose={() => setDisableOpen(false)} onDone={onChanged} /> : null}
    </div>
  );
}

function EnrollModal({ onClose, onDone }: { onClose: () => void; onDone: () => Promise<unknown> }) {
  const [step, setStep] = useState<"loading" | "scan" | "codes">("loading");
  const [enroll, setEnroll] = useState<TotpEnrollResponse | null>(null);
  const [code, setCode] = useState("");
  const [recovery, setRecovery] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  // start enrollment on mount
  useEffect(() => {
    let alive = true;
    api
      .totpEnroll()
      .then((e) => {
        if (!alive) return;
        setEnroll(e);
        setStep("scan");
      })
      .catch((err) => {
        if (!alive) return;
        toastError("Could not start enrollment", err);
        onClose();
      });
    return () => {
      alive = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const confirm = async () => {
    if (code.trim().length < 6) return;
    setError("");
    setBusy(true);
    try {
      const res = await api.totpConfirm(code.trim());
      setRecovery(res.recoveryCodes);
      setStep("codes");
      await onDone();
    } catch (err) {
      // 401 here means the code did not match the pending secret.
      if (err instanceof ApiError && err.status === 401) setError(`The code was not accepted: ${errorLine(err)}`);
      else setError(errorLine(err));
    } finally {
      setBusy(false);
    }
  };

  const copySecret = async () => {
    if (!enroll) return;
    await navigator.clipboard.writeText(enroll.secret).catch(() => {});
    toast.success("Secret copied");
  };

  const copyCodes = async () => {
    await navigator.clipboard.writeText(recovery.join("\n")).catch(() => {});
    toast.success("Recovery codes copied");
  };

  const downloadCodes = () => {
    const blob = new Blob([recovery.join("\n")], { type: "text/plain" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = "unihv-recovery-codes.txt";
    a.click();
    URL.revokeObjectURL(url);
  };

  return (
    <Modal
      open
      title={step === "codes" ? "Save your recovery codes" : "Enable two-factor authentication"}
      busy={busy || step === "loading"}
      onClose={onClose}
      footer={
        step === "scan" ? (
          <>
            <button className="btn" onClick={onClose} disabled={busy}>
              Cancel
            </button>
            <ActionButton variant="primary" loading={busy} disabled={code.trim().length < 6} onClick={confirm}>
              Confirm
            </ActionButton>
          </>
        ) : step === "codes" ? (
          <ActionButton variant="primary" onClick={onClose}>
            I have saved them
          </ActionButton>
        ) : null
      }
    >
      {step === "loading" ? (
        <div className="center-fill" style={{ minHeight: 200 }}>
          <span className="spinner lg" />
        </div>
      ) : step === "scan" && enroll ? (
        <div className="col" style={{ gap: "var(--sp-4)" }}>
          <span className="text-sm secondary">Scan this QR code with your authenticator app, then enter the 6-digit code to confirm.</span>
          <div className="row" style={{ justifyContent: "center" }}>
            <div style={{ padding: "var(--sp-3)", background: "#fff", borderRadius: "var(--radius-md)" }}>
              <img src={`data:image/png;base64,${enroll.qrPngBase64}`} alt="TOTP QR code" width={180} height={180} />
            </div>
          </div>
          <div className="col" style={{ gap: "var(--sp-1)" }}>
            <span className="text-xs muted">Or enter this secret manually:</span>
            <div className="row" style={{ gap: "var(--sp-2)" }}>
              <code className="code-block" style={{ padding: "var(--sp-2) var(--sp-3)", flex: 1, whiteSpace: "normal", wordBreak: "break-all" }}>
                {enroll.secret}
              </code>
              <ActionButton size="sm" variant="ghost" iconOnly tooltip="Copy secret" aria-label="Copy secret" onClick={copySecret}>
                <IconCopy size={15} />
              </ActionButton>
            </div>
          </div>
          <TextField label="Authentication code" mono inputMode="numeric" autoComplete="one-time-code" placeholder="123456" value={code} onChange={(e) => setCode(e.target.value)} error={error || undefined} />
        </div>
      ) : (
        <div className="col" style={{ gap: "var(--sp-4)" }}>
          <div className="banner warning">
            <IconCheck size={16} />
            <span>Store these single-use codes somewhere safe. They are shown only once and let you sign in if you lose your device.</span>
          </div>
          <div style={{ display: "grid", gridTemplateColumns: "1fr 1fr", gap: "var(--sp-2)" }}>
            {recovery.map((c) => (
              <code key={c} className="chip chip-mono" style={{ justifyContent: "center", height: 30, fontSize: "var(--fs-sm)" }}>
                {c}
              </code>
            ))}
          </div>
          <div className="row">
            <ActionButton size="sm" variant="ghost" onClick={copyCodes}>
              <IconCopy size={14} /> Copy
            </ActionButton>
            <ActionButton size="sm" variant="ghost" onClick={downloadCodes}>
              <IconDownload size={14} /> Download
            </ActionButton>
          </div>
        </div>
      )}
    </Modal>
  );
}

function DisableModal({ onClose, onDone }: { onClose: () => void; onDone: () => Promise<unknown> }) {
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const submit = async () => {
    if (!password) return;
    setError("");
    setBusy(true);
    try {
      await api.totpDisable(password);
      toast.success("2FA disabled");
      await onDone();
      onClose();
    } catch (err) {
      // 401 = the password did not match; anything else (e.g. 403 when a
      // two-factor verification is required first) carries its own message.
      if (err instanceof ApiError && err.status === 401) setError(`The password was not accepted: ${errorLine(err)}`);
      else setError(errorLine(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal
      open
      title="Disable two-factor authentication"
      busy={busy}
      onClose={onClose}
      footer={
        <>
          <button className="btn" onClick={onClose} disabled={busy}>
            Cancel
          </button>
          <ActionButton variant="danger" loading={busy} disabled={!password} onClick={submit}>
            Disable 2FA
          </ActionButton>
        </>
      }
    >
      <div className="col" style={{ gap: "var(--sp-3)" }}>
        <div className="banner danger">
          <IconShield size={16} />
          <span>Disabling 2FA weakens your account security. Confirm with your password to continue.</span>
        </div>
        <TextField label="Password" type="password" autoComplete="current-password" autoFocus value={password} onChange={(e) => setPassword(e.target.value)} error={error || undefined} />
      </div>
    </Modal>
  );
}
