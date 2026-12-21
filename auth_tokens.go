package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	TokenIssuerAPI        = "FlowAPI"
	TokenAudienceAPI      = "flow-api"
	TokenAudienceInsights = "flow-insights-api"
	DefaultJWTKeyID       = "primary"
	SSOAssertionIssuer    = "flowUI"
	SSOAssertionAudience  = "FlowAPI"

	AuthSourceAD    = "ad"
	AuthSourceLocal = "local"

	maxSSOAssertionLifetime = 2 * time.Minute
	ssoClockSkewLeeway      = 30 * time.Second
	maxTrackedReplayJTIs    = 16384
)

// SessionClaims represents the signed JWT claims issued by FlowAPI for authenticated sessions.
type SessionClaims struct {
	AuthSource string   `json:"auth_src"`
	Groups     []string `json:"groups,omitempty"`
	jwt.RegisteredClaims
}

// SSOAssertionClaims represents a short-lived asymmetric JWT signed by FlowUI during Browser Negotiate SSO.
type SSOAssertionClaims struct {
	jwt.RegisteredClaims
}

// GenerateSSOKeyPairPEM creates a fresh ECDSA P-256 PKCS#8 private key and PKIX public key PEM pair
// compatible out-of-the-box with .NET 10 (Windows CNG & Linux OpenSSL) and Go stdlib.
func GenerateSSOKeyPairPEM() (privateKeyPEM string, publicKeyPEM string, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return "", "", err
	}
	privPEMBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	pubPEMBytes := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	return string(privPEMBytes), string(pubPEMBytes), nil
}

func generateTokenJTI() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func (s *APIServer) resolveJWTKeyRing() (string, []byte, map[string][]byte, error) {
	ring := make(map[string][]byte)

	// 1. Key ring from config or shared FLOW_JWT_SIGNING_KEYS(_FILE)
	if s.cfg != nil && len(s.cfg.JWTSigningKeys) > 0 {
		for k, v := range s.cfg.JWTSigningKeys {
			if tk, tv := strings.TrimSpace(k), strings.TrimSpace(v); tk != "" && tv != "" {
				ring[tk] = []byte(tv)
			}
		}
	} else {
		rawKeys := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEYS"))
		if rawKeys == "" {
			if keysFile := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEYS_FILE")); keysFile != "" {
				data, err := readOperatorFile(keysFile)
				if err != nil {
					return "", nil, nil, fmt.Errorf("failed reading FLOW_JWT_SIGNING_KEYS_FILE: %w", err)
				}
				rawKeys = strings.TrimSpace(string(data))
			}
		}
		if rawKeys != "" {
			parsed := make(map[string]string)
			if err := json.Unmarshal([]byte(rawKeys), &parsed); err != nil {
				return "", nil, nil, fmt.Errorf("invalid FLOW_JWT_SIGNING_KEYS JSON: %w", err)
			}
			for k, v := range parsed {
				if tk, tv := strings.TrimSpace(k), strings.TrimSpace(v); tk != "" && tv != "" {
					ring[tk] = []byte(tv)
				}
			}
		}
	}

	// 2. Active key ID
	activeKID := ""
	if s.cfg != nil {
		activeKID = strings.TrimSpace(s.cfg.JWTKeyID)
	}
	if activeKID == "" {
		activeKID = strings.TrimSpace(os.Getenv("FLOW_JWT_KEY_ID"))
	}
	if activeKID == "" {
		activeKID = strings.TrimSpace(os.Getenv("FLOW_API_JWT_KEY_ID"))
	}

	// 3. Single signing secret from config or shared/legacy env vars
	singleSecret := ""
	if s.cfg != nil && strings.TrimSpace(s.cfg.JWTSecret) != "" {
		singleSecret = strings.TrimSpace(s.cfg.JWTSecret)
	} else if envSec := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEY")); envSec != "" {
		singleSecret = envSec
	} else if envFile := strings.TrimSpace(os.Getenv("FLOW_JWT_SIGNING_KEY_FILE")); envFile != "" {
		data, err := readOperatorFile(envFile)
		if err != nil {
			return "", nil, nil, fmt.Errorf("failed reading FLOW_JWT_SIGNING_KEY_FILE: %w", err)
		}
		singleSecret = strings.TrimSpace(string(data))
	} else if envSec := strings.TrimSpace(os.Getenv("FLOW_API_JWT_SECRET")); envSec != "" {
		singleSecret = envSec
	} else if envFile := strings.TrimSpace(os.Getenv("FLOW_API_JWT_SECRET_FILE")); envFile != "" {
		data, err := readOperatorFile(envFile)
		if err != nil {
			return "", nil, nil, fmt.Errorf("failed reading FLOW_API_JWT_SECRET_FILE: %w", err)
		}
		singleSecret = strings.TrimSpace(string(data))
	}

	if singleSecret != "" {
		kid := activeKID
		if kid == "" {
			kid = DefaultJWTKeyID
		}
		if _, exists := ring[kid]; !exists {
			ring[kid] = []byte(singleSecret)
		}
		if activeKID == "" {
			activeKID = kid
		}
	}

	// 4. Fallback to ephemeral per-process secret if no key was configured
	if len(ring) == 0 {
		s.tokenStateMu.Lock()
		if len(s.jwtSecret) == 0 {
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				s.tokenStateMu.Unlock()
				return "", nil, nil, fmt.Errorf("failed generating ephemeral JWT secret: %w", err)
			}
			s.jwtSecret = buf
		}
		ephemeral := s.jwtSecret
		s.tokenStateMu.Unlock()
		ring[DefaultJWTKeyID] = ephemeral
		return DefaultJWTKeyID, ephemeral, ring, nil
	}

	if activeKID == "" {
		if _, ok := ring[DefaultJWTKeyID]; ok {
			activeKID = DefaultJWTKeyID
		} else {
			keys := make([]string, 0, len(ring))
			for k := range ring {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			activeKID = keys[0]
		}
	}
	activeSecret, ok := ring[activeKID]
	if !ok {
		return "", nil, nil, fmt.Errorf("configured JWT key ID %q not found in signing key ring", activeKID)
	}
	return activeKID, activeSecret, ring, nil
}

func (s *APIServer) resolveJWTSecret() ([]byte, error) {
	_, secret, _, err := s.resolveJWTKeyRing()
	return secret, err
}

func (s *APIServer) resolveTokenTTL() time.Duration {
	if rawTTL := strings.TrimSpace(os.Getenv("FLOW_API_TOKEN_TTL")); rawTTL != "" {
		if dur, err := time.ParseDuration(rawTTL); err == nil && dur > 0 {
			return dur
		}
		if secs, err := strconv.Atoi(rawTTL); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	if s.cfg != nil && s.cfg.TokenTTL > 0 {
		return s.cfg.TokenTTL
	}
	return time.Hour
}

// IssueSessionToken mints a signed HS256 Bearer JWT for an authenticated API principal.
func (s *APIServer) IssueSessionToken(username, authSource string, groups []string) (string, time.Time, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return "", time.Time{}, errors.New("cannot issue session token for empty username")
	}
	activeKID, secret, _, err := s.resolveJWTKeyRing()
	if err != nil {
		return "", time.Time{}, err
	}
	jti, err := generateTokenJTI()
	if err != nil {
		return "", time.Time{}, err
	}

	now := time.Now().UTC()
	exp := now.Add(s.resolveTokenTTL())
	claims := SessionClaims{
		AuthSource: authSource,
		Groups:     groups,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    TokenIssuerAPI,
			Audience:  jwt.ClaimStrings{TokenAudienceAPI, TokenAudienceInsights},
			Subject:   username,
			ID:        jti,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-ssoClockSkewLeeway)),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	if activeKID != "" {
		tok.Header["kid"] = activeKID
	}
	signed, err := tok.SignedString(secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed signing session token: %w", err)
	}
	if authSource == AuthSourceAD {
		s.putCachedADUser([]string{username}, adCacheEntry{
			canonicalUser: username,
			groups:        groups,
		})
	}
	return signed, exp, nil
}

// VerifySessionToken validates an HS256 Bearer JWT issued by FlowAPI and checks token revocation.
func (s *APIServer) VerifySessionToken(rawToken string) (*SessionClaims, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return nil, errors.New("empty bearer token")
	}
	_, activeSecret, keyRing, err := s.resolveJWTKeyRing()
	if err != nil {
		return nil, err
	}

	var claims SessionClaims
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(TokenIssuerAPI),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(ssoClockSkewLeeway),
	)
	tok, err := parser.ParseWithClaims(rawToken, &claims, func(t *jwt.Token) (any, error) {
		if kid, _ := t.Header["kid"].(string); strings.TrimSpace(kid) != "" {
			if k, ok := keyRing[strings.TrimSpace(kid)]; ok {
				return k, nil
			}
			return nil, fmt.Errorf("unknown JWT key ID %q", kid)
		}
		return activeSecret, nil
	})
	if err != nil || tok == nil || !tok.Valid {
		if err != nil {
			return nil, fmt.Errorf("invalid or expired bearer token: %w", err)
		}
		return nil, errors.New("invalid bearer token")
	}
	if strings.TrimSpace(claims.Subject) == "" {
		return nil, errors.New("bearer token missing subject")
	}
	if claims.ID != "" && s.isTokenRevoked(claims.ID) {
		return nil, errors.New("bearer token has been revoked")
	}
	return &claims, nil
}

// RevokeSessionToken records a token JTI as revoked until its expiration time (persisted to DB when available).
func (s *APIServer) RevokeSessionToken(jti string, expiresAt time.Time) {
	jti = strings.TrimSpace(jti)
	if jti == "" {
		return
	}
	now := time.Now().UTC()
	if expiresAt.IsZero() {
		expiresAt = now.Add(s.resolveTokenTTL())
	}

	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = s.recordTokenStateDB(ctx, jti, tokenKindJWTRevoke, expiresAt)
		cancel()
	}

	s.tokenStateMu.Lock()
	defer s.tokenStateMu.Unlock()
	if s.revokedTokens == nil {
		s.revokedTokens = make(map[string]time.Time)
	}
	for k, exp := range s.revokedTokens {
		if now.After(exp.Add(ssoClockSkewLeeway)) {
			delete(s.revokedTokens, k)
		}
	}
	if len(s.revokedTokens) >= maxTrackedReplayJTIs {
		// Evict the entry closest to expiration so new logouts are never silently dropped (fail-closed)
		var oldestKey string
		var oldestExp time.Time
		for k, exp := range s.revokedTokens {
			if oldestKey == "" || exp.Before(oldestExp) {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey != "" {
			delete(s.revokedTokens, oldestKey)
		}
	}
	s.revokedTokens[jti] = expiresAt
}

func (s *APIServer) isTokenRevoked(jti string) bool {
	now := time.Now().UTC()
	s.tokenStateMu.Lock()
	if len(s.revokedTokens) > 0 {
		if exp, ok := s.revokedTokens[jti]; ok {
			if now.After(exp.Add(ssoClockSkewLeeway)) {
				delete(s.revokedTokens, jti)
			} else {
				s.tokenStateMu.Unlock()
				return true
			}
		}
	}
	s.tokenStateMu.Unlock()

	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		found, exp := s.isTokenStatePresentDB(ctx, jti, tokenKindJWTRevoke, now)
		cancel()
		if found {
			s.tokenStateMu.Lock()
			if s.revokedTokens == nil {
				s.revokedTokens = make(map[string]time.Time)
			}
			s.revokedTokens[jti] = exp
			s.tokenStateMu.Unlock()
			return true
		}
	}
	return false
}

func decodePEMOrBase64PEM(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.Contains(trimmed, "-----BEGIN ") {
		normalized := strings.ReplaceAll(trimmed, `\n`, "\n")
		return []byte(normalized)
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(decoded) > 0 {
		return decoded
	}
	return []byte(trimmed)
}

func parseSSOVerifierPublicKey(raw string) (crypto.PublicKey, []string, error) {
	pemBytes := decodePEMOrBase64PEM(raw)
	if len(pemBytes) == 0 {
		return nil, nil, errors.New("FLOW_UI_SSO_PUBLIC_KEY is not configured on FlowAPI")
	}

	block, _ := pem.Decode(pemBytes)
	var der []byte
	var blockType string
	if block != nil {
		der = block.Bytes
		blockType = block.Type
	} else {
		der = pemBytes
	}

	if blockType == "CERTIFICATE" {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, nil, fmt.Errorf("failed parsing SSO public certificate: %w", err)
		}
		return classifySSOPublicKey(cert.PublicKey)
	}

	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		if cert, certErr := x509.ParseCertificate(der); certErr == nil {
			return classifySSOPublicKey(cert.PublicKey)
		}
		return nil, nil, fmt.Errorf("failed parsing PKIX SSO public key: %w", err)
	}
	return classifySSOPublicKey(pub)
}

func classifySSOPublicKey(pub any) (crypto.PublicKey, []string, error) {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return k, []string{jwt.SigningMethodES256.Alg(), jwt.SigningMethodES384.Alg()}, nil
	case ed25519.PublicKey:
		return k, []string{jwt.SigningMethodEdDSA.Alg()}, nil
	default:
		return nil, nil, fmt.Errorf("unsupported SSO public key type %T (expected ECDSA P-256/P-384 or Ed25519)", pub)
	}
}

func (s *APIServer) resolveSSOPublicKeyRing() (string, map[string]string, error) {
	keyRing := make(map[string]string)
	rawKeys := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEYS"))
	if rawKeys == "" {
		if keysFile := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEYS_FILE")); keysFile != "" {
			data, err := readOperatorFile(keysFile)
			if err != nil {
				return "", nil, fmt.Errorf("failed reading FLOW_UI_SSO_PUBLIC_KEYS_FILE: %w", err)
			}
			rawKeys = strings.TrimSpace(string(data))
		}
	}
	if rawKeys != "" {
		parsed := make(map[string]string)
		if err := json.Unmarshal([]byte(rawKeys), &parsed); err != nil {
			return "", nil, fmt.Errorf("invalid FLOW_UI_SSO_PUBLIC_KEYS JSON: %w", err)
		}
		for k, v := range parsed {
			if tk, tv := strings.TrimSpace(k), strings.TrimSpace(v); tk != "" && tv != "" {
				keyRing[tk] = tv
			}
		}
	} else if s.cfg != nil && len(s.cfg.SSOPublicKeys) > 0 {
		for k, v := range s.cfg.SSOPublicKeys {
			if tk, tv := strings.TrimSpace(k), strings.TrimSpace(v); tk != "" && tv != "" {
				keyRing[tk] = tv
			}
		}
	}

	singleKey := ""
	if envKey := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEY")); envKey != "" {
		singleKey = envKey
	} else if envFile := strings.TrimSpace(os.Getenv("FLOW_UI_SSO_PUBLIC_KEY_FILE")); envFile != "" {
		data, err := readOperatorFile(envFile)
		if err != nil {
			return "", nil, fmt.Errorf("failed reading FLOW_UI_SSO_PUBLIC_KEY_FILE: %w", err)
		}
		singleKey = strings.TrimSpace(string(data))
	} else if s.cfg != nil && strings.TrimSpace(s.cfg.SSOPublicKey) != "" {
		singleKey = strings.TrimSpace(s.cfg.SSOPublicKey)
	}

	if singleKey == "" && len(keyRing) == 0 {
		return "", nil, errors.New("SSO assertion exchange is disabled: FLOW_UI_SSO_PUBLIC_KEY is not configured")
	}
	return singleKey, keyRing, nil
}

// VerifySSOAssertion validates a short-lived asymmetric SSO assertion signed by FlowUI,
// enforces mTLS client certificate presence & allowlists when configured, supports multi-key kid lookup,
// and blocks replay via JTI tracking.
func (s *APIServer) VerifySSOAssertion(r *http.Request, rawAssertion string) (string, error) {
	if err := verifySSOClientCertificate(r, s.cfg); err != nil {
		return "", err
	}

	rawAssertion = strings.TrimSpace(rawAssertion)
	if rawAssertion == "" {
		return "", errors.New("missing SSO assertion token")
	}

	singleKey, keyRing, err := s.resolveSSOPublicKeyRing()
	if err != nil {
		return "", err
	}

	var claims SSOAssertionClaims
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{
			jwt.SigningMethodES256.Alg(),
			jwt.SigningMethodES384.Alg(),
			jwt.SigningMethodEdDSA.Alg(),
		}),
		jwt.WithIssuer(SSOAssertionIssuer),
		jwt.WithAudience(SSOAssertionAudience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(ssoClockSkewLeeway),
	)
	tok, err := parser.ParseWithClaims(rawAssertion, &claims, func(t *jwt.Token) (any, error) {
		var rawPub string
		kid, _ := t.Header["kid"].(string)
		kid = strings.TrimSpace(kid)

		if len(keyRing) > 0 {
			if kid != "" {
				if k, ok := keyRing[kid]; ok {
					rawPub = k
				} else if singleKey != "" {
					rawPub = singleKey
				} else {
					return nil, fmt.Errorf("unknown SSO signing key id %q", kid)
				}
			} else if singleKey != "" {
				rawPub = singleKey
			} else if len(keyRing) == 1 {
				for _, v := range keyRing {
					rawPub = v
				}
			} else {
				return nil, errors.New("SSO assertion missing kid header required for multi-key verification")
			}
		} else {
			rawPub = singleKey
		}

		pubKey, validAlgs, parseErr := parseSSOVerifierPublicKey(rawPub)
		if parseErr != nil {
			return nil, parseErr
		}
		algAllowed := false
		for _, a := range validAlgs {
			if t.Method.Alg() == a {
				algAllowed = true
				break
			}
		}
		if !algAllowed {
			return nil, fmt.Errorf("unexpected signing method %q for configured SSO public key", t.Method.Alg())
		}
		return pubKey, nil
	})
	if err != nil || tok == nil || !tok.Valid {
		if err != nil {
			return "", fmt.Errorf("invalid SSO assertion: %w", err)
		}
		return "", errors.New("invalid SSO assertion")
	}

	principal := strings.TrimSpace(claims.Subject)
	if principal == "" {
		return "", errors.New("SSO assertion missing subject principal")
	}
	if strings.TrimSpace(claims.ID) == "" {
		return "", errors.New("SSO assertion missing unique jti")
	}
	if claims.IssuedAt == nil || claims.ExpiresAt == nil {
		return "", errors.New("SSO assertion requires both iat and exp claims")
	}
	if claims.ExpiresAt.Time.Sub(claims.IssuedAt.Time) > maxSSOAssertionLifetime {
		return "", errors.New("SSO assertion lifetime exceeds maximum allowed window (120s)")
	}

	if !s.consumeSSOAssertionJTI(claims.ID, claims.ExpiresAt.Time) {
		return "", errors.New("SSO assertion replay detected (jti already consumed)")
	}

	return principal, nil
}

func (s *APIServer) consumeSSOAssertionJTI(jti string, expiresAt time.Time) bool {
	now := time.Now().UTC()
	s.tokenStateMu.Lock()
	if s.usedSSOJTIs == nil {
		s.usedSSOJTIs = make(map[string]time.Time)
	}
	for k, exp := range s.usedSSOJTIs {
		if now.After(exp.Add(ssoClockSkewLeeway)) {
			delete(s.usedSSOJTIs, k)
		}
	}
	if _, exists := s.usedSSOJTIs[jti]; exists {
		s.tokenStateMu.Unlock()
		return false
	}
	if len(s.usedSSOJTIs) >= maxTrackedReplayJTIs {
		s.tokenStateMu.Unlock()
		return false
	}
	s.usedSSOJTIs[jti] = expiresAt
	s.tokenStateMu.Unlock()

	if s.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := s.recordTokenStateDB(ctx, jti, tokenKindSSOJTI, expiresAt)
		cancel()
		if errors.Is(err, errTokenStateDuplicate) {
			return false
		}
	}
	return true
}

// SignSSOAssertion creates a signed ES256 or EdDSA assertion for FlowUI -> FlowAPI exchange (used by CLI/tests).
func SignSSOAssertion(privateKeyPEM, principal string, ttl time.Duration) (string, error) {
	return SignSSOAssertionWithKeyID(privateKeyPEM, "", principal, ttl)
}

// SignSSOAssertionWithKeyID creates a signed ES256 or EdDSA assertion with an optional JWS kid header.
func SignSSOAssertionWithKeyID(privateKeyPEM, keyID, principal string, ttl time.Duration) (string, error) {
	pemBytes := decodePEMOrBase64PEM(privateKeyPEM)
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return "", errors.New("invalid PEM private key")
	}

	var privKey any
	var err error
	if block.Type == "EC PRIVATE KEY" {
		privKey, err = x509.ParseECPrivateKey(block.Bytes)
	} else {
		privKey, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	}
	if err != nil {
		return "", fmt.Errorf("failed parsing SSO private key: %w", err)
	}

	jti, err := generateTokenJTI()
	if err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	now := time.Now().UTC()
	claims := SSOAssertionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    SSOAssertionIssuer,
			Audience:  jwt.ClaimStrings{SSOAssertionAudience},
			Subject:   strings.TrimSpace(principal),
			ID:        jti,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now.Add(-5 * time.Second)),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}

	var method jwt.SigningMethod
	switch k := privKey.(type) {
	case *ecdsa.PrivateKey:
		if k.Curve == elliptic.P384() {
			method = jwt.SigningMethodES384
		} else {
			method = jwt.SigningMethodES256
		}
	case ed25519.PrivateKey:
		method = jwt.SigningMethodEdDSA
	default:
		return "", fmt.Errorf("unsupported private key type %T", privKey)
	}

	tok := jwt.NewWithClaims(method, claims)
	if kid := strings.TrimSpace(keyID); kid != "" {
		tok.Header["kid"] = kid
	}
	return tok.SignedString(privKey)
}
