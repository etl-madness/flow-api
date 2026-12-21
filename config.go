package main

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/etl-madness/flowcore"
)

// StartupConnectionString defines the primary database connection string loaded at startup.
// Supports all go-flow database drivers:
//   - Microsoft SQL Server: "sqlserver://sa:Password123!@localhost:1433?database=master&trustServerCertificate=true"
//   - Azure SQL (Entra ID): "sqlserver://server.database.windows.net?database=mydb&fedauth=ActiveDirectoryDefault"
//   - PostgreSQL:           "postgres://user:pass@localhost:5432/dbname?sslmode=disable"
//   - MySQL / MariaDB:      "mysql://user:pass@tcp(localhost:3306)/dbname?parseTime=true"
//   - SQLite:               "sql://sqlite@flow_api.db" or "flow_api.db"
//   - Oracle:               "oracle://user:pass@localhost:1521/service_name"
var StartupConnectionString = "sqlserver://db.example.com?database=EXAMPLE_DB&trustServerCertificate=true"

// DefaultDataDir is the default root directory for mandatory per-job sandboxed workspaces
// when neither --data-dir (-data-dir) nor FLOW_API_DATA_DIR is specified.
const DefaultDataDir = "/var/lib/flow-api/jobs"

// ServerConfig holds the runtime configuration for FlowAPI.
type ServerConfig struct {
	ConnectionString     string
	ListenAddr           string
	DefaultSecureKey     string
	KeyFilePath          string
	EnvFilePath          string
	LogFilePath          string
	DataDir              string
	TablesConfigPath     string
	PrintDDLDialect      string
	ServiceName          string
	Debug                bool
	StrictACL            bool
	DisableStrictACL     bool
	BootstrapUser        string
	BootstrapPass        string
	BootstrapPerm        string
	HashPassword         string
	GenSSOKeys           bool
	TLSCertPath              string
	TLSKeyPath               string
	TLSClientCAPath          string
	TLSRequireClientCert     bool
	TLSMinVersion            uint16
	TLSAllowedClientCNs      []string
	TLSSSOAllowedCNs         []string
	TLSSSOAllowedThumbprints []string
	TLSCRLPath               string
	TLSRevokedSerials        []string
	JWTSecret                string
	JWTKeyID                 string
	JWTSigningKeys           map[string]string
	TokenTTL                 time.Duration
	SSOPublicKey             string
	SSOPublicKeys            map[string]string
	DisableSwagger           bool
	LoginRateLimit           int
	LoginRateWindow          time.Duration
	DisableAuthRateLimit     bool
}

// LoadStartupConfig initializes ServerConfig starting from the StartupConnectionString variable,
// with optional overrides from an environment file (-env-file / FLOW_API_ENV_FILE), environment
// variables, and CLI flags.
func LoadStartupConfig(args []string) (*ServerConfig, error) {
	fs := flag.NewFlagSet("FlowAPI", flag.ContinueOnError)

	dsnFlag := fs.String("dsn", "", "Database connection string override (defaults to StartupConnectionString / FLOW_API_DSN)")
	addrFlag := fs.String("addr", "", "HTTP listen address (default :8080 or FLOW_API_ADDR / PORT)")
	secureKeyFlag := fs.String("secure-key", "", "Default encryption/decryption key (falls back to FLOW_SECURE_KEY or SECURE_KEY)")
	keyFileFlag := fs.String("key-file", "", "Path to file containing default encryption/decryption key")
	envFileFlag := fs.String("env-file", "", "Optional path to KEY=VALUE environment configuration file (or FLOW_API_ENV_FILE)")
	logFileFlag := fs.String("log-file", "", "Optional file path to append server logs (or FLOW_API_LOG_FILE)")
	dataDirFlag := fs.String("data-dir", "", "Root directory override (--data-dir) for mandatory per-job <user_login>/<pid>-<run_id> sandboxed workspaces (defaults to FLOW_API_DATA_DIR or /var/lib/flow-api/jobs)")
	tablesConfigFlag := fs.String("tables-config", "", "Optional path to JSON/YAML database schema & table name mapping file (or FLOW_TABLES_CONFIG)")
	printDDLFlag := fs.String("print-ddl", "", "Print CREATE TABLE DDL for the given dialect (sqlserver, postgres, mysql, sqlite, oracle) using the active table configuration, then exit")
	serviceNameFlag := fs.String("service-name", "FlowAPI", "Service name when running under the Windows Service Control Manager")
	debugFlag := fs.Bool("debug", false, "Enable verbose debug logging")
	strictACLFlag := fs.Bool("strict-acl", true, "Enforce strict ACL-only pipeline authorization for all non-admin users so accounts without ACLs have no pipeline access (default: true; set -strict-acl=false or FLOW_API_STRICT_ACL=false for legacy global pipeline roles)")
	bootstrapUserFlag := fs.String("bootstrap-user", "", "Initial API username to seed/upsert at startup (or FLOW_API_BOOTSTRAP_USER)")
	bootstrapPassFlag := fs.String("bootstrap-pass", "", "Password for -bootstrap-user (or FLOW_API_BOOTSTRAP_PASS)")
	bootstrapPermFlag := fs.String("bootstrap-perm", PermAll, "Permission role for -bootstrap-user (default: all)")
	hashPasswordFlag := fs.String("hash-password", "", "Generate and print a bcrypt hash for the given plaintext password, then exit")
	genSSOKeysFlag := fs.Bool("gen-sso-keys", false, "Generate and print an ECDSA P-256 (ES256) keypair for FlowUI <-> FlowAPI SSO assertion exchange, then exit")
	tlsCertFlag := fs.String("tls-cert", "", "Optional path to PEM server TLS certificate for HTTPS (or FLOW_API_TLS_CERT)")
	tlsKeyFlag := fs.String("tls-key", "", "Optional path to PEM server TLS private key for HTTPS (or FLOW_API_TLS_KEY)")
	tlsClientCAFlag := fs.String("tls-client-ca", "", "Optional path to PEM CA bundle to verify client mTLS certificates (or FLOW_API_TLS_CLIENT_CA)")
	tlsRequireClientCertFlag := fs.Bool("tls-require-client-cert", false, "Require a verified mTLS client certificate on all TLS connections (or FLOW_API_TLS_REQUIRE_CLIENT_CERT)")
	disableSwaggerFlag := fs.Bool("disable-swagger", false, "Disable public /swagger, /docs, and /api/v1/openapi.json routes (or FLOW_API_DISABLE_SWAGGER)")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	envFilePath := strings.TrimSpace(*envFileFlag)
	if envFilePath == "" {
		envFilePath = strings.TrimSpace(os.Getenv("FLOW_API_ENV_FILE"))
	}
	if envFilePath != "" {
		if err := loadEnvFile(envFilePath); err != nil {
			return nil, fmt.Errorf("failed loading env file %q: %w", envFilePath, err)
		}
	}

	dsn := strings.TrimSpace(StartupConnectionString)
	if envDSN := strings.TrimSpace(os.Getenv("FLOW_API_DSN")); envDSN != "" {
		dsn = envDSN
	}
	if strings.TrimSpace(*dsnFlag) != "" {
		dsn = strings.TrimSpace(*dsnFlag)
	}

	addr := ":8080"
	if envPort := strings.TrimSpace(os.Getenv("PORT")); envPort != "" {
		if _, err := strconv.Atoi(envPort); err == nil {
			addr = ":" + envPort
		} else {
			addr = envPort
		}
	}
	if envAddr := strings.TrimSpace(os.Getenv("FLOW_API_ADDR")); envAddr != "" {
		addr = envAddr
	}
	if strings.TrimSpace(*addrFlag) != "" {
		addr = strings.TrimSpace(*addrFlag)
	}

	logFilePath := strings.TrimSpace(*logFileFlag)
	if logFilePath == "" {
		logFilePath = strings.TrimSpace(os.Getenv("FLOW_API_LOG_FILE"))
	}

	dataDirFlagExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "data-dir" {
			dataDirFlagExplicit = true
		}
	})

	envDataDir := strings.TrimSpace(os.Getenv("FLOW_API_DATA_DIR"))
	var dataDir string
	if dataDirFlagExplicit {
		dataDir = strings.TrimSpace(*dataDirFlag)
		if dataDir == "" {
			return nil, fmt.Errorf("--data-dir cannot be empty (per-job workspace directory is mandatory)")
		}
	} else if envDataDir != "" {
		dataDir = envDataDir
	} else {
		dataDir = DefaultDataDir
	}

	absDataDir, absErr := cleanOperatorPath(dataDir)
	if absErr != nil {
		return nil, fmt.Errorf("invalid -data-dir %q: %w", dataDir, absErr)
	}
	if (dataDirFlagExplicit || envDataDir != "") && strings.TrimSpace(*printDDLFlag) == "" && *hashPasswordFlag == "" && !*genSSOKeysFlag {
		if mkErr := os.MkdirAll(absDataDir, 0750); mkErr != nil { // #nosec G703 -- operator-configured startup -data-dir validated by cleanOperatorPath
			return nil, fmt.Errorf("failed creating -data-dir %q: %w", absDataDir, mkErr)
		}
	}
	dataDir = absDataDir

	tablesConfigPath := strings.TrimSpace(*tablesConfigFlag)
	if tablesConfigPath == "" {
		tablesConfigPath = strings.TrimSpace(os.Getenv("FLOW_TABLES_CONFIG"))
	}
	if tablesConfigPath != "" {
		tblCfg, tblErr := flowcore.LoadTableConfigFile(tablesConfigPath)
		if tblErr != nil {
			return nil, fmt.Errorf("failed loading -tables-config %q: %w", tablesConfigPath, tblErr)
		}
		if err := ApplyTableConfig(tblCfg); err != nil {
			return nil, fmt.Errorf("invalid table config in %q: %w", tablesConfigPath, err)
		}
	}

	serviceName := strings.TrimSpace(*serviceNameFlag)
	if serviceName == "" {
		serviceName = "FlowAPI"
	}

	debug := *debugFlag
	if !debug {
		if envDebug := strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_DEBUG"))); envDebug == "true" || envDebug == "1" {
			debug = true
		}
	}

	strictFlagExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "strict-acl" {
			strictFlagExplicit = true
		}
	})
	strictACL := *strictACLFlag
	if !strictFlagExplicit {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_STRICT_ACL"))) {
		case "false", "0", "no", "off":
			strictACL = false
		case "true", "1", "yes", "on":
			strictACL = true
		}
	}

	bootstrapUser := strings.TrimSpace(os.Getenv("FLOW_API_BOOTSTRAP_USER"))
	if strings.TrimSpace(*bootstrapUserFlag) != "" {
		bootstrapUser = strings.TrimSpace(*bootstrapUserFlag)
	}

	bootstrapPass := os.Getenv("FLOW_API_BOOTSTRAP_PASS")
	if *bootstrapPassFlag != "" {
		bootstrapPass = *bootstrapPassFlag
	}

	bootstrapPerm := strings.TrimSpace(os.Getenv("FLOW_API_BOOTSTRAP_PERM"))
	if strings.TrimSpace(*bootstrapPermFlag) != "" {
		bootstrapPerm = strings.TrimSpace(*bootstrapPermFlag)
	}
	if bootstrapPerm == "" {
		bootstrapPerm = PermAll
	}

	tlsCertPath := strings.TrimSpace(*tlsCertFlag)
	if tlsCertPath == "" {
		tlsCertPath = strings.TrimSpace(os.Getenv("FLOW_API_TLS_CERT"))
	}
	tlsKeyPath := strings.TrimSpace(*tlsKeyFlag)
	if tlsKeyPath == "" {
		tlsKeyPath = strings.TrimSpace(os.Getenv("FLOW_API_TLS_KEY"))
	}
	if (tlsCertPath == "") != (tlsKeyPath == "") {
		return nil, fmt.Errorf("both -tls-cert (FLOW_API_TLS_CERT) and -tls-key (FLOW_API_TLS_KEY) must be provided together")
	}

	tlsClientCAPath := strings.TrimSpace(*tlsClientCAFlag)
	if tlsClientCAPath == "" {
		tlsClientCAPath = strings.TrimSpace(os.Getenv("FLOW_API_TLS_CLIENT_CA"))
	}

	tlsRequireExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tls-require-client-cert" {
			tlsRequireExplicit = true
		}
	})
	tlsRequireClientCert := *tlsRequireClientCertFlag
	if !tlsRequireExplicit {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_TLS_REQUIRE_CLIENT_CERT"))) {
		case "true", "1", "yes", "on":
			tlsRequireClientCert = true
		}
	}
	if tlsRequireClientCert && tlsClientCAPath == "" {
		return nil, fmt.Errorf("-tls-require-client-cert (FLOW_API_TLS_REQUIRE_CLIENT_CERT) requires -tls-client-ca (FLOW_API_TLS_CLIENT_CA)")
	}

	var tlsMinVersion uint16 = tls.VersionTLS12
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_TLS_MIN_VERSION"))) {
	case "", "1.2", "tls1.2", "tls12":
		tlsMinVersion = tls.VersionTLS12
	case "1.3", "tls1.3", "tls13":
		tlsMinVersion = tls.VersionTLS13
	default:
		return nil, fmt.Errorf("invalid FLOW_API_TLS_MIN_VERSION %q: expected 1.2 or 1.3", os.Getenv("FLOW_API_TLS_MIN_VERSION"))
	}

	tlsAllowedClientCNs := parseCSVList(os.Getenv("FLOW_API_TLS_ALLOWED_CLIENT_CNS"))
	tlsSSOAllowedCNs := parseCSVList(os.Getenv("FLOW_API_TLS_SSO_ALLOWED_CNS"))
	tlsSSOAllowedThumbprints := parseCSVList(os.Getenv("FLOW_API_TLS_SSO_ALLOWED_THUMBPRINTS"))
	tlsCRLPath := strings.TrimSpace(os.Getenv("FLOW_API_TLS_CRL_PATH"))
	tlsRevokedSerials := parseCSVList(os.Getenv("FLOW_API_TLS_REVOKED_SERIALS"))

	disableSwaggerExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "disable-swagger" {
			disableSwaggerExplicit = true
		}
	})
	disableSwagger := *disableSwaggerFlag
	if !disableSwaggerExplicit {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_DISABLE_SWAGGER"))) {
		case "true", "1", "yes", "on":
			disableSwagger = true
		}
	}

	loginRateLimit := 10
	if rawRL := strings.TrimSpace(os.Getenv("FLOW_API_LOGIN_RATE_LIMIT")); rawRL != "" {
		n, err := strconv.Atoi(rawRL)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid FLOW_API_LOGIN_RATE_LIMIT %q: expected non-negative integer", rawRL)
		}
		loginRateLimit = n
	}
	loginRateWindow := time.Minute
	if rawRW := strings.TrimSpace(os.Getenv("FLOW_API_LOGIN_RATE_WINDOW")); rawRW != "" {
		if dur, err := time.ParseDuration(rawRW); err == nil && dur > 0 {
			loginRateWindow = dur
		} else {
			return nil, fmt.Errorf("invalid FLOW_API_LOGIN_RATE_WINDOW %q: expected positive duration (e.g. 1m, 30s)", rawRW)
		}
	}
	disableAuthRateLimit := false
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FLOW_API_AUTH_RATE_LIMIT_DISABLED"))) {
	case "true", "1", "yes", "on":
		disableAuthRateLimit = true
	}

	jwtKeyID := strings.TrimSpace(os.Getenv("FLOW_JWT_KEY_ID"))
	if jwtKeyID == "" {
		jwtKeyID = strings.TrimSpace(os.Getenv("FLOW_API_JWT_KEY_ID"))
	}
	jwtSecret := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEY"))
	if jwtSecret == "" {
		if jwtKeyFile := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEY_FILE")); jwtKeyFile != "" {
			data, err := readOperatorFile(jwtKeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed reading FLOW_JWT_SIGNING_KEY_FILE %q: %w", jwtKeyFile, err)
			}
			jwtSecret = strings.TrimSpace(string(data))
		}
	}
	if jwtSecret == "" {
		jwtSecret = strings.TrimSpace(os.Getenv("FLOW_API_JWT_SECRET"))
	}
	if jwtSecret == "" {
		if jwtKeyFile := strings.TrimSpace(os.Getenv("FLOW_API_JWT_SECRET_FILE")); jwtKeyFile != "" {
			data, err := readOperatorFile(jwtKeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed reading FLOW_API_JWT_SECRET_FILE %q: %w", jwtKeyFile, err)
			}
			jwtSecret = strings.TrimSpace(string(data))
		}
	}
	var jwtSigningKeys map[string]string
	rawJWTKeysJSON := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEYS"))
	if rawJWTKeysJSON == "" {
		if jwtKeysFile := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEYS_FILE")); jwtKeysFile != "" {
			data, err := readOperatorFile(jwtKeysFile)
			if err != nil {
				return nil, fmt.Errorf("failed reading FLOW_JWT_SIGNING_KEYS_FILE %q: %w", jwtKeysFile, err)
			}
			rawJWTKeysJSON = strings.TrimSpace(string(data))
		}
	}
	if rawJWTKeysJSON != "" {
		parsed := make(map[string]string)
		if err := json.Unmarshal([]byte(rawJWTKeysJSON), &parsed); err != nil {
			return nil, fmt.Errorf("invalid FLOW_JWT_SIGNING_KEYS JSON: %w", err)
		}
		jwtSigningKeys = parsed
	}
	tokenTTL := time.Hour
	if rawTTL := strings.TrimSpace(os.Getenv("FLOW_API_TOKEN_TTL")); rawTTL != "" {
		if dur, err := time.ParseDuration(rawTTL); err == nil && dur > 0 {
			tokenTTL = dur
		} else if secs, err := strconv.Atoi(rawTTL); err == nil && secs > 0 {
			tokenTTL = time.Duration(secs) * time.Second
		} else {
			return nil, fmt.Errorf("invalid FLOW_API_TOKEN_TTL %q: expected positive duration (e.g. 1h, 30m)", rawTTL)
		}
	}

	ssoPubKey := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEY"))
	if ssoPubKey == "" {
		if ssoPubFile := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEY_FILE")); ssoPubFile != "" {
			data, err := readOperatorFile(ssoPubFile)
			if err != nil {
				return nil, fmt.Errorf("failed reading FLOW_UI_SSO_PUBLIC_KEY_FILE %q: %w", ssoPubFile, err)
			}
			ssoPubKey = strings.TrimSpace(string(data))
		}
	}

	var ssoPubKeys map[string]string
	rawKeysJSON := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEYS"))
	if rawKeysJSON == "" {
		if keysFile := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEYS_FILE")); keysFile != "" {
			data, err := readOperatorFile(keysFile)
			if err != nil {
				return nil, fmt.Errorf("failed reading FLOW_UI_SSO_PUBLIC_KEYS_FILE %q: %w", keysFile, err)
			}
			rawKeysJSON = strings.TrimSpace(string(data))
		}
	}
	if rawKeysJSON != "" {
		parsed := make(map[string]string)
		if err := json.Unmarshal([]byte(rawKeysJSON), &parsed); err != nil {
			return nil, fmt.Errorf("invalid FLOW_UI_SSO_PUBLIC_KEYS JSON: %w", err)
		}
		ssoPubKeys = parsed
	}

	key := resolveKey(*secureKeyFlag, *keyFileFlag)
	if strings.TrimSpace(*printDDLFlag) == "" && *hashPasswordFlag == "" && !*genSSOKeysFlag {
		ensureDotnetRuntimeEnv(dataDir)
	}

	return &ServerConfig{
		ConnectionString:         dsn,
		ListenAddr:               addr,
		DefaultSecureKey:         key,
		KeyFilePath:              strings.TrimSpace(*keyFileFlag),
		EnvFilePath:              envFilePath,
		LogFilePath:              logFilePath,
		DataDir:                  dataDir,
		TablesConfigPath:         tablesConfigPath,
		PrintDDLDialect:          strings.TrimSpace(*printDDLFlag),
		ServiceName:              serviceName,
		Debug:                    debug,
		StrictACL:                strictACL,
		DisableStrictACL:         !strictACL,
		BootstrapUser:            bootstrapUser,
		BootstrapPass:            bootstrapPass,
		BootstrapPerm:            bootstrapPerm,
		HashPassword:             *hashPasswordFlag,
		GenSSOKeys:               *genSSOKeysFlag,
		TLSCertPath:              tlsCertPath,
		TLSKeyPath:               tlsKeyPath,
		TLSClientCAPath:          tlsClientCAPath,
		TLSRequireClientCert:     tlsRequireClientCert,
		TLSMinVersion:            tlsMinVersion,
		TLSAllowedClientCNs:      tlsAllowedClientCNs,
		TLSSSOAllowedCNs:         tlsSSOAllowedCNs,
		TLSSSOAllowedThumbprints: tlsSSOAllowedThumbprints,
		TLSCRLPath:               tlsCRLPath,
		TLSRevokedSerials:        tlsRevokedSerials,
		JWTSecret:                jwtSecret,
		JWTKeyID:                 jwtKeyID,
		JWTSigningKeys:           jwtSigningKeys,
		TokenTTL:                 tokenTTL,
		SSOPublicKey:             ssoPubKey,
		SSOPublicKeys:            ssoPubKeys,
		DisableSwagger:           disableSwagger,
		LoginRateLimit:           loginRateLimit,
		LoginRateWindow:          loginRateWindow,
		DisableAuthRateLimit:     disableAuthRateLimit,
	}, nil
}

func cleanOperatorPath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("invalid or empty file path")
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", err
	}
	return filepath.Clean(absPath), nil
}

func readOperatorFile(rawPath string) ([]byte, error) {
	absPath, err := cleanOperatorPath(rawPath)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(absPath))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(absPath))
}

// loadEnvFile parses a KEY=VALUE configuration file (supporting '#', ';' comments,
// optional 'export ' prefixes, and single/double quotes while preserving literal
// backslashes for Windows paths and DOMAIN\user identities) and populates unset
// environment variables.
func loadEnvFile(path string) error {
	data, err := readOperatorFile(path)
	if err != nil {
		return err
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eqIdx := strings.IndexByte(line, '=')
		if eqIdx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eqIdx])
		val := strings.TrimSpace(line[eqIdx+1:])
		if key == "" {
			continue
		}
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		} else if hashIdx := strings.Index(val, " #"); hashIdx >= 0 {
			val = strings.TrimSpace(val[:hashIdx])
		}
		if strings.TrimSpace(os.Getenv(key)) == "" {
			_ = os.Setenv(key, val)
		}
	}
	return nil
}

func resolveKey(cliKey, keyFilePath string) string {
	if strings.TrimSpace(cliKey) != "" {
		return strings.TrimSpace(cliKey)
	}
	if strings.TrimSpace(keyFilePath) != "" {
		if data, err := readSafeLocalFile(keyFilePath); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	if envKey := strings.TrimSpace(os.Getenv("FLOW_SECURE_KEY")); envKey != "" {
		return envKey
	}
	if envKey := strings.TrimSpace(os.Getenv("SECURE_KEY")); envKey != "" {
		return envKey
	}
	return ""
}

const safeLocalPathAlphabet = " !\"#$%&'()*+,-./0123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz{|}~"

func sanitizeRelativeLocalPath(rel string) (string, bool) {
	if rel == "" || rel == "." || strings.Contains(rel, "..") || !filepath.IsLocal(rel) {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(rel))
	for i := 0; i < len(rel); i++ {
		idx := strings.IndexByte(safeLocalPathAlphabet, rel[i])
		if idx < 0 {
			return "", false
		}
		b.WriteByte(safeLocalPathAlphabet[idx])
	}
	return b.String(), true
}

func allowedLocalBaseDirs() []string {
	var dirs []string
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil {
			dirs = append(dirs, filepath.Clean(abs))
		}
	}
	if tmp := os.TempDir(); tmp != "" {
		if abs, err := filepath.Abs(tmp); err == nil {
			dirs = append(dirs, filepath.Clean(abs))
		}
	}
	return dirs
}

func resolveSafeLocalRootAndRel(rawPath string) (string, string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) || strings.Contains(trimmed, "..") {
		return "", "", fmt.Errorf("invalid or unsafe file path")
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", "", err
	}
	for _, baseDir := range allowedLocalBaseDirs() {
		rel, relErr := filepath.Rel(baseDir, absPath)
		if relErr != nil {
			continue
		}
		if cleanRel, ok := sanitizeRelativeLocalPath(rel); ok {
			safePath := filepath.Join(baseDir, cleanRel)
			if !strings.Contains(safePath, "..") && strings.HasPrefix(safePath, baseDir) {
				return baseDir, cleanRel, nil
			}
		}
	}
	return "", "", fmt.Errorf("file path %q is outside permitted directories", rawPath)
}

func resolveSafeLocalPath(rawPath string) (string, error) {
	baseDir, cleanRel, err := resolveSafeLocalRootAndRel(rawPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(baseDir, cleanRel), nil
}

func readSafeLocalFile(rawPath string) ([]byte, error) {
	baseDir, cleanRel, err := resolveSafeLocalRootAndRel(rawPath)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(cleanRel)
}

func writeSafeLocalFile(rawPath string, data []byte, perm os.FileMode) error {
	baseDir, cleanRel, err := resolveSafeLocalRootAndRel(rawPath)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.WriteFile(cleanRel, data, perm)
}

// JobWorkspace represents an isolated per-job directory under -data-dir:
// <data-dir>/<sanitized_user_login>/<pid>-<run_id>.
type JobWorkspace struct {
	RootDir string
	UserDir string
	Dir     string
	RunID   string
}

// sanitizeUserDirName converts a user login (e.g. "RSYSLAB\\SVC_FLOW_API",
// "U00001@RSYSLAB.COM", "admin") into a safe single path segment.
func sanitizeUserDirName(userLogin string) string {
	trimmed := strings.TrimSpace(strings.ToLower(userLogin))
	if trimmed == "" {
		return "anonymous"
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastUnderscore := false
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			b.WriteByte(ch)
			lastUnderscore = false
		} else if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	cleaned := strings.Trim(b.String(), "_-")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "anonymous"
	}
	if len(cleaned) > 64 {
		cleaned = cleaned[:64]
	}
	return cleaned
}

// NewJobWorkspace creates <data-dir>/<user_login>/<pid>-<run_id> for the duration of a job.
func NewJobWorkspace(dataDir, userLogin, runID string) (*JobWorkspace, error) {
	trimmedRoot := strings.TrimSpace(dataDir)
	if trimmedRoot == "" {
		return nil, nil
	}
	absRoot, err := filepath.Abs(trimmedRoot)
	if err != nil {
		return nil, fmt.Errorf("failed resolving data-dir %q: %w", dataDir, err)
	}
	absRoot = filepath.Clean(absRoot)

	safeUser := sanitizeUserDirName(userLogin)
	safeRunID := sanitizeUserDirName(runID)
	if safeRunID == "" || safeRunID == "anonymous" {
		safeRunID = generateID("run")
	}
	userDir := filepath.Join(absRoot, safeUser)
	jobDir := filepath.Join(userDir, fmt.Sprintf("%d-%s", os.Getpid(), safeRunID))

	if err := os.MkdirAll(jobDir, 0750); err != nil {
		return nil, fmt.Errorf("failed creating job workspace %q: %w", jobDir, err)
	}
	return &JobWorkspace{
		RootDir: absRoot,
		UserDir: userDir,
		Dir:     jobDir,
		RunID:   runID,
	}, nil
}

// ResolvePath resolves rawPath strictly inside the job workspace directory.
func (w *JobWorkspace) ResolvePath(rawPath string) (string, error) {
	if w == nil || w.Dir == "" {
		return resolveSafeLocalPath(rawPath)
	}
	return flowcore.ResolveConfinedPath(w.Dir, rawPath)
}

// ReadFile reads a file strictly inside the job workspace directory.
func (w *JobWorkspace) ReadFile(rawPath string) ([]byte, error) {
	if w == nil || w.Dir == "" {
		return readSafeLocalFile(rawPath)
	}
	p, err := w.ResolvePath(rawPath)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(w.Dir, p)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(w.Dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(rel)
}

// WriteFile writes a file (creating subdirectories as needed) strictly inside the job workspace directory.
func (w *JobWorkspace) WriteFile(rawPath string, data []byte, perm os.FileMode) error {
	if w == nil || w.Dir == "" {
		return writeSafeLocalFile(rawPath, data, perm)
	}
	p, err := w.ResolvePath(rawPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(w.Dir, p)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(w.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if dir := filepath.Dir(rel); dir != "" && dir != "." {
		if mkErr := root.MkdirAll(dir, 0750); mkErr != nil {
			return mkErr
		}
	}
	return root.WriteFile(rel, data, perm)
}

// Cleanup removes the per-job workspace directory when the job finishes.
func (w *JobWorkspace) Cleanup() {
	if w == nil || w.Dir == "" {
		return
	}
	_ = os.RemoveAll(w.Dir)
}
