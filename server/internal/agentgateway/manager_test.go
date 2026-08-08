package agentgateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"path/filepath"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/config"
	"github.com/gtek-it/castor/server/internal/store"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DBPath: filepath.Join(dir, "test.db"), AgentGatewayAddr: ":9443",
		AgentGatewayPublicURL: "https://10.10.0.1:9443", AgentPKIDir: filepath.Join(dir, "pki"),
		AgentEnrollTTL: 10 * time.Minute, AgentCertTTL: 24 * time.Hour,
	}
	st, err := store.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	m, err := New(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func makeCSR(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "ignored"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func TestEnrollmentIssuesBoundClientCertificateAndRejectsReplay(t *testing.T) {
	m := testManager(t)
	ctx := context.Background()
	invite, err := m.CreateEnrollment(ctx, "azure-hv-01")
	if err != nil {
		t.Fatal(err)
	}
	if invite.Token == "" || invite.CACert == "" {
		t.Fatalf("incomplete invite: %+v", invite)
	}
	result, err := m.Enroll(ctx, invite.Token, makeCSR(t))
	if err != nil {
		t.Fatal(err)
	}
	if result.AgentID != invite.AgentID || result.Certificate == "" {
		t.Fatalf("bad result: %+v", result)
	}
	block, _ := pem.Decode([]byte(result.Certificate))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if got := agentIDFromCertificate(cert); got != invite.AgentID {
		t.Fatalf("certificate agent id = %q", got)
	}
	if _, err := m.Enroll(ctx, invite.Token, makeCSR(t)); err == nil {
		t.Fatal("enrollment token replay unexpectedly succeeded")
	}
}

func TestMalformedCSRDoesNotConsumeEnrollment(t *testing.T) {
	m := testManager(t)
	ctx := context.Background()
	invite, err := m.CreateEnrollment(ctx, "azure-hv-02")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Enroll(ctx, invite.Token, "not a csr"); err == nil {
		t.Fatal("malformed CSR unexpectedly accepted")
	}
	if _, err := m.Enroll(ctx, invite.Token, makeCSR(t)); err != nil {
		t.Fatalf("valid retry failed after malformed CSR: %v", err)
	}
}
