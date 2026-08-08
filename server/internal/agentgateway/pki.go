package agentgateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const (
	caCertFile     = "agent-ca.crt"
	caKeyFile      = "agent-ca.key"
	serverCertFile = "gateway.crt"
	serverKeyFile  = "gateway.key"
)

type pkiMaterial struct {
	dir        string
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	caPEM      []byte
	serverCert string
	serverKey  string
}

func ensurePKI(dir, publicURL string) (*pkiMaterial, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("agent gateway: create PKI dir: %w", err)
	}
	caCertPath, caKeyPath := filepath.Join(dir, caCertFile), filepath.Join(dir, caKeyFile)
	if _, err := os.Stat(caCertPath); os.IsNotExist(err) {
		if err := generateCA(caCertPath, caKeyPath); err != nil {
			return nil, err
		}
	}
	caCert, caKey, caPEM, err := loadCA(caCertPath, caKeyPath)
	if err != nil {
		return nil, err
	}
	serverCertPath, serverKeyPath := filepath.Join(dir, serverCertFile), filepath.Join(dir, serverKeyFile)
	regenerate := false
	if certPEM, err := os.ReadFile(serverCertPath); err != nil {
		regenerate = true
	} else if block, _ := pem.Decode(certPEM); block == nil {
		regenerate = true
	} else if cert, err := x509.ParseCertificate(block.Bytes); err != nil || time.Until(cert.NotAfter) < 7*24*time.Hour || !certMatchesURL(cert, publicURL) {
		regenerate = true
	}
	if regenerate {
		if err := generateServerCertificate(caCert, caKey, publicURL, serverCertPath, serverKeyPath); err != nil {
			return nil, err
		}
	}
	return &pkiMaterial{dir: dir, caCert: caCert, caKey: caKey, caPEM: caPEM, serverCert: serverCertPath, serverKey: serverKeyPath}, nil
}

func generateCA(certPath, keyPath string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("agent gateway: generate CA key: %w", err)
	}
	now := time.Now().UTC()
	tpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "UniHV Hyper-V Agent CA", Organization: []string{"UniHV"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return fmt.Errorf("agent gateway: create CA certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("agent gateway: marshal CA key: %w", err)
	}
	if err := writePEM(certPath, 0o644, "CERTIFICATE", der); err != nil {
		return err
	}
	return writePEM(keyPath, 0o600, "PRIVATE KEY", keyDER)
}

func loadCA(certPath, keyPath string) (*x509.Certificate, *ecdsa.PrivateKey, []byte, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("agent gateway: read CA certificate: %w", err)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, nil, nil, fmt.Errorf("agent gateway: invalid CA certificate PEM")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil || !cert.IsCA {
		return nil, nil, nil, fmt.Errorf("agent gateway: invalid CA certificate")
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("agent gateway: read CA key: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, nil, fmt.Errorf("agent gateway: invalid CA key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("agent gateway: parse CA key: %w", err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, nil, fmt.Errorf("agent gateway: CA key is not ECDSA")
	}
	return cert, key, certPEM, nil
}

func generateServerCertificate(ca *x509.Certificate, caKey *ecdsa.PrivateKey, publicURL, certPath, keyPath string) error {
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("agent gateway: invalid public URL")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	tpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: u.Hostname(), Organization: []string{"UniHV"}},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		tpl.IPAddresses = []net.IP{ip}
	} else {
		tpl.DNSNames = []string{u.Hostname()}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := writePEM(certPath, 0o644, "CERTIFICATE", der); err != nil {
		return err
	}
	return writePEM(keyPath, 0o600, "PRIVATE KEY", keyDER)
}

func certMatchesURL(cert *x509.Certificate, rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && cert.VerifyHostname(u.Hostname()) == nil
}

func signAgentCSR(ca *x509.Certificate, caKey *ecdsa.PrivateKey, agentID string, csrDER []byte, ttl time.Duration) ([]byte, *x509.Certificate, error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil || csr.CheckSignature() != nil {
		return nil, nil, fmt.Errorf("invalid certificate signing request")
	}
	switch csr.PublicKey.(type) {
	case *ecdsa.PublicKey, *rsa.PublicKey:
	default:
		return nil, nil, fmt.Errorf("unsupported CSR public key type")
	}
	uri, _ := url.Parse("urn:unihv:agent:" + agentID)
	now := time.Now().UTC()
	tpl := &x509.Certificate{
		SerialNumber: randomSerial(), Subject: pkix.Name{CommonName: "unihv-agent-" + agentID},
		NotBefore: now.Add(-2 * time.Minute), NotAfter: now.Add(ttl),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs: []*url.URL{uri},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, csr.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert, nil
}

func certificateFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func writePEM(path string, mode os.FileMode, typ string, der []byte) error {
	data := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
	if err := os.WriteFile(path, data, mode); err != nil {
		return fmt.Errorf("agent gateway: write %s: %w", filepath.Base(path), err)
	}
	return os.Chmod(path, mode)
}

func randomSerial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}
