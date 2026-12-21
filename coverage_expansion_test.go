package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRenderTokenStateDDLAllDialects(t *testing.T) {
	dialects := []struct {
		name    string
		dialect string
		want    string
	}{
		{"sqlite", "sqlite", "CREATE TABLE IF NOT EXISTS"},
		{"sqlite alias", "sqlite3", "CREATE TABLE IF NOT EXISTS"},
		{"postgres", "postgres", "TIMESTAMPTZ"},
		{"postgres alias", "pgx", "TIMESTAMPTZ"},
		{"sqlserver", "sqlserver", "IF OBJECT_ID"},
		{"sqlserver alias", "mssql", "IF OBJECT_ID"},
		{"mysql", "mysql", "CREATE TABLE IF NOT EXISTS"},
		{"mysql alias", "mariadb", "CREATE TABLE IF NOT EXISTS"},
		{"oracle", "oracle", "TIMESTAMP WITH TIME ZONE"},
		{"oracle alias", "godror", "TIMESTAMP WITH TIME ZONE"},
	}

	for _, tc := range dialects {
		t.Run(tc.name, func(t *testing.T) {
			ddl, err := RenderTokenStateDDL(tc.dialect)
			if err != nil {
				t.Fatalf("RenderTokenStateDDL(%q): %v", tc.dialect, err)
			}
			if !strings.Contains(ddl, tc.want) {
				t.Fatalf("RenderTokenStateDDL(%q) missing %q", tc.dialect, tc.want)
			}
		})
	}

	if ddl, err := RenderTokenStateDDL("unsupported"); err == nil || ddl != "" {
		t.Fatalf("expected unsupported dialect error, ddl=%q err=%v", ddl, err)
	}
}

func TestDBServerLabelAndCSVHelpers(t *testing.T) {
	tests := []struct {
		server, dbName, want string
	}{
		{"", "", ""},
		{" server ", "", "server"},
		{"", " database ", "database"},
		{" server ", " database ", "server/database"},
	}
	for _, tc := range tests {
		if got := formatDBServerLabel(tc.server, tc.dbName); got != tc.want {
			t.Errorf("formatDBServerLabel(%q, %q) = %q, want %q", tc.server, tc.dbName, got, tc.want)
		}
	}

	csvTests := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{" , , ", nil},
		{" one, two ,, three ", []string{"one", "two", "three"}},
	}
	for _, tc := range csvTests {
		got := parseCSVList(tc.raw)
		if len(got) != len(tc.want) {
			t.Errorf("parseCSVList(%q) = %v, want %v", tc.raw, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("parseCSVList(%q) = %v, want %v", tc.raw, got, tc.want)
				break
			}
		}
	}
}

func TestPersistentTokenStateHelpersAndFallback(t *testing.T) {
	if isTokenStateDuplicateErr(nil) {
		t.Fatal("nil duplicate error must be false")
	}
	duplicateCases := []string{
		"UNIQUE constraint failed",
		"duplicate key value",
		"Duplicate entry 'x'",
		"violates primary key",
		"ORA-00001",
	}
	for _, msg := range duplicateCases {
		if !isTokenStateDuplicateErr(errors.New(msg)) {
			t.Errorf("expected duplicate error for %q", msg)
		}
	}
	if isTokenStateDuplicateErr(errors.New("network timeout")) {
		t.Fatal("unexpected duplicate classification")
	}

	if isTokenStateMissingTableErr(nil) {
		t.Fatal("nil missing-table error must be false")
	}
	missingCases := []string{
		"no such table: flow_api_token_state",
		"Invalid object name 'flow_api_token_state'",
		"relation flow_api_token_state does not exist",
		"ORA-00942: table or view does not exist",
	}
	for _, msg := range missingCases {
		if !isTokenStateMissingTableErr(errors.New(msg)) {
			t.Errorf("expected missing-table error for %q", msg)
		}
	}
	if isTokenStateMissingTableErr(errors.New("connection refused")) {
		t.Fatal("unexpected missing-table classification")
	}

	db, dialect, err := OpenDatabase("sqlite://:memory:")
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer db.Close()

	srv := NewAPIServer(&ServerConfig{}, db, dialect)
	expires := time.Now().UTC().Add(time.Hour)
	if err := srv.recordTokenStateDB(context.Background(), "fallback-jti", tokenKindJWTRevoke, expires); err != nil {
		t.Fatalf("missing-table record should fall back: %v", err)
	}
	if present, _ := srv.isTokenStatePresentDB(context.Background(), "fallback-jti", tokenKindJWTRevoke, time.Now().UTC()); present {
		t.Fatal("missing-table state must not report present")
	}

	ddl, err := RenderTokenStateDDL(dialect)
	if err != nil {
		t.Fatalf("RenderTokenStateDDL: %v", err)
	}
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("create token table: %v", err)
	}

	if err := srv.recordTokenStateDB(context.Background(), "duplicate-jti", tokenKindSSOJTI, expires); err != nil {
		t.Fatalf("first record: %v", err)
	}
	if err := srv.recordTokenStateDB(context.Background(), "duplicate-jti", tokenKindSSOJTI, expires); err != errTokenStateDuplicate {
		t.Fatalf("second record err = %v, want duplicate", err)
	}
	if present, gotExp := srv.isTokenStatePresentDB(context.Background(), "duplicate-jti", tokenKindSSOJTI, time.Now().UTC()); !present {
		t.Fatal("recorded token state not present")
	} else if gotExp.Before(time.Now().UTC()) {
		t.Fatalf("unexpected expiry: %v", gotExp)
	}
	if present, _ := srv.isTokenStatePresentDB(context.Background(), "unknown-jti", tokenKindSSOJTI, time.Now().UTC()); present {
		t.Fatal("unknown token state reported present")
	}
}

func TestAuthRateLimiterAndClientIPBranches(t *testing.T) {
	now := time.Now().UTC()
	var limiter authRateLimiter
	if ok, retry := limiter.allow("", 1, time.Minute, now); !ok || retry != 0 {
		t.Fatalf("invalid key should be allowed: ok=%v retry=%v", ok, retry)
	}
	if ok, retry := limiter.allow("client", 0, time.Minute, now); !ok || retry != 0 {
		t.Fatalf("disabled limit should be allowed: ok=%v retry=%v", ok, retry)
	}
	if ok, retry := limiter.allow("client", 1, 0, now); !ok || retry != 0 {
		t.Fatalf("disabled window should be allowed: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := limiter.allow("client", 1, time.Minute, now); !ok {
		t.Fatal("first request should be allowed")
	}
	if ok, retry := limiter.allow("client", 1, time.Minute, now); ok || retry < time.Second {
		t.Fatalf("second request should be limited: ok=%v retry=%v", ok, retry)
	}
	if ok, _ := limiter.allow("client", 1, time.Minute, now.Add(2*time.Minute)); !ok {
		t.Fatal("expired request should be allowed")
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	if got := clientIPFromRequest(req); got != "127.0.0.1" {
		t.Fatalf("clientIPFromRequest = %q", got)
	}
	req.RemoteAddr = " 10.0.0.8 "
	if got := clientIPFromRequest(req); got != "10.0.0.8" {
		t.Fatalf("trimmed client IP = %q", got)
	}
	if got := clientIPFromRequest(nil); got != "" {
		t.Fatalf("nil client IP = %q", got)
	}

	srv := &APIServer{}
	if limit, _, enabled := srv.authRateLimitConfig(); !enabled || limit != defaultLoginRateLimit {
		t.Fatalf("default rate config = limit %d enabled %v", limit, enabled)
	}
	srv.cfg = &ServerConfig{DisableAuthRateLimit: true}
	if _, _, enabled := srv.authRateLimitConfig(); enabled {
		t.Fatal("disabled rate limit reported enabled")
	}
	srv.cfg = &ServerConfig{LoginRateLimit: -1}
	if _, _, enabled := srv.authRateLimitConfig(); enabled {
		t.Fatal("negative rate limit reported enabled")
	}
	srv.cfg = &ServerConfig{LoginRateLimit: 2, LoginRateWindow: time.Minute}
	req.RemoteAddr = "10.0.0.9:1234"
	if ok, retry := srv.checkAuthRateLimit(req, "test", "Alice"); !ok || retry != 0 {
		t.Fatalf("first auth rate check: ok=%v retry=%v", ok, retry)
	}
	if ok, retry := srv.checkAuthRateLimit(req, "test", "Alice"); !ok || retry != 0 {
		t.Fatalf("second auth rate check: ok=%v retry=%v", ok, retry)
	}
	if ok, retry := srv.checkAuthRateLimit(req, "test", "Alice"); ok || retry == 0 {
		t.Fatalf("third auth rate check: ok=%v retry=%v", ok, retry)
	}
}

func TestSSOKeyParsingAndSigningBranches(t *testing.T) {
	if got := decodePEMOrBase64PEM(""); got != nil {
		t.Fatalf("empty PEM decode = %q", got)
	}
	if got := decodePEMOrBase64PEM(`-----BEGIN PUBLIC KEY-----\nabc\n`); !strings.Contains(string(got), "\n") {
		t.Fatalf("escaped PEM not normalized: %q", got)
	}
	if got := decodePEMOrBase64PEM("not-a-pem"); string(got) != "not-a-pem" {
		t.Fatalf("raw PEM fallback = %q", got)
	}

	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	key, algs, err := classifySSOPublicKey(&ecdsaKey.PublicKey)
	if err != nil || key == nil || len(algs) != 2 {
		t.Fatalf("classify ECDSA: key=%v algs=%v err=%v", key, algs, err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key: %v", err)
	}
	if _, algs, err := classifySSOPublicKey(edPub); err != nil || len(algs) != 1 {
		t.Fatalf("classify Ed25519: algs=%v err=%v", algs, err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	if _, _, err := classifySSOPublicKey(&rsaKey.PublicKey); err == nil {
		t.Fatal("RSA public key should be rejected")
	}

	if _, _, err := parseSSOVerifierPublicKey(""); err == nil {
		t.Fatal("empty public key should fail")
	}
	if _, _, err := parseSSOVerifierPublicKey("not-a-key"); err == nil {
		t.Fatal("invalid public key should fail")
	}

	p256DER, err := x509.MarshalPKIXPublicKey(&ecdsaKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: p256DER}))
	if _, _, err := parseSSOVerifierPublicKey(pemText); err != nil {
		t.Fatalf("parse PEM public key: %v", err)
	}

	edPubDER, err := x509.MarshalPKIXPublicKey(edPub)
	if err != nil {
		t.Fatalf("marshal Ed25519 public key: %v", err)
	}
	edPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: edPubDER}))
	if _, _, err := parseSSOVerifierPublicKey(edPEM); err != nil {
		t.Fatalf("parse Ed25519 PEM public key: %v", err)
	}

	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", "")
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS_FILE", "")
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY", "")
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY_FILE", "")
	srv := NewAPIServer(&ServerConfig{SSOPublicKeys: map[string]string{"kid": pemText}}, nil, "sqlite")
	single, ring, err := srv.resolveSSOPublicKeyRing()
	if err != nil || single != "" || len(ring) != 1 {
		t.Fatalf("config key ring: single=%q ring=%v err=%v", single, ring, err)
	}
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", `{"kid":"pem-value"}`)
	single, ring, err = srv.resolveSSOPublicKeyRing()
	if err != nil || len(ring) != 1 || ring["kid"] != "pem-value" {
		t.Fatalf("env key ring: single=%q ring=%v err=%v", single, ring, err)
	}
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", "{bad")
	if _, _, err := srv.resolveSSOPublicKeyRing(); err == nil {
		t.Fatal("invalid key ring JSON should fail")
	}
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", "")
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEY", pemText)
	if single, _, err := srv.resolveSSOPublicKeyRing(); err != nil || strings.TrimSpace(single) != strings.TrimSpace(pemText) {
		t.Fatalf("single env key: single=%q err=%v", single, err)
	}

	if _, err := SignSSOAssertion("not-pem", "EXAMPLE\\alice", time.Minute); err == nil {
		t.Fatal("signing invalid PEM should fail")
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(ecdsaKey)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	if assertion, err := SignSSOAssertion(privPEM, "EXAMPLE\\alice", time.Minute); err != nil || assertion == "" {
		t.Fatalf("sign ECDSA assertion: assertion=%q err=%v", assertion, err)
	}

	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P384 key: %v", err)
	}
	p384DER, err := x509.MarshalPKCS8PrivateKey(p384Key)
	if err != nil {
		t.Fatalf("marshal P384 key: %v", err)
	}
	p384PEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p384DER}))
	if assertion, err := SignSSOAssertion(p384PEM, "EXAMPLE\\alice", time.Minute); err != nil || assertion == "" {
		t.Fatalf("sign P384 assertion: assertion=%q err=%v", assertion, err)
	}

	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 private key: %v", err)
	}
	edPrivDER, err := x509.MarshalPKCS8PrivateKey(edPriv)
	if err != nil {
		t.Fatalf("marshal Ed25519 private key: %v", err)
	}
	edPrivPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edPrivDER}))
	if assertion, err := SignSSOAssertion(edPrivPEM, "EXAMPLE\\alice", time.Minute); err != nil || assertion == "" {
		t.Fatalf("sign Ed25519 assertion: assertion=%q err=%v", assertion, err)
	}

	rsaDER, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("marshal RSA private key: %v", err)
	}
	rsaPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaDER}))
	if _, err := SignSSOAssertion(rsaPEM, "EXAMPLE\\alice", time.Minute); err == nil {
		t.Fatal("signing with unsupported RSA private key should fail")
	}
}

func TestDotnetRuntimeHelpers(t *testing.T) {
	if got := isWritableDotnetSubdir(""); got {
		t.Fatal("empty dotnet subdir reported writable")
	}
	blockingFile := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blockingFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := isWritableDotnetSubdir(blockingFile); got {
		t.Fatal("file-backed dotnet subdir unexpectedly considered writable")
	}
	dir := t.TempDir()
	if !isWritableDotnetSubdir(dir) {
		t.Fatal("temp dotnet subdir not writable")
	}

	existingToolDir := filepath.Join(dir, ".dotnet", "tools")
	if err := os.MkdirAll(existingToolDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	appendPathIfDirExists("")
	appendPathIfDirExists(filepath.Join(dir, "missing"))
	appendPathIfDirExists(existingToolDir)
	if !strings.Contains(os.Getenv("PATH"), existingToolDir) {
		t.Fatalf("PATH does not contain %q: %q", existingToolDir, os.Getenv("PATH"))
	}
	appendPathIfDirExists(existingToolDir)

	homeKey := dotnetHomeEnvKey()
	t.Setenv(homeKey, dir)
	t.Setenv("DOTNET_SKIP_FIRST_TIME_EXPERIENCE", "")
	t.Setenv("DOTNET_NOLOGO", "")
	t.Setenv("DOTNET_CLI_TELEMETRY_OPTOUT", "")
	t.Setenv("MSBUILDDISABLENODEREUSE", "")
	t.Setenv("DOTNET_CLI_DO_NOT_USE_MSBUILD_SERVER", "")
	resolved := ensureDotnetRuntimeEnv(dir)
	if resolved == "" {
		t.Fatal("ensureDotnetRuntimeEnv returned empty")
	}
	for _, key := range []string{"DOTNET_SKIP_FIRST_TIME_EXPERIENCE", "DOTNET_NOLOGO", "DOTNET_CLI_TELEMETRY_OPTOUT", "MSBUILDDISABLENODEREUSE", "DOTNET_CLI_DO_NOT_USE_MSBUILD_SERVER"} {
		if os.Getenv(key) == "" {
			t.Errorf("%s was not set", key)
		}
	}
}

func TestStartupConfigVariantsAndValidation(t *testing.T) {
	envKeys := []string{
		"FLOW_API_DSN", "PORT", "FLOW_API_ADDR", "FLOW_API_LOG_FILE",
		"FLOW_API_DATA_DIR", "FLOW_TABLES_CONFIG", "FLOW_API_DEBUG",
		"FLOW_API_STRICT_ACL", "FLOW_API_BOOTSTRAP_USER",
		"FLOW_API_BOOTSTRAP_PASS", "FLOW_API_BOOTSTRAP_PERM",
		"FLOW_API_TLS_CERT", "FLOW_API_TLS_KEY", "FLOW_API_TLS_CLIENT_CA",
		"FLOW_API_TLS_REQUIRE_CLIENT_CERT", "FLOW_API_TLS_MIN_VERSION",
		"FLOW_API_DISABLE_SWAGGER", "FLOW_API_LOGIN_RATE_LIMIT",
		"FLOW_API_LOGIN_RATE_WINDOW", "FLOW_API_AUTH_RATE_LIMIT_DISABLED",
		"FLOW_API_JWT_SECRET", "FLOW_API_TOKEN_TTL",
		"FLOW_UI_SSO_PUBLIC_KEY", "FLOW_UI_SSO_PUBLIC_KEYS",
		"FLOW_API_ENV_FILE",
	}
	for _, key := range envKeys {
		t.Setenv(key, "")
	}

	cfg, err := LoadStartupConfig([]string{
		"-dsn", "sqlite://:memory:",
		"-addr", "127.0.0.1:9090",
		"-secure-key", "test-key",
		"-debug",
		"-strict-acl=false",
		"-bootstrap-user", "admin",
		"-bootstrap-pass", "password",
		"-bootstrap-perm", "all",
		"-print-ddl", "sqlite",
	})
	if err != nil {
		t.Fatalf("LoadStartupConfig success: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:9090" || cfg.PrintDDLDialect != "sqlite" || cfg.StrictACL {
		t.Fatalf("unexpected startup config: %+v", cfg)
	}

	t.Setenv("PORT", "9091")
	t.Setenv("FLOW_API_ADDR", "127.0.0.1:9092")
	t.Setenv("FLOW_API_DEBUG", "true")
	t.Setenv("FLOW_API_STRICT_ACL", "false")
	t.Setenv("FLOW_API_TLS_MIN_VERSION", "1.3")
	t.Setenv("FLOW_API_DISABLE_SWAGGER", "true")
	t.Setenv("FLOW_API_LOGIN_RATE_LIMIT", "25")
	t.Setenv("FLOW_API_LOGIN_RATE_WINDOW", "30s")
	t.Setenv("FLOW_API_AUTH_RATE_LIMIT_DISABLED", "true")
	t.Setenv("FLOW_API_TOKEN_TTL", "90m")
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", `{"kid":"pem"}`)
	cfg, err = LoadStartupConfig([]string{"-tls-client-ca", "ca.pem"})
	if err != nil {
		t.Fatalf("LoadStartupConfig env success: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:9092" || cfg.TLSMinVersion != tls.VersionTLS13 || !cfg.Debug || !cfg.DisableSwagger {
		t.Fatalf("unexpected env startup config: %+v", cfg)
	}

	invalidArgs := [][]string{
		{"-definitely-invalid"},
		{"-data-dir", ""},
		{"-tls-cert", "server.pem"},
		{"-tls-require-client-cert"},
	}
	for _, args := range invalidArgs {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			if _, err := LoadStartupConfig(args); err == nil {
				t.Fatalf("expected LoadStartupConfig to reject %v", args)
			}
		})
	}

	t.Setenv("FLOW_API_TLS_REQUIRE_CLIENT_CERT", "true")
	t.Setenv("FLOW_API_TLS_MIN_VERSION", "invalid")
	if _, err := LoadStartupConfig(nil); err == nil {
		t.Fatal("expected invalid TLS minimum to fail")
	}

	t.Setenv("FLOW_API_TLS_MIN_VERSION", "")
	t.Setenv("FLOW_API_TLS_REQUIRE_CLIENT_CERT", "")
	t.Setenv("FLOW_API_LOGIN_RATE_LIMIT", "-1")
	if _, err := LoadStartupConfig(nil); err == nil {
		t.Fatal("expected invalid rate limit to fail")
	}
	t.Setenv("FLOW_API_LOGIN_RATE_LIMIT", "")
	t.Setenv("FLOW_API_LOGIN_RATE_WINDOW", "bad")
	if _, err := LoadStartupConfig(nil); err == nil {
		t.Fatal("expected invalid rate window to fail")
	}
	t.Setenv("FLOW_API_LOGIN_RATE_WINDOW", "")
	t.Setenv("FLOW_API_TOKEN_TTL", "bad")
	if _, err := LoadStartupConfig(nil); err == nil {
		t.Fatal("expected invalid token TTL to fail")
	}
	t.Setenv("FLOW_API_TOKEN_TTL", "")
	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", "{bad")
	if _, err := LoadStartupConfig(nil); err == nil {
		t.Fatal("expected invalid SSO key JSON to fail")
	}

	t.Setenv("FLOW_UI_SSO_PUBLIC_KEYS", "")
	badEnvFile := filepath.Join(t.TempDir(), "missing.env")
	t.Setenv("FLOW_API_ENV_FILE", badEnvFile)
	if _, err := LoadStartupConfig(nil); err == nil {
		t.Fatal("expected missing env file to fail")
	}
}

func TestMainEarlyExitModes(t *testing.T) {
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })

	os.Args = []string{"flow-api", "-hash-password", "test-password"}
	main()

	os.Args = []string{"flow-api", "-gen-sso-keys"}
	main()

	os.Args = []string{"flow-api", "-print-ddl", "sqlite"}
	main()
}

func TestTemplateStoreBranches(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	ctx := context.Background()

	for _, tc := range []struct {
		raw, want string
	}{
		{" pipeline ", "pipeline"},
		{"scripts", "pipeline"},
		{"option", "options"},
		{"configuration", "config"},
	} {
		got, err := NormalizeTemplateType(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeTemplateType(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := NormalizeTemplateType("unknown"); err == nil {
		t.Fatal("unknown template type should fail")
	}

	if _, err := srv.ListTemplates(ctx, "unknown", "", false); err == nil {
		t.Fatal("ListTemplates with unknown type should fail")
	}
	if list, err := srv.ListTemplates(ctx, "", "", true); err != nil || list == nil {
		t.Fatalf("ListTemplates include content: list=%v err=%v", list, err)
	}
	if _, err := srv.GetTemplateByID(ctx, 0); err == nil {
		t.Fatal("GetTemplateByID zero should fail")
	}
	if _, err := srv.GetTemplateByID(ctx, 999999); !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("missing template err = %v", err)
	}
	if _, err := srv.GetTemplateByTypeNameOwner(ctx, "unknown", "missing", "nobody"); err == nil {
		t.Fatal("GetTemplateByTypeNameOwner unknown type should fail")
	}
	if _, err := srv.GetTemplateByTypeNameOwner(ctx, "pipeline", "missing", "nobody"); !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("missing type/name template err = %v", err)
	}

	if _, err := srv.CreateOrUpsertTemplate(ctx, TemplateRecord{Type: "unknown", Name: "bad"}, false); err == nil {
		t.Fatal("CreateOrUpsertTemplate unknown type should fail")
	}
	if _, err := srv.CreateOrUpsertTemplate(ctx, TemplateRecord{Type: "pipeline", Name: " "}, false); err == nil {
		t.Fatal("CreateOrUpsertTemplate missing name should fail")
	}

	rec, err := srv.CreateOrUpsertTemplate(ctx, TemplateRecord{
		Type: "pipelines", Name: "branch-template", Description: "initial",
		Content: "<flow/>", CreatedBy: "alice", UpdatedBy: "",
	}, false)
	if err != nil {
		t.Fatalf("CreateOrUpsertTemplate: %v", err)
	}
	if _, err := srv.CreateOrUpsertTemplate(ctx, TemplateRecord{
		Type: "pipeline", Name: "branch-template", CreatedBy: "alice",
	}, false); !errors.Is(err, ErrTemplateExists) {
		t.Fatalf("duplicate template err = %v", err)
	}

	updated, err := srv.UpdateTemplateByID(ctx, rec.ID, TemplateRecord{
		Type: "scripts", Name: "renamed-template", Description: "updated",
		Content: "<flow><node/></flow>", UpdatedBy: "admin",
	})
	if err != nil {
		t.Fatalf("UpdateTemplateByID: %v", err)
	}
	if updated.Name != "renamed-template" || updated.UpdatedBy != "admin" {
		t.Fatalf("unexpected updated template: %+v", updated)
	}

	overwritten, err := srv.CreateOrUpsertTemplate(ctx, TemplateRecord{
		Type: "pipeline", Name: "renamed-template", Description: "overwritten",
		Content: "<flow>overwrite</flow>", CreatedBy: "alice", UpdatedBy: "admin",
	}, true)
	if err != nil {
		t.Fatalf("overwrite template: %v", err)
	}
	if overwritten.Description != "overwritten" {
		t.Fatalf("unexpected overwrite: %+v", overwritten)
	}

	if err := srv.DeleteTemplateByID(ctx, overwritten.ID); err != nil {
		t.Fatalf("DeleteTemplateByID: %v", err)
	}
	if err := srv.DeleteTemplateByID(ctx, overwritten.ID); !errors.Is(err, ErrTemplateNotFound) {
		t.Fatalf("delete missing template err = %v", err)
	}
	if err := srv.DeleteTemplateByID(ctx, 0); err == nil {
		t.Fatal("DeleteTemplateByID zero should fail")
	}
}

func TestSessionTokenAndReplayBranches(t *testing.T) {
	srv := NewAPIServer(&ServerConfig{
		JWTSecret: "0123456789abcdef0123456789abcdef",
		TokenTTL:  time.Hour,
	}, nil, "sqlite")

	if _, _, err := srv.IssueSessionToken("", AuthSourceLocal, nil); err == nil {
		t.Fatal("issuing token for empty username should fail")
	}
	token, expires, err := srv.IssueSessionToken("alice", AuthSourceLocal, []string{"users"})
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	if _, err := srv.VerifySessionToken(""); err == nil {
		t.Fatal("verifying empty bearer token should fail")
	}
	claims, err := srv.VerifySessionToken(token)
	if err != nil || claims.Subject != "alice" {
		t.Fatalf("VerifySessionToken: claims=%+v err=%v", claims, err)
	}

	srv.RevokeSessionToken("", expires)
	srv.RevokeSessionToken("expired-jti", time.Now().Add(-time.Hour))
	if srv.isTokenRevoked("expired-jti") {
		t.Fatal("expired revoke entry should not remain revoked")
	}
	srv.RevokeSessionToken(claims.ID, expires)
	if _, err := srv.VerifySessionToken(token); err == nil {
		t.Fatal("revoked bearer token should fail")
	}

	srv.revokedTokens = make(map[string]time.Time)
	oldest := time.Now().Add(time.Minute)
	srv.revokedTokens["oldest"] = oldest
	for i := 0; i < maxTrackedReplayJTIs-1; i++ {
		srv.revokedTokens["fill-"+strconv.Itoa(i)] = time.Now().Add(time.Duration(i+2) * time.Minute)
	}
	srv.revokedTokens["oldest"] = time.Now().Add(-time.Hour)
	srv.RevokeSessionToken("capacity-entry", time.Now().Add(time.Hour))

	srv.usedSSOJTIs = map[string]time.Time{
		"old": time.Now().Add(-time.Hour),
	}
	if !srv.consumeSSOAssertionJTI("fresh-jti", time.Now().Add(time.Minute)) {
		t.Fatal("fresh SSO JTI should be consumed")
	}
	if srv.consumeSSOAssertionJTI("fresh-jti", time.Now().Add(time.Minute)) {
		t.Fatal("duplicate SSO JTI should be rejected")
	}
}

func TestTemplateEndpointErrorBranches(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	handler := srv.Handler()

	cases := []struct {
		method, path string
		body         any
		want         int
	}{
		{http.MethodGet, "/api/v1/templates?type=unknown", nil, http.StatusBadRequest},
		{http.MethodPut, "/api/v1/templates", nil, http.StatusMethodNotAllowed},
		{http.MethodPost, "/api/v1/templates", map[string]any{"type": "unknown", "name": "bad"}, http.StatusBadRequest},
		{http.MethodPost, "/api/v1/templates", map[string]any{"type": "pipeline", "name": ""}, http.StatusBadRequest},
		{http.MethodGet, "/api/v1/templates/not-a-number", nil, http.StatusBadRequest},
		{http.MethodGet, "/api/v1/templates/-1", nil, http.StatusBadRequest},
		{http.MethodGet, "/api/v1/templates/999999", nil, http.StatusNotFound},
		{http.MethodPut, "/api/v1/templates/999999", map[string]any{"name": "missing"}, http.StatusNotFound},
		{http.MethodDelete, "/api/v1/templates/999999", nil, http.StatusNotFound},
		{http.MethodPost, "/api/v1/templates/999999/instantiate", map[string]any{"name": "missing"}, http.StatusNotFound},
		{http.MethodPost, "/api/v1/templates/1/unknown", nil, http.StatusNotFound},
		{http.MethodPut, "/api/v1/templates/1/instantiate", nil, http.StatusMethodNotAllowed},
	}

	for _, tc := range cases {
		rr := doTemplateJSONReq(t, handler, tc.method, tc.path, "admin_user", "admin_pass", tc.body)
		if rr.Code != tc.want {
			t.Errorf("%s %s status=%d body=%s; want %d", tc.method, tc.path, rr.Code, rr.Body.String(), tc.want)
		}
	}
}
