package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/etl-madness/flowcore"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/microsoft/go-mssqldb"
	_ "github.com/microsoft/go-mssqldb/azuread"
	"github.com/microsoft/go-mssqldb/integratedauth"
	"github.com/microsoft/go-mssqldb/msdsn"
	_ "github.com/sijms/go-ora/v2"
	_ "modernc.org/sqlite"
)

func init() {
	configureUnixKerberosSQLServerAuth()
}

func configureUnixKerberosSQLServerAuth() {
	flowcore.ConfigureUnixKerberosSQLServerAuth()
}

func getRegisteredAuthProvider(name string) (integratedauth.Provider, error) {
	return integratedauth.ProviderFunc(func(cfg msdsn.Config) (integratedauth.IntegratedAuthenticator, error) {
		clone := cfg
		clone.Parameters = make(map[string]string, len(cfg.Parameters)+1)
		for k, v := range cfg.Parameters {
			clone.Parameters[k] = v
		}
		clone.Parameters["authenticator"] = name
		return integratedauth.GetIntegratedAuthenticator(clone)
	}), nil
}

func normalizeKrb5Config(cfg *msdsn.Config) {
	flowcore.NormalizeKrb5Config(cfg)
}

func resolveKerberosPrincipalUser() string {
	return flowcore.ResolveKerberosPrincipalUser()
}

func qualifyKerberosServerSPN(spn, explicitRealm, explicitConf string) string {
	return flowcore.QualifyKerberosServerSPN(spn, explicitRealm, explicitConf)
}

func defaultRealmFromKrb5Conf(confPath string) string {
	return flowcore.DefaultRealmFromKrb5Conf(confPath)
}

func isOnPremADIntegratedDSN(dsn string) bool {
	lower := strings.ToLower(dsn)
	if !strings.Contains(lower, "activedirectoryintegrated") {
		return false
	}
	return !strings.Contains(lower, ".database.windows.net") && !strings.Contains(lower, ".Synapse.sql.azuresynapse.net")
}

func stripADIntegratedParams(dsn string) string {
	// For ADO-style connection strings (Data Source=...;Authentication=ActiveDirectoryIntegrated;...),
	// remove Authentication=ActiveDirectoryIntegrated and fedauth=ActiveDirectoryIntegrated so go-mssqldb uses SSPI/Kerberos.
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(dsn)), "sqlserver://") {
		parts := strings.Split(dsn, ";")
		kept := make([]string, 0, len(parts))
		for _, p := range parts {
			kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
			if len(kv) == 2 {
				k := strings.ToLower(strings.TrimSpace(kv[0]))
				v := strings.ToLower(strings.TrimSpace(kv[1]))
				if (k == "authentication" || k == "fedauth") && v == "activedirectoryintegrated" {
					continue
				}
			}
			if strings.TrimSpace(p) != "" {
				kept = append(kept, p)
			}
		}
		return strings.Join(kept, ";")
	}
	return dsn
}

// ParseDSN extracts the sql.Open driver name, canonical dialect type, and clean DSN
// from any go-flow connection string format (including sql://driver@dsn, db://driver@dsn,
// Azure AD fedauth=, postgres://, mysql://, oracle://, sqlserver://, and sqlite files).
func ParseDSN(rawDSN string) (sqlDriver string, dialect string, cleanDSN string) {
	return ParseDSNWithDriver(rawDSN, "")
}

// ParseDSNWithDriver extracts the sql.Open driver name, canonical dialect type, and clean DSN,
// using explicitDriverHint when no scheme prefix is embedded in rawDSN.
func ParseDSNWithDriver(rawDSN, explicitDriverHint string) (sqlDriver string, dialect string, cleanDSN string) {
	dsn := strings.TrimSpace(rawDSN)
	driverHint := strings.ToLower(strings.TrimSpace(explicitDriverHint))

	if strings.HasPrefix(dsn, "sql://") || strings.HasPrefix(dsn, "db://") {
		stripped := strings.TrimPrefix(strings.TrimPrefix(dsn, "sql://"), "db://")
		parts := strings.SplitN(stripped, "@", 2)
		if len(parts) == 2 {
			driverHint = strings.ToLower(strings.TrimSpace(parts[0]))
			dsn = parts[1]
		}
	}

	if driverHint == "" {
		driverHint = detectDriverFromDSN(dsn)
	}

	switch strings.ToLower(driverHint) {
	case "azuresql", "azuread":
		if isOnPremADIntegratedDSN(dsn) {
			return "sqlserver", "sqlserver", stripADIntegratedParams(dsn)
		}
		return "azuresql", "sqlserver", dsn
	case "sqlserver", "mssql":
		if isOnPremADIntegratedDSN(dsn) {
			return "sqlserver", "sqlserver", stripADIntegratedParams(dsn)
		}
		if strings.Contains(strings.ToLower(dsn), "fedauth=") || strings.Contains(strings.ToLower(dsn), "activedirectory") {
			return "azuresql", "sqlserver", dsn
		}
		return "sqlserver", "sqlserver", dsn
	case "postgres", "postgresql", "pq", "pgx":
		return "postgres", "postgres", dsn
	case "mysql", "mariadb":
		clean := strings.TrimPrefix(dsn, "mysql://")
		return "mysql", "mysql", clean
	case "sqlite", "sqlite3":
		clean := strings.TrimPrefix(strings.TrimPrefix(dsn, "sqlite://"), "sqlite3://")
		return "sqlite", "sqlite", clean
	case "oracle", "ora", "godror":
		return "oracle", "oracle", dsn
	default:
		return driverHint, driverHint, dsn
	}
}

func detectDriverFromDSN(dsn string) string {
	lowerDSN := strings.ToLower(strings.TrimSpace(dsn))
	switch {
	case isOnPremADIntegratedDSN(dsn):
		return "sqlserver"
	case strings.Contains(lowerDSN, "fedauth=") || strings.Contains(lowerDSN, "activedirectory"):
		return "azuresql"
	case strings.HasPrefix(lowerDSN, "postgres://"), strings.HasPrefix(lowerDSN, "postgresql://"), strings.Contains(lowerDSN, "dbname="):
		return "postgres"
	case strings.HasPrefix(lowerDSN, "sqlserver://"), strings.Contains(lowerDSN, "server="):
		return "sqlserver"
	case strings.Contains(lowerDSN, "@tcp("), strings.HasPrefix(lowerDSN, "mysql://"):
		return "mysql"
	case lowerDSN == ":memory:",
		strings.HasPrefix(lowerDSN, "sqlite://"),
		strings.HasPrefix(lowerDSN, "sqlite3://"),
		strings.HasPrefix(lowerDSN, "file:"),
		strings.HasSuffix(lowerDSN, ".db"),
		strings.HasSuffix(lowerDSN, ".sqlite"),
		strings.HasSuffix(lowerDSN, ".sqlite3"):
		return "sqlite"
	case strings.HasPrefix(lowerDSN, "oracle://"):
		return "oracle"
	default:
		return "sqlserver"
	}
}

// RedactDSN masks any password in a database connection string for safe logging.
func RedactDSN(rawDSN string) string {
	return redactNodeOutput(rawDSN)
}

// OpenDatabase opens a database connection using any supported go-flow DSN format.
func OpenDatabase(rawDSN string) (*sql.DB, string, error) {
	return OpenDatabaseWithDriver(rawDSN, "")
}

// OpenDatabaseWithDriver opens a database connection using any supported go-flow DSN format and optional driver hint.
func OpenDatabaseWithDriver(rawDSN, driverHint string) (*sql.DB, string, error) {
	sqlDriver, dialect, cleanDSN := ParseDSNWithDriver(rawDSN, driverHint)
	db, err := sql.Open(sqlDriver, cleanDSN)
	if err != nil {
		return nil, "", fmt.Errorf("failed opening %s database: %w", sqlDriver, err)
	}
	return db, dialect, nil
}

// Placeholder returns the dialect-specific positional parameter placeholder (1-indexed).
func Placeholder(dialect string, index int) string {
	switch strings.ToLower(dialect) {
	case "postgres":
		return fmt.Sprintf("$%d", index)
	case "sqlserver", "azuresql":
		return fmt.Sprintf("@p%d", index)
	case "oracle":
		return fmt.Sprintf(":%d", index)
	default:
		return "?"
	}
}

// buildSQL concatenates pre-validated SQL fragments, sanitized identifiers, and dialect placeholders.
func buildSQL(parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p)
	}
	return b.String()
}

// BuildInsertQuery constructs a dialect-aware parameterized INSERT statement.
func BuildInsertQuery(dialect, tableConst string, columns []string) string {
	table := resolveTableName(dialect, tableConst)
	placeholders := make([]string, len(columns))
	for i := range columns {
		placeholders[i] = Placeholder(dialect, i+1)
	}
	return fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s)",
		table,
		strings.Join(columns, ", "),
		strings.Join(placeholders, ", "),
	)
}

func defaultApplicationName() string {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return "go-flowAPI"
	}
	base := filepath.Base(exe)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	if name == "" {
		return "go-flowAPI"
	}
	return name
}

// FetchDatabaseSessionIdentity queries the active database connection for its SPID/PID,
// authenticated database user, and session application name across all 5 supported engines.
func FetchDatabaseSessionIdentity(ctx context.Context, querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, dialect string) (spid int64, dbUser string, appName string, err error) {
	spid, dbUser, appName, _, err = FetchDatabaseSessionIdentityWithServer(ctx, querier, dialect)
	return spid, dbUser, appName, err
}

func formatDBServerLabel(server, dbName string) string {
	server = strings.TrimSpace(server)
	dbName = strings.TrimSpace(dbName)
	switch {
	case server != "" && dbName != "":
		return server + "/" + dbName
	case server != "":
		return server
	default:
		return dbName
	}
}

// FetchDatabaseSessionIdentityWithServer queries the active database connection for its SPID/PID,
// authenticated database user, session application name, and database server/catalog label
// (e.g. "T15P/PROTO" or "sqlite:flow_api.db") across all 5 supported engines.
func FetchDatabaseSessionIdentityWithServer(ctx context.Context, querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, dialect string) (spid int64, dbUser string, appName string, dbServer string, err error) {
	defaultApp := defaultApplicationName()
	if querier == nil {
		return int64(os.Getpid()), "", defaultApp, "", nil
	}

	normDriver := strings.ToLower(strings.TrimSpace(dialect))
	querySession5 := func(query string) error {
		var pid sql.NullInt64
		var u, a, srv, dbn sql.NullString
		e := querier.QueryRowContext(ctx, query).Scan(&pid, &u, &a, &srv, &dbn)
		if e != nil {
			return e
		}
		spid = pid.Int64
		dbUser = strings.TrimSpace(u.String)
		appName = strings.TrimSpace(a.String)
		dbServer = formatDBServerLabel(srv.String, dbn.String)
		return nil
	}
	querySession3 := func(query string) error {
		var pid sql.NullInt64
		var u, a sql.NullString
		e := querier.QueryRowContext(ctx, query).Scan(&pid, &u, &a)
		spid = pid.Int64
		dbUser = strings.TrimSpace(u.String)
		appName = strings.TrimSpace(a.String)
		return e
	}

	switch {
	case strings.Contains(normDriver, "sqlserver") || strings.Contains(normDriver, "mssql") || strings.Contains(normDriver, "azuresql") || strings.Contains(normDriver, "azuread"):
		err = querySession5("SELECT CAST(@@SPID AS BIGINT), CAST(SYSTEM_USER AS NVARCHAR(256)), CAST(ISNULL(APP_NAME(), '') AS NVARCHAR(256)), CAST(COALESCE(CAST(SERVERPROPERTY('ServerName') AS NVARCHAR(256)), @@SERVERNAME, '') AS NVARCHAR(256)), CAST(ISNULL(DB_NAME(), '') AS NVARCHAR(256))")
		if err != nil {
			err = querySession3("SELECT CAST(@@SPID AS BIGINT), CAST(SYSTEM_USER AS NVARCHAR(256)), CAST(ISNULL(APP_NAME(), '') AS NVARCHAR(256))")
		}
	case strings.Contains(normDriver, "postgres") || strings.Contains(normDriver, "pq") || strings.Contains(normDriver, "pgx"):
		err = querySession5("SELECT CAST(pg_backend_pid() AS BIGINT), CAST(CURRENT_USER AS TEXT), COALESCE(current_setting('application_name', true), ''), COALESCE(host(inet_server_addr()), 'localhost'), COALESCE(current_database(), '')")
		if err != nil {
			err = querySession3("SELECT CAST(pg_backend_pid() AS BIGINT), CAST(CURRENT_USER AS TEXT), COALESCE(current_setting('application_name', true), '')")
		}
	case strings.Contains(normDriver, "mysql") || strings.Contains(normDriver, "mariadb"):
		err = querySession5("SELECT CAST(CONNECTION_ID() AS UNSIGNED), CURRENT_USER(), COALESCE(@@session.program_name, ''), COALESCE(@@hostname, ''), COALESCE(DATABASE(), '')")
		if err != nil {
			err = querySession5("SELECT CAST(CONNECTION_ID() AS UNSIGNED), CURRENT_USER(), '', COALESCE(@@hostname, ''), COALESCE(DATABASE(), '')")
		}
		if err != nil {
			err = querySession3("SELECT CAST(CONNECTION_ID() AS UNSIGNED), CURRENT_USER(), ''")
		}
	case strings.Contains(normDriver, "oracle") || strings.Contains(normDriver, "ora") || strings.Contains(normDriver, "godror"):
		err = querySession5("SELECT TO_NUMBER(SYS_CONTEXT('USERENV', 'SID')), SYS_CONTEXT('USERENV', 'SESSION_USER'), COALESCE(SYS_CONTEXT('USERENV', 'MODULE'), SYS_CONTEXT('USERENV', 'CLIENT_PROGRAM_NAME'), ''), COALESCE(SYS_CONTEXT('USERENV', 'SERVER_HOST'), ''), COALESCE(SYS_CONTEXT('USERENV', 'DB_NAME'), '') FROM DUAL")
		if err != nil {
			err = querySession3("SELECT TO_NUMBER(SYS_CONTEXT('USERENV', 'SID')), SYS_CONTEXT('USERENV', 'SESSION_USER'), COALESCE(SYS_CONTEXT('USERENV', 'MODULE'), SYS_CONTEXT('USERENV', 'CLIENT_PROGRAM_NAME'), '') FROM DUAL")
		}
	case strings.Contains(normDriver, "sqlite"):
		userName, _ := runtimeIdentity()
		if userName == "" {
			userName = "sqlite"
		}
		srv := "sqlite"
		var seq sql.NullInt64
		var name, file sql.NullString
		if pErr := querier.QueryRowContext(ctx, "PRAGMA database_list").Scan(&seq, &name, &file); pErr == nil {
			f := strings.TrimSpace(file.String)
			if f != "" {
				if idx := strings.LastIndexAny(f, `/\`); idx >= 0 && idx+1 < len(f) {
					f = f[idx+1:]
				}
				srv = "sqlite:" + f
			}
		}
		return int64(os.Getpid()), userName, defaultApp, srv, nil
	default:
		userName, _ := runtimeIdentity()
		return int64(os.Getpid()), userName, defaultApp, "", nil
	}

	if appName == "" {
		appName = defaultApp
	}
	if spid == 0 {
		spid = int64(os.Getpid())
	}
	return spid, dbUser, appName, dbServer, err
}
