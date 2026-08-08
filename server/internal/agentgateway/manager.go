// Package agentgateway implements enrollment and the outbound-only mTLS
// transport used by native Windows Hyper-V agents.
package agentgateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strings"
	"time"

	"github.com/gtek-it/castor/server/internal/config"
	"github.com/gtek-it/castor/server/internal/store"
)

type Manager struct {
	cfg   *config.Config
	store *store.Store
	pki   *pkiMaterial
}

type Enrollment struct {
	AgentID  string    `json:"agentId"`
	Token    string    `json:"token"`
	URL      string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
	CACert   string    `json:"caCert"`
}

type EnrollResult struct {
	AgentID    string    `json:"agentId"`
	Certificate string    `json:"certificate"`
	CACert      string    `json:"caCert"`
	GatewayURL  string    `json:"gatewayUrl"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

func New(cfg *config.Config, st *store.Store) (*Manager, error) {
	if cfg.AgentGatewayAddr == "" {
		return nil, nil
	}
	pki, err := ensurePKI(cfg.AgentPKIDir, cfg.AgentGatewayPublicURL)
	if err != nil {
		return nil, err
	}
	return &Manager{cfg: cfg, store: st, pki: pki}, nil
}

func (m *Manager) CreateEnrollment(ctx context.Context, name string) (*Enrollment, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return nil, fmt.Errorf("agent name must contain 1 to 128 characters")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate enrollment token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	now := time.Now().UTC()
	e := &store.HyperVAgentEnrollment{
		ID: store.NewUUID(), AgentID: store.NewUUID(), Name: name,
		TokenHash: hex.EncodeToString(hash[:]), ExpiresAt: now.Add(m.cfg.AgentEnrollTTL).Unix(),
	}
	if err := m.store.CreateHyperVAgentEnrollment(ctx, e); err != nil {
		return nil, err
	}
	return &Enrollment{
		AgentID: e.AgentID, Token: token,
		URL: m.cfg.AgentGatewayPublicURL + "/api/v1/agent/enroll",
		ExpiresAt: time.Unix(e.ExpiresAt, 0).UTC(), CACert: string(m.pki.caPEM),
	}, nil
}

func (m *Manager) Enroll(ctx context.Context, token, csrPEM string) (*EnrollResult, error) {
	hash := sha256.Sum256([]byte(strings.TrimSpace(token)))
	// Validate CSR before consuming the one-time token, so a malformed request
	// cannot burn an otherwise valid enrollment invitation.
	block, _ := pem.Decode([]byte(csrPEM))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, fmt.Errorf("invalid CSR PEM")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		return nil, fmt.Errorf("invalid CSR signature")
	}
	e, err := m.store.ConsumeHyperVAgentEnrollment(ctx, hex.EncodeToString(hash[:]), time.Now().Unix())
	if err != nil {
		return nil, fmt.Errorf("invalid or expired enrollment token")
	}
	certPEM, cert, err := signAgentCSR(m.pki.caCert, m.pki.caKey, e.AgentID, block.Bytes, m.cfg.AgentCertTTL)
	if err != nil {
		return nil, err
	}
	a := &store.HyperVAgent{
		ID: e.AgentID, Name: e.Name, CertFingerprint: certificateFingerprint(cert),
		CertExpiresAt: cert.NotAfter.Unix(), Status: "disconnected",
	}
	if err := m.store.CreateHyperVAgent(ctx, a); err != nil {
		return nil, fmt.Errorf("persist agent identity: %w", err)
	}
	return &EnrollResult{
		AgentID: e.AgentID, Certificate: string(certPEM), CACert: string(m.pki.caPEM),
		GatewayURL: m.cfg.AgentGatewayPublicURL + "/agent/connect", ExpiresAt: cert.NotAfter.UTC(),
	}, nil
}
