# FlowUI & FlowAPI Authentication Configuration Guide (`ui1.example.com` & `api1.example.com`)

Based on the `FlowAPI` `AUTHENTICATION_ARCHITECTURE.md` specification, both `FlowAPI` and `flowUI` support cross-platform Active Directory authentication with native TLS/mTLS, Kerberos/SPNEGO, and `ES256` signed SSO assertions on FreeBSD without requiring Samba/Winbind domain joins.

---

## Architectural Recommendation (`ui1.example.com` & `api1.example.com`)

1. **Separated UI/API Topology with Mutual TLS (`mTLS`):**
   * Run **`flowUI`** on **`ui1.example.com`** (`:443` or `:8443`) as the user-facing HTTPS portal and **`FlowAPI`** on **`api1.example.com`** (`:8444`).
   * Enable **mTLS (`FLOW_API_TLS_CLIENT_CA`)** alongside the **asymmetric `ES256` SSO keypair (`FLOW_UI_SSO_PRIVATE_KEY` / `FLOW_UI_SSO_PUBLIC_KEY`)**. Because `FlowAPI` never trusts raw proxy headers (`X-Flow-Windows-User`), binding `/api/v1/auth/sso-exchange` to both a verified Enterprise CA client certificate and a 30-second single-use `ES256` JWT prevents unauthorized hosts or scripts from impersonating users.

2. **Pure-Go Kerberos + `ldapsearch -Y GSSAPI` (No Samba/Winbind Needed):**
   * On FreeBSD, `FlowAPI` validates interactive AD passwords via pure-Go `gokrb5/v8` Kerberos `AS-REQ` directly against your Windows Server 2019 KDC (port `88`) and resolves transitive nested AD groups via GSSAPI-authenticated `ldapsearch` using a refreshed service ticket (`KRB5CCNAME`).

3. **Certificate Template Strategy on Windows Server 2019 CA:**
   * Your existing **FreeBSD WebServer** template handles Server Authentication (`1.3.6.1.5.5.7.3.1`) for `ui1.example.com` (`flowUI`) and `api1.example.com` (`FlowAPI`).
   * For mTLS between `flowUI` (`ui1.example.com`) and `FlowAPI` (`api1.example.com`), ensure your template also includes **Client Authentication (`1.3.6.1.5.5.7.3.2`)** in Application Policies (Extended Key Usage), or duplicate it into a dedicated **Client Auth** template so `flowUI` can present a verified client certificate to `FlowAPI`.

---

## Step-by-Step Configuration Guide

### 1. Windows Server 2019: Active Directory, Keytabs & Enterprise CA

Run the following commands on your Windows Server 2019 Domain Controller / CA (replace `EXAMPLE` / `EXAMPLE.COM` if your NetBIOS/realm names differ):

1. **Create Service Accounts & Register SPNs:**
   Create two standard domain service accounts (`svc_flowui` and `svc_flowapi` with *"Password never expires"* and **AES-256 Kerberos** enabled), then map their HTTP SPNs:
   ```powershell
   setspn -S HTTP/ui1.example.com EXAMPLE\svc_flowui
   setspn -S HTTP/api1.example.com EXAMPLE\svc_flowapi
   ```
   *(Because `ui1.example.com` and `api1.example.com` are distinct hostnames, `svc_flowui` and `svc_flowapi` have completely isolated Kerberos principals with no SPN collisions.)*

2. **Export Keytabs for FreeBSD:**
   ```powershell
   ktpass /princ HTTP/ui1.example.com@EXAMPLE.COM /mapuser EXAMPLE\svc_flowui /crypto AES256-SHA1 /ptype KRB5_NT_PRINCIPAL /pass * /out flowui.keytab

   ktpass /princ HTTP/api1.example.com@EXAMPLE.COM /mapuser EXAMPLE\svc_flowapi /crypto AES256-SHA1 /ptype KRB5_NT_PRINCIPAL /pass * /out flowapi.keytab
   ```

3. **Issue Certificates from Your Enterprise CA:**
   * **Enterprise Root/Intermediate CA Bundle:** Export your Windows CA root (and any intermediate CA) in **Base-64 encoded X.509 (`.cer`)** format and concatenate them into `example-ca.crt`.
   * **Server Certificates (`ui1.crt` / `ui1.key` and `api1.crt` / `api1.key`):** Request a server certificate for `ui1.example.com` (`CN=ui1.example.com`, SAN `DNS:ui1.example.com`) and a server certificate for `api1.example.com` (`CN=api1.example.com`, SAN `DNS:api1.example.com`) using your **FreeBSD WebServer** template. If exporting from `.pfx`, convert to PEM:
     ```sh
     openssl pkcs12 -in ui1.pfx -nocerts -nodes -out ui1.key
     openssl pkcs12 -in ui1.pfx -nokeys -out ui1.crt
     openssl pkcs12 -in api1.pfx -nocerts -nodes -out api1.key
     openssl pkcs12 -in api1.pfx -nokeys -out api1.crt
     ```
   * **Client mTLS Certificate (`flowui-client.crt` / `flowui-client.key`):** Issue a certificate with **Client Authentication (`1.3.6.1.5.5.7.3.2`)** EKU for `CN=ui1.example.com` (or reuse `ui1.crt`/`ui1.key` **only** if your WebServer template includes both Server and Client Authentication EKUs). Verify the EKU before deploying—a Server-Auth-only cert will fail with `x509: certificate specifies an incompatible key usage`:
     ```sh
     openssl x509 -in flowui-client.crt -noout -text | grep -A 3 "Extended Key Usage"
     # Must include: TLS Web Client Authentication
     ```

---

### 2. FreeBSD (`api1.example.com` & `ui1.example.com`): OS Prerequisites & Kerberos

1. **Install Required Packages:**
   `FlowAPI` uses `ldapsearch -Y GSSAPI` on FreeBSD for transitive AD group resolution, and `flowUI` requires `.NET 10` runtime dependencies + MIT Kerberos:
   ```sh
   pkg install -y krb5 openldap26-client cyrus-sasl-gssapi ca_root_nss
   ```

2. **Configure `/etc/krb5.conf`:**
   ```ini
   [libdefaults]
       default_realm = EXAMPLE.COM
       dns_lookup_realm = false
       dns_lookup_kdc = true
       ticket_lifetime = 24h
       renew_lifetime = 7d
       forwardable = true

   [realms]
       EXAMPLE.COM = {
           kdc = dc1.example.com
           admin_server = dc1.example.com
       }

   [domain_realm]
       .example.com = EXAMPLE.COM
       example.com = EXAMPLE.COM
   ```

3. **Stage TLS Certs, Keytabs, and Trust Store on FreeBSD:**
   Install the Enterprise CA into the FreeBSD system trust store on **both** `api1.example.com` and `ui1.example.com`:
   ```sh
   cp example-ca.crt /usr/local/share/certs/example-ca.crt
   certctl rehash
   ```
   On **`api1.example.com`** (`FlowAPI`):
   ```sh
   mkdir -p /usr/local/etc/flow-api/tls
   chmod 700 /usr/local/etc/flow-api/tls
   cp example-ca.crt api1.crt api1.key flowapi.keytab /usr/local/etc/flow-api/tls/
   chmod 600 /usr/local/etc/flow-api/tls/*
   ```
   On **`ui1.example.com`** (`flowUI`):
   ```sh
   mkdir -p /usr/local/etc/flow-ui/tls
   chmod 700 /usr/local/etc/flow-ui/tls
   cp example-ca.crt ui1.crt ui1.key flowui-client.crt flowui-client.key flowui.keytab /usr/local/etc/flow-ui/tls/
   chmod 600 /usr/local/etc/flow-ui/tls/*
   ```

4. **Initialize & Maintain Service TGT Cache (`KRB5CCNAME`) on `api1.example.com`:**
   `FlowAPI` needs an active Kerberos ticket cache (`KRB5CCNAME`) to query Active Directory via `ldapsearch -Y GSSAPI`:
   ```sh
   kinit -kt /usr/local/etc/flow-api/tls/flowapi.keytab -c /var/run/flow-api.ccache HTTP/api1.example.com@EXAMPLE.COM
   ```
   *(Run `flow-api-krb5-refresh.sh --loop` or a cron/service job every 6 hours to keep `/var/run/flow-api.ccache` renewed.)*

---

### 3. Generate Asymmetric SSO Keypair

On `api1.example.com`, generate the `ECDSA P-256` (`ES256`) keypair:
```sh
FlowAPI -gen-sso-keys
```
Copy the generated `FLOW_UI_SSO_PRIVATE_KEY` for `flowUI` (`ui1.example.com`) and `FLOW_UI_SSO_PUBLIC_KEY` for `FlowAPI` (`api1.example.com`).

---

### 4. Configure `FlowAPI` on `api1.example.com` (`/usr/local/etc/flow-api/flow-api.env`)

```ini
# Network & Native TLS / mTLS
FLOW_API_ADDR=":8444"
FLOW_API_TLS_CERT="/usr/local/etc/flow-api/tls/api1.crt"
FLOW_API_TLS_KEY="/usr/local/etc/flow-api/tls/api1.key"
FLOW_API_TLS_CLIENT_CA="/usr/local/etc/flow-api/tls/example-ca.crt"
FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"
FLOW_API_TLS_SSO_ALLOWED_CNS="ui1.example.com"
# Optional hardening:
# FLOW_API_TLS_CRL_PATH="/usr/local/etc/flow-api/tls/example.crl"
# FLOW_API_TLS_MIN_VERSION="1.3"
# FLOW_API_DISABLE_SWAGGER="true"
# FLOW_API_LOGIN_RATE_LIMIT="10"
# FLOW_API_LOGIN_RATE_WINDOW="1m"

# JWT & Asymmetric SSO Verification
FLOW_API_JWT_SECRET="<generate-32-byte-random-hex-secret>"
FLOW_API_TOKEN_TTL="1h"
FLOW_AD_CACHE_TTL="2m"
FLOW_UI_SSO_PUBLIC_KEY="<base64-public-key-from-gen-sso-keys>"

# Active Directory & FreeBSD Kerberos
AD_DOMAIN="EXAMPLE"
AD_REALM="EXAMPLE.COM"
AD_DC_HOST="dc1.example.com"
AD_LDAP_BASE_DN="DC=example,DC=com"
KRB5_CONFIG="/etc/krb5.conf"
KRB5_KTNAME="/usr/local/etc/flow-api/tls/flowapi.keytab"
KRB5CCNAME="FILE:/var/run/flow-api.ccache"
```

---

### 5. Configure `flowUI` on `ui1.example.com` (`/usr/local/etc/flow-ui/flow-ui.env`)

```ini
# Frontend HTTPS Listener
ASPNETCORE_URLS="https://0.0.0.0:443"

# Upstream FlowAPI Connection & mTLS Client Cert
FLOW_API_URL="https://api1.example.com:8444"
FLOW_API_CA_CERT_PATH="/usr/local/etc/flow-ui/tls/example-ca.crt"
FLOW_API_CLIENT_CERT_PATH="/usr/local/etc/flow-ui/tls/flowui-client.crt"
FLOW_API_CLIENT_KEY_PATH="/usr/local/etc/flow-ui/tls/flowui-client.key"

# Windows Browser SSO (SPNEGO) + Signed ES256 Assertion
FLOW_UI_AUTH_MODE="Windows"
FLOW_UI_NEGOTIATE_SSO="true"
FLOW_UI_SSO_KEY_ID="ui1-2026"
FLOW_UI_SSO_PRIVATE_KEY_FILE="/usr/local/etc/flow-ui/tls/sso-private.pem"

# Active Directory & MIT Kerberos GSSAPI
AD_DOMAIN="EXAMPLE"
AD_REALM="EXAMPLE.COM"
KRB5_CONFIG="/etc/krb5.conf"
KRB5_KTNAME="/usr/local/etc/flow-ui/tls/flowui.keytab"
```

---

### 6. Grant AD Permissions & Verify

1. **Authorize an AD Security Group in your Metadata Database:**
   ```sql
   INSERT INTO dbo.flow_api_users (username, password_hash, permission, is_active, description)
   VALUES ('EXAMPLE\ETL_Admins', '__WINDOWS_INTEGRATED__', 'all', 1, 'AD ETL Administrators');
   ```

2. **Client Browser Intranet Zone:**
   Ensure `*.example.com` is in your Windows domain GPO **Local Intranet** zone (or Chrome/Edge `AuthServerAllowlist`) so browsers automatically send Kerberos `Negotiate` tickets to `https://ui1.example.com`.

3. **Verify End-to-End:**
   * **Test GSSAPI LDAP resolution on `api1.example.com`:**
     ```sh
     KRB5CCNAME=FILE:/var/run/flow-api.ccache ldapsearch -Y GSSAPI -H ldap://dc1.example.com -b "DC=example,DC=com" "(sAMAccountName=svc_flowapi)" dn
     ```
   * **Test API health & mTLS from `ui1.example.com`:**
     ```sh
     curl --cacert /usr/local/etc/flow-ui/tls/example-ca.crt \
          --cert /usr/local/etc/flow-ui/tls/flowui-client.crt \
          --key /usr/local/etc/flow-ui/tls/flowui-client.key \
          https://api1.example.com:8444/api/v1/auth/me
     ```
     *(Should return a structured `401` JSON response.)*
   * **Test Browser SSO:** Open `https://ui1.example.com` from a domain-joined Windows workstation and click **Browser Windows SSO**.

---

## Understanding `FLOW_API_TLS_REQUIRE_CLIENT_CERT`: `"true"` vs `"false"`

When `FLOW_API_TLS_CLIENT_CA` is configured, `FLOW_API_TLS_REQUIRE_CLIENT_CERT` controls how Go's TLS listener handles clients that do **not** present an Enterprise CA-signed client certificate:

| Aspect | `FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"` *(default)* | `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"` |
| :--- | :--- | :--- |
| **Go TLS `ClientAuth` mode** | `tls.VerifyClientCertIfGiven` | `tls.RequireAndVerifyClientCert` |
| **Transport encryption** | TLS 1.2+ server auth (same) | TLS 1.2+ mutual auth |
| **mTLS on `/api/v1/auth/sso-exchange`** | **Still strictly enforced** (`VerifySSOAssertion` requires a verified client cert whenever `FLOW_API_TLS_CLIENT_CA` is set) | **Strictly enforced** at both the TLS handshake and handler layer |
| **Invalid client cert presented** | Rejected during TLS handshake | Rejected during TLS handshake |
| **Public endpoints (`/swagger/`, `/docs/`, `/api/v1/openapi.json`, `/api/v1/health`, `/api/v1/auth/login`)** | Accessible over standard HTTPS without a client cert | **Blocked at TLS handshake** (`tls: client didn't provide a certificate`) unless a valid client cert is presented |
| **Protected API endpoints (`/api/v1/execute`, `/api/v1/artifacts/*`, etc.)** | Accessible with valid Bearer JWT or Basic Auth from any host that can reach the port | Requires **both** a valid Enterprise CA client cert **and** valid Bearer JWT / Basic Auth |
| **Stolen Bearer JWT / Basic Auth impact** | Usable from any network-reachable host | Unusable from hosts that do not possess a CA-signed client cert + private key |
| **Pre-auth attack surface** | Unauthenticated hosts can reach the HTTP router and `/api/v1/auth/login` | Unknown hosts are dropped during the TLS handshake before any HTTP parsing |

> **Note:** Trusting or passing the Root CA (`example-ca.crt`) only lets a client verify the **server's** certificate. It does **not** supply a client identity certificate. When `"true"` is set, every client must present a **client leaf certificate** (with Extended Key Usage `Client Authentication`, OID `1.3.6.1.5.5.7.3.2`) plus its matching private key signed by `FLOW_API_TLS_CLIENT_CA`.

### When to Choose Each Mode

* **Use `"false"` (with `FLOW_API_TLS_CLIENT_CA` set)** when human operators, browsers accessing `/swagger/`, or scripts without client certificates need to connect using Bearer JWT or Basic Auth, while still enforcing mTLS on `flowUI` → `FlowAPI` SSO exchanges. Restrict the `FlowAPI` port at the firewall (`pf`) to trusted subnets.
* **Use `"true"`** when `FlowAPI` is strictly a backend-to-backend service (only `flowUI` and enrolled mTLS clients should ever connect) and you want transport-level defense-in-depth against API discovery, login brute-forcing, and stolen tokens.

---

## Client Setup Examples When `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"`

First, ensure the client has a **client leaf certificate** (`client.crt` + `client.key`) signed by `EXAMPLE-DC1-CA` with the **Client Authentication (`1.3.6.1.5.5.7.3.2`)** EKU, plus the Enterprise CA bundle (`example-ca.crt`).

### 1. Browser Setup (Edge, Chrome, Firefox)

Browsers require the client certificate and private key packaged as a password-protected PKCS#12 (`.pfx` / `.p12`) file:

```sh
openssl pkcs12 -export \
  -inkey client.key \
  -in client.crt \
  -certfile example-ca.crt \
  -out flowapi-client.pfx
```

* **Windows (Edge & Chrome — uses the Windows Certificate Store):**
  1. Ensure `example-ca.crt` is installed in **Trusted Root Certification Authorities** (automatic on domain-joined Windows machines via AD GPO).
  2. Double-click `flowapi-client.pfx` (or run `Import-PfxCertificate -FilePath .\flowapi-client.pfx -CertStoreLocation Cert:\CurrentUser\My` in PowerShell) to import it into **Current User → Personal**.
  3. Restart the browser and navigate to `https://api1.example.com:8444/swagger/`. Select the imported client certificate when prompted.
* **macOS (Safari & Chrome):**
  1. Import `example-ca.crt` into **Keychain Access → System** and mark it *Always Trust*.
  2. Double-click `flowapi-client.pfx` to import it into the **login** keychain.
* **Firefox (uses its own certificate store):**
  1. Open **Settings → Privacy & Security → Certificates → View Certificates**.
  2. Under **Authorities**, import `example-ca.crt` (check *Trust this CA to identify websites*).
  3. Under **Your Certificates**, click **Import…** and select `flowapi-client.pfx`.

### 2. C# (.NET `HttpClient` / `SocketsHttpHandler`)

```csharp
using System.Net.Http.Headers;
using System.Net.Security;
using System.Security.Cryptography.X509Certificates;

// Load the client leaf cert + private key (PEM files; on Windows, copy to ephemeral/exportable storage if needed)
using var rawClientCert = X509Certificate2.CreateFromPemFile(
    "/path/to/client.crt",
    "/path/to/client.key");
// Note: On Windows, SChannel requires a persisted/PKCS12-backed key handle:
using var clientCert = X509CertificateLoader.LoadPkcs12(
    rawClientCert.Export(X509ContentType.Pkcs12),
    password: null);

// Optional: load the Enterprise CA if it is not installed in the OS trust store
var customCaCollection = new X509Certificate2Collection();
customCaCollection.ImportFromPemFile("/path/to/example-ca.crt");

using var handler = new SocketsHttpHandler
{
    SslOptions = new SslClientAuthenticationOptions
    {
        ClientCertificates = new X509CertificateCollection { clientCert },
        RemoteCertificateValidationCallback = (sender, cert, chain, errors) =>
        {
            if (errors == SslPolicyErrors.None)
                return true;
            if (cert is null)
                return false;

            using var customChain = new X509Chain();
            customChain.ChainPolicy.TrustMode = X509ChainTrustMode.CustomRootTrust;
            customChain.ChainPolicy.CustomTrustStore.AddRange(customCaCollection);
            customChain.ChainPolicy.RevocationMode = X509RevocationMode.NoCheck;
            return customChain.Build(new X509Certificate2(cert));
        }
    }
};

using var http = new HttpClient(handler)
{
    BaseAddress = new Uri("https://api1.example.com:8444")
};

// Authenticate with a Bearer JWT (or BasicAuth)
http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Bearer", "<your-jwt-token>");

using var resp = await http.GetAsync("/api/v1/auth/me");
Console.WriteLine($"{(int)resp.StatusCode}: {await resp.Content.ReadAsStringAsync()}");
```

*(If you already have a `.pfx` file instead of PEM files, replace the `CreateFromPemFile` lines with `X509CertificateLoader.LoadPkcs12FromFile("/path/to/flowapi-client.pfx", "pfx-password")`.)*

### 3. `curl`

* **With PEM client certificate and key:**
  ```sh
  # Access Swagger UI / OpenAPI spec
  curl --cacert /path/to/example-ca.crt \
       --cert /path/to/client.crt \
       --key /path/to/client.key \
       https://api1.example.com:8444/swagger/

  # Call an authenticated API endpoint with Bearer JWT
  curl --cacert /path/to/example-ca.crt \
       --cert /path/to/client.crt \
       --key /path/to/client.key \
       -H "Authorization: Bearer <your-jwt-token>" \
       https://api1.example.com:8444/api/v1/auth/me
  ```

* **With a PKCS#12 (`.pfx` / `.p12`) bundle:**
  ```sh
  curl --cacert /path/to/example-ca.crt \
       --cert-type P12 \
       --cert /path/to/flowapi-client.pfx:<pfx-password> \
       https://api1.example.com:8444/api/v1/health
  ```

---

## Supporting Multiple mTLS Clients & Multiple `flowUI` Servers

`FlowAPI` does **not** pin a single client certificate or Common Name (CN). Instead, it loads `FLOW_API_TLS_CLIENT_CA` into a Go `x509.CertPool` and accepts **any** valid, unexpired client certificate with the **Client Authentication (`1.3.6.1.5.5.7.3.2`)** EKU that chains to a CA in that bundle.

1. **Issue Unique Client Certificates per Host / Client:**
   * Rather than copying one private key across machines, issue a dedicated client certificate from `EXAMPLE-DC1-CA` for each consumer (e.g., `ui1-client`, `ui2-client`, `ci-runner-1`, individual operator browsers).
   * No configuration change or restart is required on `api1.example.com` when adding new clients signed by the same CA.

2. **Adding Additional `flowUI` Servers (e.g., `ui2.example.com`):**
   * Register its own SPN and keytab (`HTTP/ui2.example.com@EXAMPLE.COM` → `flowui-ui2.keytab`).
   * Issue its own server cert (`ui2.crt` / `ui2.key`) and mTLS client cert (`ui2-client.crt` / `ui2-client.key`), and add `ui2.example.com` to `FLOW_API_TLS_SSO_ALLOWED_CNS="ui1.example.com,ui2.example.com"` on `api1.example.com`.
   * Generate a dedicated SSO keypair (`FlowAPI -gen-sso-keys`), set `FLOW_UI_SSO_KEY_ID="ui2-2026"` + `FLOW_UI_SSO_PRIVATE_KEY_FILE` on `ui2.example.com`, and add both public keys to `FLOW_UI_SSO_PUBLIC_KEYS` (`{"ui1-2026":"...","ui2-2026":"..."}`) on `api1.example.com` for zero-downtime key rotation and per-node isolation.

3. **Trusting Multiple CAs in `FLOW_API_TLS_CLIENT_CA` (Optional):**
   * If client certificates are issued by more than one Root or Subordinate CA, concatenate their PEM certificates into the single `FLOW_API_TLS_CLIENT_CA` bundle and restart `FlowAPI`:
     ```sh
     cat example-root-ca.crt example-sub-ca.crt > /usr/local/etc/flow-api/tls/example-ca.crt
     chmod 600 /usr/local/etc/flow-api/tls/example-ca.crt
     ```

