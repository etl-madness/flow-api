# Release Notes — `FlowAPI` (`v1.6.0`)

## Release Notes (`v1.6.0`) — `flowcore` Rebrand, Zero-Trust AD/mTLS Architecture & Security Hardening

### Added & Updated
- **`FlowAPI` & `flowcore` Rebrand (`go.mod`, `product_version.json`, packaging)**:
  - Rebranded from `go-flowAPI` (`github.com/etl-madness/flow`) to **`FlowAPI`** built on `github.com/etl-madness/flowcore v1.6.1`, aligning binaries, service configs, man pages, and `aud="FlowAPI"` SSO assertion tokens.
- **Zero-Trust Active Directory, Signed `ES256`/`Ed25519` SSO & Multi-Key (`kid`) Rotation (`auth_tokens.go`, `ad_auth.go`, `config.go`, `main.go`)**:
  - Strictly rejects unverified Windows identity headers (`X-Flow-Windows-User`, `X-Flow-Windows-Groups`, and `Basic <user>:__WINDOWS_INTEGRATED__`) even over loopback.
  - Added `/api/v1/auth/login`, `/api/v1/auth/sso-exchange`, `/api/v1/auth/me`, and `/api/v1/auth/logout` with short-lived `HS256` Bearer JWTs and authoritative API-side AD credential + nested group resolution (`gokrb5/v8` Kerberos `AS-REQ` + GSSAPI `ldapsearch` on Unix, Win32 SSPI/Authz on Windows).
  - Added multi-key `kid` SSO public key ring support (`FLOW_UI_SSO_PUBLIC_KEYS` / `FLOW_UI_SSO_PUBLIC_KEYS_FILE`) alongside single-key `FLOW_UI_SSO_PUBLIC_KEY` for zero-downtime key rotation and per-`FlowUI`-node signing keys, and updated `FlowAPI -gen-sso-keys` to emit a suggested `FLOW_UI_SSO_KEY_ID`.
- **Mutual TLS (`mTLS`) Hardening, Revocation & Audit Metadata (`tls_security.go`, `main.go`, `ad_auth.go`)**:
  - Added native HTTPS & mTLS (`FLOW_API_TLS_CERT`, `FLOW_API_TLS_KEY`, `FLOW_API_TLS_CLIENT_CA`, `FLOW_API_TLS_REQUIRE_CLIENT_CERT`, `FLOW_API_TLS_MIN_VERSION`).
  - Added mTLS client certificate allowlisting (`FLOW_API_TLS_SSO_ALLOWED_CNS`, `FLOW_API_TLS_SSO_ALLOWED_THUMBPRINTS`, `FLOW_API_TLS_ALLOWED_CLIENT_CNS`) and certificate revocation enforcement via auto-reloading X.509 CRLs (`FLOW_API_TLS_CRL_PATH`) and static hex serial denylists (`FLOW_API_TLS_REVOKED_SERIALS`).
  - Recorded verified mTLS client leaf certificate metadata (`client_cert_cn`, `client_cert_subject`, `client_cert_serial`, `client_cert_sha256`) in `flow_api_events.details_json`.
- **Auth Rate Limiting, HSTS & Swagger Production Toggle (`ratelimit.go`, `handlers.go`, `config.go`)**:
  - Added per-IP and per-username sliding-window rate limiting on `/api/v1/auth/login` and `/api/v1/auth/sso-exchange` (`FLOW_API_LOGIN_RATE_LIMIT`, `FLOW_API_LOGIN_RATE_WINDOW`, default `10/1m`), returning `429 Too Many Requests` + `Retry-After` and auditing `auth.rate_limited`.
  - Emitted `Strict-Transport-Security: max-age=31536000; includeSubDomains` automatically on TLS responses.
  - Added `FLOW_API_DISABLE_SWAGGER` / `-disable-swagger` to disable unauthenticated `/swagger`, `/docs`, and `/api/v1/openapi.json` routes in production (`404`).
- **Persistent JWT Revocation & SSO JTI Replay State (`token_store.go`, `tables.go`, `SCHEMA.md`, `docker/init/*`)**:
  - Added the 15th metadata table `flow_api_token_state` (`TableTokenState`, generated via `FlowAPI -print-ddl <dialect>`) across SQL Server, PostgreSQL, MySQL, SQLite, and Oracle so JWT logouts and SSO `jti` replay blocks persist across restarts and synchronize across multi-replica `FlowAPI` instances, with fail-closed in-memory eviction.
- **Documentation, Packaging & Tests**:
  - Added threat-model checklists in `docs/AUTHENTICATION_ARCHITECTURE.md`, FreeBSD `ui1`/`api1` mTLS & Kerberos guide (`docs/freebsd_flowui_go_flowapi_authentication_setup.md`), Windows Enterprise CA certificate & browser mTLS tutorial (`docs/windows_ca_ssl_certificates_for_freebsd_tutorial.md`), updated `SCHEMA.md`, `flow-api.env`, `flow-api.env(5)`, and `Install-FlowAPIService.ps1`, and added `security_hardening_test.go`.

### Fixed
- Fixed `TestMultipartUploadAndEncryptionCRUD` multipart filename after the `flowcore` package rename (`uploaded_flow.xml`), and sanitized unit tests and documentation to use generic `EXAMPLE` / `example.com` hosts.

---

## Release Notes (`v1.5.6`) — Windows Proxy Source Allowlisting

- Removed the `FLOW_WINDOWS_PROXY_SECRET` requirement. Forwarded Windows identity headers are now trusted only from loopback or sources explicitly allowed by `FLOW_AUTO_HOST_ALLOWED_HOSTS` / `FLOW_AUTO_HOST_ALLOWED_IPS`; remote proxy deployments should configure the proxy source CIDR, IP, or FQDN instead of a shared header secret.

## Release Notes (`v1.5.4`) — Mandatory `FLOW_API_DATA_DIR`, Per-Job C# `.NET` Isolation & XSD `http`/`https` Compatibility (`flow v1.5.4`)

### Added & Updated
- **Mandatory Per-Job Workspace Root (`FLOW_API_DATA_DIR` / `--data-dir`, `config.go`, `main.go`)**:
  - `FLOW_API_DATA_DIR` is now mandatory and defaults to `/var/lib/flow-api/jobs`, with `--data-dir` (or `-data-dir`) acting as the command-line location override (rejecting explicit empty `--data-dir=""`).
  - Verified and created automatically on server startup and in OS package install hooks (`.deb`, `.rpm`, Arch, FreeBSD, OpenBSD, macOS `launchd`, Windows SCM, and Docker).
- **Per-Job C# (`<script language="csx">`) `.NET` & NuGet Isolation (`dotnet_env.go`, `Dockerfile`, `docker-entrypoint.sh`, `packaging/services/*`)**:
  - Paired with `github.com/etl-madness/flow v1.5.4` so `DOTNET_CLI_HOME`, `HOME`/`USERPROFILE`, and `NUGET_PACKAGES` default to each job's temporary `<FLOW_API_DATA_DIR>/<user_login>/<pid>-<run_id>/.dotnet_home` directory and are deleted automatically when the job finishes (with optional `NUGET_PACKAGES` override in `flow-api.env` for shared NuGet caching), resolving `Access to the path '/.dotnet' is denied` on Linux/BSD services (`ProtectHome=true`) and non-root containers.
  - Updated `Dockerfile` to install `dotnet-script` system-wide under `/opt/dotnet-tools` (`a+rX`) instead of `/root/.dotnet/tools`, and updated `systemd`, OpenRC, SysVinit, FreeBSD `rc.d`, OpenBSD `rc.d`, `launchd`, and `Install-FlowAPIService.ps1` with non-interactive `.NET` defaults (`DOTNET_SKIP_FIRST_TIME_EXPERIENCE=1`, `DOTNET_NOLOGO=1`, `DOTNET_CLI_TELEMETRY_OPTOUT=1`) and tool `PATH` entries.
- **XSD `http://` & `https://` `XMLSchema-instance` Support (`xsd/pipeline.xsd`, `xsd/options.xsd`, `v150_pipeline_test.go`)**:
  - Added `<xs:anyAttribute namespace="https://www.w3.org/2001/XMLSchema-instance" processContents="skip" />` to `<pipeline>` in `xsd/pipeline.xsd` and `<flow_cli_options>` in `xsd/options.xsd` so XML artifacts validate cleanly with either `http://` or `https://` for `xmlns:xsi` and `xsi:noNamespaceSchemaLocation`.
- **Documentation & Tests**: Updated `packaging/README.md`, `FlowAPI(1)`, `flow-api.env(5)`, `flow-api.texi`, `DOCKER.md`, `README.md`, `docs/API_ENDPOINTS_REFERENCE.md`, `docs/FREEBSD_API_AD_INTEGRATION_GUIDE.md`, `datadir_test.go`, `dotnet_env_test.go`, and `v150_pipeline_test.go`.

---

## Release Notes (`v1.5.3`) — Kafka Read Options (`flow v1.5.3`) & Windows MSI Packaging

### Added & Updated
- Upgraded `github.com/etl-madness/flow` to `v1.5.3` (`go.mod`, `product_version.json`), adding `<kafka operation="read">` support across `/api/v1/validate`, `/api/v1/execute`, and `/api/v1/execute/stream` for:
  - **Non-Committing Reads (`commit_offsets="false"`)**: Optional boolean attribute (default `true`) enabling both consumer-group peeks (`group` set, reading from committed offsets without advancing them) and groupless direct partition reads (`group` omitted, reading from `start_offset`), plus immediate consumer cleanup inside `<group transaction="true">`.
  - **Clean Empty-Poll Timeout (`idle_timeout`)**: Optional positive Go duration (`<= timeout`) that verifies broker connectivity, topic metadata, and consumer-group assignment under `timeout` before starting the idle poll timer—returning `0` messages cleanly (`[]` in `output_variable` or `"0"` in `LAST_OUTPUT`) when empty while still failing on dead brokers, auth errors, missing topics, or `timeout` expirations.
- Synced bundled `xsd/pipeline.xsd` (`KafkaType`) with `flow v1.5.3` (`commit_offsets` and `idle_timeout` attributes) and extended `kafka_pipeline_test.go` with XSD/AST validation and end-to-end mock-broker tests for group peeks, groupless direct reads, and `idle_timeout` empty polls.

### Windows Packaging
- Added a current-user Windows MSI alongside the existing machine installer, with separate upgrade identities, per-user installation under `%LOCALAPPDATA%\Programs`, user-scoped `PATH` updates, and matching WinGet scope entries. The machine MSI identity remains unchanged.
- Added MSI metadata checks for scope, component identities, PATH behavior, user install location, and uninstall cleanup. MSI builds now require WiX `wix` or WiX v3 `candle/light`; the unsupported `wixl` fallback was removed.

---

## Release Notes (`v1.5.2`) — Apache Kafka Integration (`flow v1.5.2`)

### Added & Updated
- Upgraded `github.com/etl-madness/flow` to `v1.5.2` (`go.mod`, `product_version.json`), adding native `<kafka operation="read|write">` execution and AST validation across `/api/v1/validate`, `/api/v1/execute`, and `/api/v1/execute/stream`.
- Synced bundled `xsd/pipeline.xsd` with `flow v1.5.2` (`KafkaType` and `<kafka>` placement in `<flow>`, `<preflight>`, `<group>`, `<parallel>`, `<if>`, `<foreach>`, `<while>`, and `<lock>`).
- Extended `DatabaseSink.registerNodesRecursive` and `nodeIdentityFromAST` in `telemetry.go` to register database targets (`db="..."`) and `"kafka"` node identities for `<kafka>` steps, and updated `formatScriptResults` in `executor.go` to format string `ReturnCode` error diagnostics cleanly across `markdown`, `text`, and `csv` outputs.
- Added `kafka_pipeline_test.go` covering XSD/AST validation, variable round-trips (including tombstones and headers), SQLite outbox writes and transactional `<group transaction="true">` reads with rollback redelivery, SSE streaming, `-data-dir` TLS file path confinement, and `pipeline_events` telemetry.

### Fixed
- Corrected Windows package version resolution to prefer `-Version`, `VERSION`, or the latest reachable Git tag, preserve a leading `v` in artifact filenames, and reject MSI versions outside Windows Installer limits.
- Normalized accidentally quoted single `-X` linker assignments in PowerShell package builds so configured Go linker overrides are applied.

---

## Release Notes (`v1.5.1`) — `flow v1.5.1` Engine Upgrade, Standardized Variable Attributes, XSD Bundle & Distributed Lock Table

### Fixed
- Upgraded `github.com/etl-madness/flow` to `v1.5.1` to address minor bug fixes and improvements in `<if>` when using `condition` expressions such as ` evaluation for >, <, >=, <=, ==, and !=, including {{Variable}} interpolation.`.

---

## Release Notes (`v1.5.0`) — `flow v1.5.0` Engine Upgrade, Standardized Variable Attributes, XSD Bundle & Distributed Lock Table

### Overview

Version `v1.5.0` upgrades `FlowAPI` to `github.com/etl-madness/flow v1.5.0` (`go 1.27`), bringing canonical `input_variable` / `output_variable` pipeline attribute enforcement, bundled `xsd/pipeline.xsd` and `xsd/options.xsd` schemas, distributed `<lock>` table support (`flow_locks`), and full AST telemetry coverage for `v1.4.8`–`v1.5.0` nodes:

1. **Core Engine Upgrade to `github.com/etl-madness/flow v1.5.0` (`go.mod`, `xsd/pipeline.xsd`, `Dockerfile`)**:
   - Upgraded `github.com/etl-madness/flow` from `v1.4.7` to `v1.5.0` (`go 1.27`), enforcing the standardized `input_variable` (input) and `output_variable` (output) XML attribute convention across all pipeline nodes in XSD and AST validation (`/api/v1/validate` and `/api/v1/execute`).
   - Bundled the authoritative `xsd/pipeline.xsd` and `xsd/options.xsd` schemas in the repository and container runtime image (`/app/xsd/`).
   - Inherited `flow v1.4.8`–`v1.5.0` capabilities including distributed `<lock>`, `<hdfs>`, `<hadoop_job>`, and Apache Hive / Impala / Trino drivers.

2. **AST Telemetry & Distributed Lock Table Parity (`telemetry.go`, `tables.go`, `handlers.go`, `docker/init/*.sql`, `SCHEMA.md`)**:
   - Extended `DatabaseSink.registerNodesRecursive` and `nodeIdentityFromAST` in `telemetry.go` to resolve database session identities and node kinds for `<lock>` (including nested `<lock>` children), `<hdfs>`, `<hadoop_job>`, `<kv>`, `<kv_bulk>`, and transactional `<group>` nodes.
   - Added `TableLocks` (`dbo.flow_locks`, configurable via `-tables-config` / `flowcore.TableConfig.Locks`) to `tables.go`, `/api/v1/health`, `docker/init/{sqlite,postgres,sqlserver}-init.sql`, and `SCHEMA.md`.

3. **OpenAPI Spec, Fixtures & `v1.5.0` Validation Suite (`product_version.json`, `swagger.go`, `datadir_test.go`, `v150_pipeline_test.go`)**:
   - Updated `product_version.json` and OpenAPI `info.version` to `v1.5.0` with canonical `<pipeline>` XML examples.
   - Migrated test fixtures to `input_variable` / `output_variable` and added `v150_pipeline_test.go` covering end-to-end execution, XSD validation against `xsd/pipeline.xsd`, legacy attribute rejection, and `TableLocks` configuration.

---

## Release Notes (`v1.4.2`) — Windows / Active Directory Template Role Resolution Fix

### Overview

Version `1.4.2` fixes Windows Integrated / Active Directory permission merging for template roles (`template-viewer` and `template-admin`) introduced in `v1.4.1`:

1. **Preserve Template Roles for Windows / AD Principals (`auth.go`)**:
   - Fixed `AuthenticateWindowsIdentityWithPassword` where `permRank` / `rankToPerm` previously collapsed comma-separated roles (e.g., `write,template-viewer` or `read-only,template-viewer`) down to only the highest base role (`write` / `read-only`), stripping `template-viewer` and `template-admin`.
   - Additive `template-viewer` and `template-admin` tokens are now aggregated across all matched Windows user and AD group rows and preserved in the resolved `APIUser.Permission`, so `GET /api/v1/templates` and `/api/v1/permissions/effective` (`can_view_all_templates`, `can_manage_all_templates`) honor them accurately.
   - Windows users or AD groups granted only `template-viewer` or `template-admin` (without a separate base role) can now authenticate cleanly.

2. **OpenAPI Spec Version (`swagger.go`) & Regression Tests (`templates_test.go`)**:
   - Updated OpenAPI `info.version` to `1.4.2`.
   - Added `TestWindowsIdentityPreservesTemplatePermissions` covering Windows AD users with whitespace-padded combined roles (`\twrite,template-viewer`) and AD groups with standalone `template-admin`.

---

## Release Notes (`v1.4.1`) — Reusable Pipeline, Options & Config Templates with Authorship & Per-User Isolation

### Overview

Version `1.4.1` introduces reusable **Pipeline, Options, and Config Templates** stored in a dedicated `flow_template_content` table with full authorship tracking (`CreatedBy`, `UpdatedBy`, `CreatedAt`, `UpdatedAt`), per-user visibility isolation by default, and dedicated template roles:

1. **Dedicated Template Storage (`tables.go`, `templates_store.go`, `main.go`, `docker/init/*.sql`)**:
   - Added `TableTemplateContent` (`dbo.flow_template_content`, overridable via `-ldflags="-X main.DefaultTableTemplateContent=..."`) with columns `ID`, `Type`, `Name`, `Description`, `TemplateXML`, `CreatedBy`, `UpdatedBy`, `CreatedAt`, `UpdatedAt`, and `UNIQUE (Type, Name, CreatedBy)`.
   - Appended `flow_template_content` DDL to `-print-ddl <dialect>` across all 5 dialects (`sqlserver`, `postgres`, `mysql`, `sqlite`, `oracle`) and bundled Docker init scripts.
   - Templates are isolated from runnable artifact tables and cannot be executed directly via `/api/v1/execute`.

2. **Template CRUD & Instantiation REST API (`handlers_templates.go`, `handlers.go`, `swagger.go`)**:
   - `GET /api/v1/templates` (optional `?type=`, `?owner=`, `?include_content=true`) and `GET /api/v1/templates/{id}`
   - `POST /api/v1/templates`, `PUT /api/v1/templates/{id}`, and `DELETE /api/v1/templates/{id}`
   - `POST /api/v1/templates/{id}/instantiate` — saves a template as a live `pipeline`, `options`, or `config` artifact, enforcing existing strict pipeline ACLs or global write permissions.
   - Documented all endpoints and schemas in OpenAPI 3.0.3 (`/api/v1/openapi.json` / `/swagger/`) and audited all operations to `flow_api_events`.

3. **Per-User Visibility & Template Roles (`auth.go`, `acl.go`)**:
   - Users see and manage **only their own templates** by default (`CreatedBy == authenticated user`).
   - Added combinable role tokens **`template-viewer`** (view and instantiate templates from any author) and **`template-admin`** (view, edit, delete, and instantiate templates from any author; automatically included in `all`).
   - Exposed `can_write_templates`, `can_view_all_templates`, and `can_manage_all_templates` in `/api/v1/permissions/effective`.

---

## Release Notes (`v1.3.10`) — Database Server Telemetry (`db_server`) & Cross-DB `sql_bulk` Source/Target Tracking

### Overview

Version `1.3.10` upgrades `FlowAPI` to **`github.com/etl-madness/flow v1.4.7`** and adds database server/catalog tracking (`db_server`) across pipeline run summaries, step execution events, health checks, and database connection tests:

1. **Database Server Identity Capture (`db.go`, `telemetry.go`, `executor.go`, `handlers.go`)**:
   - Added `FetchDatabaseSessionIdentityWithServer` across SQL Server/Azure SQL, PostgreSQL, MySQL/MariaDB, Oracle, and SQLite (capturing `<server>/<database>` or `sqlite:<filename>`).
   - Persists `db_server` in `pipeline_runs` and `pipeline_events` when the column exists (remaining 100% backwards-compatible with existing schemas).
   - For cross-database `<sql_bulk>` nodes, records both `source->target` database servers (`db_server`) and `source->target` SPIDs (`spid`).
   - In `QueryPipelineRuns`, automatically falls back to the active logging database server for legacy rows or existing tables without `db_server`, so `FlowUI` immediately displays the logging database server.
   - Included `db_server` in `/api/v1/health` and `/api/v1/db/test` responses.

2. **Container Init SQL (`docker/init/{sqlite,postgres,sqlserver}-init.sql`)**:
   - Added the `db_server` column to `pipeline_runs` and `pipeline_events` in all bundled Docker initialization scripts.

---

## Release Notes (`v1.3.9`) — Docker Build-Time Schema/Table Overrides (`FLOW_EXTRA_LDFLAGS`), Dynamic SQLite Entrypoint DDL & Unix SQL Server Auth Fix

### Overview

Version `1.3.9` extends build-time database schema and table name overrides to all Docker builds, ensures containerized SQLite initialization always honors build-time and runtime table overrides, and incorporates the Unix SQL Server authentication selection fix from `github.com/etl-madness/flow`:

1. **Docker Build-Time Schema & Table Overrides (`Dockerfile`, `docker-compose*.yml`)**:
   - Added `ARG FLOW_EXTRA_LDFLAGS=""` to `Dockerfile` and appended `${FLOW_EXTRA_LDFLAGS}` to `go build -ldflags="-s -w ${FLOW_EXTRA_LDFLAGS}"`.
   - Forwarded `FLOW_EXTRA_LDFLAGS` under `build.args` in `docker-compose.yml`, `docker-compose.ad-sidecar.yml`, `docker-compose.sqlserver.yml`, `docker-compose.postgres.yml`, and `docker-compose.sqlite.yml` so custom default schemas (e.g., `-X github.com/etl-madness/flowcore.DefaultSchema=etl`) can be baked into container images via `docker build --build-arg` or `docker compose up -d --build`.

2. **Dynamic SQLite Schema Initialization (`docker/docker-entrypoint.sh`)**:
   - Updated `docker/docker-entrypoint.sh` to always initialize SQLite databases via `/app/FlowAPI -print-ddl sqlite` (passing `-tables-config "$FLOW_TABLES_CONFIG"` when set), ensuring build-time `DefaultTable*` overrides are honored automatically without requiring a separate runtime config file.

3. **Unix SQL Server Authentication Selection Fix (`github.com/etl-madness/flow`)**:
   - Inherits the `smart_unix` authenticator fix in `flow/krb5_auth.go`: bare `user:password` SQL logins (such as `sa`) without an explicit `authenticator=krb5` parameter now fall back cleanly to standard SQL Server Authentication instead of attempting a Kerberos AS-REQ when `/etc/krb5.conf` or `KRB5CCNAME` is present on Linux, FreeBSD, OpenBSD, or macOS hosts.

---

## Release Notes (`v1.3.7`) — Per-Job Sandboxed Workspaces (`-data-dir`), Configurable Schema/Tables (`-tables-config`, `-print-ddl`), OpenBSD Packaging & Shared Kerberos Auth

### Overview

Version `1.3.7` upgrades `FlowAPI` to **`github.com/etl-madness/flow v1.4.5`** and introduces per-job sandboxed workspaces, build-time and runtime database schema/table name overrides with dynamic DDL generation, native OpenBSD packaging, and comprehensive FreeBSD Active Directory Kerberos documentation:

1. **Per-Job Sandboxed Workspace Isolation (`-data-dir` / `FLOW_API_DATA_DIR`, `config.go`, `executor.go`, `datadir_test.go`)**:
   - Added `-data-dir` CLI flag and `FLOW_API_DATA_DIR` environment variable.
   - When configured, every pipeline execution creates an isolated `<data-dir>/<user_login>/<pid>-<run_id>` directory for the duration of the job (using sanitized usernames such as `EXAMPLE\SVC_FLOW_API` → `example_svc_flow_api`), confines all script subprocesses (`cmd.Dir`, `TMPDIR`/`TEMP`/`TMP`/`FLOW_JOB_DIR`), Flow file nodes (`<file_read>`, `<file_save>`, `<excel_*>`, `<template>`, `<xml_xpath>`, `<json_path>`, `<yaml_path>`), XSLT output, XSD temp files, and local file-backed stores (`sqlite`, `bbolt`, `badger`) strictly inside the job directory, and deletes the directory automatically when the job finishes.

2. **Configurable Database Schema & Table Names + Dynamic DDL (`-tables-config`, `-print-ddl`, `tables.go`, `config.go`, `main.go`, `tables_test.go`)**:
   - Replaced compile-time constants in `tables.go` with `flowcore.TableConfig`-backed variables supporting both **build-time overrides** (`-ldflags "-X github.com/etl-madness/flowcore.DefaultSchema=..."`) and **runtime JSON/YAML mapping files** via `-tables-config <path>` / `FLOW_TABLES_CONFIG`.
   - Added `-print-ddl <dialect>` (`sqlserver`, `postgres`, `mysql`, `sqlite`, `oracle`) to output ready-to-run `CREATE SCHEMA` / `CREATE TABLE` / `CREATE INDEX` DDL matching the active schema and table names.
   - Updated `docker/docker-entrypoint.sh` to initialize SQLite via `FlowAPI -tables-config "$FLOW_TABLES_CONFIG" -print-ddl sqlite` when `FLOW_TABLES_CONFIG` is set.
   - Updated `packaging/scripts/common.sh`, `Build-Packages.ps1`, and `Build-Windows.ps1` to accept `FLOW_EXTRA_LDFLAGS` for baking custom build-time schema/table defaults directly into `.deb`, `.rpm`, `.pkg`, `.tgz`, `.zip`, and `.msi` packages.

3. **OpenBSD Packaging & FreeBSD Active Directory Integration (`packaging/openbsd/`, `packaging/services/openbsd/`, `docs/FREEBSD_API_AD_INTEGRATION_GUIDE.md`)**:
   - Added full OpenBSD package support (`build-openbsd-pkg.sh`, `PLIST.tmpl`, `+DESC`, `+INSTALL`, `+DEINSTALL`, and `/etc/rc.d/flow_api` with `rcctl` integration).
   - Added `docs/FREEBSD_API_AD_INTEGRATION_GUIDE.md` covering MIT Kerberos (`kinit` / `klist` / `ktutil -f`), `flow_api` `rc.d` configuration, `/etc/cron.d` ticket renewal, `flow_api_env` `PATH` setup for `pwsh`/tools, and `-data-dir` usage (and bundled it in the FreeBSD `.pkg`).
   - Updated `flow-api.env`, `Install-FlowAPIService.ps1`, and man pages (`FlowAPI(1)`, `flow-api.env(5)`) for `-data-dir`, `-tables-config`, and `-print-ddl`.

4. **Shared Unix Kerberos SQL Server Auth (`db.go`)**:
   - Delegated `configureUnixKerberosSQLServerAuth` and Kerberos config/SPN normalization helpers directly to `github.com/etl-madness/flow v1.4.5`, eliminating ~140 lines of duplicated code across `FlowAPI` and `go-flow`.

---

## Release Notes (`v1.3.2`) — Parameterized SQL Resource URIs, Container Scripting Runtimes & Quality Hardening

### Overview

Version `1.3.2` hardens external `sql://` and `db://` artifact URI resolution against SQL injection, expands scripting runtime support in container images, and improves maintainability and test coverage across the API server:

1. **Parameterized SQL Resource URI Lookups (`executor.go` — CodeQL `go/sql-injection` Remediation)**:
   - Replaced arbitrary raw `#<SQL_QUERY>` execution in `loadSQLResourceURI` with structured URL-query-style lookup fragments:
     ```text
     sql://<driver>@<dsn>#table=<schema.table>[&column=<xml_col>][&key_col=<col>&key=<val> | &name=<val> | &id=<val>]
     ```
   - Validates every SQL identifier (`schema`, `table`, `column`/`col`, `key_col`) strictly against `^[A-Za-z_][A-Za-z0-9_]{0,127}$` and reconstructs identifier tokens from a constant ASCII alphabet so zero user-tainted string bytes enter SQL text.
   - Automatically defaults the `column` parameter for standard repository tables (`flow_pipeline_content` → `PipelineXML`, `flow_options_content` → `OptionsXML`, `flow_config_content` → `ConfigXML`) and supports concise `&name=<val>` (`WHERE Name = <param>`) and `&id=<val>` (`WHERE ID = <param>`) shorthands.
   - Binds all lookup filter values exclusively as dialect-aware query parameters (`@p1` for SQL Server/Azure SQL, `$1` for PostgreSQL, `:1` for Oracle, `?` for MySQL/SQLite), matching `go-flow v1.2.2`.
   - Rejects raw `#SELECT ...` fragments, duplicate/unknown parameters, and invalid identifiers prior to opening any database connection.

2. **Local Filesystem Path-Traversal Hardening (`config.go`, `executor.go` — CodeQL `go/path-injection` Remediation)**:
   - Added centralized path sanitization and directory confinement helpers (`resolveSafeLocalPath`, `readSafeLocalFile`, `writeSafeLocalFile`) for all local file operations (`resolveKey`, `loadInlineOrFileBytes`, `resolveArtifactBytes`, `transformXMLWithXSLT`, and `ValidateXSD`).
   - Rejects path-traversal segments (`..`), null/control characters, and non-local relative paths (`filepath.IsLocal`), confining local file fallback reads and XSLT output writes strictly to permitted working and temporary directories.

3. **Container Image Scripting Support (`Dockerfile` / `docker/`)**:
   - Added PowerShell (`pwsh`) and `.NET` `dotnet-script` runtime support inside the `FlowAPI` container image so pipelines utilizing PowerShell or C# `<script>` nodes execute out-of-the-box in containerized deployments.

4. **Code Quality, Duplication Reduction & Test Coverage (`acl.go`, `handlers_acl.go`, `handlers.go`, `swagger.go`, `api_test.go`)**:
   - Extracted shared group-membership SQL queries, HTTP parameter/CRUD helpers, and OpenAPI 3.0.3 schema/response builders to eliminate duplicated code blocks.
   - Added comprehensive unit and integration tests covering structured SQL URI lookups across dialects, ACL enforcement, group CRUD, telemetry filters, Kerberos SPN/config helpers, and server bootstrap validation (`84%+` overall statement coverage).

---

## Release Notes (`v1.3.1`) — Granular Pipeline & Pipeline-Group ACLs and Default-Strict Authorization

### Overview

- **Granular Pipeline & Pipeline-Group ACLs (`dbo.flow_pipeline_acl`)**: User- and group-level `allow` / `deny` rules for `create`, `read`, `update`, `delete`, `execute`, and `all` across individual pipelines, logical pipeline groups (explicit memberships + case-insensitive `name_pattern` globs such as `fin_*`), or wildcard `*`.
- **Default Strict Pipeline Authorization (`-strict-acl=true` by default)**: Non-admin (`non-"all"`) accounts have zero pipeline access by default unless granted via explicit `allow` rules in `dbo.flow_pipeline_acl` (with explicit `deny` overriding `allow`).
- **API User Groups & Pipeline Groups Management**: Added `/api/v1/groups`, `/api/v1/pipeline-groups`, and `/api/v1/acls` endpoints alongside Active Directory / Windows group resolution (`X-Flow-Windows-Groups`).
- **Effective Permissions Matrix & Simulator**: Added `GET /api/v1/permissions/effective` and `GET /api/v1/me/permissions` with admin principal inspection (`?username=...`) and simulated group evaluation (`?groups=...`).
