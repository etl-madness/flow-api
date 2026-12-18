package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testPKIBundle struct {
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	caPEM      []byte
	caFile     string
	srvCertPEM []byte
	srvKeyPEM  []byte
	srvFile    string
	srvKeyFile string
	rootPool   *x509.CertPool
}

func generateHardeningTestPKI(t *testing.T) *testPKIBundle {
	t.Helper()
	tmpDir := t.TempDir()
	now := time.Now().UTC()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "EXAMPLE-TEST-CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caFile := filepath.Join(tmpDir, "ca.crt")
	if err := os.WriteFile(caFile, caPEM, 0600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}

	b := &testPKIBundle{
		caCert:   caCert,
		caKey:    caKey,
		caPEM:    caPEM,
		caFile:   caFile,
		rootPool: x509.NewCertPool(),
	}
	b.rootPool.AppendCertsFromPEM(caPEM)

	b.srvCertPEM, b.srvKeyPEM, _ = b.issueLeaf(t, "api.example.com", 2, x509.ExtKeyUsageServerAuth, []net.IP{net.ParseIP("127.0.0.1")}, []string{"localhost", "api.example.com"})
	b.srvFile = filepath.Join(tmpDir, "srv.crt")
	b.srvKeyFile = filepath.Join(tmpDir, "srv.key")
	_ = os.WriteFile(b.srvFile, b.srvCertPEM, 0600)
	_ = os.WriteFile(b.srvKeyFile, b.srvKeyPEM, 0600)
	return b
}

func (b *testPKIBundle) issueLeaf(t *testing.T, cn string, serial int64, eku x509.ExtKeyUsage, ips []net.IP, dnsNames []string) ([]byte, []byte, *x509.Certificate) {
	t.Helper()
	now := time.Now().UTC()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		IPAddresses:  ips,
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, b.caCert, &key.PublicKey, b.caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	parsed, _ := x509.ParseCertificate(der)
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, parsed
}

func TestSecurityHardening_MTLSAllowlistCRLAndAudit(t *testing.T) {
	apiSrv, _, _ := setupTestServer(t)
	ctx := context.Background()
	_, _ = apiSrv.UpsertAPIUser(ctx, `EXAMPLE\ETL_Admins`, WindowsIntegratedAuthMarker, PermAll, "AD Admins", true)
	apiSrv.adProvider = &mockADProvider{
		available: true,
		users: map[string]mockADAccount{
			`example\alice`: {canonical: `EXAMPLE\alice`, groups: []string{`EXAMPLE\ETL_Admins`}},
		},
	}

	privPEM, pubPEM, err := GenerateSSOKeyPairPEM()
	if err != nil {
		t.Fatalf("GenerateSSOKeyPairPEM failed: %v", err)
	}
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY", pubPEM)

	pki := generateHardeningTestPKI(t)
	allowedCertPEM, allowedKeyPEM, allowedLeaf := pki.issueLeaf(t, "ui.example.com", 10, x509.ExtKeyUsageClientAuth, nil, []string{"ui.example.com"})
	otherCertPEM, otherKeyPEM, _ := pki.issueLeaf(t, "rogue-workstation.example.com", 11, x509.ExtKeyUsageClientAuth, nil, nil)
	revokedCertPEM, revokedKeyPEM, revokedLeaf := pki.issueLeaf(t, "ui.example.com", 12, x509.ExtKeyUsageClientAuth, nil, []string{"ui.example.com"})

	// Create a CRL revoking serial 12
	crlDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: time.Now().UTC().Add(-time.Minute),
		NextUpdate: time.Now().UTC().Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{
			{SerialNumber: revokedLeaf.SerialNumber, RevocationTime: time.Now().UTC().Add(-time.Minute)},
		},
	}, pki.caCert, pki.caKey)
	if err != nil {
		t.Fatalf("CreateRevocationList failed: %v", err)
	}
	crlFile := filepath.Join(t.TempDir(), "ca.crl")
	if err := os.WriteFile(crlFile, pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: crlDER}), 0600); err != nil {
		t.Fatalf("write CRL failed: %v", err)
	}

	apiSrv.cfg.TLSCertPath = pki.srvFile
	apiSrv.cfg.TLSKeyPath = pki.srvKeyFile
	apiSrv.cfg.TLSClientCAPath = pki.caFile
	apiSrv.cfg.TLSRequireClientCert = false
	apiSrv.cfg.TLSSSOAllowedCNs = []string{"ui.example.com"}
	apiSrv.cfg.TLSSSOAllowedThumbprints = []string{certSHA256Thumbprint(allowedLeaf)}
	apiSrv.cfg.TLSCRLPath = crlFile
	apiSrv.cfg.TLSMinVersion = tls.VersionTLS13

	tlsCfg, err := buildServerTLSConfig(apiSrv.cfg)
	if err != nil {
		t.Fatalf("buildServerTLSConfig failed: %v", err)
	}
	if tlsCfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3 MinVersion, got %x", tlsCfg.MinVersion)
	}

	tlsSrv := httptest.NewUnstartedServer(apiSrv.Handler())
	tlsSrv.TLS = tlsCfg
	tlsSrv.StartTLS()
	defer tlsSrv.Close()

	makeClient := func(certPEM, keyPEM []byte) *http.Client {
		kp, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("X509KeyPair failed: %v", err)
		}
		return &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					RootCAs:      pki.rootPool,
					Certificates: []tls.Certificate{kp},
					MinVersion:   tls.VersionTLS13,
				},
			},
		}
	}

	// 1. Revoked client cert (serial 12) is rejected at TLS handshake by CRL
	revokedClient := makeClient(revokedCertPEM, revokedKeyPEM)
	if _, err := revokedClient.Get(tlsSrv.URL + "/api/v1/health"); err == nil {
		t.Fatalf("expected TLS handshake error for CRL-revoked client certificate")
	}

	// 2. Valid CA-signed client cert with unauthorized CN is rejected on /api/v1/auth/sso-exchange
	otherClient := makeClient(otherCertPEM, otherKeyPEM)
	a1, _ := SignSSOAssertion(privPEM, `EXAMPLE\alice`, 30*time.Second)
	resp, err := otherClient.Post(tlsSrv.URL+"/api/v1/auth/sso-exchange", "application/json", strings.NewReader(`{"assertion":"`+a1+`"}`))
	if err != nil {
		t.Fatalf("POST sso-exchange with other cert failed transport: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "not authorized for SSO") {
		t.Fatalf("expected 401 unauthorized CN for SSO exchange, got %d: %s", resp.StatusCode, string(body))
	}

	// 3. Allowed client cert succeeds, returns HSTS header, and logs mTLS cert metadata in flow_api_events
	allowedClient := makeClient(allowedCertPEM, allowedKeyPEM)
	a2, _ := SignSSOAssertion(privPEM, `EXAMPLE\alice`, 30*time.Second)
	resp, err = allowedClient.Post(tlsSrv.URL+"/api/v1/auth/sso-exchange", "application/json", strings.NewReader(`{"assertion":"`+a2+`"}`))
	if err != nil {
		t.Fatalf("POST sso-exchange with allowed cert failed: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with allowed mTLS cert, got %d: %s", resp.StatusCode, string(body))
	}
	if hsts := resp.Header.Get("Strict-Transport-Security"); !strings.Contains(hsts, "max-age=31536000") {
		t.Fatalf("expected HSTS header on TLS response, got %q", hsts)
	}

	// Verify flow_api_events recorded client_cert_cn and client_cert_sha256
	var details string
	err = apiSrv.db.QueryRow(`SELECT details_json FROM flow_api_events WHERE event_type = 'auth.sso_exchange' ORDER BY occurred_at DESC LIMIT 1`).Scan(&details)
	if err != nil {
		t.Fatalf("query flow_api_events failed: %v", err)
	}
	if !strings.Contains(details, `"client_cert_cn":"ui.example.com"`) || !strings.Contains(details, certSHA256Thumbprint(allowedLeaf)) {
		t.Fatalf("expected client cert audit metadata in details_json, got: %s", details)
	}
}

func TestSecurityHardening_LoginRateLimitAndSwaggerDisable(t *testing.T) {
	apiSrv, _, _ := setupTestServer(t)
	apiSrv.cfg.LoginRateLimit = 2
	apiSrv.cfg.LoginRateWindow = time.Minute
	apiSrv.cfg.DisableSwagger = true

	ts := httptest.NewServer(apiSrv.Handler())
	defer ts.Close()
	client := ts.Client()

	// 1. Swagger / OpenAPI routes return 404 when FLOW_API_DISABLE_SWAGGER=true
	for _, path := range []string{"/swagger", "/swagger/", "/docs", "/api/v1/openapi.json"} {
		resp, err := client.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for disabled Swagger path %s, got %d", path, resp.StatusCode)
		}
	}

	// 2. Third login attempt within window triggers 429 Too Many Requests with Retry-After
	loginPayload := []byte(`{"username":"admin_user","password":"wrong_password","provider":"local"}`)
	for i := 1; i <= 2; i++ {
		resp, err := client.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginPayload))
		if err != nil {
			t.Fatalf("login attempt %d failed: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i, resp.StatusCode)
		}
	}
	resp, err := client.Post(ts.URL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginPayload))
	if err != nil {
		t.Fatalf("3rd login attempt failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests on 3rd login attempt, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429 response")
	}
}

func TestSecurityHardening_PersistentTokenRevocationAndMultiKeySSO(t *testing.T) {
	apiSrv1, _, _ := setupTestServer(t)
	apiSrv1.cfg.JWTSecret = "persistent-test-secret-32-bytes!!"

	// 1. Issue JWT on instance 1, revoke it, then verify a fresh APIServer instance sharing the DB still rejects it
	tok, exp, err := apiSrv1.IssueSessionToken("admin_user", AuthSourceLocal, nil)
	if err != nil {
		t.Fatalf("IssueSessionToken failed: %v", err)
	}
	claims, err := apiSrv1.VerifySessionToken(tok)
	if err != nil {
		t.Fatalf("VerifySessionToken failed before revoke: %v", err)
	}
	apiSrv1.RevokeSessionToken(claims.ID, exp)

	// Simulate restart / second replica sharing the same DB
	apiSrv2 := NewAPIServer(&ServerConfig{JWTSecret: "persistent-test-secret-32-bytes!!"}, apiSrv1.db, apiSrv1.dialect)
	if _, err := apiSrv2.VerifySessionToken(tok); err == nil {
		t.Fatalf("expected revoked JWT to remain rejected across restart/replica via flow_api_token_state")
	}

	// 2. Multi-key kid SSO verification & cross-replica JTI replay rejection
	priv1, pub1, err := GenerateSSOKeyPairPEM()
	if err != nil {
		t.Fatalf("GenerateSSOKeyPairPEM 1 failed: %v", err)
	}
	priv2, pub2, err := GenerateSSOKeyPairPEM()
	if err != nil {
		t.Fatalf("GenerateSSOKeyPairPEM 2 failed: %v", err)
	}
	keyRingJSON, _ := json.Marshal(map[string]string{
		"ui1-2026": pub1,
		"ui2-2026": pub2,
	})
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", string(keyRingJSON))
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY", "")

	// Unknown kid is rejected
	badKidAssertion, err := SignSSOAssertionWithKeyID(priv1, "unknown-kid", `EXAMPLE\alice`, 30*time.Second)
	if err != nil {
		t.Fatalf("SignSSOAssertionWithKeyID failed: %v", err)
	}
	if _, err := apiSrv1.VerifySSOAssertion(nil, badKidAssertion); err == nil {
		t.Fatalf("expected unknown kid to be rejected")
	}

	// Valid kid 1 succeeds on apiSrv1, and replay of same assertion is rejected on apiSrv2 via DB!
	a1, err := SignSSOAssertionWithKeyID(priv1, "ui1-2026", `EXAMPLE\alice`, 30*time.Second)
	if err != nil {
		t.Fatalf("SignSSOAssertionWithKeyID 1 failed: %v", err)
	}
	principal, err := apiSrv1.VerifySSOAssertion(nil, a1)
	if err != nil || principal != `EXAMPLE\alice` {
		t.Fatalf("expected VerifySSOAssertion with ui1-2026 to succeed, got principal=%q err=%v", principal, err)
	}
	if _, err := apiSrv2.VerifySSOAssertion(nil, a1); err == nil {
		t.Fatalf("expected cross-replica SSO JTI replay to be rejected via flow_api_token_state")
	}

	// Valid kid 2 also succeeds (zero-downtime rotation / second FlowUI node)
	a2, err := SignSSOAssertionWithKeyID(priv2, "ui2-2026", `EXAMPLE\bob`, 30*time.Second)
	if err != nil {
		t.Fatalf("SignSSOAssertionWithKeyID 2 failed: %v", err)
	}
	if p2, err := apiSrv2.VerifySSOAssertion(nil, a2); err != nil || p2 != `EXAMPLE\bob` {
		t.Fatalf("expected VerifySSOAssertion with ui2-2026 to succeed, got principal=%q err=%v", p2, err)
	}
}
