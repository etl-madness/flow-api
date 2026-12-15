package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type mockADProvider struct {
	available bool
	users     map[string]mockADAccount
	spnegoMap map[string]string // token -> principal
}

type mockADAccount struct {
	canonical string
	password  string
	groups    []string
	disabled  bool
}

func (m *mockADProvider) IsAvailable() bool { return m.available }

func (m *mockADProvider) lookup(principal string) (mockADAccount, bool) {
	k := strings.ToLower(strings.TrimSpace(principal))
	if acc, ok := m.users[k]; ok {
		return acc, true
	}
	_, short, _ := splitADPrincipal(principal)
	if acc, ok := m.users[strings.ToLower(short)]; ok {
		return acc, true
	}
	return mockADAccount{}, false
}

func (m *mockADProvider) AuthenticatePassword(_ context.Context, principal, password string) (string, []string, error) {
	acc, ok := m.lookup(principal)
	if !ok {
		return "", nil, ErrADAccountNotFound
	}
	if acc.disabled {
		return "", nil, ErrADAccountDisabled
	}
	if acc.password == "" || acc.password != password {
		return "", nil, errors.New("invalid AD password")
	}
	return acc.canonical, append([]string{}, acc.groups...), nil
}

func (m *mockADProvider) ResolveUserAndGroups(_ context.Context, principal string) (string, []string, error) {
	acc, ok := m.lookup(principal)
	if !ok {
		return "", nil, ErrADAccountNotFound
	}
	if acc.disabled {
		return "", nil, ErrADAccountDisabled
	}
	return acc.canonical, append([]string{}, acc.groups...), nil
}

func (m *mockADProvider) AuthenticateNegotiate(_ *http.Request, spnegoB64 string) (string, []string, string, error) {
	principal, ok := m.spnegoMap[strings.TrimSpace(spnegoB64)]
	if !ok {
		return "", nil, "", errors.New("invalid SPNEGO ticket")
	}
	acc, found := m.lookup(principal)
	if !found {
		return "", nil, "", ErrADAccountNotFound
	}
	if acc.disabled {
		return "", nil, "", ErrADAccountDisabled
	}
	return acc.canonical, append([]string{}, acc.groups...), "mut-auth-resp-tok", nil
}

func TestSecureADLoginSSOExchangeBearerAndHardening(t *testing.T) {
	apiSrv, ts, _ := setupTestServer(t)
	client := ts.Client()
	ctx := context.Background()

	t.Setenv("FLOW_AD_CACHE_TTL", "0") // test live AD resolution without stale cache

	// Seed service-account group env/file to verify it NEVER bleeds into end-user AD logins
	grpFile := filepath.Join(t.TempDir(), "ad-groups.txt")
	if err := os.WriteFile(grpFile, []byte("CORP\\Service_SuperAdmins\n"), 0600); err != nil {
		t.Fatalf("write ad-groups.txt: %v", err)
	}
	t.Setenv("FLOW_WINDOWS_GROUPS", "CORP\\Service_SuperAdmins")
	t.Setenv("FLOW_WINDOWS_GROUPS_FILE", grpFile)

	_, _ = apiSrv.UpsertAPIUser(ctx, `CORP\Service_SuperAdmins`, WindowsIntegratedAuthMarker, PermAll, "Service account group", true)
	_, _ = apiSrv.UpsertAPIUser(ctx, `CORP\ETL_Runners`, WindowsIntegratedAuthMarker, PermExecutionOnly, "AD Runners group", true)
	_, _ = apiSrv.UpsertAPIUser(ctx, `CORP\ETL_Admins`, WindowsIntegratedAuthMarker, PermAll, "AD Admins group", true)
	_, _ = apiSrv.UpsertAPIUser(ctx, `alice@otherdomain.com`, WindowsIntegratedAuthMarker, PermAll, "Different domain UPN", true)

	mockAD := &mockADProvider{
		available: true,
		users: map[string]mockADAccount{
			`corp\bob`: {
				canonical: `CORP\bob`,
				password:  "BobADPass!123",
				groups:    []string{`CORP\Domain Users`, `CORP\ETL_Runners`},
			},
			`bob`: {
				canonical: `CORP\bob`,
				password:  "BobADPass!123",
				groups:    []string{`CORP\Domain Users`, `CORP\ETL_Runners`},
			},
			`corp\alice`: {
				canonical: `CORP\alice`,
				password:  "AliceADPass!123",
				groups:    []string{`CORP\Domain Users`}, // NOT in ETL_Admins and must NOT match alice@otherdomain.com
			},
			`corp\dana`: {
				canonical: `CORP\dana`,
				password:  "DanaADPass!123",
				groups:    []string{`CORP\ETL_Admins`},
			},
			`corp\terminated`: {
				canonical: `CORP\terminated`,
				password:  "OldPass!123",
				groups:    []string{`CORP\ETL_Admins`},
				disabled:  true,
			},
		},
		spnegoMap: map[string]string{
			"VALID_SPNEGO_DANA": `CORP\dana`,
		},
	}
	apiSrv.adProvider = mockAD

	// 1. Cross-domain UPN collision check: CORP\alice must NOT match alice@otherdomain.com AND must NOT inherit FLOW_WINDOWS_GROUPS
	if u, err := apiSrv.AuthenticateWindowsIdentity(ctx, `CORP\alice`, []string{`CORP\Domain Users`}); err == nil {
		t.Fatalf("expected CORP\\alice NOT to match alice@otherdomain.com or inherit FLOW_WINDOWS_GROUPS, got %+v", u)
	}

	// 2. Unauthenticated loopback spoofing via X-Flow-Windows-User + X-Flow-Windows-Groups is rejected (401)
	code, _ := doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/users", "", "", nil, map[string]string{
		HeaderWindowsUser:   `CORP\dana`,
		HeaderWindowsGroups: `CORP\ETL_Admins`,
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for forged X-Flow-Windows-User header from loopback, got %d", code)
	}

	// 3. Interactive AD login via POST /api/v1/auth/login (authoritative group lookup, no FLOW_WINDOWS_GROUPS bleed)
	loginBody := map[string]string{
		"username": `CORP\bob`,
		"password": "BobADPass!123",
		"provider": "ad",
	}
	code, respBytes := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/auth/login", "", "", loginBody, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 from /api/v1/auth/login for CORP\\bob, got %d: %s", code, string(respBytes))
	}
	var loginResp authTokenResponse
	if err := json.Unmarshal(respBytes, &loginResp); err != nil {
		t.Fatalf("unmarshal loginResp: %v", err)
	}
	if loginResp.Token == "" || loginResp.AuthenticatedAs != `CORP\bob` || loginResp.Permission != PermExecutionOnly {
		t.Fatalf("unexpected loginResp (verified no group bleed into PermAll): %+v", loginResp)
	}

	// 4. Verify Bearer token on GET /api/v1/auth/me and verify non-admin Bob gets 403 on /api/v1/users
	code, meBytes := doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/auth/me", "", "", nil, map[string]string{
		"Authorization": "Bearer " + loginResp.Token,
	})
	if code != http.StatusOK || !strings.Contains(string(meBytes), `CORP\\bob`) {
		t.Fatalf("expected 200 on /api/v1/auth/me with Bearer token, got %d: %s", code, string(meBytes))
	}
	code, _ = doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/users", "", "", nil, map[string]string{
		"Authorization": "Bearer " + loginResp.Token,
	})
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for execution-only AD user on /api/v1/users, got %d", code)
	}

	// 5. Logout revokes Bearer token immediately
	code, _ = doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/auth/logout", "", "", nil, map[string]string{
		"Authorization": "Bearer " + loginResp.Token,
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 from /api/v1/auth/logout, got %d", code)
	}
	code, _ = doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/auth/me", "", "", nil, map[string]string{
		"Authorization": "Bearer " + loginResp.Token,
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 using revoked Bearer token after logout, got %d", code)
	}

	// 6. Direct HTTP Basic Auth with AD credentials works for CLI/Swagger callers (and rejects wrong AD password)
	code, _ = doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/users", `CORP\dana`, "DanaADPass!123", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 for direct BasicAuth with valid AD credentials, got %d", code)
	}
	code, _ = doAuthJSON(t, client, http.MethodGet, ts.URL+"/api/v1/users", `CORP\dana`, "WrongPass", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for direct BasicAuth with invalid AD password, got %d", code)
	}

	// 7. Inbound HTTP Negotiate (SPNEGO) authentication + mutual-auth response header
	reqNeg, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/users", nil)
	reqNeg.Header.Set("Authorization", "Negotiate VALID_SPNEGO_DANA")
	respNeg, err := client.Do(reqNeg)
	if err != nil {
		t.Fatalf("Negotiate request error: %v", err)
	}
	_ = respNeg.Body.Close()
	if respNeg.StatusCode != http.StatusOK || !strings.Contains(respNeg.Header.Get("WWW-Authenticate"), "mut-auth-resp-tok") {
		t.Fatalf("expected 200 and mutual-auth Negotiate token, got status=%d hdr=%q", respNeg.StatusCode, respNeg.Header.Get("WWW-Authenticate"))
	}

	// 8. Asymmetric ES256 & Ed25519 SSO Assertion Exchange (/api/v1/auth/sso-exchange) + Replay & Disabled AD Checks
	privPEM, pubPEM, err := GenerateSSOKeyPairPEM()
	if err != nil {
		t.Fatalf("GenerateSSOKeyPairPEM: %v", err)
	}
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY", pubPEM)

	assertion, err := SignSSOAssertion(privPEM, `CORP\dana`, 30*time.Second)
	if err != nil {
		t.Fatalf("SignSSOAssertion: %v", err)
	}
	code, ssoBytes := doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/auth/sso-exchange", "", "", map[string]string{
		"assertion": assertion,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 on valid ES256 SSO assertion exchange, got %d: %s", code, string(ssoBytes))
	}
	var ssoResp authTokenResponse
	_ = json.Unmarshal(ssoBytes, &ssoResp)
	if ssoResp.Permission != PermAll || ssoResp.AuthenticatedAs != `CORP\dana` || ssoResp.Token == "" {
		t.Fatalf("unexpected ssoResp: %+v", ssoResp)
	}

	// Replay of the exact same SSO assertion JTI must be rejected (401)
	code, _ = doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/auth/sso-exchange", "", "", map[string]string{
		"assertion": assertion,
	}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on replayed SSO assertion JTI, got %d", code)
	}

	// Disabled AD account in SSO assertion must be rejected by API-side AD verification (401)
	termAssertion, _ := SignSSOAssertion(privPEM, `CORP\terminated`, 30*time.Second)
	code, _ = doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/auth/sso-exchange", "", "", map[string]string{
		"assertion": termAssertion,
	}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when AD user is disabled in AD during SSO exchange, got %d", code)
	}

	// Also verify Ed25519 keypair compatibility for SSO assertion exchange
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	edPrivDER, _ := x509.MarshalPKCS8PrivateKey(edPriv)
	edPubDER, _ := x509.MarshalPKIXPublicKey(edPub)
	edPrivPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edPrivDER}))
	edPubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: edPubDER}))
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY", edPubPEM)

	edAssertion, err := SignSSOAssertion(edPrivPEM, `CORP\dana`, 30*time.Second)
	if err != nil {
		t.Fatalf("SignSSOAssertion Ed25519: %v", err)
	}
	code, _ = doAuthJSON(t, client, http.MethodPost, ts.URL+"/api/v1/auth/sso-exchange", "", "", map[string]string{
		"assertion": edAssertion,
	}, nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 on valid Ed25519 SSO assertion exchange, got %d", code)
	}
}

func generateTestPKI(t *testing.T) (caPEM, srvCertPEM, srvKeyPEM, cliCertPEM, cliKeyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Flow Test Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	makeLeaf := func(cn string, serial int64, eku x509.ExtKeyUsage, ips []net.IP) ([]byte, []byte) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			IPAddresses:  ips,
			DNSNames:     []string{"localhost"},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, _ := x509.MarshalPKCS8PrivateKey(k)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	srvCertPEM, srvKeyPEM = makeLeaf("localhost", 2, x509.ExtKeyUsageServerAuth, []net.IP{net.ParseIP("127.0.0.1")})
	cliCertPEM, cliKeyPEM = makeLeaf("flowui-client", 3, x509.ExtKeyUsageClientAuth, nil)
	return
}

func TestNativeMutualTLSAndSSOClientCertEnforcement(t *testing.T) {
	apiSrv, _, _ := setupTestServer(t)
	ctx := context.Background()
	_, _ = apiSrv.UpsertAPIUser(ctx, `CORP\mtls_admin`, WindowsIntegratedAuthMarker, PermAll, "mTLS admin", true)
	apiSrv.adProvider = &mockADProvider{
		available: true,
		users: map[string]mockADAccount{
			`corp\mtls_admin`: {
				canonical: `CORP\mtls_admin`,
				password:  "Pass!123",
				groups:    []string{`CORP\Domain Users`},
			},
		},
	}

	tmpDir := t.TempDir()
	caPEM, srvCert, srvKey, cliCert, cliKey := generateTestPKI(t)
	caFile := filepath.Join(tmpDir, "ca.pem")
	srvCertFile := filepath.Join(tmpDir, "srv.pem")
	srvKeyFile := filepath.Join(tmpDir, "srv-key.pem")
	_ = os.WriteFile(caFile, caPEM, 0600)
	_ = os.WriteFile(srvCertFile, srvCert, 0600)
	_ = os.WriteFile(srvKeyFile, srvKey, 0600)

	privSSO, pubSSO, _ := GenerateSSOKeyPairPEM()
	apiSrv.cfg.TLSCertPath = srvCertFile
	apiSrv.cfg.TLSKeyPath = srvKeyFile
	apiSrv.cfg.TLSClientCAPath = caFile
	apiSrv.cfg.TLSRequireClientCert = false // VerifyClientCertIfGiven mode: SSO exchange still enforces VerifiedChains!
	apiSrv.cfg.SSOPublicKey = pubSSO

	tlsCfg, err := buildServerTLSConfig(apiSrv.cfg)
	if err != nil || tlsCfg == nil {
		t.Fatalf("buildServerTLSConfig failed: %v", err)
	}

	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, tlsCfg)
	srv := &http.Server{Handler: apiSrv.Handler(), TLSConfig: tlsCfg}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	baseURL := "https://" + rawLn.Addr().String()
	rootPool := x509.NewCertPool()
	rootPool.AppendCertsFromPEM(caPEM)

	// 1. HTTPS client WITHOUT client cert is blocked on /api/v1/auth/sso-exchange when -tls-client-ca is configured
	noCertClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: rootPool, MinVersion: tls.VersionTLS12},
		},
	}
	a1, _ := SignSSOAssertion(privSSO, `CORP\mtls_admin`, 30*time.Second)
	body1, _ := json.Marshal(map[string]string{"assertion": a1})
	resp1, err := noCertClient.Post(baseURL+"/api/v1/auth/sso-exchange", "application/json", bytes.NewReader(body1))
	if err != nil {
		t.Fatalf("noCertClient post failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/v1/auth/sso-exchange without mTLS client cert, got %d", resp1.StatusCode)
	}

	// 2. HTTPS client WITH valid CA-signed client cert succeeds on /api/v1/auth/sso-exchange
	clientPair, err := tls.X509KeyPair(cliCert, cliKey)
	if err != nil {
		t.Fatal(err)
	}
	mtlsClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      rootPool,
				Certificates: []tls.Certificate{clientPair},
				MinVersion:   tls.VersionTLS12,
			},
		},
	}
	a2, _ := SignSSOAssertion(privSSO, `CORP\mtls_admin`, 30*time.Second)
	body2, _ := json.Marshal(map[string]string{"assertion": a2})
	resp2, err := mtlsClient.Post(baseURL+"/api/v1/auth/sso-exchange", "application/json", bytes.NewReader(body2))
	if err != nil {
		t.Fatalf("mtlsClient post failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/auth/sso-exchange with valid mTLS client cert, got %d", resp2.StatusCode)
	}
}

func TestWindowsNativeADProviderCurrentOSUser(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows native Authz/SID resolution test applies only on windows")
	}
	curr, err := user.Current()
	if err != nil || curr == nil || strings.TrimSpace(curr.Username) == "" {
		t.Skip("os/user.Current unavailable")
	}
	prov := defaultPlatformADProvider()
	canonical, groups, err := prov.ResolveUserAndGroups(context.Background(), curr.Username)
	if err != nil {
		t.Fatalf("ResolveUserAndGroups(%q) failed on Windows: %v", curr.Username, err)
	}
	if canonical == "" {
		t.Fatalf("expected non-empty canonical Windows username for %q", curr.Username)
	}
	t.Logf("Resolved current Windows user %q -> canonical=%q with %d OS/AD groups", curr.Username, canonical, len(groups))
}
