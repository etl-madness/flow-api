package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"
)

const (
	tokenKindJWTRevoke = "jwt_revoke"
	tokenKindSSOJTI    = "sso_jti"
)

var errTokenStateDuplicate = errors.New("token state jti already exists")

func isTokenStateDuplicateErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "primary key") ||
		strings.Contains(msg, "ora-00001")
}

func isTokenStateMissingTableErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") ||
		strings.Contains(msg, "invalid object name") ||
		strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "doesn't exist") ||
		strings.Contains(msg, "ora-00942")
}

func (s *APIServer) warnTokenStateTableMissing(err error) {
	s.tokenTableErr.Do(func() {
		log.Printf("[FlowAPI] WARNING: persistent token state table %q unavailable (%v); falling back to in-memory JWT revocation and SSO JTI tracking. Run FlowAPI -print-ddl <dialect> to create it.", TableTokenState, err)
	})
}

func (s *APIServer) recordTokenStateDB(ctx context.Context, jti, kind string, expiresAt time.Time) error {
	if s.db == nil || strings.TrimSpace(jti) == "" {
		return nil
	}
	tbl := resolveTableName(s.dialect, TableTokenState)
	now := time.Now().UTC()

	// Best-effort opportunistic cleanup of expired rows
	pruneQuery := buildSQL("DELETE FROM ", tbl, " WHERE expires_at < ", Placeholder(s.dialect, 1))
	_, _ = s.db.ExecContext(ctx, pruneQuery, now.Add(-ssoClockSkewLeeway))

	insQuery := buildSQL(
		"INSERT INTO ", tbl, " (jti, token_kind, expires_at, created_at) VALUES (",
		Placeholder(s.dialect, 1), ", ",
		Placeholder(s.dialect, 2), ", ",
		Placeholder(s.dialect, 3), ", ",
		Placeholder(s.dialect, 4), ")",
	)
	_, err := s.db.ExecContext(ctx, insQuery, jti, kind, expiresAt.UTC(), now)
	if err != nil {
		if isTokenStateDuplicateErr(err) {
			return errTokenStateDuplicate
		}
		if isTokenStateMissingTableErr(err) {
			s.warnTokenStateTableMissing(err)
			return nil
		}
		return err
	}
	return nil
}

func (s *APIServer) isTokenStatePresentDB(ctx context.Context, jti, kind string, now time.Time) (bool, time.Time) {
	if s.db == nil || strings.TrimSpace(jti) == "" {
		return false, time.Time{}
	}
	tbl := resolveTableName(s.dialect, TableTokenState)
	query := buildSQL(
		"SELECT expires_at FROM ", tbl,
		" WHERE jti = ", Placeholder(s.dialect, 1),
		" AND token_kind = ", Placeholder(s.dialect, 2),
		" AND expires_at >= ", Placeholder(s.dialect, 3),
	)
	var exp time.Time
	err := s.db.QueryRowContext(ctx, query, jti, kind, now.Add(-ssoClockSkewLeeway)).Scan(&exp)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, time.Time{}
		}
		if isTokenStateMissingTableErr(err) {
			s.warnTokenStateTableMissing(err)
			return false, time.Time{}
		}
		return false, time.Time{}
	}
	return true, exp
}
