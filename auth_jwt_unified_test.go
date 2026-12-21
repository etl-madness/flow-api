package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func TestUnifiedJWTKeyRingAndAudience(t *testing.T) {
	t.Setenv("FLOW_JWT_SIGNING_KEYS", `{"k1":"secret-one-32-bytes-long-value!","k2":"secret-two-32-bytes-long-value!"}`)
	t.Setenv("FLOW_JWT_KEY_ID", "k2")

	srv := &APIServer{cfg: &ServerConfig{}}
	tok, _, err := srv.IssueSessionToken("alice", AuthSourceLocal, []string{"CORP\\Admins"})
	if err != nil {
		t.Fatalf("IssueSessionToken failed: %v", err)
	}

	parsed, _, err := jwt.NewParser().ParseUnverified(tok, &SessionClaims{})
	if err != nil {
		t.Fatalf("ParseUnverified failed: %v", err)
	}
	if kid, _ := parsed.Header["kid"].(string); kid != "k2" {
		t.Fatalf("expected kid k2, got %q", kid)
	}

	claims, err := srv.VerifySessionToken(tok)
	if err != nil {
		t.Fatalf("VerifySessionToken failed: %v", err)
	}
	if claims.Subject != "alice" || claims.Issuer != TokenIssuerAPI {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	hasAPI, hasInsights := false, false
	for _, aud := range claims.Audience {
		if aud == TokenAudienceAPI {
			hasAPI = true
		}
		if aud == TokenAudienceInsights {
			hasInsights = true
		}
	}
	if !hasAPI || !hasInsights {
		t.Fatalf("expected audiences %q and %q, got %v", TokenAudienceAPI, TokenAudienceInsights, claims.Audience)
	}

	// Verify key rotation: switch active kid to k1 while k2 remains in ring
	t.Setenv("FLOW_JWT_KEY_ID", "k1")
	if _, err := srv.VerifySessionToken(tok); err != nil {
		t.Fatalf("expected token signed with k2 to verify after rotating active kid to k1: %v", err)
	}
}

func TestHandleAuthRefresh(t *testing.T) {
	apiSrv, _, _ := setupTestServer(t)
	apiSrv.cfg.JWTSecret = "shared-test-signing-key-32-bytes!"

	// Seed active local user
	if _, err := apiSrv.UpsertAPIUser(context.Background(), "admin", "secret", PermAll, "test admin", true); err != nil {
		t.Fatalf("UpsertAPIUser failed: %v", err)
	}
	tok, _, err := apiSrv.IssueSessionToken("admin", AuthSourceLocal, nil)
	if err != nil {
		t.Fatalf("IssueSessionToken failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	apiSrv.handleAuthRefresh(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from refresh, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp authTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode refresh response failed: %v", err)
	}
	if resp.Token == "" || resp.Token == tok {
		t.Fatalf("expected a new refreshed token")
	}
	if resp.AuthenticatedAs != "admin" {
		t.Fatalf("expected authenticated_as=admin, got %q", resp.AuthenticatedAs)
	}

	// Revoke token and confirm refresh is rejected
	claims, err := apiSrv.VerifySessionToken(resp.Token)
	if err != nil {
		t.Fatalf("verify refreshed token failed: %v", err)
	}
	apiSrv.RevokeSessionToken(claims.ID, claims.ExpiresAt.Time)

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req2.Header.Set("Authorization", "Bearer "+resp.Token)
	rec2 := httptest.NewRecorder()
	apiSrv.handleAuthRefresh(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked token refresh, got %d", rec2.Code)
	}
}
