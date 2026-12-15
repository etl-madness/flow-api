# FlowUI & `go-flowAPI` Authentication & Authorization Architecture

This document describes the end-to-end authentication, Active Directory (AD) user/group validation, session token lifecycle, transport encryption (TLS / mTLS), and role/ACL authorization architecture across **`flowUI`** (`.NET 10` Blazor Server) and **`go-flowAPI`** (Go HTTP/HTTPS/SSE daemon) on **Windows Server**, **Linux**, **Docker**, and **FreeBSD**.

---

## 1. Core Security Principles

1. **Zero Trust in Unverified Identity Headers:** `go-flowAPI` **never** trusts raw HTTP identity headers (`X-Flow-Windows-User`, `X-Flow-Windows-Groups`, or `Basic <user>:__WINDOWS_INTEGRATED__`) — regardless of whether a request originates from `127.0.0.1` loopback or an internal container subnet. This prevents privilege escalation from co-located processes, sibling containers, or in-pipeline `<http_client>` / `<script>` tasks.
2. **Authoritative AD Validation at the API:** Active Directory user verification (confirming the account exists and is not disabled/locked) and **transitive nested AD security group resolution** occur authoritatively inside `go-flowAPI`, never from caller-asserted group lists.
3. **Strict Isolation of Service Account Identity:** Service-account Kerberos tickets (`KRB5CCNAME` / `KRB5_KTNAME`) and server environment variables are strictly isolated from end-user web and API sessions:
   - Unauthenticated browsers visiting `flowUI` **never** fall back to `WindowsIdentity.GetCurrent()` or `FLOW_WINDOWS_USER`.
   - Service-account AD groups (`FLOW_WINDOWS_GROUPS` / `FLOW_WINDOWS_GROUPS_FILE`) are **never** merged into end-user AD logins.
   - Downstream pipeline `<database>` nodes with integrated authentication execute under `go-flowAPI`'s run-as service account, while RBAC/ACL enforcement and `pipeline_runs` / `flow_api_events` audit trails record the authenticated human/caller identity.
4. **Short-Lived Cryptographic Tokens & Optional mTLS:**
   - Interactive logins (`POST /api/v1/auth/login`) and Browser SSO exchanges (`POST /api/v1/auth/sso-exchange`) mint a short-lived `HS256` **Bearer JWT** (`Authorization: Bearer <token>`) with server-side `jti` revocation (`POST /api/v1/auth/logout`).
   - Browser Kerberos/SPNEGO SSO between `flowUI` and `go-flowAPI` uses a **30-second, single-use (`jti` replay-protected) `ES256` (`ECDSA P-256`) or `Ed25519` signed assertion**, optionally bound to **Mutual TLS (`mTLS`)** client certificates.

---

## 2. End-to-End Authentication Flows

```mermaid
sequenceDiagram
    autonumber
    actor User as Browser / CLI Caller
    participant UI as flowUI (.NET 10 Blazor Server)
    participant API as go-flowAPI (HTTPS / mTLS)
    participant AD as Active Directory (KDC / LDAP / Win32 SSPI)
    participant DB as Metadata DB (flow_api_users & flow_pipeline_acl)

    alt Flow 1: Browser Windows SSO (HTTP Negotiate / Kerberos SPNEGO)
        User->>UI: GET /auth/negotiate (Authorization: Negotiate <SPNEGO>)
        UI->>UI: Verify SPNEGO via Windows SSPI or Linux KRB5_KTNAME keytab
        UI->>UI: Sign 30s single-use ES256 JWT assertion (FLOW_UI_SSO_PRIVATE_KEY)
        UI->>API: POST /api/v1/auth/sso-exchange (over TLS / mTLS)
        API->>API: Verify mTLS client cert (if configured) + FLOW_UI_SSO_PUBLIC_KEY + JTI replay check
        API->>AD: Verify AD account active & resolve nested AD groups
    else Flow 2: Interactive AD Credentials (UI or Direct API Login)
        User->>UI: Enter DOMAIN\user (or user@domain.com) + Password
        UI->>API: POST /api/v1/auth/login {"username","password","provider":"ad"}
        API->>AD: Verify AD password (Windows LogonUserW / Unix Pure-Go gokrb5 KDC AS-REQ)
        API->>AD: Resolve transitive nested AD groups
    else Flow 3: Direct API Negotiate or Basic Auth (CLI / Swagger / Scripts)
        User->>API: Authorization: Negotiate <SPNEGO> or Basic base64(user:pass)
        API->>AD: Verify SSPI / SPNEGO keytab or AD/local credentials + nested AD groups
    else Flow 4: Local API Account (ApiBasic)
        User->>UI: Enter local username + password
        UI->>API: POST /api/v1/auth/login {"username","password","provider":"local"}
        API->>DB: Verify bcrypt / SHA-256 password hash in flow_api_users
    end

    API->>DB: Match user & groups against flow_api_users + flow_pipeline_acl (honor disabled rows)
    API-->>UI: 200 OK + Signed Bearer JWT + canonical username, permission & groups
    UI->>API: GET /api/v1/permissions/effective & all REST/SSE calls (Authorization: Bearer <token>)
```

---

## 3. Cross-Platform Active Directory Mechanics

Both `flowUI` and `go-flowAPI` can be deployed in any combination of **Windows Server**, **Linux**, **Docker**, and **FreeBSD** within the same Active Directory domain:

| Capability | Windows Server (`windows/amd64`, `windows/arm64`) | Linux / Docker / FreeBSD (`!windows`, `CGO_ENABLED=0`) |
| :--- | :--- | :--- |
| **API AD Password Verification** | Win32 `advapi32.dll!LogonUserW` (`LOGON32_LOGON_NETWORK`) + `GetTokenInformation(TokenGroups)` SID translation. | Pure-Go `gokrb5/v8` Kerberos `AS-REQ` directly against the KDC (`:88`) using `krb5.conf` / `AD_REALM` — **never sends plaintext passwords over LDAP `:389`**. |
| **API Nested AD Group & Status Lookup** | `LookupAccountNameW` + `netapi32.dll!NetUserGetInfo` (`UF_ACCOUNTDISABLE` / `UF_LOCKOUT` check) + `authz.dll!AuthzInitializeContextFromSid` (`AuthzContextInfoGroupsSids` resolves Universal, Global, Domain Local, and nested groups). | Parameterized, RFC-4515-escaped `ldapsearch -Y GSSAPI` using the service's run-as Kerberos ticket (`KRB5CCNAME` / `KRB5_KTNAME`), checking `!(userAccountControl & 2)`, `primaryGroupID`, and `LDAP_MATCHING_RULE_IN_CHAIN` (`1.2.840.113556.1.4.1941`). |
| **Inbound API `Negotiate` (SPNEGO)** | Native Windows `secur32.dll` SSPI (`AcquireCredentialsHandleW("Negotiate")` + `AcceptSecurityContext` + `QuerySecurityContextToken`) under the Windows Service AD account (`HTTP/<api-host>` SPN). | Pure-Go `gokrb5/v8/spnego` validating tickets against `KRB5_KTNAME` (`HTTP/<api-host>@REALM`) with PAC decoding + GSSAPI group enrichment. |
| **Inbound UI Browser `Negotiate` SSO** | ASP.NET Core `AddNegotiate()` via native Windows SSPI / IIS or Kestrel (`HTTP/<ui-host>` SPN). | ASP.NET Core `AddNegotiate()` via MIT Kerberos GSSAPI + `KRB5_KTNAME` (`HTTP/<ui-host>@REALM`). |
| **Pipeline Integrated DB Execution** | Runs under the `GoFlowAPI` Windows Service AD account / gMSA. | Runs under `go-flowAPI`'s shared `KRB5CCNAME` / `KRB5_KTNAME` service ticket (`db.go` `smart_unix` Kerberos provider). |

---

## 4. `go-flowAPI` Authentication Endpoints & Token Lifecycle

| Endpoint | Method | Auth | Purpose |
| :--- | :--- | :--- | :--- |
| `/api/v1/auth/login` | `POST` | Public | Validates `{"username", "password", "provider": "auto\|ad\|local"}`, checks RBAC/ACLs, audits `auth.login`, and returns a signed `Bearer` JWT (`FLOW_API_TOKEN_TTL`, default `1h`). |
| `/api/v1/auth/sso-exchange` | `POST` | Signed Assertion (+ optional mTLS) | Verifies a 30s single-use `ES256`/`Ed25519` assertion from `flowUI` (`FLOW_UI_SSO_PUBLIC_KEY`), enforces mTLS client cert when `-tls-client-ca` is set, resolves AD status & nested groups at the API, audits `auth.sso_exchange`, and returns a signed `Bearer` JWT. |
| `/api/v1/auth/me` | `GET` | `Bearer` / `Negotiate` / `Basic` | Returns canonical `authenticated_as`, `permission`, `groups`, `is_active`, and `strict_acl` (returning `401` with exact error reason on failure). |
| `/api/v1/auth/logout` | `POST` | `Bearer` | Revokes the caller's JWT `jti` immediately on the server until natural expiration and records `auth.logout`. |

### Live Permission & Revocation Semantics
When a client presents `Authorization: Bearer <jwt>`, `go-flowAPI`:
1. Verifies the `HS256` signature (`FLOW_API_JWT_SECRET`), expiration (`exp`), and server `jti` revocation denylist.
2. Refreshes AD user status and nested AD groups whenever the in-memory AD cache (`FLOW_AD_CACHE_TTL`, default `2m`) expires — immediately rejecting tokens if the AD account was disabled or deleted.
3. Re-evaluates `dbo.flow_api_users` and `dbo.flow_pipeline_acl` on every request so disabling a user/group or revoking a pipeline ACL takes effect immediately without waiting for JWT expiration.

---

## 5. Production Configuration Guide

### Step 1: Generate the Asymmetric UI <-> API SSO Assertion Keypair
Run `go-flowAPI -gen-sso-keys` on any host to generate a matched `ECDSA P-256` (`ES256`) keypair:

```bash
go-flowAPI -gen-sso-keys
```

- Set **`FLOW_UI_SSO_PRIVATE_KEY`** (or `FLOW_UI_SSO_PRIVATE_KEY_FILE`) on **`flowUI`**.
- Set **`FLOW_UI_SSO_PUBLIC_KEY`** (or `FLOW_UI_SSO_PUBLIC_KEY_FILE`) on **`go-flowAPI`**.

*(Note: `go-flowAPI` holds **only** the public key; even if `go-flowAPI` configuration is inspected, it cannot mint UI assertions, and even with a valid assertion `go-flowAPI` still verifies the user and groups directly against Active Directory.)*

### Step 2: Configure Native HTTPS & Mutual TLS (`mTLS`) (Recommended)

#### On `go-flowAPI` (`go-flow-api.env` or CLI flags):
```ini
FLOW_API_ADDR=":8443"
FLOW_API_TLS_CERT="/etc/go-flow-api/tls/api-server.crt"
FLOW_API_TLS_KEY="/etc/go-flow-api/tls/api-server.key"

# Optional mTLS CA bundle: requires verified client cert on /api/v1/auth/sso-exchange
# (and on all endpoints when FLOW_API_TLS_REQUIRE_CLIENT_CERT="true")
FLOW_API_TLS_CLIENT_CA="/etc/go-flow-api/tls/internal-ca.crt"
FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"

FLOW_API_JWT_SECRET="replace-with-32-byte-random-secret"
FLOW_API_TOKEN_TTL="1h"
FLOW_UI_SSO_PUBLIC_KEY="<base64-public-key-from-gen-sso-keys>"
```

#### On `flowUI` (`flow-ui.env`):
```ini
FLOW_API_URL="https://flow-api.corp.example.com:8443"
FLOW_API_CA_CERT_PATH="/etc/flow-ui/tls/internal-ca.crt"
FLOW_API_CLIENT_CERT_PATH="/etc/flow-ui/tls/flowui-client.crt"
FLOW_API_CLIENT_KEY_PATH="/etc/flow-ui/tls/flowui-client.key"

FLOW_UI_AUTH_MODE="Windows"
FLOW_UI_NEGOTIATE_SSO="true"
FLOW_UI_SSO_PRIVATE_KEY="<base64-private-key-from-gen-sso-keys>"
AD_DOMAIN="CORP"
AD_REALM="CORP.EXAMPLE.COM"
```

### Step 3: Active Directory SPN & Service Account Setup

1. **Register HTTP SPNs in Active Directory** (required for passwordless `Negotiate` / Kerberos SPNEGO):
   ```powershell
   # For FlowUI Browser Windows SSO:
   setspn -S HTTP/flowui.corp.example.com CORP\svc_flowui

   # For direct CLI / Swagger Negotiate SSO against go-flowAPI:
   setspn -S HTTP/flow-api.corp.example.com CORP\svc_flowapi
   ```
2. **Windows Server Deployment:**
   - Run `Install-GoFlowAPIService.ps1 -Credential (Get-Credential "CORP\svc_flowapi")` and `Install-FlowUIService.ps1 -Credential (Get-Credential "CORP\svc_flowui") -AuthMode Windows`.
   - Windows SSPI automatically services `HTTP/<fqdn>` SPNs under the service account without requiring keytab files.
3. **Linux / Docker / FreeBSD Deployment:**
   - Provide `/etc/krb5.conf` (`KRB5_CONFIG`), a service keytab (`KRB5_KTNAME`), and a refreshed TGT credential cache (`KRB5CCNAME`, maintained by `krb5-sidecar` in Docker or `go-flow-api-krb5-refresh.sh --loop` on bare-metal Linux/FreeBSD), plus `AD_DOMAIN`, `AD_REALM`, `AD_DC_HOST`, and `AD_LDAP_BASE_DN`.
4. **Browser Intranet Zone:**
   - Access `flowUI` via its FQDN (`https://flowui.corp.example.com`, **not** `localhost`, as browsers only send NTLM to `localhost`) and ensure `*.corp.example.com` is in the client browser's **Local Intranet** / `AuthServerAllowlist` policy so Kerberos tickets are sent automatically.

### Step 4: Authorize AD Users or Groups in `go-flowAPI`
Register AD groups or users in `dbo.flow_api_users` (for global roles like `all` or `scoped`) and/or grant granular pipeline permissions directly in `dbo.flow_pipeline_acl`:

```sql
-- Grant global Admin ('all') to an Active Directory group:
INSERT INTO dbo.flow_api_users (username, password_hash, permission, is_active, description)
VALUES ('CORP\ETL_Admins', '__WINDOWS_INTEGRATED__', 'all', 1, 'Active Directory ETL Administrators');

-- Or grant granular read + execute on a pipeline group directly in dbo.flow_pipeline_acl
-- (no row in dbo.flow_api_users required; members automatically authenticate as 'scoped'):
INSERT INTO dbo.flow_pipeline_acl (principal_type, principal_name, target_type, target_name, permissions, effect, description)
VALUES ('group', 'CORP\Finance_Analysts', 'pipeline_group', 'finance_etl', 'read,execute', 'allow', 'Finance AD Runners');
```

---

## 6. Complete Authentication & TLS Environment Variable Summary

| Variable | Component | Default | Description |
| :--- | :--- | :--- | :--- |
| `FLOW_API_TLS_CERT` / `-tls-cert` | `go-flowAPI` | *(unset)* | Server TLS certificate PEM path (enables HTTPS). |
| `FLOW_API_TLS_KEY` / `-tls-key` | `go-flowAPI` | *(unset)* | Server TLS private key PEM path. |
| `FLOW_API_TLS_CLIENT_CA` / `-tls-client-ca` | `go-flowAPI` | *(unset)* | Client CA PEM bundle for mTLS verification (enforced on `/api/v1/auth/sso-exchange`). |
| `FLOW_API_TLS_REQUIRE_CLIENT_CERT` / `-tls-require-client-cert` | `go-flowAPI` | `false` | Require verified mTLS client certificates on **all** API routes. |
| `FLOW_API_JWT_SECRET` | `go-flowAPI` | *(ephemeral CSPRNG)* | Secret key for signing `HS256` session Bearer JWTs (set explicitly for multi-replica or restart persistence). |
| `FLOW_API_TOKEN_TTL` | `go-flowAPI` | `1h` | Lifetime of issued session Bearer JWTs (e.g., `30m`, `1h`, `8h`). |
| `FLOW_AD_CACHE_TTL` | `go-flowAPI` | `2m` | TTL for cached AD user active status and nested group memberships (`0` disables caching). |
| `FLOW_UI_SSO_PUBLIC_KEY` / `FLOW_UI_SSO_PUBLIC_KEY_FILE` | `go-flowAPI` | *(unset)* | `ECDSA P-256` (`ES256`) or `Ed25519` public key PEM (or Base64 PEM) verifying `flowUI` SSO assertions. |
| `FLOW_UI_SSO_PRIVATE_KEY` / `FLOW_UI_SSO_PRIVATE_KEY_FILE` | `flowUI` | *(unset)* | Matching `ECDSA P-256` PKCS#8 private key PEM (or Base64 PEM) used to sign 30s Browser SSO assertions. |
| `FLOW_UI_AUTH_MODE` | `flowUI` | `ApiBasic` | Default login provider: `ApiBasic`, `Windows` (Browser SSO + AD fallback), or `WindowsCredentials` (AD user + password). |
| `FLOW_UI_NEGOTIATE_SSO` | `flowUI` | `true` | Enables `/auth/negotiate` SPNEGO endpoint and the **Browser Windows SSO** button. |
| `FLOW_API_CA_CERT_PATH` | `flowUI` | *(unset)* | Custom Root/Intermediate CA PEM file trusted when calling `go-flowAPI` over HTTPS. |
| `FLOW_API_CLIENT_CERT_PATH` | `flowUI` | *(unset)* | Client certificate (`.pfx`/`.p12` or `.pem`) presented to `go-flowAPI` for mTLS. |
| `FLOW_API_CLIENT_KEY_PATH` | `flowUI` | *(unset)* | Client PEM private key path when `FLOW_API_CLIENT_CERT_PATH` is PEM. |
| `FLOW_API_CLIENT_CERT_PASSWORD` | `flowUI` | *(unset)* | Optional password for `.pfx` or encrypted PEM client key. |
| `AD_DOMAIN` / `AD_REALM` / `AD_DC_HOST` / `AD_LDAP_BASE_DN` | Both | *(domain-specific)* | Active Directory NetBIOS domain, uppercase Kerberos realm, Domain Controller FQDN, and LDAP base DN. |
| `KRB5_CONFIG` / `KRB5_KTNAME` / `KRB5CCNAME` | Both (Unix) | *(system default)* | Kerberos configuration, SPN/service keytab, and `kinit` ticket cache on Linux, Docker, and FreeBSD. |
