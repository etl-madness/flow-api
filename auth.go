package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/user"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Permission Scope Constants
const (
	PermScoped         = "scoped"
	PermExecutionOnly  = "execution-only"
	PermReadOnly       = "read-only"
	PermWrite          = "write"
	PermUpload         = "upload"
	PermTemplateViewer = "template-viewer"
	PermTemplateAdmin  = "template-admin"
	PermAll            = "all"

	WindowsIntegratedAuthMarker = "__WINDOWS_INTEGRATED__"
	WindowsAutoHostUserMarker   = "__AUTO_HOST__"
	HeaderWindowsUser           = "X-Flow-Windows-User"
	HeaderWindowsGroups         = "X-Flow-Windows-Groups"
)

// APIUser represents a row in TableAPIUsers (dbo.flow_api_users) enriched with resolved group memberships.
type APIUser struct {
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Permission   string    `json:"permission"`
	Groups       []string  `json:"groups,omitempty"`
	IsActive     bool      `json:"is_active"`
	Description  string    `json:"description,omitempty"`
	CreatedAt    time.Time `json:"created_at,omitempty"`
	UpdatedAt    time.Time `json:"updated_at,omitempty"`
}

type contextKey string

const (
	authUserContextKey       contextKey = "auth_user"
	negotiateTokenContextKey contextKey = "negotiate_resp_token"
)

// UserFromContext retrieves the authenticated *APIUser from the request context.
func UserFromContext(ctx context.Context) *APIUser {
	if u, ok := ctx.Value(authUserContextKey).(*APIUser); ok {
		return u
	}
	return nil
}

// HasPermission checks if the user's permission string grants the required capability.
// Supported role values in TableAPIUsers.permission:
//   - "scoped"         (or "granular", "acl", "none"):  pipeline access governed strictly by TablePipelineACL
//   - "execution-only" (or "execution_only", "execute"): can execute/validate pipelines and read/list/export artifacts & logs
//   - "read-only"      (or "read_only", "read"):        can read/list/export artifacts and query logs
//   - "upload"         (or "upload-only"):              can upload/create/update/read artifacts (cannot delete)
//   - "write"          (or "write-only", "read-write"): can upload/create/update/delete/read artifacts
//   - "all"            (or "admin", "*"):               full access to all endpoints
//
// Multiple permissions may also be combined with commas (e.g. "read-only,execution-only").
func (u *APIUser) HasPermission(required string) bool {
	if u == nil || !u.IsActive {
		return false
	}

	reqNorm := normalizePermToken(required)
	tokens := strings.Split(u.Permission, ",")
	for _, raw := range tokens {
		tok := normalizePermToken(raw)
		if tok == PermAll {
			return true
		}
		switch reqNorm {
		case PermScoped:
			if tok == PermScoped || tok == PermReadOnly || tok == PermExecutionOnly || tok == PermWrite || tok == PermUpload {
				return true
			}
		case PermReadOnly:
			// "read-only", "execution-only", "upload", and "write" can read artifacts and logs
			if tok == PermReadOnly || tok == PermExecutionOnly || tok == PermWrite || tok == PermUpload {
				return true
			}
		case PermUpload:
			if tok == PermUpload || tok == PermWrite {
				return true
			}
		case PermWrite:
			// Only explicit "write" grants destructive artifact operations (DELETE)
			if tok == PermWrite {
				return true
			}
		case PermExecutionOnly:
			// "execution-only" and "write" can execute pipelines
			if tok == PermExecutionOnly || tok == PermWrite {
				return true
			}
		case PermTemplateViewer:
			if tok == PermTemplateViewer || tok == PermTemplateAdmin {
				return true
			}
		case PermTemplateAdmin:
			if tok == PermTemplateAdmin {
				return true
			}
		case PermAll:
			if tok == PermAll {
				return true
			}
		}
	}
	return false
}

// CanViewAllTemplates returns true if the user can view/instantiate templates authored by any user.
func (u *APIUser) CanViewAllTemplates() bool {
	return u.HasPermission(PermTemplateViewer)
}

// CanManageAllTemplates returns true if the user can edit/delete templates authored by any user.
func (u *APIUser) CanManageAllTemplates() bool {
	return u.HasPermission(PermTemplateAdmin)
}

// CanWriteOwnTemplates returns true if the user can create, edit, and delete their own templates.
func (u *APIUser) CanWriteOwnTemplates() bool {
	return u.HasPermission(PermWrite) || u.HasPermission(PermUpload) || u.HasPermission(PermTemplateAdmin)
}

func normalizePermToken(p string) string {
	s := strings.ToLower(strings.TrimSpace(p))
	switch s {
	case "all", "admin", "*", "full":
		return PermAll
	case "scoped", "granular", "acl", "none":
		return PermScoped
	case "execution-only", "execution_only", "execute", "exec", "runner":
		return PermExecutionOnly
	case "read-only", "read_only", "read", "readonly", "viewer":
		return PermReadOnly
	case "upload", "upload-only", "upload_only":
		return PermUpload
	case "write", "write-only", "write_only", "read-write", "editor":
		return PermWrite
	case "template-viewer", "template_viewer", "templates-read-all", "templates_read_all", "template-reader":
		return PermTemplateViewer
	case "template-admin", "template_admin", "templates-all", "templates_all":
		return PermTemplateAdmin
	default:
		return s
	}
}

func permRank(p string) int {
	best := 0
	for _, part := range strings.Split(p, ",") {
		switch normalizePermToken(part) {
		case PermAll:
			if 6 > best {
				best = 6
			}
		case PermWrite:
			if 5 > best {
				best = 5
			}
		case PermUpload:
			if 4 > best {
				best = 4
			}
		case PermExecutionOnly:
			if 3 > best {
				best = 3
			}
		case PermReadOnly:
			if 2 > best {
				best = 2
			}
		case PermScoped:
			if 1 > best {
				best = 1
			}
		}
	}
	return best
}

func rankToPerm(rank int) string {
	switch rank {
	case 6:
		return PermAll
	case 5:
		return PermWrite
	case 4:
		return PermUpload
	case 3:
		return PermExecutionOnly
	case 1:
		return PermScoped
	default:
		return PermReadOnly
	}
}

// ValidatePermissionString checks that a permission string contains only valid permission tokens.
func ValidatePermissionString(perm string) error {
	if strings.TrimSpace(perm) == "" {
		return fmt.Errorf("permission cannot be empty; expected scoped, execution-only, read-only, write, upload, or all")
	}
	for _, part := range strings.Split(perm, ",") {
		norm := normalizePermToken(part)
		switch norm {
		case PermAll, PermScoped, PermExecutionOnly, PermReadOnly, PermWrite, PermUpload, PermTemplateViewer, PermTemplateAdmin:
			// valid
		default:
			return fmt.Errorf("unsupported permission %q: expected scoped, execution-only, read-only, write, upload, template-viewer, template-admin, or all", strings.TrimSpace(part))
		}
	}
	return nil
}

// VerifyPassword compares a candidate password against storedHash.
// Supports:
//  1. Bcrypt hashes ($2a$, $2b$, $2y$)
//  2. SHA-256 hex hashes prefixed with "sha256:"
//  3. Constant-time plaintext comparison (using SHA-256 digests so length is not leaked)
func VerifyPassword(storedHash, candidate string) bool {
	stored := strings.TrimSpace(storedHash)
	if stored == "" || strings.EqualFold(stored, "WINDOWS") || strings.EqualFold(stored, WindowsIntegratedAuthMarker) {
		return false
	}

	if strings.HasPrefix(stored, "$2a$") || strings.HasPrefix(stored, "$2b$") || strings.HasPrefix(stored, "$2y$") {
		return bcrypt.CompareHashAndPassword([]byte(stored), []byte(candidate)) == nil
	}

	if strings.HasPrefix(strings.ToLower(stored), "sha256:") {
		expectedHex := strings.TrimSpace(stored[len("sha256:"):])
		sum := sha256.Sum256([]byte(candidate))
		candidateHex := hex.EncodeToString(sum[:])
		return subtle.ConstantTimeCompare([]byte(strings.ToLower(expectedHex)), []byte(candidateHex)) == 1
	}

	storedDigest := sha256.Sum256([]byte(stored))
	candDigest := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(storedDigest[:], candDigest[:]) == 1
}

// HashPasswordBcrypt hashes a plaintext password using bcrypt for storage in TableAPIUsers.
func HashPasswordBcrypt(password string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// splitADPrincipal splits "DOMAIN\user" or "user@domain.com" into domain, shortName, and canonical full form.
func splitADPrincipal(principal string) (domain, shortName, full string) {
	full = strings.TrimSpace(principal)
	if full == "" {
		return "", "", ""
	}
	if idx := strings.LastIndex(full, "\\"); idx >= 0 && idx+1 < len(full) {
		return strings.TrimSpace(full[:idx]), strings.TrimSpace(full[idx+1:]), full
	}
	if atIdx := strings.Index(full, "@"); atIdx > 0 && atIdx+1 < len(full) {
		return strings.TrimSpace(full[atIdx+1:]), strings.TrimSpace(full[:atIdx]), full
	}
	return "", full, full
}

// LookupLocalUserRecord fetches a row from TableAPIUsers case-insensitively without checking password.
func (s *APIServer) LookupLocalUserRecord(ctx context.Context, username string) (*APIUser, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, fmt.Errorf("username is required")
	}
	table := resolveTableName(s.dialect, TableAPIUsers)
	ph := Placeholder(s.dialect, 1)

	query := buildSQL(
		"SELECT username, password_hash, permission, is_active, COALESCE(description, '') FROM ",
		table, " WHERE LOWER(username) = LOWER(", ph, ")",
	)

	var u APIUser
	var activeRaw any
	err := s.db.QueryRowContext(ctx, query, username).Scan(
		&u.Username,
		&u.PasswordHash,
		&u.Permission,
		&activeRaw,
		&u.Description,
	)
	if err != nil {
		return nil, err
	}
	u.IsActive = parseDBBool(activeRaw)
	if dbGroups, grpErr := s.ListGroupsForUser(ctx, u.Username); grpErr == nil && len(dbGroups) > 0 {
		u.Groups = dbGroups
	}
	return &u, nil
}

func isWindowsMarkerHash(storedHash string) bool {
	s := strings.TrimSpace(storedHash)
	return s == "" || strings.EqualFold(s, "WINDOWS") || strings.EqualFold(s, WindowsIntegratedAuthMarker)
}

// AuthenticateUser looks up username in TableAPIUsers (case-insensitively) and verifies the password.
func (s *APIServer) AuthenticateUser(ctx context.Context, username, password string) (*APIUser, error) {
	u, err := s.LookupLocalUserRecord(ctx, username)
	if err != nil {
		return nil, err
	}
	if !u.IsActive {
		return nil, fmt.Errorf("user %q is disabled", username)
	}
	if !VerifyPassword(u.PasswordHash, password) {
		return nil, fmt.Errorf("invalid credentials")
	}
	return u, nil
}

func isContainerOrAutoUser(u string) bool {
	u = strings.TrimSpace(strings.ToLower(u))
	if u == "" || u == strings.ToLower(WindowsAutoHostUserMarker) || u == "app" || u == "root" || u == "flow" || u == "flowapi" || u == "nonroot" {
		return true
	}
	for _, suffix := range []string{`\app`, `\root`, `\flow`, `\flowapi`, `/app`, `/root`, `/flow`, `/flowapi`} {
		if strings.HasSuffix(u, suffix) {
			return true
		}
	}
	return false
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		host = strings.TrimSpace(remoteAddr)
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type autoHostDNSCacheEntry struct {
	ips       []net.IP
	names     []string
	expiresAt time.Time
}

var (
	autoHostDNSCacheMu  sync.RWMutex
	autoHostDNSCache    = make(map[string]autoHostDNSCacheEntry)
	autoHostDNSCacheTTL = 60 * time.Second

	autoHostLookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		ips := make([]net.IP, 0, len(addrs))
		for _, a := range addrs {
			if a.IP != nil {
				ips = append(ips, a.IP)
			}
		}
		return ips, nil
	}

	autoHostLookupAddr = func(ctx context.Context, ip string) ([]string, error) {
		return net.DefaultResolver.LookupAddr(ctx, ip)
	}
)

func resolveAutoHostFQDNIPs(fqdn string) []net.IP {
	key := "fwd:" + strings.ToLower(fqdn)
	now := time.Now()

	autoHostDNSCacheMu.RLock()
	if entry, ok := autoHostDNSCache[key]; ok && now.Before(entry.expiresAt) {
		autoHostDNSCacheMu.RUnlock()
		return entry.ips
	}
	autoHostDNSCacheMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ips, err := autoHostLookupIP(ctx, fqdn)
	if err != nil {
		return nil
	}

	autoHostDNSCacheMu.Lock()
	autoHostDNSCache[key] = autoHostDNSCacheEntry{ips: ips, expiresAt: now.Add(autoHostDNSCacheTTL)}
	autoHostDNSCacheMu.Unlock()
	return ips
}

func resolveAutoHostPTRNames(ip string) []string {
	key := "ptr:" + ip
	now := time.Now()

	autoHostDNSCacheMu.RLock()
	if entry, ok := autoHostDNSCache[key]; ok && now.Before(entry.expiresAt) {
		autoHostDNSCacheMu.RUnlock()
		return entry.names
	}
	autoHostDNSCacheMu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	names, err := autoHostLookupAddr(ctx, ip)
	if err != nil {
		return nil
	}

	autoHostDNSCacheMu.Lock()
	autoHostDNSCache[key] = autoHostDNSCacheEntry{names: names, expiresAt: now.Add(autoHostDNSCacheTTL)}
	autoHostDNSCacheMu.Unlock()
	return names
}

// isAllowedAutoHostRequest returns true when __AUTO_HOST__ resolution is permitted for r.
// Loopback callers are always allowed; remote callers (already verified by isTrustedWindowsHeaderRequest)
// are allowed when their IP matches an entry in FLOW_AUTO_HOST_ALLOWED_HOSTS or FLOW_AUTO_HOST_ALLOWED_IPS:
//   - exact IP (e.g. 10.20.30.40)
//   - CIDR subnet (e.g. 172.16.0.0/12)
//   - FQDN with 60s DNS re-resolution for rotating IPs (e.g. flowui.k8s.example.com)
//   - wildcard FQDN suffix via PTR lookup (e.g. *.k8s.example.com)
//   - "*" to allow any caller from a configured trusted proxy network
func isAllowedAutoHostRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if isLoopbackRemoteAddr(r.RemoteAddr) {
		return true
	}
	allowedParts := []string{
		strings.TrimSpace(os.Getenv("FLOW_AUTO_HOST_ALLOWED_HOSTS")),
		strings.TrimSpace(os.Getenv("FLOW_AUTO_HOST_ALLOWED_IPS")),
	}
	allowedRaw := strings.Trim(strings.Join(allowedParts, ","), ",")
	if allowedRaw == "" {
		return false
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	remoteIP := net.ParseIP(host)
	for _, entry := range strings.FieldsFunc(allowedRaw, func(c rune) bool { return c == ',' || c == ';' }) {
		token := strings.TrimSpace(entry)
		if token == "" {
			continue
		}
		if token == "*" {
			return true
		}
		if strings.Contains(token, "/") {
			if _, cidr, parseErr := net.ParseCIDR(token); parseErr == nil && remoteIP != nil && cidr.Contains(remoteIP) {
				return true
			}
			continue
		}
		if allowedIP := net.ParseIP(token); allowedIP != nil {
			if remoteIP != nil && allowedIP.Equal(remoteIP) {
				return true
			}
			continue
		}
		if strings.EqualFold(token, host) {
			return true
		}
		if remoteIP == nil {
			continue
		}
		// Wildcard FQDN suffix (e.g. "*.k8s.example.com" or ".k8s.example.com") via reverse DNS (PTR)
		if strings.HasPrefix(token, "*.") || strings.HasPrefix(token, ".") {
			suffix := strings.ToLower(strings.TrimPrefix(token, "*"))
			if !strings.HasPrefix(suffix, ".") {
				suffix = "." + suffix
			}
			for _, ptrName := range resolveAutoHostPTRNames(remoteIP.String()) {
				normPtr := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(ptrName), "."))
				if strings.HasSuffix(normPtr, suffix) {
					return true
				}
			}
			continue
		}
		// Exact FQDN (e.g. "flowui.k8s.example.com") via cached forward DNS lookup (supports rotating IPs)
		for _, resolvedIP := range resolveAutoHostFQDNIPs(token) {
			if resolvedIP.Equal(remoteIP) {
				return true
			}
		}
	}
	return false
}

// isTrustedWindowsHeaderRequest always returns false: unauthenticated X-Flow-Windows-* headers
// are never trusted over HTTP. Callers must authenticate via /api/v1/auth/login,
// /api/v1/auth/sso-exchange (cryptographically signed assertion), Bearer JWT, or Negotiate SPNEGO.
func (s *APIServer) isTrustedWindowsHeaderRequest(_ *http.Request) bool {
	return false
}

// resolveWindowsUserAndGroups normalizes a verified Windows/AD principal and deduplicates its
// API-resolved AD groups. Service-account group env/files (FLOW_WINDOWS_GROUPS[_FILE]) are strictly
// isolated to explicit host service resolution (allowAutoHost=true) and never merged into user logins.
func resolveWindowsUserAndGroups(windowsUser string, windowsGroups []string, allowAutoHost bool) (string, []string) {
	windowsUser = strings.TrimSpace(windowsUser)
	var targetOSUser *user.User

	if isContainerOrAutoUser(windowsUser) {
		if !allowAutoHost {
			return "", nil
		}
		if envWin := strings.TrimSpace(os.Getenv("FLOW_WINDOWS_USER")); envWin != "" {
			windowsUser = envWin
		} else if hostUser := strings.TrimSpace(os.Getenv("HOST_USERNAME")); hostUser != "" {
			hostDom := strings.TrimSpace(os.Getenv("HOST_USERDOMAIN"))
			if hostDom != "" {
				windowsUser = hostDom + `\` + hostUser
			} else {
				windowsUser = hostUser
			}
		} else if curr, err := user.Current(); err == nil && curr != nil && !isContainerOrAutoUser(curr.Username) {
			windowsUser = strings.TrimSpace(curr.Username)
			targetOSUser = curr
		} else {
			dom := strings.TrimSpace(os.Getenv("USERDOMAIN"))
			usr := strings.TrimSpace(os.Getenv("USERNAME"))
			if usr != "" && !isContainerOrAutoUser(usr) {
				if dom != "" {
					windowsUser = dom + `\` + usr
				} else {
					windowsUser = usr
				}
			}
		}
	}

	if targetOSUser == nil && windowsUser != "" {
		if curr, err := user.Current(); err == nil && curr != nil && strings.EqualFold(strings.TrimSpace(curr.Username), windowsUser) {
			targetOSUser = curr
		} else if lookedUp, err := user.Lookup(windowsUser); err == nil && lookedUp != nil {
			targetOSUser = lookedUp
		}
	}

	mergedGroups := make([]string, 0, len(windowsGroups)+16)
	seen := make(map[string]struct{}, len(windowsGroups)+16)
	addGroup := func(g string) {
		g = strings.TrimSpace(g)
		if g == "" {
			return
		}
		key := strings.ToLower(g)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			mergedGroups = append(mergedGroups, g)
		}
	}

	for _, g := range windowsGroups {
		addGroup(g)
	}

	if allowAutoHost {
		if envGroups := strings.TrimSpace(os.Getenv("FLOW_WINDOWS_GROUPS")); envGroups != "" {
			for _, g := range parseWindowsGroupsHeader(envGroups) {
				addGroup(g)
			}
		}

		if groupsFile := strings.TrimSpace(os.Getenv("FLOW_WINDOWS_GROUPS_FILE")); groupsFile != "" {
			if data, err := readOperatorFile(groupsFile); err == nil && len(data) > 0 {
				for _, g := range parseWindowsGroupsHeader(string(data)) {
					addGroup(g)
				}
			}
		}
	}

	if targetOSUser != nil {
		if gids, err := targetOSUser.GroupIds(); err == nil {
			for _, gid := range gids {
				for _, qName := range lookupGroupSidQualified(gid) {
					addGroup(qName)
				}
				if grp, err := user.LookupGroupId(gid); err == nil && grp != nil {
					addGroup(grp.Name)
				}
			}
		}
	}

	return windowsUser, mergedGroups
}

// AuthenticateWindowsIdentity matches a verified Windows/AD user (DOMAIN\user, user@domain, or user)
// or any of their AD groups against active entries in TableAPIUsers or TablePipelineACL.
func (s *APIServer) AuthenticateWindowsIdentity(ctx context.Context, windowsUser string, windowsGroups []string) (*APIUser, error) {
	return s.authenticateWindowsIdentityInternal(ctx, windowsUser, windowsGroups, false)
}

func (s *APIServer) authenticateWindowsIdentityInternal(ctx context.Context, windowsUser string, windowsGroups []string, allowAutoHost bool) (*APIUser, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	windowsUser, adGroups := resolveWindowsUserAndGroups(windowsUser, windowsGroups, allowAutoHost)
	if windowsUser == "" {
		return nil, fmt.Errorf("windows username is empty")
	}

	userDomain, shortUser, _ := splitADPrincipal(windowsUser)

	users, err := s.ListAPIUsers(ctx)
	if err != nil {
		return nil, err
	}

	// Build AD-only group lookup set BEFORE merging local DB groups so local API group names
	// cannot collide with or impersonate AD group rows in TableAPIUsers.
	adGroupSet := make(map[string]struct{}, len(adGroups)*2)
	for _, g := range adGroups {
		trimmed := strings.TrimSpace(g)
		if trimmed == "" {
			continue
		}
		adGroupSet[strings.ToLower(trimmed)] = struct{}{}
		if slashIdx := strings.LastIndex(trimmed, `\`); slashIdx >= 0 && slashIdx+1 < len(trimmed) {
			adGroupSet[strings.ToLower(trimmed[slashIdx+1:])] = struct{}{}
		} else if userDomain != "" && !strings.Contains(userDomain, ".") {
			adGroupSet[strings.ToLower(userDomain+`\`+trimmed)] = struct{}{}
		}
	}

	bestRank := 0
	hasTemplateViewer := false
	hasTemplateAdmin := false
	var matchedPrincipals []string

	for _, row := range users {
		rowName := strings.TrimSpace(row.Username)
		if rowName == "" {
			continue
		}

		rowDomain, rowShort, _ := splitADPrincipal(rowName)
		isDirectUser := strings.EqualFold(rowName, windowsUser) ||
			(rowDomain == "" && strings.EqualFold(rowName, shortUser)) ||
			(rowDomain == "" && rowShort != "" && strings.EqualFold(rowShort, shortUser))
		_, isGroupMatch := adGroupSet[strings.ToLower(rowName)]

		if !isDirectUser && !isGroupMatch {
			continue
		}

		// Explicitly deny login if either the direct user row or a matched AD group row is disabled
		if !row.IsActive {
			if isDirectUser {
				return nil, fmt.Errorf("windows user %q is disabled in %s", windowsUser, TableAPIUsers)
			}
			return nil, fmt.Errorf("windows group %q is disabled in %s", rowName, TableAPIUsers)
		}

		matchedPrincipals = append(matchedPrincipals, rowName)
		if r := permRank(row.Permission); r > bestRank {
			bestRank = r
		}
		for _, part := range strings.Split(row.Permission, ",") {
			switch normalizePermToken(part) {
			case PermTemplateAdmin:
				hasTemplateAdmin = true
			case PermTemplateViewer:
				hasTemplateViewer = true
			}
		}
	}

	// Combine AD groups with local APIUserGroups for downstream pipeline ACL evaluation
	effectiveGroups := make([]string, 0, len(adGroups)+8)
	effectiveGroupSet := make(map[string]struct{}, len(adGroupSet)+8)
	for k := range adGroupSet {
		effectiveGroupSet[k] = struct{}{}
	}
	seenGroupDisplay := make(map[string]struct{}, len(adGroups)+8)
	addEffectiveGroup := func(g string) {
		g = strings.TrimSpace(g)
		if g == "" {
			return
		}
		k := strings.ToLower(g)
		effectiveGroupSet[k] = struct{}{}
		if _, exists := seenGroupDisplay[k]; !exists {
			seenGroupDisplay[k] = struct{}{}
			effectiveGroups = append(effectiveGroups, g)
		}
	}
	for _, g := range adGroups {
		addEffectiveGroup(g)
	}
	if dbGroups, grpErr := s.ListGroupsForUser(ctx, windowsUser); grpErr == nil {
		for _, g := range dbGroups {
			addEffectiveGroup(g)
		}
	}

	if bestRank == 0 && !hasTemplateAdmin && !hasTemplateViewer {
		// Pass a copy of effectiveGroupSet so HasWindowsACLOrGroupRegistration cannot mutate caller state
		probeSet := make(map[string]struct{}, len(effectiveGroupSet))
		for k := range effectiveGroupSet {
			probeSet[k] = struct{}{}
		}
		if hasACL, aclMatches := s.HasWindowsACLOrGroupRegistration(ctx, windowsUser, shortUser, probeSet); hasACL {
			bestRank = 1 // PermScoped
			matchedPrincipals = append(matchedPrincipals, aclMatches...)
		}
	}

	if (bestRank == 0 && !hasTemplateAdmin && !hasTemplateViewer) || len(matchedPrincipals) == 0 {
		return nil, fmt.Errorf("windows user %q (and their AD/Windows groups) is not registered in %s", windowsUser, TableAPIUsers)
	}

	var resolvedParts []string
	if bestRank > 0 {
		resolvedParts = append(resolvedParts, rankToPerm(bestRank))
	}
	if bestRank < 6 {
		if hasTemplateAdmin {
			resolvedParts = append(resolvedParts, PermTemplateAdmin)
		} else if hasTemplateViewer {
			resolvedParts = append(resolvedParts, PermTemplateViewer)
		}
	}
	resolvedPerm := strings.Join(resolvedParts, ",")
	desc := fmt.Sprintf("Windows Identity (%s via %s)", windowsUser, strings.Join(matchedPrincipals, ", "))

	return &APIUser{
		Username:    windowsUser,
		Permission:  resolvedPerm,
		Groups:      effectiveGroups,
		IsActive:    true,
		Description: desc,
	}, nil
}

func parseWindowsGroupsHeader(rawHeader string) []string {
	rawHeader = strings.TrimSpace(rawHeader)
	if rawHeader == "" {
		return nil
	}

	// Support base64-encoded JSON array or newline/comma-separated list
	if decoded, err := base64.StdEncoding.DecodeString(rawHeader); err == nil && len(decoded) > 0 {
		var jsonGroups []string
		if err := json.Unmarshal(decoded, &jsonGroups); err == nil {
			return jsonGroups
		}
		rawHeader = string(decoded)
	}

	parts := strings.FieldsFunc(rawHeader, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r'
	})
	var out []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// AuthenticateRequest inspects the HTTP request for:
//  1. Signed API Session Bearer JWTs (Authorization: Bearer <jwt>)
//  2. Kerberos / SSPI HTTP Negotiate tokens (Authorization: Negotiate <spnego>)
//  3. HTTP Basic Auth against local TableAPIUsers hashes or Active Directory credentials
//
// Unauthenticated X-Flow-Windows-* headers and __WINDOWS_INTEGRATED__ markers are strictly rejected.
func (s *APIServer) AuthenticateRequest(r *http.Request) (*APIUser, string, bool, error) {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		rawJWT := strings.TrimSpace(authHeader[7:])
		claims, err := s.VerifySessionToken(rawJWT)
		if err != nil {
			return nil, "", true, err
		}
		attempted := strings.TrimSpace(claims.Subject)
		if claims.AuthSource == AuthSourceLocal {
			u, err := s.LookupLocalUserRecord(r.Context(), attempted)
			if err != nil {
				return nil, attempted, true, fmt.Errorf("local user %q no longer exists", attempted)
			}
			if !u.IsActive {
				return nil, attempted, true, fmt.Errorf("user %q is disabled", attempted)
			}
			return u, u.Username, true, nil
		}

		adGroups, err := s.ResolveADGroupsForSession(r.Context(), attempted, claims.Groups)
		if err != nil {
			return nil, attempted, true, err
		}
		u, err := s.AuthenticateWindowsIdentity(r.Context(), attempted, adGroups)
		if u != nil {
			attempted = u.Username
		}
		return u, attempted, true, err
	}

	if len(authHeader) > 10 && strings.EqualFold(authHeader[:10], "Negotiate ") {
		rawSPNEGO := strings.TrimSpace(authHeader[10:])
		canonicalUser, adGroups, respToken, err := s.AuthenticateNegotiateToken(r, rawSPNEGO)
		if respToken != "" {
			*r = *r.WithContext(context.WithValue(r.Context(), negotiateTokenContextKey, respToken))
		}
		if err != nil {
			return nil, canonicalUser, true, err
		}
		u, authErr := s.AuthenticateWindowsIdentity(r.Context(), canonicalUser, adGroups)
		if u != nil {
			canonicalUser = u.Username
		}
		return u, canonicalUser, true, authErr
	}

	winUserHeader := strings.TrimSpace(r.Header.Get(HeaderWindowsUser))
	winGroupsHeader := strings.TrimSpace(r.Header.Get(HeaderWindowsGroups))
	basicUser, basicPass, hasBasic := r.BasicAuth()

	if winUserHeader != "" || winGroupsHeader != "" || (hasBasic && (basicPass == WindowsIntegratedAuthMarker || strings.EqualFold(basicPass, "WINDOWS"))) {
		attempted := winUserHeader
		if attempted == "" {
			attempted = strings.TrimSpace(basicUser)
		}
		return nil, attempted, true, fmt.Errorf("unverified Windows identity header rejected: authenticate via /api/v1/auth/login, /api/v1/auth/sso-exchange, Bearer token, or Negotiate")
	}

	if !hasBasic || strings.TrimSpace(basicUser) == "" {
		return nil, "", false, fmt.Errorf("authentication credentials required")
	}

	trimmedUser := strings.TrimSpace(basicUser)
	localRec, localErr := s.LookupLocalUserRecord(r.Context(), trimmedUser)
	if localErr == nil && localRec != nil && !isWindowsMarkerHash(localRec.PasswordHash) {
		if !localRec.IsActive {
			return nil, trimmedUser, true, fmt.Errorf("user %q is disabled", trimmedUser)
		}
		if VerifyPassword(localRec.PasswordHash, basicPass) {
			return localRec, localRec.Username, true, nil
		}
		return nil, trimmedUser, true, fmt.Errorf("invalid credentials")
	}

	// Attempt Active Directory authentication when the account is an AD principal, has a WINDOWS marker row, or has no local password row
	if basicPass != "" && s.IsADAuthAvailable() {
		u, canonical, adErr := s.AuthenticateADCredentials(r.Context(), trimmedUser, basicPass)
		if adErr == nil && u != nil {
			return u, canonical, true, nil
		}
		if strings.Contains(trimmedUser, `\`) || strings.Contains(trimmedUser, "@") || (localErr == nil && localRec != nil) {
			return nil, trimmedUser, true, adErr
		}
	}

	return nil, trimmedUser, true, fmt.Errorf("invalid credentials")
}

func parseDBBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case int64:
		return val != 0
	case int:
		return val != 0
	case []byte:
		s := strings.ToLower(strings.TrimSpace(string(val)))
		return s == "1" || s == "true" || s == "t" || s == "y" || s == "yes"
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		return s == "1" || s == "true" || s == "t" || s == "y" || s == "yes"
	default:
		return false
	}
}

func writeAuthChallengeHeaders(w http.ResponseWriter, r *http.Request) {
	if r != nil {
		if respTok, ok := r.Context().Value(negotiateTokenContextKey).(string); ok && respTok != "" {
			w.Header().Add("WWW-Authenticate", "Negotiate "+respTok)
			return
		}
	}
	w.Header().Add("WWW-Authenticate", `Bearer realm="go-flowAPI"`)
	w.Header().Add("WWW-Authenticate", "Negotiate")
	w.Header().Add("WWW-Authenticate", `Basic realm="go-flowAPI"`)
}

// authenticateOrWrite401 authenticates the HTTP request and writes a 401 response + audit event on failure.
func (s *APIServer) authenticateOrWrite401(w http.ResponseWriter, r *http.Request, start time.Time) (*APIUser, bool) {
	user, attemptedUser, hasCreds, err := s.AuthenticateRequest(r)
	if !hasCreds {
		writeAuthChallengeHeaders(w, r)
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.missing_credentials",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     attemptedUser,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusUnauthorized,
			Status:       "UNAUTHORIZED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: "Authentication credentials required",
		})
		writeJSONError(w, http.StatusUnauthorized, "Authentication credentials required")
		return nil, false
	}

	if err != nil {
		writeAuthChallengeHeaders(w, r)
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.failed",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     attemptedUser,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusUnauthorized,
			Status:       "UNAUTHORIZED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: err.Error(),
		})
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return nil, false
	}
	if respTok, ok := r.Context().Value(negotiateTokenContextKey).(string); ok && respTok != "" {
		w.Header().Set("WWW-Authenticate", "Negotiate "+respTok)
	}
	return user, true
}

// RequireAuth authenticates the request (BasicAuth or trusted Windows Integrated) and attaches *APIUser
// (including local & AD group memberships) to the request context for resource-level ACL checks.
func (s *APIServer) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now().UTC()
		user, ok := s.authenticateOrWrite401(w, r, start)
		if !ok {
			return
		}
		ctx := context.WithValue(r.Context(), authUserContextKey, user)
		next(w, r.WithContext(ctx))
	}
}

// RequirePermission wraps an http.HandlerFunc with authentication against TableAPIUsers
// (supporting both BasicAuth and trusted Windows Integrated user/group matching) and enforces
// that the authenticated user holds the required global permission scope.
func (s *APIServer) RequirePermission(requiredPerm string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now().UTC()
		user, ok := s.authenticateOrWrite401(w, r, start)
		if !ok {
			return
		}

		if !user.HasPermission(requiredPerm) {
			s.logAPIEvent(r.Context(), APIAuditEvent{
				OccurredAt:   start,
				EventType:    "auth.forbidden",
				HTTPMethod:   r.Method,
				Path:         r.URL.Path,
				AuthUser:     user.Username,
				RemoteAddr:   r.RemoteAddr,
				StatusCode:   http.StatusForbidden,
				Status:       "FORBIDDEN",
				DurationMs:   time.Since(start).Milliseconds(),
				ErrorMessage: fmt.Sprintf("user %q (permission=%q) lacks required permission %q", user.Username, user.Permission, requiredPerm),
			})
			writeJSONError(w, http.StatusForbidden, fmt.Sprintf("Insufficient permissions: endpoint requires %q permission (user has %q)", requiredPerm, user.Permission))
			return
		}

		ctx := context.WithValue(r.Context(), authUserContextKey, user)
		next(w, r.WithContext(ctx))
	}
}
