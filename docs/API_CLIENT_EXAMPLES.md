# `FlowAPI` Client Integration Guide: Authentication, Certificates & Running Jobs

This guide shows how to authenticate to **`FlowAPI`** (`v1.6.0`), configure TLS / mTLS certificates, list and inspect pipelines (jobs), execute jobs synchronously or via live SSE streaming, and revoke session tokens using **`curl`**, **C# (.NET 10)**, **Go**, and **Python**.

All examples use generic hostnames (`api1.example.com:8444`) and Active Directory domain (`EXAMPLE` / `EXAMPLE.COM`). Replace them with your environment's values.

---

## 1. Authentication Methods Overview

| Method | Flow | Endpoint / Header | Best For |
| :--- | :--- | :--- | :--- |
| **1. `ApiBasic` (Local Account)** | Exchange local DB credentials for a Bearer JWT, or send `Basic` per request | `POST /api/v1/auth/login` (`"provider":"local"`) or `Authorization: Basic ...` | Service accounts, CI/CD scripts, non-AD environments |
| **2. Windows AD / Credentials** | Exchange AD username (`EXAMPLE\alice` or `alice@example.com`) + password for a Bearer JWT (validated via Windows `LogonUserW` or Unix Kerberos `AS-REQ`) | `POST /api/v1/auth/login` (`"provider":"ad"`) | Cross-platform apps, scripts, or non-domain hosts authenticating AD users |
| **3. API Windows Integrated SSO (`Negotiate`)** | Passwordless Kerberos SPNEGO directly against `FlowAPI` (`HTTP/api1.example.com`) | `Authorization: Negotiate <SPNEGO>` | Domain-joined Windows hosts (SSPI) or Linux/macOS/FreeBSD clients with `kinit` |
| **4. Signed SSO Assertion (`FlowUI` → `FlowAPI`)** | Short-lived 30s single-use `ES256`/`Ed25519` JWT (`aud="FlowAPI"`) + mTLS client cert | `POST /api/v1/auth/sso-exchange` | Trusted web portals like `FlowUI` exchanging Browser SSO identities |

> **Recommendation:** For `ApiBasic` and `Windows AD / Credentials`, prefer `POST /api/v1/auth/login` to obtain a short-lived `HS256` **Bearer JWT** and call `POST /api/v1/auth/logout` when done—this avoids sending passwords on every request and enables immediate server-side revocation (`flow_api_token_state`).

---

## 2. Certificate & Kerberos Prerequisites

### A. Trusting the API Server's HTTPS Certificate (Enterprise CA)
When `FlowAPI` runs with native HTTPS (`FLOW_API_TLS_CERT` / `FLOW_API_TLS_KEY`) signed by an internal Enterprise CA (such as Windows Server AD CS `EXAMPLE-DC1-CA`):
1. Obtain the Base-64 PEM Root/Intermediate CA bundle (`example-ca.crt`).
2. Either install it into your OS trust store:
   - **Windows:** Automatic on domain-joined machines via AD GPO (or import into *Local Machine → Trusted Root Certification Authorities*).
   - **Linux (Debian/Ubuntu):** `sudo cp example-ca.crt /usr/local/share/ca-certificates/ && sudo update-ca-certificates`
   - **FreeBSD:** `sudo cp example-ca.crt /usr/local/share/certs/ && sudo certctl rehash`
   - **macOS:** Import into *Keychain Access → System* and mark *Always Trust*.
3. Or pass `example-ca.crt` explicitly to your HTTP client (shown in every example below).

### B. Client Certificates for Mutual TLS (`mTLS`)
You only need a **client leaf certificate** (`client.crt` + `client.key`, or `client.pfx`) when:
- `FlowAPI` has `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"` (all routes require mTLS), **or**
- You are calling `/api/v1/auth/sso-exchange` while `FLOW_API_TLS_CLIENT_CA` is configured.

> **Important:** Trusting `example-ca.crt` only verifies the *server*. For mTLS, the client must present a **leaf certificate** signed by `FLOW_API_TLS_CLIENT_CA` with Extended Key Usage **`Client Authentication` (`1.3.6.1.5.5.7.3.2`)** plus its private key. If `FLOW_API_TLS_ALLOWED_CLIENT_CNS` or `FLOW_API_TLS_SSO_ALLOWED_CNS` is set on `FlowAPI`, the leaf cert's CN or DNS SAN must match an allowed entry.

* **Verify a client cert has Client Authentication EKU:**
  ```sh
  openssl x509 -in client.crt -noout -text | grep -A 2 "Extended Key Usage"
  ```
* **Convert a Windows `.pfx` to PEM (`client.crt` + `client.key`) for `curl`, Go, and Python:**
  ```sh
  openssl pkcs12 -in client.pfx -nocerts -nodes -out client.key && chmod 600 client.key
  openssl pkcs12 -in client.pfx -nokeys -out client.crt
  ```
* **Convert PEM to `.pfx` for Windows / .NET SChannel / Browsers:**
  ```sh
  openssl pkcs12 -export -inkey client.key -in client.crt -certfile example-ca.crt -out client.pfx
  ```

### C. Prerequisites for API Windows Integrated SSO (`Negotiate` / Kerberos SPNEGO)
1. **Server (`api1.example.com`):** Must have its HTTP SPN registered (`setspn -S HTTP/api1.example.com EXAMPLE\svc_flowapi`) and either run as that AD service account on Windows or have `KRB5_KTNAME` configured on Linux/FreeBSD.
2. **Client:**
   - **Domain-joined Windows:** Automatic via Windows SSPI using the signed-in user's Kerberos TGT.
   - **Linux / FreeBSD / macOS:** Run `kinit alice@EXAMPLE.COM` first so a valid TGT exists in `KRB5CCNAME`, and always connect via the **FQDN** (`https://api1.example.com:8444`, never an IP address or `localhost`).

### D. Configuring `FlowUI` ↔ `FlowAPI` When `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"`

When `FlowAPI` enforces mTLS on all routes, set the following environment variables on both sides and restart both services:

* **On `FlowAPI` (`flow-api.env`):**
  ```ini
  FLOW_API_TLS_CERT="/usr/local/etc/flow-api/tls/api1.crt"
  FLOW_API_TLS_KEY="/usr/local/etc/flow-api/tls/api1.key"
  FLOW_API_TLS_CLIENT_CA="/usr/local/etc/flow-api/tls/example-ca.crt"
  FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"
  # Optional allowlists (if set, must include FlowUI's client cert CN or DNS SAN):
  # FLOW_API_TLS_ALLOWED_CLIENT_CNS="ui1.example.com"
  # FLOW_API_TLS_SSO_ALLOWED_CNS="ui1.example.com"
  ```

* **On `FlowUI` (`flow-ui.env`) — PEM cert + key (Linux / FreeBSD / Windows):**
  ```ini
  FLOW_API_URL="https://api1.example.com:8444"
  FLOW_API_CA_CERT_PATH="/usr/local/etc/flow-ui/tls/example-ca.crt"
  FLOW_API_CLIENT_CERT_PATH="/usr/local/etc/flow-ui/tls/flowui-client.crt"
  FLOW_API_CLIENT_KEY_PATH="/usr/local/etc/flow-ui/tls/flowui-client.key"
  # FLOW_API_CLIENT_CERT_PASSWORD=""  # only if the PEM key is password-encrypted
  ```

* **Or on `FlowUI` (`flow-ui.env`) — PKCS#12 (`.pfx` / `.p12`, common on Windows):**
  ```ini
  FLOW_API_URL="https://api1.example.com:8444"
  FLOW_API_CA_CERT_PATH="C:\ProgramData\ETL Madness\Flow UI\tls\example-ca.crt"
  FLOW_API_CLIENT_CERT_PATH="C:\ProgramData\ETL Madness\Flow UI\tls\flowui-client.pfx"
  FLOW_API_CLIENT_CERT_PASSWORD="<pfx-password>"
  ```
  *(With `.pfx`/`.p12`, `FLOW_API_CLIENT_KEY_PATH` is not needed. `FLOW_API_CA_CERT_PATH` can also be omitted if `example-ca.crt` is already in the OS trust store. Ensure the `flowui` service user has read permissions—e.g. `chmod 600`—on the cert/key files.)*

---

## 3. Core API Endpoints Used in Examples

| Action | Method & Path | Payload / Notes |
| :--- | :--- | :--- |
| **Login (`ApiBasic` or `AD`)** | `POST /api/v1/auth/login` | `{"username":"...","password":"...","provider":"local\|ad\|auto"}` → returns `token` |
| **Inspect Identity** | `GET /api/v1/auth/me` | Verifies Bearer JWT, Negotiate SPNEGO, or BasicAuth |
| **List Pipelines (Jobs)** | `GET /api/v1/artifacts/pipeline` | Returns JSON list of pipelines visible under your ACLs |
| **Get Pipeline Definition** | `GET /api/v1/artifacts/pipeline/{name}` | Returns pipeline XML and metadata (`?decrypt=true` if encrypted) |
| **Run Job (Synchronous)** | `POST /api/v1/execute` | `{"file":"daily_etl","format":"json","vars":{"RUN_DATE":"2026-12-18"},"node_output":true}` |
| **Run Job (Live SSE Stream)** | `POST /api/v1/execute/stream` | Same body; streams `text/event-stream` progress events |
| **List Recent Job Runs** | `GET /api/v1/runs?limit=20` | Queries `pipeline_runs` telemetry |
| **Logout (Revoke JWT)** | `POST /api/v1/auth/logout` | Immediately revokes the Bearer JWT (`flow_api_token_state`) |

---

## 4. `curl` Examples

Set common TLS variables (omit `--cert` / `--key` if `FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"`):
```sh
API_URL="https://api1.example.com:8444"
TLS_OPTS="--cacert /path/to/example-ca.crt"
# If FLOW_API_TLS_REQUIRE_CLIENT_CERT="true", include client cert + key:
# TLS_OPTS="--cacert /path/to/example-ca.crt --cert /path/to/client.crt --key /path/to/client.key"
```

### 4.1 Login with `ApiBasic` (Local Account) → Bearer JWT
```sh
TOKEN=$(curl -sS $TLS_OPTS -X POST "$API_URL/api/v1/auth/login" \
  -H "Content-Type: application/json" \
  -d '{"username":"etl_bot","password":"StrongLocalPassword!","provider":"local"}' \
  | jq -r '.token')
```
*(Or call any endpoint directly with BasicAuth without logging in first: `curl $TLS_OPTS -u 'etl_bot:StrongLocalPassword!' "$API_URL/api/v1/artifacts/pipeline"`.)*

### 4.2 Login with Windows AD / Credentials → Bearer JWT
```sh
TOKEN=$(curl -sS $TLS_OPTS -X POST "$API_URL/api/v1/auth/login" \
  -H "Content-Type: application/json" \
  -d '{"username":"EXAMPLE\\alice","password":"ADPassword!","provider":"ad"}' \
  | jq -r '.token')
```

### 4.3 API Windows Integrated SSO (`Negotiate` / Kerberos SPNEGO)
```sh
# On Linux/FreeBSD/macOS, acquire a Kerberos TGT first:
# kinit alice@EXAMPLE.COM

# Verify identity and list pipelines using passwordless Kerberos SPNEGO:
curl -sS $TLS_OPTS --negotiate -u : "$API_URL/api/v1/auth/me"
curl -sS $TLS_OPTS --negotiate -u : "$API_URL/api/v1/artifacts/pipeline"

# Run a job directly via Kerberos Negotiate:
curl -sS $TLS_OPTS --negotiate -u : -X POST "$API_URL/api/v1/execute" \
  -H "Content-Type: application/json" \
  -d '{"file":"daily_etl","format":"json","vars":{"RUN_DATE":"2026-12-18"},"node_output":true}'
```

### 4.4 List Jobs, Get Job, Run Job, Stream SSE & Logout (Using Bearer `$TOKEN`)
```sh
# 1. List pipelines
curl -sS $TLS_OPTS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/artifacts/pipeline"

# 2. Get a specific pipeline by name
curl -sS $TLS_OPTS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/artifacts/pipeline/daily_etl"

# 3. Run a pipeline synchronously
curl -sS $TLS_OPTS -X POST "$API_URL/api/v1/execute" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"file":"daily_etl","format":"json","vars":{"RUN_DATE":"2026-12-18"},"node_output":true}'

# 4. Run a pipeline with live SSE streaming (-N disables buffering)
curl -N -sS $TLS_OPTS -X POST "$API_URL/api/v1/execute/stream" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"file":"daily_etl","format":"json","node_output":true}'

# 5. Query recent job runs
curl -sS $TLS_OPTS -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/runs?limit=10"

# 6. Logout (revoke Bearer JWT immediately)
curl -sS $TLS_OPTS -X POST -H "Authorization: Bearer $TOKEN" "$API_URL/api/v1/auth/logout"
```

---

## 5. C# (.NET 10) Examples

Works on Windows, Linux, FreeBSD, and macOS using built-in `System.Net.Http` (no extra NuGet packages required).

```csharp
using System.Net;
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Net.Security;
using System.Security.Authentication;
using System.Security.Cryptography.X509Certificates;
using System.Text;
using System.Text.Json;

// 1. Build a reusable SocketsHttpHandler supporting Enterprise CA, optional mTLS, and optional Kerberos Negotiate SSO
static SocketsHttpHandler CreateFlowApiHandler(
    string? caCertPath = null,
    string? clientCertPath = null,
    string? clientKeyPath = null,
    string? clientCertPassword = null,
    bool useWindowsIntegratedSso = false)
{
    var handler = new SocketsHttpHandler
    {
        // Enables automatic Kerberos/SPNEGO Negotiate (Windows SSPI or Unix GSSAPI kinit)
        UseDefaultCredentials = useWindowsIntegratedSso,
        Credentials = useWindowsIntegratedSso ? CredentialCache.DefaultNetworkCredentials : null
    };
    handler.SslOptions.EnabledSslProtocols = SslProtocols.Tls12 | SslProtocols.Tls13;

    // Optional mTLS client certificate (required when FLOW_API_TLS_REQUIRE_CLIENT_CERT="true")
    if (!string.IsNullOrWhiteSpace(clientCertPath))
    {
        X509Certificate2 clientCert;
        if (clientCertPath.EndsWith(".pfx", StringComparison.OrdinalIgnoreCase) ||
            clientCertPath.EndsWith(".p12", StringComparison.OrdinalIgnoreCase))
        {
            clientCert = X509CertificateLoader.LoadPkcs12FromFile(clientCertPath, clientCertPassword);
        }
        else
        {
            using var pem = string.IsNullOrEmpty(clientCertPassword)
                ? X509Certificate2.CreateFromPemFile(clientCertPath, clientKeyPath)
                : X509Certificate2.CreateFromEncryptedPemFile(clientCertPath, clientCertPassword, clientKeyPath);
            // Re-import via PKCS#12 so Windows SChannel can access the private key during mTLS
            clientCert = X509CertificateLoader.LoadPkcs12(pem.Export(X509ContentType.Pfx), password: null);
        }
        handler.SslOptions.ClientCertificates = new X509CertificateCollection { clientCert };
    }

    // Optional custom Enterprise Root/Intermediate CA validation
    if (!string.IsNullOrWhiteSpace(caCertPath))
    {
        var customCAs = new X509Certificate2Collection();
        customCAs.ImportFromPemFile(caCertPath);
        handler.SslOptions.RemoteCertificateValidationCallback = (_, cert, _, errors) =>
        {
            if (errors == SslPolicyErrors.None) return true;
            if (cert is null || (errors & ~SslPolicyErrors.RemoteCertificateChainErrors) != 0) return false;

            using var chain = new X509Chain();
            chain.ChainPolicy.TrustMode = X509ChainTrustMode.CustomRootTrust;
            chain.ChainPolicy.CustomTrustStore.AddRange(customCAs);
            chain.ChainPolicy.RevocationMode = X509RevocationMode.NoCheck;
            return chain.Build(new X509Certificate2(cert));
        };
    }

    return handler;
}

const string apiBaseUrl = "https://api1.example.com:8444";

// --- Option A: ApiBasic (provider="local") OR Windows AD / Credentials (provider="ad") -> Bearer JWT ---
using (var handler = CreateFlowApiHandler(
    caCertPath: "/path/to/example-ca.crt",
    clientCertPath: null /* or "/path/to/client.pfx" when mTLS required */))
using (var http = new HttpClient(handler) { BaseAddress = new Uri(apiBaseUrl) })
{
    // Swap provider to "local" for ApiBasic or "ad" for Active Directory credentials:
    using var loginResp = await http.PostAsJsonAsync("/api/v1/auth/login", new
    {
        username = @"EXAMPLE\alice",
        password = "ADPassword!",
        provider = "ad" // or "local" for ApiBasic
    });
    loginResp.EnsureSuccessStatusCode();

    using var loginDoc = JsonDocument.Parse(await loginResp.Content.ReadAsStringAsync());
    var token = loginDoc.RootElement.GetProperty("token").GetString()!;
    http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Bearer", token);

    // List pipelines
    var pipelinesJson = await http.GetStringAsync("/api/v1/artifacts/pipeline");
    Console.WriteLine($"Pipelines: {pipelinesJson}");

    // Get a single pipeline
    var pipelineJson = await http.GetStringAsync("/api/v1/artifacts/pipeline/daily_etl");
    Console.WriteLine($"Pipeline detail: {pipelineJson}");

    // Run a job synchronously
    using var execResp = await http.PostAsJsonAsync("/api/v1/execute", new
    {
        file = "daily_etl",
        format = "json",
        vars = new Dictionary<string, string> { ["RUN_DATE"] = "2026-12-18" },
        node_output = true
    });
    execResp.EnsureSuccessStatusCode();
    Console.WriteLine($"Execution result: {await execResp.Content.ReadAsStringAsync()}");

    // Logout (revoke JWT)
    using var logoutResp = await http.PostAsync("/api/v1/auth/logout", content: null);
    logoutResp.EnsureSuccessStatusCode();
}

// --- Option B: API Windows Integrated SSO (Kerberos Negotiate, no password) ---
using (var ssoHandler = CreateFlowApiHandler(
    caCertPath: "/path/to/example-ca.crt",
    useWindowsIntegratedSso: true))
using (var ssoHttp = new HttpClient(ssoHandler) { BaseAddress = new Uri(apiBaseUrl) })
{
    Console.WriteLine("SSO Identity: " + await ssoHttp.GetStringAsync("/api/v1/auth/me"));
    using var execResp = await ssoHttp.PostAsJsonAsync("/api/v1/execute", new
    {
        file = "daily_etl",
        format = "json"
    });
    execResp.EnsureSuccessStatusCode();
    Console.WriteLine("SSO Run Result: " + await execResp.Content.ReadAsStringAsync());
}

// --- Option C: Direct ApiBasic Header (no /auth/login round-trip) ---
using (var basicHandler = CreateFlowApiHandler(caCertPath: "/path/to/example-ca.crt"))
using (var basicHttp = new HttpClient(basicHandler) { BaseAddress = new Uri(apiBaseUrl) })
{
    var b64 = Convert.ToBase64String(Encoding.UTF8.GetBytes("etl_bot:StrongLocalPassword!"));
    basicHttp.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Basic", b64);
    Console.WriteLine("Basic Pipelines: " + await basicHttp.GetStringAsync("/api/v1/artifacts/pipeline"));
}
```

---

## 6. Go Examples

### 6.1 `ApiBasic` & Windows AD / Credentials (Standard Library Only)

```go
package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func newFlowHTTPClient(caCertPath, clientCertPath, clientKeyPath string) (*http.Client, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}

	if caCertPath != "" {
		caPEM, err := os.ReadFile(caCertPath)
		if err != nil {
			return nil, fmt.Errorf("read CA cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no valid CA certs in %s", caCertPath)
		}
		tlsCfg.RootCAs = pool
	}

	// Optional mTLS client cert (required when FLOW_API_TLS_REQUIRE_CLIENT_CERT="true")
	if clientCertPath != "" && clientKeyPath != "" {
		kp, err := tls.LoadX509KeyPair(clientCertPath, clientKeyPath)
		if err != nil {
			return nil, fmt.Errorf("load client cert/key: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{kp}
	}

	return &http.Client{
		Timeout:   5 * time.Minute,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}, nil
}

func main() {
	const baseURL = "https://api1.example.com:8444"

	// Omit clientCertPath/clientKeyPath if FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"
	client, err := newFlowHTTPClient("/path/to/example-ca.crt", "", "")
	if err != nil {
		panic(err)
	}

	// 1. Login via Windows AD credentials ("provider":"ad") or ApiBasic ("provider":"local")
	loginBody, _ := json.Marshal(map[string]string{
		"username": `EXAMPLE\alice`,
		"password": "ADPassword!",
		"provider": "ad", // or "local" for ApiBasic
	})
	resp, err := client.Post(baseURL+"/api/v1/auth/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		panic(err)
	}
	var loginRes struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loginRes)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		panic(fmt.Sprintf("login failed: HTTP %d", resp.StatusCode))
	}

	// Helper to send authenticated Bearer requests
	doBearer := func(method, path string, payload any) []byte {
		var rdr io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+loginRes.Token)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			panic(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		if res.StatusCode >= 300 {
			panic(fmt.Sprintf("%s %s -> HTTP %d: %s", method, path, res.StatusCode, string(out)))
		}
		return out
	}

	// 2. List pipelines & fetch one pipeline
	fmt.Println("Pipelines:", string(doBearer(http.MethodGet, "/api/v1/artifacts/pipeline", nil)))
	fmt.Println("Pipeline:", string(doBearer(http.MethodGet, "/api/v1/artifacts/pipeline/daily_etl", nil)))

	// 3. Run a job synchronously
	execOut := doBearer(http.MethodPost, "/api/v1/execute", map[string]any{
		"file":        "daily_etl",
		"format":      "json",
		"vars":        map[string]string{"RUN_DATE": "2026-12-18"},
		"node_output": true,
	})
	fmt.Println("Execution result:", string(execOut))

	// 4. Logout (revoke JWT)
	_ = doBearer(http.MethodPost, "/api/v1/auth/logout", nil)
}
```

### 6.2 API Windows Integrated SSO (`Negotiate` / Kerberos SPNEGO) in Go
Using pure-Go `github.com/jcmturner/gokrb5/v8` (works on Linux, FreeBSD, macOS, and Windows with a `kinit` ccache or keytab):

```go
package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/jcmturner/gokrb5/v8/client"
	"github.com/jcmturner/gokrb5/v8/config"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/spnego"
)

func runWithKerberosSPNEGO(httpClient *http.Client) {
	cfg, err := config.Load("/etc/krb5.conf")
	if err != nil {
		panic(err)
	}
	ccache, err := credentials.LoadCCache(os.Getenv("KRB5CCNAME")) // e.g., /tmp/krb5cc_1000
	if err != nil {
		panic(err)
	}
	krbClient, err := client.NewFromCCache(ccache, cfg)
	if err != nil {
		panic(err)
	}
	defer krbClient.Destroy()

	spnegoClient := spnego.NewClient(krbClient, httpClient, "HTTP/api1.example.com")

	req, _ := http.NewRequest(
		http.MethodPost,
		"https://api1.example.com:8444/api/v1/execute",
		bytes.NewBufferString(`{"file":"daily_etl","format":"json"}`),
	)
	req.Header.Set("Content-Type", "application/json")

	resp, err := spnegoClient.Do(req)
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Printf("HTTP %d: %s\n", resp.StatusCode, string(body))
}
```

---

## 7. Python (`requests`) Examples

Install dependencies:
```sh
pip install requests
# Optional — only needed for passwordless Kerberos / Windows Integrated SSO:
#   Linux/FreeBSD/macOS: pip install requests-gssapi
#   Windows:             pip install requests-negotiate-sspi
```

```python
import requests
from requests.auth import HTTPBasicAuth

API_URL = "https://api1.example.com:8444"
CA_BUNDLE = "/path/to/example-ca.crt"  # or True if installed in system trust store

# Set CLIENT_CERT = ("/path/to/client.crt", "/path/to/client.key") if FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"
CLIENT_CERT = None


def create_session() -> requests.Session:
    s = requests.Session()
    s.verify = CA_BUNDLE
    if CLIENT_CERT:
        s.cert = CLIENT_CERT
    return s


# --- Option A: Login with Windows AD / Credentials (provider="ad") or ApiBasic (provider="local") ---
with create_session() as s:
    login_resp = s.post(
        f"{API_URL}/api/v1/auth/login",
        json={
            "username": r"EXAMPLE\alice",
            "password": "ADPassword!",
            "provider": "ad",  # use "local" for ApiBasic
        },
        timeout=30,
    )
    login_resp.raise_for_status()
    token = login_resp.json()["token"]
    s.headers["Authorization"] = f"Bearer {token}"

    # 1. List pipelines (jobs)
    pipelines = s.get(f"{API_URL}/api/v1/artifacts/pipeline", timeout=30)
    pipelines.raise_for_status()
    print("Pipelines:", pipelines.json())

    # 2. Get a single pipeline
    pipe = s.get(f"{API_URL}/api/v1/artifacts/pipeline/daily_etl", timeout=30)
    pipe.raise_for_status()
    print("Pipeline:", pipe.json()["name"])

    # 3. Run a job synchronously
    exec_resp = s.post(
        f"{API_URL}/api/v1/execute",
        json={
            "file": "daily_etl",
            "format": "json",
            "vars": {"RUN_DATE": "2026-12-18"},
            "node_output": True,
        },
        timeout=300,
    )
    exec_resp.raise_for_status()
    print("Execution Result:", exec_resp.json())

    # 4. Run a job with live SSE streaming
    with s.post(
        f"{API_URL}/api/v1/execute/stream",
        json={"file": "daily_etl", "format": "json", "node_output": True},
        stream=True,
        timeout=300,
    ) as stream_resp:
        stream_resp.raise_for_status()
        for line in stream_resp.iter_lines(decode_unicode=True):
            if line:
                print("SSE:", line)

    # 5. Logout (revoke Bearer JWT immediately)
    s.post(f"{API_URL}/api/v1/auth/logout", timeout=15).raise_for_status()


# --- Option B: Direct ApiBasic Auth (without /auth/login) ---
with create_session() as s:
    s.auth = HTTPBasicAuth("etl_bot", "StrongLocalPassword!")
    r = s.get(f"{API_URL}/api/v1/artifacts/pipeline", timeout=30)
    r.raise_for_status()
    print("Direct ApiBasic pipelines:", len(r.json()))


# --- Option C: API Windows Integrated SSO (Kerberos / SPNEGO Negotiate) ---
# On Windows (domain-joined):
#   from requests_negotiate_sspi import HttpNegotiateAuth
#   negotiate_auth = HttpNegotiateAuth()
#
# On Linux / FreeBSD / macOS (after running `kinit alice@EXAMPLE.COM`):
#   from requests_gssapi import HTTPSPNEGOAuth
#   negotiate_auth = HTTPSPNEGOAuth()
#
# with create_session() as s:
#     s.auth = negotiate_auth
#     print("SSO Identity:", s.get(f"{API_URL}/api/v1/auth/me", timeout=30).json())
#     run = s.post(
#         f"{API_URL}/api/v1/execute",
#         json={"file": "daily_etl", "format": "json"},
#         timeout=300,
#     )
#     run.raise_for_status()
#     print("SSO Execution Result:", run.json())
```

---

## 8. Common Troubleshooting

| Error | Cause | Fix |
| :--- | :--- | :--- |
| `tls: client didn't provide a certificate` | `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"` is enabled on `FlowAPI`, or calling `/api/v1/auth/sso-exchange` without a client cert | Pass a CA-signed **client leaf certificate + private key** (`Client Authentication` EKU), or set `FLOW_API_TLS_REQUIRE_CLIENT_CERT="false"` if non-mTLS clients should connect. |
| `x509: certificate specifies an incompatible key usage` | Client cert was issued from a **Server Authentication**-only template and lacks the **`Client Authentication` (`1.3.6.1.5.5.7.3.2`)** EKU | Add `Client Authentication` to the Windows CA template's Application Policies (or use a `FlowClientAuth` template) and re-issue the client certificate (see example below). |
| `x509: certificate signed by unknown authority` | Client does not trust your internal Enterprise CA | Pass `example-ca.crt` via `--cacert` / `RootCAs` / `verify=` / `CustomRootTrust` or install it in the OS trust store. |
| `401 Unauthorized` on `Negotiate` | Missing `HTTP/api1.example.com` SPN, expired `kinit` ticket, or connecting via IP/`localhost` | Use the FQDN (`api1.example.com`), verify `setspn -Q HTTP/api1.example.com`, and run `kinit` on Unix clients. |
| `429 Too Many Requests` on `/api/v1/auth/login` | Exceeded `FLOW_API_LOGIN_RATE_LIMIT` / `FLOW_API_LOGIN_RATE_WINDOW` | Honor the `Retry-After` header and reuse Bearer JWTs across requests instead of calling `/api/v1/auth/login` per request. |

### Fixing `x509: certificate specifies an incompatible key usage`

1. **Confirm the EKU on the failing client certificate:**
   ```sh
   openssl x509 -in /usr/local/etc/flow-ui/tls/flowui-client.crt -noout -text | grep -A 3 "Extended Key Usage"
   # Failing cert shows only:  TLS Web Server Authentication
   # Working cert must show:   TLS Web Client Authentication
   ```
2. **Update or create the Windows Server Enterprise CA template (`certtmpl.msc`):**
   - Open your template's **Properties → Extensions → Application Policies → Edit... → Add...**, select **Client Authentication (`1.3.6.1.5.5.7.3.2`)**, and click **OK** (or create and publish a dedicated `Flow Client Auth` / `FlowClientAuth` template in `certsrv.msc`).
3. **Re-issue the client certificate on the Windows CA:**
   ```powershell
   certreq -submit -attrib "CertificateTemplate:FlowClientAuth" flowui-client.csr flowui-client.cer
   certutil -dump flowui-client.cer | findstr /i "Client Authentication"
   ```
4. **Deploy the re-issued certificate** to `FLOW_API_CLIENT_CERT_PATH` (and matching `FLOW_API_CLIENT_KEY_PATH`) on `FlowUI` or your client host, verify `TLS Web Client Authentication` with `openssl x509`, and restart `FlowUI`.

