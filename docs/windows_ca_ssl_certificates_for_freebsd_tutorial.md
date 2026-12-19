# Issuing SSL/TLS Certificates from Windows Server 2019 Enterprise CA for FreeBSD

This tutorial walks through configuring a Windows Server 2019 Enterprise CA (`EXAMPLE.COM`), generating CSRs with Subject Alternative Names (SANs) on FreeBSD, signing the certificates with `certreq`, and deploying them to `ui1.example.com` and `api1.example.com`.

---

## Phase 1: Prepare the Windows Server 2019 Enterprise CA

By default, the built-in "Web Server" template doesn't allow easy SAN control or modern SHA-256 settings unless duplicated and configured.

1. **Open Certificate Templates**
   Log into your Windows Server 2019 CA. Press `Win + R`, type `certtmpl.msc`, and press **Enter**.
   * *Verification:* The Certificate Templates Console opens, displaying default templates (such as *Web Server*).

2. **Duplicate the Web Server Template**
   Right-click **Web Server** and select **Duplicate Template**.
   * *Verification:* A *Properties of New Template* dialog box opens.

3. **Configure Template Properties**
   Adjust the following tabs in the properties window:
   * **General:** Set the *Template display name* to `Linux-FreeBSD Flow`. *(Note: Windows automatically removes spaces for the internal template name, creating `Linux-FreeBSDFlow`.)*
   * **Compatibility:** Set Certification Authority and Certificate recipient to **Windows Server 2016** (ensures SHA-256 support).
   * **Request Handling:** Ensure *Purpose* is set to **Signature and encryption**. Leave "Allow private key to be exported" unchecked—your FreeBSD servers will hold their own private keys.
   * **Subject Name:** Verify **Supply in the request** is selected so the FreeBSD CSR can specify `ui1.example.com` and `api1.example.com`.
   * **Extensions → Application Policies:** Includes **Server Authentication (`1.3.6.1.5.5.7.3.1`)** by default. If you also want to reuse certificates issued from this template for mTLS client authentication (`FLOW_API_TLS_CLIENT_CA`), click **Edit... → Add...** and add **Client Authentication (`1.3.6.1.5.5.7.3.2`)**—otherwise `FlowAPI` will reject the cert during mTLS handshakes with `x509: certificate specifies an incompatible key usage` (or create a dedicated `FlowClientAuth` template in Phase 5).
   * **Security:** Ensure your admin account or group has **Read**, **Write**, and **Enroll** permissions.
   * Click **OK** to save the template.
   * *Verification:* `Linux-FreeBSD Flow` appears in the Certificate Templates Console list.

4. **Publish the Template to Your CA**
   Press `Win + R`, type `certsrv.msc`, and press **Enter**. Expand your CA name, right-click **Certificate Templates**, choose **New** → **Certificate Template to Issue**, select `Linux-FreeBSD Flow`, and click **OK**.
   * *Verification:* `Linux-FreeBSD Flow` appears in the right-hand pane under **Certificate Templates**.

5. **Export the Enterprise Root CA Certificate**
   In `certsrv.msc`, right-click your CA name and select **Properties**. On the **General** tab, click **View Certificate**, go to the **Details** tab, and click **Copy to File...**. Export it as **Base-64 encoded X.509 (.CER)** and save it as `example-root-ca.cer`.
   * *Verification:* Opening `example-root-ca.cer` in Notepad shows plain-text beginning with `-----BEGIN CERTIFICATE-----`.

---

## Phase 2: Generate CSRs on Each FreeBSD Server

Modern browsers require a **Subject Alternative Name (SAN)** field matching the hostname; the legacy Common Name (CN) alone is ignored. Perform these steps on `ui1.example.com`, then repeat for `api1.example.com` (replacing `ui1` with `api1`).

1. **Create a Working Directory**
   SSH into `ui1.example.com` and create a restricted directory:
   ```sh
   sudo mkdir -p /usr/local/etc/ssl/example
   sudo chmod 700 /usr/local/etc/ssl/example
   cd /usr/local/etc/ssl/example
   ```
   * *Verification:* `ls -ld /usr/local/etc/ssl/example` shows `drwx------` owned by `root`.

2. **Create an OpenSSL Request Configuration File**
   Create `ui1.cnf` with SAN attributes explicitly defined:
   ```sh
   sudo tee /usr/local/etc/ssl/example/ui1.cnf > /dev/null <<EOF
   [req]
   default_bits       = 2048
   prompt             = no
   default_md         = sha256
   req_extensions     = req_ext
   distinguished_name = dn

   [dn]
   C  = US
   ST = NC
   L  = Raleigh
   O  = EXAMPLE
   OU = IT
   CN = ui1.example.com

   [req_ext]
   subjectAltName = @alt_names

   [alt_names]
   DNS.1 = ui1.example.com
   DNS.2 = ui1
   EOF
   ```
   *(For `api1.example.com`, replace `ui1` with `api1` in both the filename and contents.)*
   * *Verification:* Run `cat /usr/local/etc/ssl/example/ui1.cnf` to verify there are no typos in the DNS entries.

3. **Generate the Private Key and CSR**
   Generate a 2048-bit RSA private key and the CSR in one step:
   ```sh
   sudo openssl req -new -nodes -keyout ui1.key -out ui1.csr -config ui1.cnf
   sudo chmod 600 ui1.key
   ```
   * *Verification:* Confirm the SAN is present in the CSR:
     ```sh
     openssl req -text -noout -verify -in ui1.csr | grep -A 2 "Subject Alternative Name"
     ```
     You should see `DNS:ui1.example.com, DNS:ui1`.

---

## Phase 3: Sign the CSRs on Windows Server 2019

Transfer `ui1.csr` and `api1.csr` to your Windows Server CA (using `scp`, WinSCP, or copy-pasting the text into `.csr` files).

> **Important:** `certreq` requires the **internal template name** (no spaces), *not* the display name. Using `Linux-FreeBSD Flow` will fail with `0x80094800 (CERTSRV_E_UNSUPPORTED_CERT_TYPE)`. Use `Linux-FreeBSDFlow` instead. You can always verify internal names by running `certutil -catemplates`.

1. **Submit the CSRs Using `certreq`**
   Open an **Administrator Command Prompt** or **PowerShell** on the Windows CA and run:
   ```powershell
   certreq -submit -attrib "CertificateTemplate:Linux-FreeBSDFlow" ui1.csr ui1.cer
   certreq -submit -attrib "CertificateTemplate:Linux-FreeBSDFlow" api1.csr api1.cer
   ```
   If prompted to select a CA, choose your Enterprise CA and click **OK**.
   * *Verification:* The terminal outputs `Certificate retrieved(Issued)` and creates `ui1.cer` and `api1.cer`.

2. **Verify the SAN and Subject on the Issued Certificates**
   ```powershell
   certutil -dump ui1.cer | findstr /i "Subject: DNS="
   certutil -dump api1.cer | findstr /i "Subject: DNS="
   ```
   * *Verification:* Each output displays the matching `CN=` and `DNS Name=` entries.

---

## Phase 4: Install the Certificates and Trust the Root CA on FreeBSD

Transfer `ui1.cer`, `api1.cer`, and `example-root-ca.cer` back to `/usr/local/etc/ssl/example/` on their respective FreeBSD servers.

1. **Trust the EXAMPLE Root CA System-Wide on FreeBSD**
   Adding your Enterprise Root CA to FreeBSD's trust store allows `curl`, `fetch`, and internal scripts on the servers to trust each other over HTTPS:
   ```sh
   sudo cp /usr/local/etc/ssl/example/example-root-ca.cer /usr/local/share/certs/example-root-ca.crt
   sudo certctl rehash
   ```
   * *Verification:* Run `certctl list | grep -i example` to confirm the Root CA is active in the system trust bundle.

2. **Build a Full-Chain Certificate File (Recommended)**
   Many web servers (especially Nginx) prefer a single file containing the server certificate followed by the issuing CA certificate:
   ```sh
   sudo sh -c 'cat /usr/local/etc/ssl/example/ui1.cer /usr/local/etc/ssl/example/example-root-ca.cer > /usr/local/etc/ssl/example/ui1-fullchain.crt'
   ```
   * *Verification:* Run `grep -c "BEGIN CERTIFICATE" /usr/local/etc/ssl/example/ui1-fullchain.crt`. It should return `2` (or more if you have an intermediate CA).

3. **Configure Your Web Server**
   Point your web server to `ui1-fullchain.crt` (or `ui1.cer`) and `ui1.key`:

   * **Nginx** (`/usr/local/etc/nginx/nginx.conf`):
     ```nginx
     server {
         listen 443 ssl;
         server_name ui1.example.com;

         ssl_certificate     /usr/local/etc/ssl/example/ui1-fullchain.crt;
         ssl_certificate_key /usr/local/etc/ssl/example/ui1.key;
     }
     ```
     Test and reload:
     ```sh
     sudo nginx -t && sudo service nginx reload
     ```

   * **Apache** (`/usr/local/etc/apache24/extra/httpd-ssl.conf`):
     ```apache
     SSLCertificateFile "/usr/local/etc/ssl/example/ui1.cer"
     SSLCertificateKeyFile "/usr/local/etc/ssl/example/ui1.key"
     SSLCertificateChainFile "/usr/local/etc/ssl/example/example-root-ca.cer"
     ```
     Test and reload:
     ```sh
     sudo apachectl configtest && sudo service apache24 reload
     ```

   * *Verification:* From a domain-joined Windows machine (or any client trusting the EXAMPLE Root CA), run `curl -v https://ui1.example.com` or open it in a browser. The connection should succeed with a valid padlock and **no** certificate warning.

---

## Phase 5: Browser Client Certificates (mTLS) When `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"`

When `FlowAPI` (`api1.example.com`) is configured with `FLOW_API_TLS_CLIENT_CA` and `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"`, every HTTPS connection to `api1.example.com`—including `/swagger/`—must present a CA-signed **client leaf certificate** with the **Client Authentication (`1.3.6.1.5.5.7.3.2`)** Extended Key Usage (EKU). Trusting `example-root-ca.cer` alone only verifies the *server* certificate and will result in `tls: client didn't provide a certificate` on `FlowAPI`.

> **UI (`ui1.example.com`) vs. Direct API (`api1.example.com`) Access:**
> * **Connecting to FlowUI (`https://ui1.example.com`):** Your browser connects to `ui1` over standard HTTPS, while `flowUI` presents its own backend mTLS client certificate (`FLOW_API_CLIENT_CERT_PATH` / `FLOW_API_CLIENT_KEY_PATH`) when calling `api1`. End-user browsers do **not** need a personal client certificate to use FlowUI unless you also configure Kestrel/Nginx on `ui1` to require client certificates.
> * **Connecting a browser directly to FlowAPI (e.g., `https://api1.example.com:5180/swagger/`):** Because `FLOW_API_TLS_REQUIRE_CLIENT_CERT="true"` is active on `api1`, the **browser itself** must have a personal client certificate + private key installed.

### 1. Create & Publish a Client Authentication Template on Windows Server 2019 CA

*(If your workstations are domain-joined Windows machines, you can alternatively use the built-in **User** template—skip to Step 2, Option B.)*

1. Open `certtmpl.msc` on your Windows Server 2019 CA.
2. Right-click **Web Server** (or **User**) and select **Duplicate Template**.
3. Configure the template properties:
   * **General:** Set *Template display name* to `Flow Client Auth` (internal name: `FlowClientAuth`).
   * **Compatibility:** Set Certification Authority and Certificate recipient to **Windows Server 2016**.
   * **Request Handling:** Leave **Allow private key to be exported** **unchecked** for domain-joined Windows workstations (keeps private keys protected in Windows CNG/TPM). Only enable it on a separate template if you must export `.pfx` files from Windows MMC.
   * **Subject Name:** Select **Supply in the request** (for OpenSSL CSRs) or **Build from this Active Directory information** (for domain-joined Windows auto/MMC enrollment).
   * **Extensions → Application Policies:** Click **Edit...**, ensure **Client Authentication (`1.3.6.1.5.5.7.3.2`)** is present, and click **OK**.
   * **Security:** Grant **Read** and **Enroll** permissions to the admins/users who will request browser client certificates.
4. Open `certsrv.msc`, right-click **Certificate Templates → New → Certificate Template to Issue**, and select `Flow Client Auth`.
   * *Verification:* Run `certutil -catemplates | findstr /i FlowClientAuth` on the CA and confirm `FlowClientAuth` is listed.

### 2. Issue & Package the Browser Client Certificate

#### Option A: Generate via OpenSSL & Sign with `certreq` (Cross-Platform / Non-Domain Browsers)

1. On FreeBSD (or any workstation with OpenSSL), create `browser-client.cnf`:
   ```sh
   cat > browser-client.cnf <<EOF
   [req]
   default_bits       = 2048
   prompt             = no
   default_md         = sha256
   req_extensions     = req_ext
   distinguished_name = dn

   [dn]
   C  = US
   ST = NC
   L  = Raleigh
   O  = EXAMPLE
   OU = IT
   CN = flowapi-browser-client

   [req_ext]
   keyUsage         = critical, digitalSignature
   extendedKeyUsage = clientAuth
   EOF
   ```
2. Generate the private key and CSR:
   ```sh
   openssl req -new -nodes -keyout browser-client.key -out browser-client.csr -config browser-client.cnf
   chmod 600 browser-client.key
   ```
3. Copy `browser-client.csr` to your Windows Server 2019 CA and sign it:
   ```powershell
   certreq -submit -attrib "CertificateTemplate:FlowClientAuth" browser-client.csr browser-client.cer
   ```
   * *Verification:* Confirm the issued certificate contains the Client Authentication EKU:
     ```powershell
     certutil -dump browser-client.cer | findstr /i "Client Authentication"
     ```
4. Copy `browser-client.cer` back alongside `browser-client.key` and `example-root-ca.cer`, then bundle them into a password-protected PKCS#12 (`.pfx`) file for browser import:
   ```sh
   openssl pkcs12 -export \
     -inkey browser-client.key \
     -in browser-client.cer \
     -certfile example-root-ca.cer \
     -out browser-client.pfx
   ```
   *(Enter a strong export password when prompted; you will need it when importing into the browser.)*

#### Option B: Direct Enrollment on a Domain-Joined Windows Workstation (No OpenSSL Needed)

1. On the Windows workstation, press `Win + R`, run `certmgr.msc`, and expand **Personal → Certificates**.
2. Right-click **Certificates → All Tasks → Request New Certificate...**, click **Next**, choose **Active Directory Enrollment Policy**, select **User** (or `Flow Client Auth`), and click **Enroll**.
   * *Verification:* A certificate with Intended Purposes including **Client Authentication** appears under **Current User → Personal → Certificates** (immediately usable by Edge and Chrome).

### 3. Install the Root CA & Client Certificate in Your Web Browser

* **Windows (Microsoft Edge & Google Chrome — uses the Windows Certificate Store):**
  1. Ensure `example-root-ca.cer` is installed in **Trusted Root Certification Authorities** (automatic on domain-joined Windows machines; on non-domain machines, double-click `example-root-ca.cer` → **Install Certificate → Local Machine → Trusted Root Certification Authorities**).
  2. Double-click `browser-client.pfx` (or run in PowerShell):
     ```powershell
     Import-PfxCertificate -FilePath .\browser-client.pfx -CertStoreLocation Cert:\CurrentUser\My
     ```
     Select **Current User → Personal** and enter the export password.

* **macOS (Safari & Google Chrome — uses Keychain Access):**
  1. Double-click `example-root-ca.cer` to add it to the **System** keychain, then open it and set **Trust → When using this certificate** to **Always Trust**.
  2. Double-click `browser-client.pfx` to import it into your **login** keychain and enter the export password.

* **Mozilla Firefox (Windows, macOS, Linux — uses its own certificate store):**
  1. Open **Settings → Privacy & Security → Certificates → View Certificates...**.
  2. On the **Authorities** tab, click **Import...**, select `example-root-ca.cer`, and check **Trust this CA to identify websites**.
  3. On the **Your Certificates** tab, click **Import...**, select `browser-client.pfx`, and enter the export password.

### 4. Verify Browser mTLS Connection

1. Fully close and restart your browser so it reloads its certificate store.
2. Navigate to `https://api1.example.com:5180/swagger/` (or your configured `FLOW_API_ADDR` port).
3. When the browser displays the **Select a certificate** prompt, choose your imported `flowapi-browser-client` (or AD User) certificate and click **OK**.
   * *Verification:* Swagger UI loads with a valid HTTPS padlock, and `FlowAPI` no longer logs `http: TLS handshake error ... tls: client didn't provide a certificate`.

### 5. Issuing Certificates for Multiple mTLS Clients & `flowUI` Servers

`FlowAPI` validates client certificates against the CA bundle in `FLOW_API_TLS_CLIENT_CA`—it is **not** limited to a single `flowUI` server or a single client certificate.

1. **Issue a Unique Client Certificate per Server or User:**
   Repeat Step 2 using the same `FlowClientAuth` template with a distinct `CN` for each client (for example, `ui1-client.example.com`, `ui2-client.example.com`, `etl-worker1`, or per-user browser certificates):
   ```powershell
   certreq -submit -attrib "CertificateTemplate:FlowClientAuth" ui2-client.csr ui2-client.cer
   certreq -submit -attrib "CertificateTemplate:FlowClientAuth" etl-worker1.csr etl-worker1.cer
   ```
   Because `api1.example.com` trusts the issuing CA (`example-root-ca.cer`), new clients are accepted immediately without modifying or restarting `FlowAPI`.

2. **Supporting Multiple CAs (Root + Subordinate or Partner CA):**
   If your client certificates come from multiple CAs, concatenate their Base-64 `.cer` files into the single PEM bundle referenced by `FLOW_API_TLS_CLIENT_CA` on `api1.example.com`:
   ```sh
   sudo sh -c 'cat example-root-ca.cer example-issuing-ca.cer > /usr/local/etc/ssl/example/example-ca-bundle.crt'
   ```
   * *Verification:* `grep -c "BEGIN CERTIFICATE" /usr/local/etc/ssl/example/example-ca-bundle.crt` returns the number of CAs in the bundle. Restart `FlowAPI` after updating the CA bundle.

3. **Exporting a CRL for Client Certificate Revocation (`FLOW_API_TLS_CRL_PATH`):**
   To enforce Windows CA revocations on `api1.example.com`, export the CA's CRL periodically and point `FLOW_API_TLS_CRL_PATH` to it (reloaded automatically on file modification):
   ```powershell
   certutil -ca.cert example-root-ca.cer
   certutil -getcrl example.crl
   ```
   Copy `example.crl` to `/usr/local/etc/flow-api/tls/example.crl` on `api1.example.com` and set `FLOW_API_TLS_CRL_PATH="/usr/local/etc/flow-api/tls/example.crl"`.

