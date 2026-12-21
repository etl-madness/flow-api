package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrADAccountDisabled indicates the Active Directory / Windows account is disabled or locked out.
	ErrADAccountDisabled = errors.New("Active Directory account is disabled or locked")
	// ErrADAccountNotFound indicates the principal does not exist in Active Directory / Windows OS.
	ErrADAccountNotFound = errors.New("Active Directory account not found")
)

const maxTrackedADCacheEntries = 4096

// ADIdentityProvider abstracts OS/platform-specific Active Directory authentication and nested group resolution.
type ADIdentityProvider interface {
	IsAvailable() bool
	AuthenticatePassword(ctx context.Context, principal, password string) (canonicalUser string, groups []string, err error)
	ResolveUserAndGroups(ctx context.Context, principal string) (canonicalUser string, groups []string, err error)
	AuthenticateNegotiate(r *http.Request, spnegoB64 string) (canonicalUser string, groups []string, respTokenB64 string, err error)
}

type adCacheEntry struct {
	canonicalUser string
	groups        []string
	disabled      bool
	errMsg        string
	expiresAt     time.Time
}

func (s *APIServer) activeADProvider() ADIdentityProvider {
	if s != nil && s.adProvider != nil {
		return s.adProvider
	}
	return defaultPlatformADProvider()
}

// IsADAuthAvailable returns true when Active Directory / Windows OS authentication is available.
func (s *APIServer) IsADAuthAvailable() bool {
	p := s.activeADProvider()
	return p != nil && p.IsAvailable()
}

func resolveADCacheTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("FLOW_AD_CACHE_TTL"))
	if raw == "" {
		return 2 * time.Minute
	}
	if raw == "0" || strings.EqualFold(raw, "off") || strings.EqualFold(raw, "false") {
		return 0
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	return 2 * time.Minute
}

func normalizeADCacheKey(principal string) string {
	return strings.ToLower(strings.TrimSpace(principal))
}

func (s *APIServer) getCachedADUser(principal string) (adCacheEntry, bool) {
	ttl := resolveADCacheTTL()
	if ttl <= 0 {
		return adCacheEntry{}, false
	}
	key := normalizeADCacheKey(principal)
	if key == "" {
		return adCacheEntry{}, false
	}
	now := time.Now()
	s.adCacheMu.RLock()
	entry, ok := s.adCache[key]
	s.adCacheMu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return adCacheEntry{}, false
	}
	return entry, true
}

func (s *APIServer) putCachedADUser(keys []string, entry adCacheEntry) {
	ttl := resolveADCacheTTL()
	if ttl <= 0 {
		return
	}
	now := time.Now()
	entry.expiresAt = now.Add(ttl)

	s.adCacheMu.Lock()
	defer s.adCacheMu.Unlock()
	if s.adCache == nil {
		s.adCache = make(map[string]adCacheEntry)
	}
	if len(s.adCache) >= maxTrackedADCacheEntries {
		for k, v := range s.adCache {
			if now.After(v.expiresAt) {
				delete(s.adCache, k)
			}
		}
		if len(s.adCache) >= maxTrackedADCacheEntries {
			s.adCache = make(map[string]adCacheEntry)
		}
	}
	for _, k := range keys {
		norm := normalizeADCacheKey(k)
		if norm != "" {
			s.adCache[norm] = entry
		}
	}
}

// AuthenticateADCredentials verifies an AD principal + password via the platform AD provider,
// caches the authoritative nested AD groups, and evaluates RBAC/ACLs in FlowAPI.
func (s *APIServer) AuthenticateADCredentials(ctx context.Context, principal, password string) (*APIUser, string, error) {
	principal = strings.TrimSpace(principal)
	if principal == "" || password == "" {
		return nil, principal, errors.New("Active Directory username and password are required")
	}
	prov := s.activeADProvider()
	if prov == nil || !prov.IsAvailable() {
		return nil, principal, errors.New("Active Directory authentication is not configured or unavailable on this host")
	}

	canonicalUser, adGroups, err := prov.AuthenticatePassword(ctx, principal, password)
	if err != nil {
		return nil, principal, err
	}
	if strings.TrimSpace(canonicalUser) == "" {
		canonicalUser = principal
	}

	s.putCachedADUser([]string{principal, canonicalUser}, adCacheEntry{
		canonicalUser: canonicalUser,
		groups:        adGroups,
	})

	user, authErr := s.AuthenticateWindowsIdentity(ctx, canonicalUser, adGroups)
	if user != nil {
		canonicalUser = user.Username
	}
	return user, canonicalUser, authErr
}

// ResolveAndAuthorizeADUser authoritatively verifies that an AD user exists and is enabled,
// resolves their nested AD security groups, and validates RBAC/ACLs in FlowAPI.
func (s *APIServer) ResolveAndAuthorizeADUser(ctx context.Context, principal string) (*APIUser, string, []string, error) {
	principal = strings.TrimSpace(principal)
	if principal == "" {
		return nil, "", nil, errors.New("Active Directory principal is required")
	}

	var canonicalUser string
	var adGroups []string

	if cached, ok := s.getCachedADUser(principal); ok {
		if cached.disabled {
			return nil, principal, nil, fmt.Errorf("%w: %s", ErrADAccountDisabled, cached.errMsg)
		}
		canonicalUser = cached.canonicalUser
		adGroups = cached.groups
	} else {
		prov := s.activeADProvider()
		if prov == nil || !prov.IsAvailable() {
			return nil, principal, nil, errors.New("Active Directory resolution is not configured or unavailable on this host")
		}
		var err error
		canonicalUser, adGroups, err = prov.ResolveUserAndGroups(ctx, principal)
		if err != nil {
			if errors.Is(err, ErrADAccountDisabled) || errors.Is(err, ErrADAccountNotFound) {
				s.putCachedADUser([]string{principal}, adCacheEntry{
					canonicalUser: principal,
					disabled:      true,
					errMsg:        err.Error(),
				})
			}
			return nil, principal, nil, err
		}
		if strings.TrimSpace(canonicalUser) == "" {
			canonicalUser = principal
		}
		s.putCachedADUser([]string{principal, canonicalUser}, adCacheEntry{
			canonicalUser: canonicalUser,
			groups:        adGroups,
		})
	}

	user, err := s.AuthenticateWindowsIdentity(ctx, canonicalUser, adGroups)
	if user != nil {
		canonicalUser = user.Username
	}
	return user, canonicalUser, adGroups, err
}

// ResolveADGroupsForSession refreshes or retrieves cached AD groups for an active Bearer JWT session.
func (s *APIServer) ResolveADGroupsForSession(ctx context.Context, principal string, fallbackTokenGroups []string) ([]string, error) {
	if cached, ok := s.getCachedADUser(principal); ok {
		if cached.disabled {
			return nil, fmt.Errorf("%w: %s", ErrADAccountDisabled, cached.errMsg)
		}
		return cached.groups, nil
	}

	prov := s.activeADProvider()
	if prov != nil && prov.IsAvailable() {
		canonicalUser, groups, err := prov.ResolveUserAndGroups(ctx, principal)
		if err == nil {
			s.putCachedADUser([]string{principal, canonicalUser}, adCacheEntry{
				canonicalUser: canonicalUser,
				groups:        groups,
			})
			return groups, nil
		}
		if errors.Is(err, ErrADAccountDisabled) || errors.Is(err, ErrADAccountNotFound) {
			s.putCachedADUser([]string{principal}, adCacheEntry{
				canonicalUser: principal,
				disabled:      true,
				errMsg:        err.Error(),
			})
			return nil, err
		}
	}

	return fallbackTokenGroups, nil
}

// AuthenticateNegotiateToken validates an incoming SPNEGO / Kerberos / SSPI token and caches resolved AD groups.
func (s *APIServer) AuthenticateNegotiateToken(r *http.Request, spnegoB64 string) (string, []string, string, error) {
	prov := s.activeADProvider()
	if prov == nil || !prov.IsAvailable() {
		return "", nil, "", errors.New("HTTP Negotiate authentication is not available on this host")
	}
	canonicalUser, groups, respTok, err := prov.AuthenticateNegotiate(r, spnegoB64)
	if err != nil {
		return canonicalUser, nil, respTok, err
	}
	s.putCachedADUser([]string{canonicalUser}, adCacheEntry{
		canonicalUser: canonicalUser,
		groups:        groups,
	})
	return canonicalUser, groups, respTok, nil
}

type authLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Provider string `json:"provider"` // "auto" (default), "ad", or "local"
}

type authTokenResponse struct {
	Status          string    `json:"status"`
	Token           string    `json:"token"`
	TokenType       string    `json:"token_type"`
	ExpiresAt       time.Time `json:"expires_at"`
	AuthenticatedAs string    `json:"authenticated_as"`
	Permission      string    `json:"permission"`
	Groups          []string  `json:"groups,omitempty"`
	AuthSource      string    `json:"auth_source"`
}

type ssoExchangeRequest struct {
	Assertion string `json:"assertion"`
}

func (s *APIServer) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UTC()
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, errMsgMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed reading login request body")
		return
	}
	var req authLoginRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf(fmtMsgInvalidJSON, err))
		return
	}

	username := strings.TrimSpace(req.Username)
	password := req.Password
	providerMode := strings.ToLower(strings.TrimSpace(req.Provider))
	if providerMode == "" {
		providerMode = "auto"
	}

	certAudit := extractClientCertAuditFields(r)
	if allowed, retrySec := s.checkAuthRateLimit(r, "login", username); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.rate_limited",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     username,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusTooManyRequests,
			Status:       "RATE_LIMITED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: "too many authentication attempts",
			DetailsJSON:  mergeAuditDetails(fmt.Sprintf(`{"retry_after_sec":%d}`, retrySec), certAudit),
		})
		writeJSONError(w, http.StatusTooManyRequests, "too many authentication attempts; please try again later")
		return
	}

	if username == "" || password == "" {
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.login_failed",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     username,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusBadRequest,
			Status:       auditStatusError,
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: "username and password are required",
		})
		writeJSONError(w, http.StatusBadRequest, "username and password are required")
		return
	}

	var authedUser *APIUser
	var authSource string
	var authErr error

	switch providerMode {
	case "local", "basic", "apibasic":
		authedUser, authErr = s.AuthenticateUser(r.Context(), username, password)
		authSource = AuthSourceLocal
	case "ad", "windows", "windowscredentials":
		authedUser, _, authErr = s.AuthenticateADCredentials(r.Context(), username, password)
		authSource = AuthSourceAD
	case "auto":
		localRec, localLookupErr := s.LookupLocalUserRecord(r.Context(), username)
		if localLookupErr == nil && localRec != nil && !isWindowsMarkerHash(localRec.PasswordHash) {
			authedUser, authErr = s.AuthenticateUser(r.Context(), username, password)
			authSource = AuthSourceLocal
		} else if s.IsADAuthAvailable() {
			authedUser, _, authErr = s.AuthenticateADCredentials(r.Context(), username, password)
			authSource = AuthSourceAD
		} else {
			authedUser, authErr = s.AuthenticateUser(r.Context(), username, password)
			authSource = AuthSourceLocal
		}
	default:
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported auth provider %q (expected auto, ad, or local)", req.Provider))
		return
	}

	if authErr != nil || authedUser == nil {
		errMsg := "invalid credentials"
		if authErr != nil {
			errMsg = authErr.Error()
		}
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.login_failed",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     username,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusUnauthorized,
			Status:       "UNAUTHORIZED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: errMsg,
		})
		writeJSONError(w, http.StatusUnauthorized, errMsg)
		return
	}

	token, exp, tokErr := s.IssueSessionToken(authedUser.Username, authSource, authedUser.Groups)
	if tokErr != nil {
		writeJSONError(w, http.StatusInternalServerError, tokErr.Error())
		return
	}

	s.logAPIEvent(r.Context(), APIAuditEvent{
		OccurredAt:  start,
		EventType:   "auth.login",
		HTTPMethod:  r.Method,
		Path:        r.URL.Path,
		AuthUser:    authedUser.Username,
		RemoteAddr:  r.RemoteAddr,
		StatusCode:  http.StatusOK,
		Status:      auditStatusSuccess,
		DurationMs:  time.Since(start).Milliseconds(),
		DetailsJSON: mergeAuditDetails(fmt.Sprintf(`{"auth_source":%q,"permission":%q}`, authSource, authedUser.Permission), certAudit),
	})

	writeJSON(w, http.StatusOK, authTokenResponse{
		Status:          "ok",
		Token:           token,
		TokenType:       "Bearer",
		ExpiresAt:       exp,
		AuthenticatedAs: authedUser.Username,
		Permission:      authedUser.Permission,
		Groups:          authedUser.Groups,
		AuthSource:      authSource,
	})
}

func (s *APIServer) handleAuthSSOExchange(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UTC()
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, errMsgMethodNotAllowed)
		return
	}

	certAudit := extractClientCertAuditFields(r)
	if allowed, retrySec := s.checkAuthRateLimit(r, "sso_exchange", ""); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.rate_limited",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusTooManyRequests,
			Status:       "RATE_LIMITED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: "too many SSO exchange attempts",
			DetailsJSON:  mergeAuditDetails(fmt.Sprintf(`{"retry_after_sec":%d}`, retrySec), certAudit),
		})
		writeJSONError(w, http.StatusTooManyRequests, "too many SSO exchange attempts; please try again later")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "failed reading SSO exchange request body")
		return
	}
	var req ssoExchangeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf(fmtMsgInvalidJSON, err))
		return
	}

	principal, verifyErr := s.VerifySSOAssertion(r, req.Assertion)
	if verifyErr != nil {
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.sso_exchange_failed",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     principal,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusUnauthorized,
			Status:       "UNAUTHORIZED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: verifyErr.Error(),
			DetailsJSON:  mergeAuditDetails("", certAudit),
		})
		writeJSONError(w, http.StatusUnauthorized, verifyErr.Error())
		return
	}

	authedUser, canonicalUser, resolvedGroups, adErr := s.ResolveAndAuthorizeADUser(r.Context(), principal)
	if adErr != nil || authedUser == nil {
		errMsg := "Active Directory authorization failed"
		if adErr != nil {
			errMsg = adErr.Error()
		}
		if canonicalUser == "" {
			canonicalUser = principal
		}
		s.logAPIEvent(r.Context(), APIAuditEvent{
			OccurredAt:   start,
			EventType:    "auth.sso_exchange_failed",
			HTTPMethod:   r.Method,
			Path:         r.URL.Path,
			AuthUser:     canonicalUser,
			RemoteAddr:   r.RemoteAddr,
			StatusCode:   http.StatusUnauthorized,
			Status:       "UNAUTHORIZED",
			DurationMs:   time.Since(start).Milliseconds(),
			ErrorMessage: errMsg,
		})
		writeJSONError(w, http.StatusUnauthorized, errMsg)
		return
	}

	token, exp, tokErr := s.IssueSessionToken(authedUser.Username, AuthSourceAD, resolvedGroups)
	if tokErr != nil {
		writeJSONError(w, http.StatusInternalServerError, tokErr.Error())
		return
	}

	s.logAPIEvent(r.Context(), APIAuditEvent{
		OccurredAt:  start,
		EventType:   "auth.sso_exchange",
		HTTPMethod:  r.Method,
		Path:        r.URL.Path,
		AuthUser:    authedUser.Username,
		RemoteAddr:  r.RemoteAddr,
		StatusCode:  http.StatusOK,
		Status:      auditStatusSuccess,
		DurationMs:  time.Since(start).Milliseconds(),
		DetailsJSON: mergeAuditDetails(fmt.Sprintf(`{"permission":%q,"group_count":%d}`, authedUser.Permission, len(authedUser.Groups)), certAudit),
	})

	writeJSON(w, http.StatusOK, authTokenResponse{
		Status:          "ok",
		Token:           token,
		TokenType:       "Bearer",
		ExpiresAt:       exp,
		AuthenticatedAs: authedUser.Username,
		Permission:      authedUser.Permission,
		Groups:          authedUser.Groups,
		AuthSource:      AuthSourceAD,
	})
}

func (s *APIServer) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, errMsgMethodNotAllowed)
		return
	}
	user := UserFromContext(r.Context())
	if user == nil {
		writeJSONError(w, http.StatusUnauthorized, "Authentication credentials required")
		return
	}
	strict := true
	if s.cfg != nil {
		strict = s.cfg.StrictACL && !s.cfg.DisableStrictACL
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           "ok",
		"authenticated_as": user.Username,
		"permission":       user.Permission,
		"groups":           user.Groups,
		"is_active":        user.IsActive,
		"description":      user.Description,
		"strict_acl":       strict,
	})
}

func (s *APIServer) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UTC()
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, errMsgMethodNotAllowed)
		return
	}
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	username := ""
	if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		rawJWT := strings.TrimSpace(authHeader[7:])
		if claims, err := s.VerifySessionToken(rawJWT); err == nil && claims != nil {
			username = claims.Subject
			var exp time.Time
			if claims.ExpiresAt != nil {
				exp = claims.ExpiresAt.Time
			}
			s.RevokeSessionToken(claims.ID, exp)
		}
	}

	s.logAPIEvent(r.Context(), APIAuditEvent{
		OccurredAt: start,
		EventType:  "auth.logout",
		HTTPMethod: r.Method,
		Path:       r.URL.Path,
		AuthUser:   username,
		RemoteAddr: r.RemoteAddr,
		StatusCode: http.StatusOK,
		Status:     auditStatusSuccess,
		DurationMs: time.Since(start).Milliseconds(),
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "logged_out",
	})
}

func (s *APIServer) handleAuthRefresh(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UTC()
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, errMsgMethodNotAllowed)
		return
	}

	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHeader) <= 7 || !strings.EqualFold(authHeader[:7], "Bearer ") {
		w.Header().Add("WWW-Authenticate", `Bearer realm="FlowAPI"`)
		writeJSONError(w, http.StatusUnauthorized, "Bearer token required for refresh")
		return
	}

	rawJWT := strings.TrimSpace(authHeader[7:])
	claims, err := s.VerifySessionToken(rawJWT)
	if err != nil {
		w.Header().Add("WWW-Authenticate", `Bearer realm="FlowAPI"`)
		writeJSONError(w, http.StatusUnauthorized, fmt.Sprintf("Invalid or expired bearer token: %v", err))
		return
	}

	username := strings.TrimSpace(claims.Subject)
	var authedUser *APIUser
	if claims.AuthSource == AuthSourceLocal {
		u, lookupErr := s.LookupLocalUserRecord(r.Context(), username)
		if lookupErr != nil || u == nil || !u.IsActive {
			writeJSONError(w, http.StatusUnauthorized, "Account is disabled or no longer exists")
			return
		}
		authedUser = u
	} else {
		adGroups, grpErr := s.ResolveADGroupsForSession(r.Context(), username, claims.Groups)
		if grpErr != nil {
			writeJSONError(w, http.StatusUnauthorized, fmt.Sprintf("Failed resolving AD groups: %v", grpErr))
			return
		}
		u, winErr := s.AuthenticateWindowsIdentity(r.Context(), username, adGroups)
		if winErr != nil || u == nil {
			writeJSONError(w, http.StatusUnauthorized, fmt.Sprintf("Account is no longer authorized: %v", winErr))
			return
		}
		authedUser = u
	}

	token, exp, err := s.IssueSessionToken(authedUser.Username, claims.AuthSource, authedUser.Groups)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("Failed issuing refreshed token: %v", err))
		return
	}

	s.logAPIEvent(r.Context(), APIAuditEvent{
		OccurredAt: start,
		EventType:  "auth.refresh",
		HTTPMethod: r.Method,
		Path:       r.URL.Path,
		AuthUser:   authedUser.Username,
		RemoteAddr: r.RemoteAddr,
		StatusCode: http.StatusOK,
		Status:     auditStatusSuccess,
		DurationMs: time.Since(start).Milliseconds(),
	})

	writeJSON(w, http.StatusOK, authTokenResponse{
		Status:          "ok",
		Token:           token,
		TokenType:       "Bearer",
		ExpiresAt:       exp,
		AuthenticatedAs: authedUser.Username,
		Permission:      authedUser.Permission,
		Groups:          authedUser.Groups,
		AuthSource:      claims.AuthSource,
	})
}
