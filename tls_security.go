package main

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

func parseCSVList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeHexToken(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.ToLower(s), "0x")
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return "0"
	}
	return s
}

func normalizeThumbprint(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

func certSHA256Thumbprint(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

func certSerialHex(serial *big.Int) string {
	if serial == nil {
		return ""
	}
	return normalizeHexToken(serial.Text(16))
}

func certMatchesAllowedCNs(cert *x509.Certificate, allowed []string) bool {
	if cert == nil || len(allowed) == 0 {
		return false
	}
	cn := strings.ToLower(strings.TrimSpace(cert.Subject.CommonName))
	for _, entry := range allowed {
		want := strings.ToLower(strings.TrimSpace(entry))
		if want == "" {
			continue
		}
		if cn != "" && cn == want {
			return true
		}
		for _, dns := range cert.DNSNames {
			if strings.ToLower(strings.TrimSpace(dns)) == want {
				return true
			}
		}
	}
	return false
}

func certMatchesAllowedThumbprints(cert *x509.Certificate, allowed []string) bool {
	if cert == nil || len(allowed) == 0 {
		return false
	}
	got := certSHA256Thumbprint(cert)
	for _, entry := range allowed {
		if want := normalizeThumbprint(entry); want != "" && got == want {
			return true
		}
	}
	return false
}

type crlRevocationCache struct {
	mu      sync.RWMutex
	path    string
	modTime time.Time
	loaded  bool
	serials map[string]struct{}
}

func newCRLRevocationCache(path string) (*crlRevocationCache, error) {
	c := &crlRevocationCache{path: strings.TrimSpace(path)}
	if c.path != "" {
		if err := c.reloadIfChanged(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func parseCRLSerials(raw []byte) (map[string]struct{}, error) {
	der := raw
	if block, _ := pem.Decode(raw); block != nil {
		der = block.Bytes
	}
	rl, err := x509.ParseRevocationList(der)
	if err != nil {
		return nil, fmt.Errorf("failed parsing X.509 CRL: %w", err)
	}
	out := make(map[string]struct{}, len(rl.RevokedCertificateEntries))
	for _, entry := range rl.RevokedCertificateEntries {
		if entry.SerialNumber != nil {
			out[certSerialHex(entry.SerialNumber)] = struct{}{}
		}
	}
	return out, nil
}

func (c *crlRevocationCache) reloadIfChanged() error {
	if c == nil || c.path == "" {
		return nil
	}
	absPath, err := cleanOperatorPath(c.path)
	if err != nil {
		return err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return fmt.Errorf("failed stating CRL file %q: %w", c.path, err)
	}

	c.mu.RLock()
	unchanged := c.loaded && info.ModTime().Equal(c.modTime)
	c.mu.RUnlock()
	if unchanged {
		return nil
	}

	raw, err := readOperatorFile(absPath)
	if err != nil {
		return fmt.Errorf("failed reading CRL file %q: %w", c.path, err)
	}
	serials, err := parseCRLSerials(raw)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.serials = serials
	c.modTime = info.ModTime()
	c.loaded = true
	c.mu.Unlock()
	return nil
}

func (c *crlRevocationCache) isRevoked(serial *big.Int) (bool, error) {
	if c == nil || c.path == "" || serial == nil {
		return false, nil
	}
	if err := c.reloadIfChanged(); err != nil {
		return false, err
	}
	key := certSerialHex(serial)
	c.mu.RLock()
	_, found := c.serials[key]
	c.mu.RUnlock()
	return found, nil
}

func buildClientCertVerifier(cfg *ServerConfig) (func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error, error) {
	if cfg == nil {
		return nil, nil
	}
	var crl *crlRevocationCache
	if strings.TrimSpace(cfg.TLSCRLPath) != "" {
		var err error
		crl, err = newCRLRevocationCache(cfg.TLSCRLPath)
		if err != nil {
			return nil, err
		}
	}

	staticRevoked := make(map[string]struct{}, len(cfg.TLSRevokedSerials))
	for _, s := range cfg.TLSRevokedSerials {
		if norm := normalizeHexToken(s); norm != "" {
			staticRevoked[norm] = struct{}{}
		}
	}
	allowedCNs := append([]string(nil), cfg.TLSAllowedClientCNs...)

	if crl == nil && len(staticRevoked) == 0 && len(allowedCNs) == 0 {
		return nil, nil
	}

	return func(_ [][]byte, verifiedChains [][]*x509.Certificate) error {
		if len(verifiedChains) == 0 || len(verifiedChains[0]) == 0 {
			return nil
		}
		leaf := verifiedChains[0][0]
		serialHex := certSerialHex(leaf.SerialNumber)
		if _, revoked := staticRevoked[serialHex]; revoked {
			return fmt.Errorf("client certificate serial %s is revoked", serialHex)
		}
		if crl != nil {
			revoked, err := crl.isRevoked(leaf.SerialNumber)
			if err != nil {
				return fmt.Errorf("client certificate CRL check failed: %w", err)
			}
			if revoked {
				return fmt.Errorf("client certificate serial %s is revoked by CRL", serialHex)
			}
		}
		if len(allowedCNs) > 0 && !certMatchesAllowedCNs(leaf, allowedCNs) {
			return fmt.Errorf("client certificate CN %q is not in FLOW_API_TLS_ALLOWED_CLIENT_CNS", leaf.Subject.CommonName)
		}
		return nil
	}, nil
}

func verifySSOClientCertificate(r *http.Request, cfg *ServerConfig) error {
	if cfg == nil {
		return nil
	}
	requireMTLS := strings.TrimSpace(cfg.TLSClientCAPath) != "" ||
		len(cfg.TLSSSOAllowedCNs) > 0 ||
		len(cfg.TLSSSOAllowedThumbprints) > 0
	if !requireMTLS {
		return nil
	}
	if r == nil || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return errors.New("mTLS client certificate required for SSO assertion exchange")
	}
	leaf := r.TLS.VerifiedChains[0][0]
	if len(cfg.TLSSSOAllowedCNs) > 0 && !certMatchesAllowedCNs(leaf, cfg.TLSSSOAllowedCNs) {
		return fmt.Errorf("mTLS client certificate CN %q is not authorized for SSO assertion exchange", leaf.Subject.CommonName)
	}
	if len(cfg.TLSSSOAllowedThumbprints) > 0 && !certMatchesAllowedThumbprints(leaf, cfg.TLSSSOAllowedThumbprints) {
		return errors.New("mTLS client certificate thumbprint is not authorized for SSO assertion exchange")
	}
	return nil
}

func extractClientCertAuditFields(r *http.Request) map[string]any {
	if r == nil || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return nil
	}
	leaf := r.TLS.VerifiedChains[0][0]
	return map[string]any{
		"client_cert_cn":      leaf.Subject.CommonName,
		"client_cert_subject": leaf.Subject.String(),
		"client_cert_serial":  certSerialHex(leaf.SerialNumber),
		"client_cert_sha256":  certSHA256Thumbprint(leaf),
	}
}

func mergeAuditDetails(baseJSON string, extra map[string]any) string {
	if len(extra) == 0 {
		return baseJSON
	}
	merged := make(map[string]any)
	if trimmed := strings.TrimSpace(baseJSON); trimmed != "" {
		_ = json.Unmarshal([]byte(trimmed), &merged)
	}
	for k, v := range extra {
		merged[k] = v
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return baseJSON
	}
	return string(encoded)
}
