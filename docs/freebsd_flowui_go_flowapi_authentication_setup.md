# FlowUI & FlowAPI Authentication Configuration Guide (`fbsd1.rsyslab.com`)

Based on the `FlowAPI` `AUTHENTICATION_ARCHITECTURE.md` specification, both `FlowAPI` and `flowUI` support cross-platform Active Directory authentication with native TLS/mTLS, Kerberos/SPNEGO, and `ES256` signed SSO assertions on FreeBSD without requiring Samba/Winbind domain joins.

---

## Architectural Recommendation for `fbsd1.rsyslab.com`

1. **Co-located Single-Host Topology with Mutual TLS (`mTLS`):**
   * Run **`flowUI`** on `:443` (or `:8443`) as the user-facing HTTPS portal and **`FlowAPI`** on `:8444` (or `127.0.0.1:8444` if external CLI/Swagger clients do not connect directly to the API).
   * Enable **mTLS (`FLOW_API_TLS_CLIENT_CA`)** alongside the **asymmetric `ES256` SSO keypair (`FLOW_UI_SSO_PRIVATE_KEY` / `FLOW_UI_SSO_PUBLIC_KEY`)**. Because `FlowAPI` never trusts raw loopback headers (`X-Flow-Windows-User`), binding `/api/v1/auth/sso-exchange` to both a verified Enterprise CA client certificate and a 30-second single-use `ES256` JWT prevents any co-located script or process on `fbsd1` from impersonating users.

2. **Pure-Go Kerberos + `ldapsearch -Y GSSAPI` (No Samba/Winbind Needed):**
   * On FreeBSD, `FlowAPI` validates interactive AD passwords via pure-Go `gokrb5/v8` Kerberos `AS-REQ` directly against your Windows Server 2019 KDC (port `88`) and resolves transitive nested AD groups via GSSAPI-authenticated `ldapsearch` using a refreshed service ticket (`KRB5CCNAME`).

3. **Certificate Template Strategy on Windows Server 2019 CA:**
   * Your existing **FreeBSD WebServer** template handles Server Authentication (`1.3.6.1.5.5.7.3.1`) for `fbsd1.rsyslab.com` (used by both `flowUI` and `FlowAPI`).
   * For mTLS between `flowUI` and `FlowAPI`, ensure your template also includes **Client Authentication (`1.3.6.1.5.5.7.3.2`)** in Application Policies (Extended Key Usage), or duplicate it into a dedicated **Client Auth** template so `flowUI` can present a verified client certificate to `FlowAPI`.

---

## Step-by-Step Configuration Guide

### 1. Windows Server 2019: Active Directory, Keytabs & Enterprise CA

Run the following commands on your Windows Server 2019 Domain Controller / CA (replace `RSYSLAB` / `RSYSLAB.COM` if your NetBIOS/realm names differ):

1. **Create Service Accounts & Register SPNs:**
   Create two standard domain service accounts (`svc_flowui` and `svc_flowapi` with *"Password never expires"* and **AES-256 Kerberos** enabled), then map their HTTP SPNs:
   ```powershell
   setspn -S HTTP/fbsd1.rsyslab.com RSYSLAB\svc_flowui
   setspn -S HTTP/flowapi.rsyslab.com RSYSLAB\svc_flowapi
   ```
   *(Recommendation: Create a DNS CNAME `flowapi.rsyslab.com -> fbsd1.rsyslab.com` so `svc_flowui` and `svc_flowapi` have completely isolated Kerberos principals without duplicate SPN collisions on the same hostname.)*

2. **Export Keytabs for FreeBSD:**
   ```powershell
   ktpass /princ HTTP/fbsd1.rsyslab.com@RSYSLAB.COM /mapuser RSYSLAB\svc_flowui /crypto AES256-SHA1 /ptype KRB5_NT_PRINCIPAL /pass * /out flowui.keytab

   ktpass /princ HTTP/flowapi.rsyslab.com@RSYSLAB.COM /mapuser RSYSLAB\svc_flowapi /crypto AES256-SHA1 /ptype KRB5_NT_PRINCIPAL /pass * /out flowapi.keytab
   ```

3. **Issue Certificates from Your Enterprise CA:**
   * **Enterprise Root/Intermediate CA Bundle:** Export your Windows CA root (and any intermediate CA) in **Base-64 encoded X.509 (`.cer`)** format and concatenate them into `rsyslab-ca.crt`.
   * **Server Certificate (`fbsd1.crt` / `fbsd1.key`):** Request a certificate using your **FreeBSD WebServer** template with Subject `CN=fbsd1.rsyslab.com` and SANs `DNS:fbsd1.rsyslab.com, DNS:flowapi.rsyslab.com`. Export with private key and convert to PEM:
     ```sh
     openssl pkcs12 -in fbsd1.pfx -nocerts -nodes -out fbsd1.key
     openssl pkcs12 -in fbsd1.pfx -nokeys -out fbsd1.crt
     ```
   * **Client mTLS Certificate (`flowui-client.crt` / `flowui-client.key`):** Issue a certificate with Client Authentication EKU for `CN=flowui.rsyslab.com` (or reuse `fbsd1.crt`/`fbsd1.key` if your WebServer template includes both Server and Client Authentication EKUs).

---

### 2. FreeBSD (`fbsd1.rsyslab.com`): OS Prerequisites & Kerberos

1. **Install Required Packages:**
   `FlowAPI` uses `ldapsearch -Y GSSAPI` on FreeBSD for transitive AD group resolution, and `flowUI` requires `.NET 10` runtime dependencies + MIT Kerberos:
   ```sh
   pkg install -y krb5 openldap26-client cyrus-sasl-gssapi ca_root_nss
   ```

2. **Configure `/etc/krb5.conf`:**
   ```ini
   [libdefaults]
       default_realm = RSYSLAB.COM
       dns_lookup_realm = false
       dns_lookup_kdc = true
       ticket_lifetime = 24h
       renew_lifetime = 7d
       forwardable = true

   [realms]
       RSYSLAB.COM = {
           kdc = dc1.rsyslab.com
           admin_server = dc1.rsyslab.com
       }

   [domain_realm]
       .rsyslab.com = RSYSLAB.COM
       rsyslab.com = RSYSLAB.COM
   ```

3. **Stage TLS Certs, Keytabs, and Trust Store on FreeBSD:**
   ```sh
   mkdir -p /usr/local/etc/flow-api/tls /usr/local/etc/flow-ui/tls
   chmod 700 /usr/local/etc/flow-api/tls /usr/local/etc/flow-ui/tls

   # Install Enterprise CA into FreeBSD system trust store so .NET 10 trusts it natively
   cp rsyslab-ca.crt /usr/local/share/certs/rsyslab-ca.crt
   certctl rehash

   # Copy server/client certs & keytabs with strict permissions
   cp rsyslab-ca.crt fbsd1.crt fbsd1.key flowapi.keytab /usr/local/etc/flow-api/tls/
   cp rsyslab-ca.crt fbsd1.crt fbsd1.key flowui-client.crt flowui-client.key flowui.keytab /usr/local/etc/flow-ui/tls/
   chmod 600 /usr/local/etc/flow-api/tls/* /usr/local/etc/flow-ui/tls/*
   ```

4. **Initialize & Maintain Service TGT Cache (`KRB5CCNAME`):**
   `FlowAPI` needs an active Kerberos ticket cache (`KRB5CCNAME`) to query Active Directory via `ldapsearch -Y GSSAPI`:
   ```sh
   kinit -kt /usr/local/etc/flow-api/tls/flowapi.keytab -c /var/run/flow-api.ccache HTTP/flowapi.rsyslab.com@RSYSLAB.COM
   ```
   *(Run `flow-api-krb5-refresh.sh --loop` or a cron/service job every 6 hours to keep `/var/run/flow-api.ccache` renewed.)*

---

### 3. Generate Asymmetric SSO Keypair

On `fbsd1.rsyslab.com`, generate the `ECDSA P-256` (`ES256`) keypair:
```sh
FlowAPI -gen-sso-keys
```
Copy the generated `FLOW_UI_SSO_PRIVATE_KEY` for `flowUI` and `FLOW_UI_SSO_PUBLIC_KEY` for `FlowAPI`.

---

### 4. Configure `FlowAPI` (`/usr/local/etc/flow-api/flow-api.env`)

```ini
# Network & Native TLS / mTLS
FLOW_API_ADDR=":8444"
FLOW_API_TLS_CERT="/usr/local/etc/flow-api/tls/fbsd1.crt"
FLOW_API_TLS_KEY="/usr/local/etc/flow-api/tls/fbsd1.key"
FLOW_API_TLS_CLIENT_CA="/usr/local/etc/flow-api/tls/rsyslab-ca.crt"
FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"

# JWT & Asymmetric SSO Verification
FLOW_API_JWT_SECRET="<generate-32-byte-random-hex-secret>"
FLOW_API_TOKEN_TTL="1h"
FLOW_AD_CACHE_TTL="2m"
FLOW_UI_SSO_PUBLIC_KEY="<base64-public-key-from-gen-sso-keys>"

# Active Directory & FreeBSD Kerberos
AD_DOMAIN="RSYSLAB"
AD_REALM="RSYSLAB.COM"
AD_DC_HOST="dc1.rsyslab.com"
AD_LDAP_BASE_DN="DC=rsyslab,DC=com"
KRB5_CONFIG="/etc/krb5.conf"
KRB5_KTNAME="/usr/local/etc/flow-api/tls/flowapi.keytab"
KRB5CCNAME="FILE:/var/run/flow-api.ccache"
```

---

### 5. Configure `flowUI` (`/usr/local/etc/flow-ui/flow-ui.env`)

```ini
# Frontend HTTPS Listener
ASPNETCORE_URLS="https://0.0.0.0:443"
ASPNETCORE_Kestrel__Certificates__Default__Path="/usr/local/etc/flow-ui/tls/fbsd1.crt"
ASPNETCORE_Kestrel__Certificates__Default__KeyPath="/usr/local/etc/flow-ui/tls/fbsd1.key"

# Upstream FlowAPI Connection & mTLS Client Cert
FLOW_API_URL="https://flowapi.rsyslab.com:8444"
FLOW_API_CA_CERT_PATH="/usr/local/etc/flow-ui/tls/rsyslab-ca.crt"
FLOW_API_CLIENT_CERT_PATH="/usr/local/etc/flow-ui/tls/flowui-client.crt"
FLOW_API_CLIENT_KEY_PATH="/usr/local/etc/flow-ui/tls/flowui-client.key"

# Windows Browser SSO (SPNEGO) + Signed ES256 Assertion
FLOW_UI_AUTH_MODE="Windows"
FLOW_UI_NEGOTIATE_SSO="true"
FLOW_UI_SSO_PRIVATE_KEY="<base64-private-key-from-gen-sso-keys>"

# Active Directory & MIT Kerberos GSSAPI
AD_DOMAIN="RSYSLAB"
AD_REALM="RSYSLAB.COM"
KRB5_CONFIG="/etc/krb5.conf"
KRB5_KTNAME="/usr/local/etc/flow-ui/tls/flowui.keytab"
```

---

### 6. Grant AD Permissions & Verify

1. **Authorize an AD Security Group in your Metadata Database:**
   ```sql
   INSERT INTO dbo.flow_api_users (username, password_hash, permission, is_active, description)
   VALUES ('RSYSLAB\ETL_Admins', '__WINDOWS_INTEGRATED__', 'all', 1, 'AD ETL Administrators');
   ```

2. **Client Browser Intranet Zone:**
   Ensure `*.rsyslab.com` is in your Windows domain GPO **Local Intranet** zone (or Chrome/Edge `AuthServerAllowlist`) so browsers automatically send Kerberos `Negotiate` tickets to `https://fbsd1.rsyslab.com`.

3. **Verify End-to-End:**
   * **Test GSSAPI LDAP resolution on FreeBSD:**
     ```sh
     KRB5CCNAME=FILE:/var/run/flow-api.ccache ldapsearch -Y GSSAPI -H ldap://dc1.rsyslab.com -b "DC=rsyslab,DC=com" "(sAMAccountName=svc_flowapi)" dn
     ```
   * **Test API health & mTLS:**
     ```sh
     curl --cacert /usr/local/etc/flow-api/tls/rsyslab-ca.crt \
          --cert /usr/local/etc/flow-ui/tls/flowui-client.crt \
          --key /usr/local/etc/flow-ui/tls/flowui-client.key \
          https://flowapi.rsyslab.com:8444/api/v1/auth/me
     ```
     *(Should return a structured `401` JSON response.)*
   * **Test Browser SSO:** Open `https://fbsd1.rsyslab.com` from a domain-joined Windows workstation and click **Browser Windows SSO**.