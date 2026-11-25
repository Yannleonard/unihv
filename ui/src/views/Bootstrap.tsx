// ui/src/views/Bootstrap.tsx
//
// First-run setup. Only reachable in bootstrap mode (GET /bootstrap/status →
// required:true). Creates the first user + global admin binding in one tx.
// On success we log in automatically and offer TOTP enrollment.
//
// Server quirks handled here:
//   - POST /bootstrap answers 409 `bootstrap_required` ("… has not been
//     initialized yet.") when the instance is ALREADY initialized. The text is
//     inverted, so the truth is re-read from GET /bootstrap/status.
//   - 403 `forbidden` on POST /bootstrap is only ever the bootstrap-token check.

import { useEffect, useState, type FormEvent } from "react";
import { useNavigate, Navigate, Link } from "react-router-dom";
import { api, ApiError } from "../lib/api";
import { useAuth } from "../lib/auth";
import { AuthBrand } from "./AuthBrand";
import { TextField } from "../components/Field";
import { ActionButton } from "../components/ActionButton";
import { LoadingFill } from "../components/Spinner";
import { toast } from "../lib/toast";
import { QueryError } from "../components/QueryError";
import { errorLine } from "../lib/vmNames";
import { PASSWORD_HINT, USERNAME_HINT, passwordError, usernameError } from "../lib/validation";

export function Bootstrap() {
  const navigate = useNavigate();
  const { refresh } = useAuth();

  const [checking, setChecking] = useState(true);
  const [required, setRequired] = useState(false);
  const [statusError, setStatusError] = useState<unknown>(null);
  const [probe, setProbe] = useState(0);
  // Set once we KNOW the instance is initialized (status says so after a refused
  // setup, or we just created the administrator but could not sign in).
  const [done, setDone] = useState<"" | "already" | "created">("");
  const [doneDetail, setDoneDetail] = useState("");

  const [username, setUsername] = useState("");
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [token, setToken] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    let alive = true;
    setChecking(true);
    setStatusError(null);
    api
      .bootstrapStatus()
      .then((s) => {
        if (alive) {
          setRequired(s.required);
          setChecking(false);
        }
      })
      .catch((err) => {
        // Unknown state: do not guess "initialized" — say the probe failed.
        if (alive) {
          setStatusError(err);
          setChecking(false);
        }
      });
    return () => {
      alive = false;
    };
  }, [probe]);

  if (checking) {
    return (
      <div className="auth-screen">
        <div className="auth-card">
          <AuthBrand />
          <LoadingFill label="Checking instance status…" />
        </div>
      </div>
    );
  }

  if (statusError) {
    return (
      <div className="auth-screen">
        <div className="auth-card">
          <AuthBrand title="Set up UniHV" />
          <QueryError what="the instance status" error={statusError} onRetry={() => setProbe((n) => n + 1)} />
          <div className="auth-footnote">
            <Link to="/login">Go to sign in</Link>
          </div>
        </div>
      </div>
    );
  }

  if (done) {
    return (
      <div className="auth-screen">
        <div className="auth-card">
          <AuthBrand title={done === "created" ? "Administrator created" : "UniHV is already initialized"} />
          <div className={done === "created" ? "banner warning" : "banner info"} role="status">
            <span>
              {done === "created"
                ? `The administrator account was created, but the automatic sign-in failed${doneDetail ? `: ${doneDetail}` : "."} Sign in with the account you just created.`
                : "An administrator account already exists on this instance, so the first-run setup is closed. Sign in with an existing account."}
            </span>
          </div>
          <div className="auth-footnote">
            <Link to="/login">Go to sign in</Link>
          </div>
        </div>
      </div>
    );
  }

  if (!required) {
    return <Navigate to="/login" replace />;
  }

  // Same rules as the server (validate.go): the form refuses what it would.
  const userErr = usernameError(username.trim());
  const pwErr = passwordError(password);
  const match = password === confirm;
  const valid = !userErr && !pwErr && match;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!valid) return;
    setError("");
    setBusy(true);
    try {
      await api.bootstrap({
        username: username.trim(),
        password,
        email: email.trim() || undefined,
        bootstrapToken: token.trim() || undefined,
      });
    } catch (err) {
      setBusy(false);
      if (err instanceof ApiError && err.code === "bootstrap_required") {
        // The server uses this code (with an inverted message) when the instance
        // is already initialized. Ask the status endpoint for the truth.
        try {
          const s = await api.bootstrapStatus();
          if (!s.required) {
            setDone("already");
            return;
          }
        } catch {
          /* fall through to the server's own answer */
        }
        setError(`The server refused the setup request: ${errorLine(err)}`);
      } else if (err instanceof ApiError && err.status === 403 && err.code === "forbidden") {
        // POST /bootstrap only answers 403 forbidden for the token comparison.
        setError(`The bootstrap token is missing or incorrect: ${errorLine(err)}`);
      } else {
        // Includes 422 validation messages, shown verbatim.
        setError(errorLine(err));
      }
      return;
    }

    // The administrator now exists. Sign in with it; a failure here must not be
    // reported as a failed setup.
    try {
      const login = await api.login({ username: username.trim(), password });
      api.setCsrfToken(login.csrfToken);
      const me = await refresh();
      if (!me) throw new Error("the session could not be loaded");
      toast.success("UniHV initialized", "Administrator account created. Consider enabling 2FA in Profile.");
      navigate("/", { replace: true });
    } catch (err) {
      setDoneDetail(errorLine(err));
      setDone("created");
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="auth-screen">
      <div className="auth-card" style={{ maxWidth: 440 }}>
        <AuthBrand title="Set up UniHV" subtitle="Create the first administrator account for this instance." />
        <form className="auth-form" onSubmit={submit}>
          <TextField
            name="username"
            label="Admin username"
            autoComplete="username"
            autoFocus
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            error={username && userErr ? userErr : undefined}
            hint={USERNAME_HINT}
            required
          />
          <TextField
            name="email"
            type="email"
            label="Email (optional)"
            autoComplete="email"
            value={email}
            onChange={(e) => setEmail(e.target.value)}
          />
          <TextField
            name="password"
            type="password"
            label="Password"
            autoComplete="new-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            error={password && pwErr ? pwErr : undefined}
            hint={PASSWORD_HINT}
            required
          />
          <TextField
            name="confirm"
            type="password"
            label="Confirm password"
            autoComplete="new-password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
            error={confirm && !match ? "Passwords do not match." : undefined}
            required
          />
          <TextField
            name="bootstrapToken"
            label="Bootstrap token (if required)"
            value={token}
            onChange={(e) => setToken(e.target.value)}
            mono
            hint="Required only when the server was started with CASTOR_BOOTSTRAP_TOKEN. Leave blank otherwise."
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
            disabled={!valid}
          >
            Create administrator
          </ActionButton>
        </form>
      </div>
    </div>
  );
}
