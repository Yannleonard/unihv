package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

func errCode(t *testing.T, body map[string]any) string {
	t.Helper()
	eo, _ := body["error"].(map[string]any)
	c, _ := eo["code"].(string)
	return c
}

// TestSecondFactorEnforcedServerSide: a password-only session of a TOTP-enabled
// account must be refused everywhere except /auth/me, /auth/totp/verify and
// /auth/logout. Accounts without TOTP and external-IdP sessions are unaffected.
func TestSecondFactorEnforcedServerSide(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	const user, pass = "admin", "supersecretpw1"
	cookies, csrf := adminLogin(t, e)

	// No TOTP yet: a password session reads normally.
	for _, p := range []string{"/api/v1/providers", "/api/v1/vm/providers", "/api/v1/users"} {
		if rec := e.do(t, http.MethodGet, p, nil, cookies, ""); rec.Code != http.StatusOK {
			t.Fatalf("no-TOTP user GET %s = %d want 200 (%s)", p, rec.Code, rec.Body.String())
		}
	}

	// Enable TOTP.
	rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/enroll", nil, cookies, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("enroll = %d (%s)", rec.Code, rec.Body.String())
	}
	secret, _ := decodeBody(t, rec)["secret"].(string)
	code, _ := totp.GenerateCode(secret, time.Now())
	if rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/confirm", map[string]any{"code": code}, cookies, csrf); rec.Code != http.StatusOK {
		t.Fatalf("confirm = %d (%s)", rec.Code, rec.Body.String())
	}

	login := func() ([]*http.Cookie, string) {
		t.Helper()
		rec := e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]any{"username": user, "password": pass}, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("login = %d (%s)", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		if body["requiresTotp"] != true {
			t.Fatalf("requiresTotp = %v want true", body["requiresTotp"])
		}
		c, _ := body["csrfToken"].(string)
		return rec.Result().Cookies(), c
	}

	// Half-authenticated session: every read (and mutation) is refused.
	half, halfCSRF := login()
	for _, p := range []string{
		"/api/v1/providers", "/api/v1/hosts", "/api/v1/vm/providers", "/api/v1/vm/providers/test-kvm/vms",
		"/api/v1/users", "/api/v1/audit", "/api/v1/settings", "/api/v1/tokens", "/api/v1/ws",
	} {
		rec := e.do(t, http.MethodGet, p, nil, half, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("half-auth GET %s = %d want 403 (%s)", p, rec.Code, rec.Body.String())
		}
		if c := errCode(t, decodeBody(t, rec)); c != "aal_required" {
			t.Fatalf("half-auth GET %s code = %q want aal_required", p, c)
		}
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/tokens", map[string]any{"name": "x", "permissions": []string{"*"}}, half, halfCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("half-auth POST /tokens = %d want 403 (%s)", rec.Code, rec.Body.String())
	}

	// /auth/me stays reachable so the UI can learn the challenge is pending.
	rec = e.do(t, http.MethodGet, "/api/v1/auth/me", nil, half, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("half-auth /auth/me = %d want 200 (%s)", rec.Code, rec.Body.String())
	}
	if amr := decodeBody(t, rec)["amr"]; amr != authz.AMRPassword {
		t.Fatalf("amr = %v want pwd", amr)
	}

	// Completing the challenge unlocks the API.
	code, _ = totp.GenerateCode(secret, time.Now())
	if rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/verify", map[string]any{"code": code}, half, halfCSRF); rec.Code != http.StatusOK {
		t.Fatalf("verify = %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := e.do(t, http.MethodGet, "/api/v1/vm/providers", nil, half, ""); rec.Code != http.StatusOK {
		t.Fatalf("after verify GET /vm/providers = %d want 200 (%s)", rec.Code, rec.Body.String())
	}

	// Logout is allowed for a half-authenticated session.
	half2, half2CSRF := login()
	if rec := e.do(t, http.MethodPost, "/api/v1/auth/logout", nil, half2, half2CSRF); rec.Code != http.StatusNoContent {
		t.Fatalf("half-auth logout = %d want 204 (%s)", rec.Code, rec.Body.String())
	}

	// An external-IdP session (ldap/oidc) of the same TOTP-enabled account is NOT a
	// pending-second-factor session and keeps working.
	u, err := e.st.GetUserByUsername(ctx, user)
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	for _, amr := range []string{authz.AMRLDAP, authz.AMROIDC} {
		raw, _ := authz.RandomToken(authz.SessionIDBytes)
		now := time.Now().Unix()
		if err := e.st.CreateSession(ctx, &store.Session{
			ID: authz.HashSessionID(raw), UserID: u.ID, CSRFToken: "csrf-" + amr, AMR: amr,
			CreatedAt: now, LastSeenAt: now, ExpiresAt: now + 3600,
		}); err != nil {
			t.Fatalf("CreateSession(%s): %v", amr, err)
		}
		sso := []*http.Cookie{{Name: authz.SessionCookieName, Value: raw}}
		if rec := e.do(t, http.MethodGet, "/api/v1/vm/providers", nil, sso, ""); rec.Code != http.StatusOK {
			t.Fatalf("%s session GET /vm/providers = %d want 200 (%s)", amr, rec.Code, rec.Body.String())
		}
	}
}

// TestUpdateUserLockoutGuards: nobody deactivates their own account, and the last
// active administrator cannot be deactivated or demoted.
func TestUpdateUserLockoutGuards(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	// "limited" may update users and delete bindings but is not an admin.
	lc, lcsrf, limitedID := loginLimited(t, e, []string{"rbac.user.update", "rbac.binding.delete"})
	admin, err := e.st.GetUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("admin lookup: %v", err)
	}

	// Self-deactivation -> 409.
	rec := e.do(t, http.MethodPatch, "/api/v1/users/"+limitedID, map[string]any{"isActive": false}, lc, lcsrf)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "your own account") {
		t.Fatalf("self-deactivate = %d want 409 own-account (%s)", rec.Code, rec.Body.String())
	}
	// Last active admin deactivation -> 409.
	rec = e.do(t, http.MethodPatch, "/api/v1/users/"+admin.ID, map[string]any{"isActive": false}, lc, lcsrf)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "last active administrator") {
		t.Fatalf("deactivate last admin = %d want 409 (%s)", rec.Code, rec.Body.String())
	}
	if u, _ := e.st.GetUserByID(ctx, admin.ID); u == nil || !u.IsActive {
		t.Fatal("the last admin was deactivated despite the 409")
	}
	// Last active admin demotion (binding removal) -> 409.
	bs, _ := e.st.ListBindingsForUser(ctx, admin.ID)
	if len(bs) == 0 {
		t.Fatal("admin has no binding")
	}
	rec = e.do(t, http.MethodDelete, "/api/v1/users/"+admin.ID+"/roles/"+bs[0].ID, nil, lc, lcsrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("demote last admin = %d want 409 (%s)", rec.Code, rec.Body.String())
	}

	// A second, DEACTIVATED admin does not count as a usable administrator.
	hash, _ := authz.HashPassword("secondadminpw1")
	second := store.NewUUID()
	if err := e.st.CreateUser(ctx, &store.User{ID: second, Username: "admin2", PasswordHash: hash, IsActive: true}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := e.st.CreateBinding(ctx, &store.Binding{ID: store.NewUUID(), UserID: second, RoleID: store.RoleIDAdmin, ScopeType: "global"}); err != nil {
		t.Fatalf("CreateBinding: %v", err)
	}
	// With two active admins, deactivating one is allowed...
	rec = e.do(t, http.MethodPatch, "/api/v1/users/"+second, map[string]any{"isActive": false}, lc, lcsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("deactivate one of two admins = %d want 200 (%s)", rec.Code, rec.Body.String())
	}
	// ...and the remaining one is now the last ACTIVE admin again.
	rec = e.do(t, http.MethodPatch, "/api/v1/users/"+admin.ID, map[string]any{"isActive": false}, lc, lcsrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("deactivate last ACTIVE admin = %d want 409 (%s)", rec.Code, rec.Body.String())
	}
	// Editing the e-mail of the last admin is still fine.
	rec = e.do(t, http.MethodPatch, "/api/v1/users/"+admin.ID, map[string]any{"email": "a@example.test"}, lc, lcsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("email update = %d want 200 (%s)", rec.Code, rec.Body.String())
	}
}

// TestLocalLoginIsAudited: success and failure of POST /auth/login each write one
// audit row, and the password never reaches the audit trail.
func TestLocalLoginIsAudited(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	adminLogin(t, e) // bootstrap + one successful login

	e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]any{"username": "admin", "password": "WRONG-pass-123"}, nil, "")
	e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]any{"username": "ghost", "password": "WRONG-pass-456"}, nil, "")

	entries, _, err := e.st.ListAudit(ctx, store.AuditFilter{Action: "auth.login"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("auth.login audit rows = %d want 3", len(entries))
	}
	var success, denied int
	for _, en := range entries {
		switch en.Result {
		case "success":
			success++
			if en.TargetName != "admin" {
				t.Errorf("success row target = %q want admin", en.TargetName)
			}
		case "denied":
			denied++
			if en.HTTPStatus != http.StatusUnauthorized {
				t.Errorf("denied row status = %d want 401", en.HTTPStatus)
			}
		}
		if strings.Contains(en.Detail, "WRONG-pass") || strings.Contains(en.Detail, "supersecretpw1") {
			t.Fatalf("audit detail leaks the password: %s", en.Detail)
		}
	}
	if success != 1 || denied != 2 {
		t.Fatalf("success=%d denied=%d want 1/2", success, denied)
	}
}

// TestBootstrapTwiceSaysAlreadyInitialized: a second bootstrap is a 409 whose
// message no longer claims the instance "has not been initialized yet".
func TestBootstrapTwiceSaysAlreadyInitialized(t *testing.T) {
	e := newTestEnv(t)
	adminLogin(t, e)
	rec := e.do(t, http.MethodPost, "/api/v1/bootstrap", map[string]any{"username": "other", "password": "supersecretpw2"}, nil, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("second bootstrap = %d want 409 (%s)", rec.Code, rec.Body.String())
	}
	if c := errCode(t, decodeBody(t, rec)); c != "already_initialized" {
		t.Fatalf("code = %q want already_initialized", c)
	}
	if strings.Contains(rec.Body.String(), "not been initialized") {
		t.Fatalf("misleading message: %s", rec.Body.String())
	}
}

func TestPermissionCatalogHasNoDuplicates(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range permissionCatalog {
		if seen[p] {
			t.Errorf("permission %q listed twice", p)
		}
		seen[p] = true
	}
}

// guardedProvider wraps the sim provider to mark VMs protected, record the
// DeleteOptions it receives and return a failed task on demand.
type guardedProvider struct {
	vprovider.HypervisorProvider
	protected  map[string]bool
	failTask   map[string]bool
	deleteOpts map[string]vprovider.DeleteOptions
	deleted    map[string]bool
	stopped    map[string]bool
}

func (g *guardedProvider) ID() string { return "guarded" }

func (g *guardedProvider) GetVM(ctx context.Context, id string) (*vprovider.VMDetail, error) {
	d, err := g.HypervisorProvider.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	d.Protected = g.protected[id]
	return d, nil
}

func (g *guardedProvider) DeleteVM(ctx context.Context, id string, o vprovider.DeleteOptions) (*vprovider.Task, error) {
	g.deleteOpts[id] = o
	g.deleted[id] = true
	if g.failTask[id] {
		return &vprovider.Task{ID: "t-failed", State: vprovider.TaskFailed, Error: "disk is locked"}, nil
	}
	return &vprovider.Task{ID: "t-" + id, State: vprovider.TaskSucceeded}, nil
}

func (g *guardedProvider) PowerOp(ctx context.Context, id string, op vprovider.PowerOp) (*vprovider.Task, error) {
	g.stopped[id] = true
	return &vprovider.Task{ID: "p-" + id, State: vprovider.TaskSucceeded}, nil
}

func newGuardedProvider(e *testEnv) *guardedProvider {
	g := &guardedProvider{
		HypervisorProvider: sim.New("guarded"),
		protected:          map[string]bool{"vm-1": true},
		failTask:           map[string]bool{},
		deleteOpts:         map[string]vprovider.DeleteOptions{},
		deleted:            map[string]bool{},
		stopped:            map[string]bool{},
	}
	e.srv.vreg.Register(g)
	return g
}

// TestProtectedVMEnforcedServerSide: a non-superuser holding vm.delete/vm.power
// cannot delete (single or bulk) nor bulk-stop a protected VM; bulk honours
// deleteDisks and reports a failed task as a failure.
func TestProtectedVMEnforcedServerSide(t *testing.T) {
	e := newTestEnv(t)
	g := newGuardedProvider(e)
	lc, lcsrf, _ := loginLimited(t, e, []string{"vm.delete", "vm.power", "vm.read"})

	// Single DELETE of a protected VM -> 409 protected_resource, provider untouched.
	rec := e.do(t, http.MethodDelete, "/api/v1/vm/providers/guarded/vms/vm-1?force=true", nil, lc, lcsrf)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete protected = %d want 409 (%s)", rec.Code, rec.Body.String())
	}
	if c := errCode(t, decodeBody(t, rec)); c != "protected_resource" {
		t.Fatalf("code = %q want protected_resource", c)
	}
	if g.deleted["vm-1"] {
		t.Fatal("provider.DeleteVM was called for a protected VM")
	}

	// Bulk delete: protected refused, failed task reported as failure, deleteDisks honoured.
	g.failTask["vm-3"] = true
	rec = e.do(t, http.MethodPost, "/api/v1/vm/bulk", map[string]any{
		"action": "delete", "force": true, "deleteDisks": true,
		"targets": []map[string]any{
			{"providerId": "guarded", "vmId": "vm-1"},
			{"providerId": "guarded", "vmId": "vm-2"},
			{"providerId": "guarded", "vmId": "vm-3"},
		},
	}, lc, lcsrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk delete = %d (%s)", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["succeeded"].(float64) != 1 || body["failed"].(float64) != 2 {
		t.Fatalf("succeeded/failed = %v/%v want 1/2 (%s)", body["succeeded"], body["failed"], rec.Body.String())
	}
	results := body["results"].([]any)
	r0, r1, r2 := results[0].(map[string]any), results[1].(map[string]any), results[2].(map[string]any)
	if r0["ok"] != false || r0["error"] != "protected" {
		t.Errorf("protected target result = %v", r0)
	}
	if r1["ok"] != true {
		t.Errorf("vm-2 result = %v", r1)
	}
	if r2["ok"] != false || !strings.Contains(r2["error"].(string), "disk is locked") {
		t.Errorf("failed-task target result = %v", r2)
	}
	if g.deleted["vm-1"] {
		t.Error("bulk delete reached the provider for a protected VM")
	}
	if o := g.deleteOpts["vm-2"]; !o.DeleteDisks || !o.Force {
		t.Errorf("bulk delete options = %+v want Force+DeleteDisks", o)
	}

	// Bulk stop: protected refused, others stopped; bulk start is not blocked.
	rec = e.do(t, http.MethodPost, "/api/v1/vm/bulk", map[string]any{
		"action": "power", "op": "stop",
		"targets": []map[string]any{{"providerId": "guarded", "vmId": "vm-1"}, {"providerId": "guarded", "vmId": "vm-2"}},
	}, lc, lcsrf)
	body = decodeBody(t, rec)
	results = body["results"].([]any)
	if r := results[0].(map[string]any); r["ok"] != false || r["error"] != "protected" {
		t.Errorf("bulk stop protected = %v", r)
	}
	if g.stopped["vm-1"] || !g.stopped["vm-2"] {
		t.Errorf("stopped = %v", g.stopped)
	}
	rec = e.do(t, http.MethodPost, "/api/v1/vm/bulk", map[string]any{
		"action": "power", "op": "start",
		"targets": []map[string]any{{"providerId": "guarded", "vmId": "vm-1"}},
	}, lc, lcsrf)
	if r := decodeBody(t, rec)["results"].([]any)[0].(map[string]any); r["ok"] != true {
		t.Errorf("bulk start of a protected VM should be allowed: %v", r)
	}
}

// TestProtectedVMAdminOverride: a global superuser may still delete a protected VM
// (the override the UI offers).
func TestProtectedVMAdminOverride(t *testing.T) {
	e := newTestEnv(t)
	g := newGuardedProvider(e)
	cookies, csrf := adminLogin(t, e)
	rec := e.do(t, http.MethodDelete, "/api/v1/vm/providers/guarded/vms/vm-1?deleteDisks=true", nil, cookies, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin delete protected = %d want 200 (%s)", rec.Code, rec.Body.String())
	}
	if !g.deleteOpts["vm-1"].DeleteDisks {
		t.Error("deleteDisks not forwarded")
	}
}
