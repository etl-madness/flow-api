package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	cfg, err := LoadStartupConfig(os.Args[1:])
	if err != nil {
		log.Fatalf("[FlowAPI] configuration error: %v", err)
	}

	if cfg.HashPassword != "" {
		hash, err := HashPasswordBcrypt(cfg.HashPassword)
		if err != nil {
			log.Fatalf("[FlowAPI] failed hashing password: %v", err)
		}
		fmt.Println(hash)
		return
	}

	if cfg.GenSSOKeys {
		privPEM, pubPEM, err := GenerateSSOKeyPairPEM()
		if err != nil {
			log.Fatalf("[FlowAPI] failed generating SSO keypair: %v", err)
		}
		privB64 := base64.StdEncoding.EncodeToString([]byte(privPEM))
		pubB64 := base64.StdEncoding.EncodeToString([]byte(pubPEM))
		suggestedKID := fmt.Sprintf("flowui-%s", time.Now().UTC().Format("20060102"))
		fmt.Printf("# FlowUI <-> FlowAPI Asymmetric SSO Assertion Keypair (ECDSA P-256 / ES256)\n\n")
		fmt.Printf("# 1. Configure on FlowUI:\nFLOW_UI_SSO_KEY_ID=%s\nFLOW_UI_SSO_PRIVATE_KEY=%s\n\n", suggestedKID, privB64)
		fmt.Printf("# 2. Configure on FlowAPI (single-key or multi-key rotation JSON):\nFLOW_UI_SSO_PUBLIC_KEY=%s\n# Or for zero-downtime key rotation / per-UI-node keys:\n# FLOW_UI_SSO_PUBLIC_KEYS='{\"%s\":\"%s\"}'\n\n", pubB64, suggestedKID, pubB64)
		fmt.Printf("# --- Raw PEM Files (if using FLOW_UI_SSO_PRIVATE_KEY_FILE / FLOW_UI_SSO_PUBLIC_KEY_FILE) ---\n%s\n%s", privPEM, pubPEM)
		return
	}

	if cfg.PrintDDLDialect != "" {
		ddl, err := ActiveTableConfig.RenderDDL(cfg.PrintDDLDialect)
		if err != nil {
			log.Fatalf("[FlowAPI] failed generating DDL for %q: %v", cfg.PrintDDLDialect, err)
		}
		tmplDDL, err := RenderTemplateDDL(cfg.PrintDDLDialect)
		if err != nil {
			log.Fatalf("[FlowAPI] failed generating template DDL for %q: %v", cfg.PrintDDLDialect, err)
		}
		tokDDL, err := RenderTokenStateDDL(cfg.PrintDDLDialect)
		if err != nil {
			log.Fatalf("[FlowAPI] failed generating token state DDL for %q: %v", cfg.PrintDDLDialect, err)
		}
		fmt.Print(ddl)
		fmt.Print(tmplDDL)
		fmt.Print(tokDDL)
		return
	}

	logFile, err := configureLogOutput(cfg.LogFilePath)
	if err != nil {
		log.Fatalf("[FlowAPI] failed opening log file %q: %v", sanitizeLogString(cfg.LogFilePath), err)
	}
	if logFile != nil {
		defer logFile.Close()
	}

	handled, err := maybeRunOSService(cfg)
	if err != nil {
		log.Fatalf("[FlowAPI] OS service error: %v", err)
	}
	if handled {
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runAPIServer(ctx, cfg, nil); err != nil {
		log.Fatalf("[FlowAPI] %v", err)
	}
}

func sanitizeLogString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func configureLogOutput(logFilePath string) (*os.File, error) {
	if strings.TrimSpace(logFilePath) == "" {
		return nil, nil
	}
	absPath, err := cleanOperatorPath(logFilePath)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(absPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0750); err != nil { // #nosec G703 -- operator-configured log directory validated by cleanOperatorPath
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(filepath.Base(absPath), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	log.SetOutput(f)
	return f, nil
}

func ensureServerDataDir(dataDir string) (string, error) {
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		return "", errors.New("FLOW_API_DATA_DIR / --data-dir is mandatory and cannot be empty")
	}
	absDataDir, err := cleanOperatorPath(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid data-dir %q: %w", dataDir, err)
	}
	if err := os.MkdirAll(absDataDir, 0750); err != nil { // #nosec G703 -- validated operator/default data-dir path
		return "", fmt.Errorf("failed creating mandatory data-dir %q: %w", absDataDir, err)
	}
	return absDataDir, nil
}

func runAPIServer(ctx context.Context, cfg *ServerConfig, onReady func()) error {
	ensuredDataDir, err := ensureServerDataDir(cfg.DataDir)
	if err != nil {
		return err
	}
	cfg.DataDir = ensuredDataDir

	db, dialect, err := OpenDatabase(cfg.ConnectionString)
	if err != nil {
		return fmt.Errorf("failed to connect to startup database (%s): %w", RedactDSN(cfg.ConnectionString), err)
	}
	defer db.Close()

	srv := NewAPIServer(cfg, db, dialect)

	if cfg.BootstrapUser != "" {
		if cfg.BootstrapPass == "" {
			return errors.New("-bootstrap-pass (or FLOW_API_BOOTSTRAP_PASS) is required when -bootstrap-user is specified")
		}
		u, err := srv.UpsertAPIUser(ctx, cfg.BootstrapUser, cfg.BootstrapPass, cfg.BootstrapPerm, "Initial bootstrap administrator account", true)
		if err != nil {
			return fmt.Errorf("failed bootstrapping initial user %q: %w", cfg.BootstrapUser, err)
		}
		log.Printf("[FlowAPI] bootstrapped API user %q with permission=%q in %s", u.Username, u.Permission, resolveTableName(dialect, TableAPIUsers))
		srv.logAPIEvent(ctx, APIAuditEvent{
			EventType:    "user.bootstrap",
			HTTPMethod:   "SYSTEM",
			Path:         "/api/v1/users",
			ArtifactType: "user",
			ArtifactName: u.Username,
			AuthUser:     "system",
			StatusCode:   http.StatusCreated,
			Status:       "SUCCESS",
			DetailsJSON:  fmt.Sprintf(`{"username":%q,"permission":%q}`, u.Username, u.Permission),
		})
	}

	tlsCfg, err := buildServerTLSConfig(cfg)
	if err != nil {
		return fmt.Errorf("TLS configuration error: %w", err)
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("HTTP listen error on %s: %w", cfg.ListenAddr, err)
	}
	scheme := "http"
	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
		scheme = "https"
	}

	// Log API startup event (best-effort if table already exists)
	srv.logAPIEvent(ctx, APIAuditEvent{
		EventType:   "system.startup",
		HTTPMethod:  "SYSTEM",
		Path:        "/",
		StatusCode:  http.StatusOK,
		Status:      "SUCCESS",
		DetailsJSON: fmt.Sprintf(`{"addr":%q,"scheme":%q,"mtls":%t,"dialect":%q,"default_schema":%q}`, ln.Addr().String(), scheme, cfg.TLSClientCAPath != "", dialect, DefaultSchema),
	})

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 15 * time.Second,
	}

	serveErrCh := make(chan error, 1)
	go func() {
		safeListenAddr := sanitizeLogString(cfg.ListenAddr)
		log.Printf("[FlowAPI] listening on %s (%s, dialect=%s, defaultSchema=%q, swagger=%s://localhost%s/swagger/)", safeListenAddr, scheme, dialect, DefaultSchema, scheme, safeListenAddr)
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- fmt.Errorf("HTTP server error: %w", err)
			return
		}
		serveErrCh <- nil
	}()

	if onReady != nil {
		onReady()
	}

	select {
	case err := <-serveErrCh:
		return err
	case <-ctx.Done():
	}

	log.Printf("[FlowAPI] shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	srv.logAPIEvent(shutdownCtx, APIAuditEvent{
		EventType:   "system.shutdown",
		HTTPMethod:  "SYSTEM",
		Path:        "/",
		StatusCode:  http.StatusOK,
		Status:      "SUCCESS",
		DetailsJSON: `{"reason":"graceful_shutdown"}`,
	})

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("[FlowAPI] graceful shutdown error: %v", err)
	}
	return <-serveErrCh
}

func buildServerTLSConfig(cfg *ServerConfig) (*tls.Config, error) {
	if cfg == nil || (strings.TrimSpace(cfg.TLSCertPath) == "" && strings.TrimSpace(cfg.TLSKeyPath) == "") {
		return nil, nil
	}
	certPEM, err := readOperatorFile(cfg.TLSCertPath)
	if err != nil {
		return nil, fmt.Errorf("failed reading TLS cert %q: %w", cfg.TLSCertPath, err)
	}
	keyPEM, err := readOperatorFile(cfg.TLSKeyPath)
	if err != nil {
		return nil, fmt.Errorf("failed reading TLS key %q: %w", cfg.TLSKeyPath, err)
	}
	keyPair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid TLS certificate/key pair: %w", err)
	}

	minVer := cfg.TLSMinVersion
	if minVer == 0 {
		minVer = tls.VersionTLS12
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{keyPair},
		MinVersion:   minVer,
	}

	if strings.TrimSpace(cfg.TLSClientCAPath) != "" {
		caPEM, err := readOperatorFile(cfg.TLSClientCAPath)
		if err != nil {
			return nil, fmt.Errorf("failed reading TLS client CA %q: %w", cfg.TLSClientCAPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no valid PEM certificates found in TLS client CA file %q", cfg.TLSClientCAPath)
		}
		tlsCfg.ClientCAs = pool
		if cfg.TLSRequireClientCert {
			tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
		verifier, err := buildClientCertVerifier(cfg)
		if err != nil {
			return nil, err
		}
		if verifier != nil {
			tlsCfg.VerifyPeerCertificate = verifier
		}
	}
	return tlsCfg, nil
}
