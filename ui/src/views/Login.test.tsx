// ui/src/views/Login.test.tsx
// Smoke test: the Login view renders the brand + credential form with the
// expected fields and primary action, wired to the AuthProvider + router.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { AuthProvider } from "../lib/auth";
import { api, ApiError } from "../lib/api";
import { Login } from "./Login";
import { TotpChallenge } from "./TotpChallenge";

// Stub the API so AuthProvider's initial /auth/me resolves without a backend.
vi.mock("../lib/api", async (orig) => {
  const actual = await orig<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      me: vi.fn().mockRejectedValue(new actual.ApiError(401, "unauthenticated", "no session", "req-test")),
      login: vi.fn(),
      totpVerify: vi.fn(),
      // Login probes bootstrap state on mount: a NON-required instance keeps the
      // user on the login form (a required one would redirect to /bootstrap).
      bootstrapStatus: vi.fn().mockResolvedValue({ required: false }),
      authProviders: vi.fn().mockResolvedValue([]),
    },
  };
});

function renderLogin() {
  return render(
    <MemoryRouter initialEntries={["/login"]}>
      <AuthProvider>
        <Login />
      </AuthProvider>
    </MemoryRouter>,
  );
}

describe("Login view", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it("renders the UniHV brand logo", async () => {
    renderLogin();
    // AuthBrand renders the UniHV lockup (mark + wordmark) as one element with
    // role="img" (see icons.tsx Logo), so the brand is surfaced via its
    // accessible name.
    const brand = await screen.findByRole("img", { name: "UniHV" });
    expect(brand).toBeInTheDocument();
  });

  it("renders username + password fields and a sign-in button", async () => {
    renderLogin();
    // The form appears once the bootstrap probe resolves (required:false).
    expect(await screen.findByLabelText("Username")).toBeInTheDocument();
    expect(screen.getByLabelText("Password")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /sign in/i })).toBeInTheDocument();
  });

  it("offers a link to initialize UniHV (bootstrap)", async () => {
    renderLogin();
    expect(await screen.findByRole("link", { name: /initialize unihv/i })).toBeInTheDocument();
  });

  // The server's TOTP branch of POST /auth/login answers {requiresTotp, amr,
  // csrfToken} with NO user. The pending session must then be read from
  // /auth/me (allowed at amr=pwd) so the challenge screen is shown instead of
  // bouncing back to /login.
  it("takes a TOTP account to the second-factor step and completes sign-in", async () => {
    const user = { id: "u1", username: "alice", totpEnabled: true };
    const roles = [{ name: "admin", scopeType: "global", scopeId: null }];
    vi.mocked(api.me)
      .mockRejectedValueOnce(new ApiError(401, "unauthenticated", "no session", "req-1")) // boot
      .mockResolvedValueOnce({ user, amr: "pwd", csrfToken: "csrf-1", permissions: ["*"], roles }) // after login
      .mockResolvedValueOnce({ user, amr: "pwd+totp", csrfToken: "csrf-1", permissions: ["*"], roles }); // after verify
    vi.mocked(api.login).mockResolvedValue({ requiresTotp: true, amr: "pwd", csrfToken: "csrf-1" });
    vi.mocked(api.totpVerify).mockResolvedValue({ user, amr: "pwd+totp", csrfToken: "csrf-1", permissions: ["*"] });

    render(
      <MemoryRouter initialEntries={["/login"]}>
        <AuthProvider>
          <Routes>
            <Route path="/login" element={<Login />} />
            <Route path="/totp" element={<TotpChallenge />} />
            <Route path="/" element={<div>signed-in home</div>} />
          </Routes>
        </AuthProvider>
      </MemoryRouter>,
    );

    fireEvent.change(await screen.findByLabelText("Username"), { target: { value: "alice" } });
    fireEvent.change(screen.getByLabelText("Password"), { target: { value: "correct horse battery" } });
    fireEvent.click(screen.getByRole("button", { name: /sign in/i }));

    // The challenge is shown (not a redirect back to the login form).
    const code = await screen.findByLabelText("Authentication code");
    expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();

    fireEvent.change(code, { target: { value: "123456" } });
    fireEvent.click(screen.getByRole("button", { name: /verify/i }));

    expect(await screen.findByText("signed-in home")).toBeInTheDocument();
    expect(api.totpVerify).toHaveBeenCalledWith("123456");
  });
});
