# Issuing SSL/TLS Certificates from Windows Server 2019 Enterprise CA for FreeBSD

This tutorial walks through configuring a Windows Server 2019 Enterprise CA (`RSYSLAB.COM`), generating CSRs with Subject Alternative Names (SANs) on FreeBSD, signing the certificates with `certreq`, and deploying them to `fui1.rsyslab.com` and `fapi1.rsyslab.com`.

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
   * **Subject Name:** Verify **Supply in the request** is selected so the FreeBSD CSR can specify `fui1.rsyslab.com` and `fapi1.rsyslab.com`.
   * **Security:** Ensure your admin account or group has **Read**, **Write**, and **Enroll** permissions.
   * Click **OK** to save the template.
   * *Verification:* `Linux-FreeBSD Flow` appears in the Certificate Templates Console list.

4. **Publish the Template to Your CA**
   Press `Win + R`, type `certsrv.msc`, and press **Enter**. Expand your CA name, right-click **Certificate Templates**, choose **New** → **Certificate Template to Issue**, select `Linux-FreeBSD Flow`, and click **OK**.
   * *Verification:* `Linux-FreeBSD Flow` appears in the right-hand pane under **Certificate Templates**.

5. **Export the Enterprise Root CA Certificate**
   In `certsrv.msc`, right-click your CA name and select **Properties**. On the **General** tab, click **View Certificate**, go to the **Details** tab, and click **Copy to File...**. Export it as **Base-64 encoded X.509 (.CER)** and save it as `rsyslab-root-ca.cer`.
   * *Verification:* Opening `rsyslab-root-ca.cer` in Notepad shows plain-text beginning with `-----BEGIN CERTIFICATE-----`.

---

## Phase 2: Generate CSRs on Each FreeBSD Server

Modern browsers require a **Subject Alternative Name (SAN)** field matching the hostname; the legacy Common Name (CN) alone is ignored. Perform these steps on `fui1.rsyslab.com`, then repeat for `fapi1.rsyslab.com` (replacing `fui1` with `fapi1`).

1. **Create a Working Directory**
   SSH into `fui1.rsyslab.com` and create a restricted directory:
   ```sh
   sudo mkdir -p /usr/local/etc/ssl/rsyslab
   sudo chmod 700 /usr/local/etc/ssl/rsyslab
   cd /usr/local/etc/ssl/rsyslab
   ```
   * *Verification:* `ls -ld /usr/local/etc/ssl/rsyslab` shows `drwx------` owned by `root`.

2. **Create an OpenSSL Request Configuration File**
   Create `fui1.cnf` with SAN attributes explicitly defined:
   ```sh
   sudo tee /usr/local/etc/ssl/rsyslab/fui1.cnf > /dev/null <<EOF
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
   O  = RSYSLAB
   OU = IT
   CN = fui1.rsyslab.com

   [req_ext]
   subjectAltName = @alt_names

   [alt_names]
   DNS.1 = fui1.rsyslab.com
   DNS.2 = fui1
   EOF
   ```
   *(For `fapi1.rsyslab.com`, replace `fui1` with `fapi1` in both the filename and contents.)*
   * *Verification:* Run `cat /usr/local/etc/ssl/rsyslab/fui1.cnf` to verify there are no typos in the DNS entries.

3. **Generate the Private Key and CSR**
   Generate a 2048-bit RSA private key and the CSR in one step:
   ```sh
   sudo openssl req -new -nodes -keyout fui1.key -out fui1.csr -config fui1.cnf
   sudo chmod 600 fui1.key
   ```
   * *Verification:* Confirm the SAN is present in the CSR:
     ```sh
     openssl req -text -noout -verify -in fui1.csr | grep -A 2 "Subject Alternative Name"
     ```
     You should see `DNS:fui1.rsyslab.com, DNS:fui1`.

---

## Phase 3: Sign the CSRs on Windows Server 2019

Transfer `fui1.csr` and `fapi1.csr` to your Windows Server CA (using `scp`, WinSCP, or copy-pasting the text into `.csr` files).

> **Important:** `certreq` requires the **internal template name** (no spaces), *not* the display name. Using `Linux-FreeBSD Flow` will fail with `0x80094800 (CERTSRV_E_UNSUPPORTED_CERT_TYPE)`. Use `Linux-FreeBSDFlow` instead. You can always verify internal names by running `certutil -catemplates`.

1. **Submit the CSRs Using `certreq`**
   Open an **Administrator Command Prompt** or **PowerShell** on the Windows CA and run:
   ```powershell
   certreq -submit -attrib "CertificateTemplate:Linux-FreeBSDFlow" fui1.csr fui1.cer
   certreq -submit -attrib "CertificateTemplate:Linux-FreeBSDFlow" fapi1.csr fapi1.cer
   ```
   If prompted to select a CA, choose your Enterprise CA and click **OK**.
   * *Verification:* The terminal outputs `Certificate retrieved(Issued)` and creates `fui1.cer` and `fapi1.cer`.

2. **Verify the SAN and Subject on the Issued Certificates**
   ```powershell
   certutil -dump fui1.cer | findstr /i "Subject: DNS="
   certutil -dump fapi1.cer | findstr /i "Subject: DNS="
   ```
   * *Verification:* Each output displays the matching `CN=` and `DNS Name=` entries.

---

## Phase 4: Install the Certificates and Trust the Root CA on FreeBSD

Transfer `fui1.cer`, `fapi1.cer`, and `rsyslab-root-ca.cer` back to `/usr/local/etc/ssl/rsyslab/` on their respective FreeBSD servers.

1. **Trust the RSYSLAB Root CA System-Wide on FreeBSD**
   Adding your Enterprise Root CA to FreeBSD's trust store allows `curl`, `fetch`, and internal scripts on the servers to trust each other over HTTPS:
   ```sh
   sudo cp /usr/local/etc/ssl/rsyslab/rsyslab-root-ca.cer /usr/local/share/certs/rsyslab-root-ca.crt
   sudo certctl rehash
   ```
   * *Verification:* Run `certctl list | grep -i rsyslab` to confirm the Root CA is active in the system trust bundle.

2. **Build a Full-Chain Certificate File (Recommended)**
   Many web servers (especially Nginx) prefer a single file containing the server certificate followed by the issuing CA certificate:
   ```sh
   sudo sh -c 'cat /usr/local/etc/ssl/rsyslab/fui1.cer /usr/local/etc/ssl/rsyslab/rsyslab-root-ca.cer > /usr/local/etc/ssl/rsyslab/fui1-fullchain.crt'
   ```
   * *Verification:* Run `grep -c "BEGIN CERTIFICATE" /usr/local/etc/ssl/rsyslab/fui1-fullchain.crt`. It should return `2` (or more if you have an intermediate CA).

3. **Configure Your Web Server**
   Point your web server to `fui1-fullchain.crt` (or `fui1.cer`) and `fui1.key`:

   * **Nginx** (`/usr/local/etc/nginx/nginx.conf`):
     ```nginx
     server {
         listen 443 ssl;
         server_name fui1.rsyslab.com;

         ssl_certificate     /usr/local/etc/ssl/rsyslab/fui1-fullchain.crt;
         ssl_certificate_key /usr/local/etc/ssl/rsyslab/fui1.key;
     }
     ```
     Test and reload:
     ```sh
     sudo nginx -t && sudo service nginx reload
     ```

   * **Apache** (`/usr/local/etc/apache24/extra/httpd-ssl.conf`):
     ```apache
     SSLCertificateFile "/usr/local/etc/ssl/rsyslab/fui1.cer"
     SSLCertificateKeyFile "/usr/local/etc/ssl/rsyslab/fui1.key"
     SSLCertificateChainFile "/usr/local/etc/ssl/rsyslab/rsyslab-root-ca.cer"
     ```
     Test and reload:
     ```sh
     sudo apachectl configtest && sudo service apache24 reload
     ```

   * *Verification:* From a domain-joined Windows machine (or any client trusting the RSYSLAB Root CA), run `curl -v https://fui1.rsyslab.com` or open it in a browser. The connection should succeed with a valid padlock and **no** certificate warning.