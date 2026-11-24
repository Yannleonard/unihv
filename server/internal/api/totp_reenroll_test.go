package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
)

// TestTOTPReEnrollRequiresSecondFactor is the regression test for a 2FA bypass:
// /auth/totp/enroll replaces the active secret and disables 2FA until the new one
// is confirmed, and it used to accept a password-only session. Anyone holding the
// password could therefore strip the second factor. An account with 2FA enabled
// must now present a TOTP-verified session to re-enroll.
func TestTOTPReEnrollRequiresSecondFactor(t *testing.T) {
	e := newTestEnv(t)
	const user, pass = "admin", "supersecretpw1"

	if rec := e.do(t, http.MethodPost, "/api/v1/bootstrap", map[string]any{
		"username": user, "password": pass, "email": "admin@example.test",
	}, nil, ""); rec.Code != http.StatusCreated {
		t.Fatalf("bootstrap code = %d (%s)", rec.Code, rec.Body.String())
	}
	login := func() ([]*http.Cookie, string, map[string]any) {
		t.Helper()
		rec := e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]any{"username": user, "password": pass}, nil, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("login code = %d (%s)", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		csrf, _ := body["csrfToken"].(string)
		return rec.Result().Cookies(), csrf, body
	}

	// First enrollment: no 2FA yet, so a password session is enough.
	cookies, csrf, _ := login()
	rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/enroll", nil, cookies, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("first enroll code = %d (%s)", rec.Code, rec.Body.String())
	}
	secret, _ := decodeBody(t, rec)["secret"].(string)
	if secret == "" {
		t.Fatal("enroll returned no secret")
	}
	code, err := totp.GenerateCode(secret, time.Now())
	if err != nil {
		t.Fatalf("generate code: %v", err)
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/confirm", map[string]any{"code": code}, cookies, csrf); rec.Code != http.StatusOK {
		t.Fatalf("confirm code = %d (%s)", rec.Code, rec.Body.String())
	}

	// A NEW password-only session (the attacker's position) must not re-enroll.
	cookies2, csrf2, body := login()
	if body["requiresTotp"] != true {
		t.Fatalf("requiresTotp = %v after enabling 2FA, want true", body["requiresTotp"])
	}
	rec = e.do(t, http.MethodPost, "/api/v1/auth/totp/enroll", nil, cookies2, csrf2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("re-enroll with a password-only session: code = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
	// ...and 2FA must still be enabled afterwards.
	if _, _, body := login(); body["requiresTotp"] != true {
		t.Fatalf("2FA was disabled by the refused re-enroll (requiresTotp = %v)", body["requiresTotp"])
	}

	// After proving the second factor, re-enrollment is allowed.
	code, _ = totp.GenerateCode(secret, time.Now())
	if rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/verify", map[string]any{"code": code}, cookies2, csrf2); rec.Code != http.StatusOK {
		t.Fatalf("totp verify code = %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := e.do(t, http.MethodPost, "/api/v1/auth/totp/enroll", nil, cookies2, csrf2); rec.Code != http.StatusOK {
		t.Fatalf("re-enroll after TOTP verify: code = %d (%s)", rec.Code, rec.Body.String())
	}
}
