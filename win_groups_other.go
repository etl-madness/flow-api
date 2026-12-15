//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"time"

	"github.com/jcmturner/goidentity/v6"
	"github.com/jcmturner/gokrb5/v8/client"
	"github.com/jcmturner/gokrb5/v8/config"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/service"
	"github.com/jcmturner/gokrb5/v8/spnego"
)

func lookupGroupSidQualified(_ string) []string {
	return nil
}

type unixKerberosADProvider struct{}

var singletonUnixADProvider = &unixKerberosADProvider{}

func defaultPlatformADProvider() ADIdentityProvider {
	return singletonUnixADProvider
}

func resolveKrb5ConfPath() string {
	if p := strings.TrimSpace(os.Getenv("KRB5_CONFIG")); p != "" {
		return p
	}
	if _, err := os.Stat("/etc/krb5.conf"); err == nil {
		return "/etc/krb5.conf"
	}
	return ""
}

func resolveKeytabPath() string {
	raw := strings.TrimSpace(os.Getenv("KRB5_KTNAME"))
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "FILE:"), "file:")
	return strings.TrimSpace(raw)
}

func (p *unixKerberosADProvider) IsAvailable() bool {
	if strings.TrimSpace(os.Getenv("AD_DC_HOST")) != "" || strings.TrimSpace(os.Getenv("AD_REALM")) != "" {
		return true
	}
	if resolveKeytabPath() != "" {
		return true
	}
	if strings.TrimSpace(os.Getenv("KRB5CCNAME")) != "" {
		return true
	}
	return resolveKrb5ConfPath() != ""
}

func loadOrBuildKrb5Config() (*config.Config, string, error) {
	defaultRealm := strings.ToUpper(strings.TrimSpace(os.Getenv("AD_REALM")))
	if confPath := resolveKrb5ConfPath(); confPath != "" {
		data, err := readOperatorFile(confPath)
		if err == nil && len(data) > 0 {
			cfg, parseErr := config.NewFromString(string(data))
			if parseErr == nil {
				if defaultRealm == "" && cfg.LibDefaults.DefaultRealm != "" {
					defaultRealm = strings.ToUpper(strings.TrimSpace(cfg.LibDefaults.DefaultRealm))
				}
				return cfg, defaultRealm, nil
			}
		}
	}

	dcHost := strings.TrimSpace(os.Getenv("AD_DC_HOST"))
	if defaultRealm == "" || dcHost == "" {
		return nil, "", errors.New("Kerberos configuration unavailable: provide /etc/krb5.conf (KRB5_CONFIG) or set AD_REALM and AD_DC_HOST")
	}

	synthetic := fmt.Sprintf("[libdefaults]\n  default_realm = %s\n  dns_lookup_kdc = true\n[realms]\n  %s = {\n    kdc = %s:88\n  }\n",
		defaultRealm, defaultRealm, dcHost)
	cfg, err := config.NewFromString(synthetic)
	if err != nil {
		return nil, "", fmt.Errorf("failed building Kerberos config: %w", err)
	}
	return cfg, defaultRealm, nil
}

func resolveADDomainAndSam(principal, fallbackRealm string) (netbiosDomain, samUser, krbRealm string) {
	trimmed := strings.TrimSpace(principal)
	confDom := strings.TrimSpace(os.Getenv("AD_DOMAIN"))
	if confDom == "" {
		confDom = strings.TrimSpace(os.Getenv("HOST_USERDOMAIN"))
	}
	krbRealm = strings.ToUpper(strings.TrimSpace(os.Getenv("AD_REALM")))
	if krbRealm == "" {
		krbRealm = strings.ToUpper(strings.TrimSpace(fallbackRealm))
	}

	if slashIdx := strings.IndexByte(trimmed, '\\'); slashIdx > 0 && slashIdx+1 < len(trimmed) {
		netbiosDomain = strings.TrimSpace(trimmed[:slashIdx])
		samUser = strings.TrimSpace(trimmed[slashIdx+1:])
		if krbRealm == "" && strings.Contains(netbiosDomain, ".") {
			krbRealm = strings.ToUpper(netbiosDomain)
		}
		return netbiosDomain, samUser, krbRealm
	}

	if atIdx := strings.IndexByte(trimmed, '@'); atIdx > 0 && atIdx+1 < len(trimmed) {
		samUser = strings.TrimSpace(trimmed[:atIdx])
		upnRealm := strings.TrimSpace(trimmed[atIdx+1:])
		if upnRealm != "" {
			krbRealm = strings.ToUpper(upnRealm)
		}
		if confDom != "" {
			netbiosDomain = confDom
		} else if parts := strings.Split(krbRealm, "."); len(parts) > 0 && parts[0] != "" {
			netbiosDomain = strings.ToUpper(parts[0])
		}
		return netbiosDomain, samUser, krbRealm
	}

	samUser = trimmed
	if confDom != "" {
		netbiosDomain = confDom
	} else if parts := strings.Split(krbRealm, "."); len(parts) > 0 && parts[0] != "" {
		netbiosDomain = strings.ToUpper(parts[0])
	}
	return netbiosDomain, samUser, krbRealm
}

func (p *unixKerberosADProvider) AuthenticatePassword(ctx context.Context, principal, password string) (string, []string, error) {
	if strings.TrimSpace(principal) == "" || password == "" {
		return "", nil, errors.New("Active Directory username and password are required")
	}

	krbCfg, defaultRealm, err := loadOrBuildKrb5Config()
	if err != nil {
		return "", nil, err
	}
	netbiosDom, samUser, realm := resolveADDomainAndSam(principal, defaultRealm)
	if samUser == "" || realm == "" {
		return "", nil, errors.New("unable to determine Kerberos realm for Active Directory login (set AD_REALM or configure default_realm in krb5.conf)")
	}

	cl := client.NewWithPassword(samUser, realm, password, krbCfg, client.DisablePAFXFAST(true), client.AssumePreAuthentication(false))
	loginErr := cl.Login()
	cl.Destroy()
	if loginErr != nil {
		// Retry once with PA-FX-FAST enabled for strict KDC policies
		clFast := client.NewWithPassword(samUser, realm, password, krbCfg, client.DisablePAFXFAST(false))
		loginErr = clFast.Login()
		clFast.Destroy()
		if loginErr != nil {
			return "", nil, fmt.Errorf("Active Directory Kerberos authentication failed for %q@%s: %w", samUser, realm, loginErr)
		}
	}

	canonicalUser := samUser
	if netbiosDom != "" {
		canonicalUser = netbiosDom + `\` + samUser
	}

	// Enrich with authoritative nested AD group memberships and account status via GSSAPI LDAP when configured
	if resolvedCanonical, groups, grpErr := p.ResolveUserAndGroups(ctx, canonicalUser); grpErr == nil {
		return resolvedCanonical, groups, nil
	} else if errors.Is(grpErr, ErrADAccountDisabled) || errors.Is(grpErr, ErrADAccountNotFound) {
		return "", nil, grpErr
	}

	return canonicalUser, nil, nil
}

func escapeLDAPFilterRFC4515(val string) string {
	var b strings.Builder
	b.Grow(len(val) + 8)
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\5c`)
		case '*':
			b.WriteString(`\2a`)
		case '(':
			b.WriteString(`\28`)
		case ')':
			b.WriteString(`\29`)
		case 0:
			b.WriteString(`\00`)
		default:
			b.WriteByte(val[i])
		}
	}
	return b.String()
}

func isSafeLDAPHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '.' && c != '-' && c != ':' && c != '[' && c != ']' {
			return false
		}
	}
	return true
}

func deriveLDAPBaseDN(realm string) string {
	if explicit := strings.TrimSpace(os.Getenv("AD_LDAP_BASE_DN")); explicit != "" {
		return explicit
	}
	var parts []string
	for _, seg := range strings.Split(strings.ToLower(strings.TrimSpace(realm)), ".") {
		if seg != "" {
			parts = append(parts, "DC="+seg)
		}
	}
	return strings.Join(parts, ",")
}

func parseLDIFAttributes(ldif []byte) map[string][]string {
	attrs := make(map[string][]string)
	for _, rawLine := range strings.Split(string(ldif), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.Index(line, ":: "); idx > 0 {
			k := strings.ToLower(strings.TrimSpace(line[:idx]))
			if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line[idx+3:])); err == nil {
				attrs[k] = append(attrs[k], strings.TrimSpace(string(dec)))
			}
			continue
		}
		if idx := strings.Index(line, ": "); idx > 0 {
			k := strings.ToLower(strings.TrimSpace(line[:idx]))
			v := strings.TrimSpace(line[idx+2:])
			attrs[k] = append(attrs[k], v)
		}
	}
	return attrs
}

func findLDAPSearchBinary() (string, error) {
	for _, candidate := range []string{"/usr/local/bin/ldapsearch", "/usr/bin/ldapsearch"} {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	return exec.LookPath("ldapsearch")
}

func runGSSAPILDAPSearch(ctx context.Context, ldapURI, baseDN, filter string, attrs ...string) ([]byte, error) {
	binPath, err := findLDAPSearchBinary()
	if err != nil {
		return nil, fmt.Errorf("ldapsearch binary not found for GSSAPI AD group lookup: %w", err)
	}
	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	args := []string{"-LLL", "-o", "ldif-wrap=no", "-Y", "GSSAPI", "-H", ldapURI, "-b", baseDN, filter}
	args = append(args, attrs...)

	cmd := exec.CommandContext(qCtx, binPath, args...) // #nosec G204 -- fixed binary path with validated LDAP URI and RFC-4515-escaped filter args
	env := os.Environ()
	if rawCC := strings.TrimSpace(os.Getenv("KRB5CCNAME")); rawCC != "" && !strings.Contains(rawCC, ":") {
		env = append(env, "KRB5CCNAME=FILE:"+rawCC)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ldapsearch GSSAPI query failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (p *unixKerberosADProvider) ResolveUserAndGroups(ctx context.Context, principal string) (string, []string, error) {
	_, defaultRealm, _ := loadOrBuildKrb5Config()
	netbiosDom, samUser, realm := resolveADDomainAndSam(principal, defaultRealm)
	if samUser == "" {
		return "", nil, errors.New("empty Active Directory username")
	}

	canonicalUser := samUser
	if netbiosDom != "" {
		canonicalUser = netbiosDom + `\` + samUser
	}

	dcHost := strings.TrimSpace(os.Getenv("AD_DC_HOST"))
	baseDN := deriveLDAPBaseDN(realm)

	if dcHost != "" && baseDN != "" {
		if !isSafeLDAPHost(dcHost) {
			return "", nil, fmt.Errorf("invalid AD_DC_HOST %q", dcHost)
		}
		ldapScheme := "ldap"
		if strings.EqualFold(strings.TrimSpace(os.Getenv("AD_LDAP_PORT")), "636") ||
			strings.EqualFold(strings.TrimSpace(os.Getenv("AD_LDAP_TLS")), "true") {
			ldapScheme = "ldaps"
		}
		ldapURI := fmt.Sprintf("%s://%s", ldapScheme, dcHost)
		if strings.HasPrefix(strings.ToLower(dcHost), "ldap://") || strings.HasPrefix(strings.ToLower(dcHost), "ldaps://") {
			ldapURI = dcHost
		}

		userFilter := fmt.Sprintf("(&(objectClass=user)(sAMAccountName=%s))", escapeLDAPFilterRFC4515(samUser))
		userLDIF, err := runGSSAPILDAPSearch(ctx, ldapURI, baseDN, userFilter, "dn", "sAMAccountName", "userAccountControl", "primaryGroupID")
		if err != nil {
			return "", nil, err
		}

		userAttrs := parseLDIFAttributes(userLDIF)
		dns := userAttrs["dn"]
		if len(dns) == 0 || strings.TrimSpace(dns[0]) == "" {
			return "", nil, fmt.Errorf("%w: %q not found under %s", ErrADAccountNotFound, samUser, baseDN)
		}
		userDN := dns[0]

		if sams := userAttrs["samaccountname"]; len(sams) > 0 && sams[0] != "" {
			samUser = sams[0]
			if netbiosDom != "" {
				canonicalUser = netbiosDom + `\` + samUser
			} else {
				canonicalUser = samUser
			}
		}

		if uacs := userAttrs["useraccountcontrol"]; len(uacs) > 0 {
			if uacVal, parseErr := strconv.ParseInt(strings.TrimSpace(uacs[0]), 10, 64); parseErr == nil {
				if (uacVal & 0x2) != 0 {
					return "", nil, fmt.Errorf("%w: %s (userAccountControl=%d)", ErrADAccountDisabled, canonicalUser, uacVal)
				}
			}
		}

		seen := make(map[string]struct{}, 32)
		groups := make([]string, 0, 32)
		addGroup := func(g string) {
			g = strings.TrimSpace(g)
			if g == "" {
				return
			}
			k := strings.ToLower(g)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				groups = append(groups, g)
			}
			if netbiosDom != "" && !strings.Contains(g, `\`) {
				qual := netbiosDom + `\` + g
				qk := strings.ToLower(qual)
				if _, ok := seen[qk]; !ok {
					seen[qk] = struct{}{}
					groups = append(groups, qual)
				}
			}
		}

		if pgids := userAttrs["primarygroupid"]; len(pgids) > 0 && strings.TrimSpace(pgids[0]) == "513" {
			addGroup("Domain Users")
		}

		groupFilter := fmt.Sprintf("(member:1.2.840.113556.1.4.1941:=%s)", escapeLDAPFilterRFC4515(userDN))
		groupLDIF, grpErr := runGSSAPILDAPSearch(ctx, ldapURI, baseDN, groupFilter, "sAMAccountName")
		if grpErr != nil {
			return "", nil, grpErr
		}
		grpAttrs := parseLDIFAttributes(groupLDIF)
		for _, gName := range grpAttrs["samaccountname"] {
			addGroup(gName)
		}

		return canonicalUser, groups, nil
	}

	// Fallback to SSSD / Winbind / NSS local lookup if AD_DC_HOST is unset
	if u, err := user.Lookup(canonicalUser); err == nil && u != nil {
		return canonicalUser, lookupOSGroupsUnix(u), nil
	}
	if u, err := user.Lookup(samUser); err == nil && u != nil {
		return canonicalUser, lookupOSGroupsUnix(u), nil
	}

	return "", nil, errors.New("AD_DC_HOST is required on Unix/Linux to resolve Active Directory user and nested groups")
}

func lookupOSGroupsUnix(u *user.User) []string {
	if u == nil {
		return nil
	}
	gids, err := u.GroupIds()
	if err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, gid := range gids {
		if grp, err := user.LookupGroupId(gid); err == nil && grp != nil && grp.Name != "" {
			k := strings.ToLower(grp.Name)
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				out = append(out, grp.Name)
			}
		}
	}
	return out
}

func (p *unixKerberosADProvider) AuthenticateNegotiate(r *http.Request, spnegoB64 string) (string, []string, string, error) {
	if strings.TrimSpace(spnegoB64) == "" {
		return "", nil, "", errors.New("empty SPNEGO Negotiate token")
	}
	ktPath := resolveKeytabPath()
	if ktPath == "" {
		return "", nil, "", errors.New("KRB5_KTNAME keytab is required on Unix/Linux to accept inbound HTTP Negotiate SPNEGO tokens")
	}
	ktBytes, err := readOperatorFile(ktPath)
	if err != nil {
		return "", nil, "", fmt.Errorf("failed reading keytab %q: %w", ktPath, err)
	}
	kt := keytab.New()
	if err := kt.Unmarshal(ktBytes); err != nil {
		return "", nil, "", fmt.Errorf("failed parsing keytab %q: %w", ktPath, err)
	}

	var authedIdentity goidentity.Identity
	inner := http.HandlerFunc(func(_ http.ResponseWriter, innerReq *http.Request) {
		authedIdentity = goidentity.FromHTTPRequestContext(innerReq)
	})

	reqClone := r.Clone(r.Context())
	reqClone.Header.Set("Authorization", "Negotiate "+strings.TrimSpace(spnegoB64))
	rec := httptest.NewRecorder()
	spnegoHandler := spnego.SPNEGOKRB5Authenticate(inner, kt, service.DecodePAC(true))
	spnegoHandler.ServeHTTP(rec, reqClone)

	if rec.Code != http.StatusOK || authedIdentity == nil || !authedIdentity.Authenticated() {
		return "", nil, "", fmt.Errorf("Kerberos SPNEGO verification failed (status %d)", rec.Code)
	}

	netbiosDom, samUser, _ := resolveADDomainAndSam(authedIdentity.UserName()+"@"+authedIdentity.Domain(), authedIdentity.Domain())
	canonicalUser := samUser
	if netbiosDom != "" {
		canonicalUser = netbiosDom + `\` + samUser
	}

	if resolvedCanonical, groups, grpErr := p.ResolveUserAndGroups(r.Context(), canonicalUser); grpErr == nil {
		return resolvedCanonical, groups, "", nil
	} else if errors.Is(grpErr, ErrADAccountDisabled) || errors.Is(grpErr, ErrADAccountNotFound) {
		return "", nil, "", grpErr
	}

	return canonicalUser, nil, "", nil
}
