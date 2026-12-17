package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/etl-madness/flowcore/flowcrypto"
)

var ErrArtifactNotFound = errors.New("artifact not found")
var ErrArtifactExists = errors.New("artifact already exists")

// ArtifactRecord represents a pipeline, options, or config XML document stored in the database.
type ArtifactRecord struct {
	ID              int64    `json:"id,omitempty"`
	Type            string   `json:"type"`
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	Groups          []string `json:"groups,omitempty"`
	Content         string   `json:"content,omitempty"`
	Encrypted       bool     `json:"encrypted"`
	Signed          bool     `json:"signed"`
	SignatureFormat string   `json:"signature_format,omitempty"`
}

func inspectArtifactSecurity(content string) (encrypted bool, signed bool, sigFormat string) {
	raw := []byte(strings.TrimSpace(content))
	if flowcrypto.IsSignedPayload(raw) {
		signed = true
		if fmtStr, _, inner, err := flowcrypto.ParseSignedPayload(raw); err == nil {
			sigFormat = fmtStr
			if flowcrypto.IsEncryptedPayload(inner) {
				encrypted = true
			}
		}
		return encrypted, signed, sigFormat
	}
	if flowcrypto.IsEncryptedPayload(raw) {
		encrypted = true
	}
	return encrypted, signed, sigFormat
}

// ResolveArtifactTarget maps an artifact type ("pipeline", "options", "config")
// to its adjustable table constant and XML content column name.
func ResolveArtifactTarget(artifactType string) (tableConst string, xmlColumn string, canonicalType string, err error) {
	switch strings.ToLower(strings.TrimSpace(artifactType)) {
	case "pipeline", "pipelines", "script", "scripts", "":
		return TablePipelineContent, "PipelineXML", "pipeline", nil
	case "options", "option":
		return TableOptionsContent, "OptionsXML", "options", nil
	case "config", "configs", "configuration":
		return TableConfigContent, "ConfigXML", "config", nil
	default:
		return "", "", "", fmt.Errorf("unsupported artifact type %q: expected pipeline, options, or config", artifactType)
	}
}

// DecodeUploadedBytes strips UTF-8 BOM and converts UTF-16LE/BE byte streams to UTF-8 string
// (matching db_importer/mssql_importer.go behavior).
func DecodeUploadedBytes(data []byte) string {
	if len(data) >= 3 && data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF {
		return string(data[3:])
	}
	if len(data) >= 2 {
		if data[0] == 0xFF && data[1] == 0xFE && len(data)%2 == 0 {
			codeUnits := make([]uint16, 0, len(data)/2-1)
			for i := 2; i+1 < len(data); i += 2 {
				codeUnits = append(codeUnits, uint16(data[i])|uint16(data[i+1])<<8)
			}
			return string(utf16.Decode(codeUnits))
		}
		if data[0] == 0xFE && data[1] == 0xFF && len(data)%2 == 0 {
			codeUnits := make([]uint16, 0, len(data)/2-1)
			for i := 2; i+1 < len(data); i += 2 {
				codeUnits = append(codeUnits, uint16(data[i+1])|uint16(data[i])<<8)
			}
			return string(utf16.Decode(codeUnits))
		}
	}
	return string(data)
}

func buildArtifactUpsertQuery(dialect, tableName, xmlColumn string) string {
	switch strings.ToLower(dialect) {
	case "sqlserver", "azuresql":
		return fmt.Sprintf(`
			MERGE INTO %s AS target
			USING (SELECT @p1 AS Name) AS source
			ON (target.Name = source.Name)
			WHEN MATCHED THEN
				UPDATE SET Description = @p2, %s = @p3
			WHEN NOT MATCHED THEN
				INSERT (Name, Description, %s) VALUES (@p1, @p2, @p3);
		`, tableName, xmlColumn, xmlColumn)
	case "postgres":
		return fmt.Sprintf(`
			INSERT INTO %s (Name, Description, %s) VALUES ($1, $2, $3)
			ON CONFLICT (Name) DO UPDATE SET Description = EXCLUDED.Description, %s = EXCLUDED.%s;
		`, tableName, xmlColumn, xmlColumn, xmlColumn)
	case "mysql":
		return fmt.Sprintf(`
			INSERT INTO %s (Name, Description, %s) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE Description = VALUES(Description), %s = VALUES(%s);
		`, tableName, xmlColumn, xmlColumn, xmlColumn)
	case "oracle":
		return fmt.Sprintf(`
			MERGE INTO %s target
			USING (SELECT :1 AS Name FROM DUAL) source
			ON (target.Name = source.Name)
			WHEN MATCHED THEN
				UPDATE SET target.Description = :2, target.%s = :3
			WHEN NOT MATCHED THEN
				INSERT (Name, Description, %s) VALUES (:1, :2, :3)
		`, tableName, xmlColumn, xmlColumn)
	case "sqlite", "sqlite3":
		fallthrough
	default:
		return fmt.Sprintf(`
			INSERT INTO %s (Name, Description, %s) VALUES (?, ?, ?)
			ON CONFLICT(Name) DO UPDATE SET Description = excluded.Description, %s = excluded.%s;
		`, tableName, xmlColumn, xmlColumn, xmlColumn)
	}
}

// UpsertArtifact inserts or updates an artifact record in the database across all supported dialects.
func (s *APIServer) UpsertArtifact(ctx context.Context, artifactType, name, desc, rawContent string, encrypt bool, secureKey string) (*ArtifactRecord, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("artifact name is required")
	}

	tableConst, xmlCol, canonicalType, err := ResolveArtifactTarget(artifactType)
	if err != nil {
		return nil, err
	}
	table := resolveTableName(s.dialect, tableConst)

	contentToStore := rawContent
	if encrypt && !flowcrypto.IsEncryptedPayload([]byte(rawContent)) {
		key := strings.TrimSpace(secureKey)
		if key == "" {
			key = s.cfg.DefaultSecureKey
		}
		if key == "" {
			return nil, fmt.Errorf("encryption requested, but no secure_key was provided and FLOW_SECURE_KEY is not configured")
		}
		armored, err := flowcrypto.EncryptArmored([]byte(rawContent), key)
		if err != nil {
			return nil, fmt.Errorf("failed encrypting artifact content: %w", err)
		}
		contentToStore = armored
	}

	query := buildArtifactUpsertQuery(s.dialect, table, xmlCol)
	if _, err := s.db.ExecContext(ctx, query, name, desc, contentToStore); err != nil {
		return nil, fmt.Errorf("failed upserting %s %q into %s: %w", canonicalType, name, table, err)
	}

	var id int64
	idQuery := buildSQL("SELECT ID FROM ", table, " WHERE Name = ", Placeholder(s.dialect, 1))
	_ = s.db.QueryRowContext(ctx, idQuery, name).Scan(&id)

	enc, signed, sigFmt := inspectArtifactSecurity(contentToStore)
	var groups []string
	if canonicalType == "pipeline" {
		if snap, snapErr := s.loadACLSnapshot(ctx); snapErr == nil {
			groups = snap.groupsForPipeline(name, nil)
		}
	}
	return &ArtifactRecord{
		ID:              id,
		Type:            canonicalType,
		Name:            name,
		Description:     desc,
		Groups:          groups,
		Content:         contentToStore,
		Encrypted:       enc,
		Signed:          signed,
		SignatureFormat: sigFmt,
	}, nil
}

// CreateArtifact inserts a new artifact and returns ErrArtifactExists if the name already exists.
func (s *APIServer) CreateArtifact(ctx context.Context, artifactType, name, desc, rawContent string, encrypt bool, secureKey string) (*ArtifactRecord, error) {
	existing, err := s.GetArtifact(ctx, artifactType, name, false, "")
	if err == nil && existing != nil {
		return nil, ErrArtifactExists
	}
	if err != nil && !errors.Is(err, ErrArtifactNotFound) {
		return nil, err
	}
	return s.UpsertArtifact(ctx, artifactType, name, desc, rawContent, encrypt, secureKey)
}

// UpdateArtifact updates an existing artifact and returns ErrArtifactNotFound if the name does not exist.
func (s *APIServer) UpdateArtifact(ctx context.Context, artifactType, name, desc, rawContent string, encrypt bool, secureKey string) (*ArtifactRecord, error) {
	existing, err := s.GetArtifact(ctx, artifactType, name, false, "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(desc) == "" {
		desc = existing.Description
	}
	return s.UpsertArtifact(ctx, artifactType, name, desc, rawContent, encrypt, secureKey)
}

// UpdateArtifactByID updates an existing artifact by its database table ID and returns ErrArtifactNotFound if the ID does not exist.
func (s *APIServer) UpdateArtifactByID(ctx context.Context, artifactType string, id int64, desc, rawContent string, encrypt bool, secureKey string) (*ArtifactRecord, error) {
	existing, err := s.GetArtifactByID(ctx, artifactType, id, false, "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(desc) == "" {
		desc = existing.Description
	}
	return s.UpsertArtifact(ctx, artifactType, existing.Name, desc, rawContent, encrypt, secureKey)
}

func (s *APIServer) finalizeArtifactRecord(rec *ArtifactRecord, table string, decrypt bool, secureKey string) (*ArtifactRecord, error) {
	enc, signed, sigFmt := inspectArtifactSecurity(rec.Content)
	rec.Encrypted = enc
	rec.Signed = signed
	rec.SignatureFormat = sigFmt

	if decrypt && flowcrypto.IsEncryptedPayload([]byte(rec.Content)) {
		key := strings.TrimSpace(secureKey)
		if key == "" {
			key = s.cfg.DefaultSecureKey
		}
		if key == "" {
			return nil, fmt.Errorf("artifact %q (id=%d) in %s is encrypted, but no secure_key was provided", rec.Name, rec.ID, table)
		}
		plain, err := flowcrypto.DecryptAuto([]byte(rec.Content), key, true)
		if err != nil {
			return nil, fmt.Errorf("failed decrypting artifact %q (id=%d): %w", rec.Name, rec.ID, err)
		}
		rec.Content = string(plain)
		encAfter, signedAfter, sigFmtAfter := inspectArtifactSecurity(rec.Content)
		rec.Encrypted = enc || encAfter
		rec.Signed = signed || signedAfter
		if sigFmtAfter != "" {
			rec.SignatureFormat = sigFmtAfter
		}
	}

	return rec, nil
}

// GetArtifact fetches a single artifact by name, optionally decrypting its content if encrypted.
func (s *APIServer) GetArtifact(ctx context.Context, artifactType, name string, decrypt bool, secureKey string) (*ArtifactRecord, error) {
	name = strings.TrimSpace(name)
	tableConst, xmlCol, canonicalType, err := ResolveArtifactTarget(artifactType)
	if err != nil {
		return nil, err
	}
	table := resolveTableName(s.dialect, tableConst)
	ph := Placeholder(s.dialect, 1)

	query := buildSQL("SELECT ID, Name, COALESCE(Description, ''), COALESCE(", xmlCol, ", '') FROM ", table, " WHERE Name = ", ph)
	var rec ArtifactRecord
	rec.Type = canonicalType

	err = s.db.QueryRowContext(ctx, query, name).Scan(&rec.ID, &rec.Name, &rec.Description, &rec.Content)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrArtifactNotFound
		}
		return nil, fmt.Errorf("failed querying %s for %q: %w", table, name, err)
	}

	if rec.Type == "pipeline" {
		if snap, err := s.loadACLSnapshot(ctx); err == nil {
			rec.Groups = snap.groupsForPipeline(rec.Name, nil)
		}
	}

	return s.finalizeArtifactRecord(&rec, table, decrypt, secureKey)
}

// GetArtifactByID fetches a single artifact by its database table ID primary key, optionally decrypting its content if encrypted.
func (s *APIServer) GetArtifactByID(ctx context.Context, artifactType string, id int64, decrypt bool, secureKey string) (*ArtifactRecord, error) {
	if id <= 0 {
		return nil, fmt.Errorf("invalid artifact ID %d: must be a positive integer", id)
	}
	tableConst, xmlCol, canonicalType, err := ResolveArtifactTarget(artifactType)
	if err != nil {
		return nil, err
	}
	table := resolveTableName(s.dialect, tableConst)
	ph := Placeholder(s.dialect, 1)

	query := buildSQL("SELECT ID, Name, COALESCE(Description, ''), COALESCE(", xmlCol, ", '') FROM ", table, " WHERE ID = ", ph)
	var rec ArtifactRecord
	rec.Type = canonicalType

	err = s.db.QueryRowContext(ctx, query, id).Scan(&rec.ID, &rec.Name, &rec.Description, &rec.Content)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrArtifactNotFound
		}
		return nil, fmt.Errorf("failed querying %s for ID %d: %w", table, id, err)
	}

	if rec.Type == "pipeline" {
		if snap, err := s.loadACLSnapshot(ctx); err == nil {
			rec.Groups = snap.groupsForPipeline(rec.Name, nil)
		}
	}

	return s.finalizeArtifactRecord(&rec, table, decrypt, secureKey)
}

// ListArtifacts returns all artifacts of the given type from the database.
func (s *APIServer) ListArtifacts(ctx context.Context, artifactType string, includeContent bool) ([]ArtifactRecord, error) {
	tableConst, xmlCol, canonicalType, err := ResolveArtifactTarget(artifactType)
	if err != nil {
		return nil, err
	}
	table := resolveTableName(s.dialect, tableConst)

	query := buildSQL("SELECT ID, Name, COALESCE(Description, ''), COALESCE(", xmlCol, ", '') FROM ", table, " ORDER BY Name ASC")
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed listing %s from %s: %w", canonicalType, table, err)
	}
	defer rows.Close()

	var items []ArtifactRecord
	for rows.Next() {
		var rec ArtifactRecord
		rec.Type = canonicalType
		var content string
		if err := rows.Scan(&rec.ID, &rec.Name, &rec.Description, &content); err != nil {
			return nil, err
		}
		rec.Encrypted, rec.Signed, rec.SignatureFormat = inspectArtifactSecurity(content)
		if includeContent {
			rec.Content = content
		}
		items = append(items, rec)
	}
	if items == nil {
		items = []ArtifactRecord{}
	}
	return items, rows.Err()
}

// DeleteArtifact deletes an artifact by name and returns ErrArtifactNotFound if no row was deleted.
func (s *APIServer) DeleteArtifact(ctx context.Context, artifactType, name string) error {
	name = strings.TrimSpace(name)
	tableConst, _, canonicalType, err := ResolveArtifactTarget(artifactType)
	if err != nil {
		return err
	}
	table := resolveTableName(s.dialect, tableConst)
	ph := Placeholder(s.dialect, 1)

	query := buildSQL("DELETE FROM ", table, " WHERE Name = ", ph)
	res, err := s.db.ExecContext(ctx, query, name)
	if err != nil {
		return fmt.Errorf("failed deleting %q from %s: %w", name, table, err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return ErrArtifactNotFound
	}
	if canonicalType == "pipeline" {
		s.CleanupPipelineReferences(ctx, name)
	}
	return nil
}

// DeleteArtifactByID deletes an artifact by its database table ID and returns ErrArtifactNotFound if no row was deleted.
func (s *APIServer) DeleteArtifactByID(ctx context.Context, artifactType string, id int64) error {
	if id <= 0 {
		return fmt.Errorf("invalid artifact ID %d: must be a positive integer", id)
	}
	tableConst, _, canonicalType, err := ResolveArtifactTarget(artifactType)
	if err != nil {
		return err
	}
	var existingName string
	if canonicalType == "pipeline" {
		if existing, getErr := s.GetArtifactByID(ctx, artifactType, id, false, ""); getErr == nil && existing != nil {
			existingName = existing.Name
		}
	}
	table := resolveTableName(s.dialect, tableConst)
	ph := Placeholder(s.dialect, 1)

	query := buildSQL("DELETE FROM ", table, " WHERE ID = ", ph)
	res, err := s.db.ExecContext(ctx, query, id)
	if err != nil {
		return fmt.Errorf("failed deleting ID %d from %s: %w", id, table, err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return ErrArtifactNotFound
	}
	if canonicalType == "pipeline" && existingName != "" {
		s.CleanupPipelineReferences(ctx, existingName)
	}
	return nil
}

// UpsertAPIUser creates or updates a BasicAuth user in TableAPIUsers (requires "all" permission when called via API).
func (s *APIServer) UpsertAPIUser(ctx context.Context, username, rawPassword, permission, description string, isActive bool) (*APIUser, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, fmt.Errorf("username is required")
	}
	if err := ValidatePermissionString(permission); err != nil {
		return nil, err
	}

	var passwordHash string
	trimmedPass := strings.TrimSpace(rawPassword)
	if trimmedPass == "" || strings.EqualFold(trimmedPass, "WINDOWS") {
		passwordHash = "WINDOWS"
	} else if strings.HasPrefix(rawPassword, "$2a$") || strings.HasPrefix(rawPassword, "$2b$") || strings.HasPrefix(strings.ToLower(rawPassword), "sha256:") {
		passwordHash = rawPassword
	} else {
		var err error
		passwordHash, err = HashPasswordBcrypt(rawPassword)
		if err != nil {
			return nil, fmt.Errorf("failed hashing password: %w", err)
		}
	}

	table := resolveTableName(s.dialect, TableAPIUsers)
	activeInt := 0
	if isActive {
		activeInt = 1
	}

	// Delete + Insert within a transaction or dialect upsert for portable user management
	delQuery := buildSQL("DELETE FROM ", table, " WHERE username = ", Placeholder(s.dialect, 1))
	_, _ = s.db.ExecContext(ctx, delQuery, username)

	insQuery := BuildInsertQuery(s.dialect, TableAPIUsers, []string{"username", "password_hash", "permission", "is_active", "description"})
	if _, err := s.db.ExecContext(ctx, insQuery, username, passwordHash, permission, activeInt, description); err != nil {
		return nil, fmt.Errorf("failed saving user %q in %s: %w", username, table, err)
	}

	return &APIUser{
		Username:    username,
		Permission:  permission,
		IsActive:    isActive,
		Description: description,
	}, nil
}

// ListAPIUsers lists all users in TableAPIUsers (PasswordHash has json:"-" so it is never serialized to JSON).
func (s *APIServer) ListAPIUsers(ctx context.Context) ([]APIUser, error) {
	table := resolveTableName(s.dialect, TableAPIUsers)
	query := buildSQL("SELECT username, COALESCE(password_hash, ''), permission, is_active, COALESCE(description, '') FROM ", table, " ORDER BY username ASC")
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []APIUser
	for rows.Next() {
		var u APIUser
		var activeRaw any
		if err := rows.Scan(&u.Username, &u.PasswordHash, &u.Permission, &activeRaw, &u.Description); err != nil {
			return nil, err
		}
		u.IsActive = parseDBBool(activeRaw)
		users = append(users, u)
	}
	if users == nil {
		users = []APIUser{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	memTable := resolveTableName(s.dialect, TableAPIUserGroups)
	mRows, mErr := s.db.QueryContext(ctx, buildSQL("SELECT group_name, username FROM ", memTable, " ORDER BY group_name ASC"))
	if mErr == nil {
		defer mRows.Close()
		groupsByUserLower := make(map[string][]string)
		for mRows.Next() {
			var gName, uName string
			if err := mRows.Scan(&gName, &uName); err == nil {
				key := strings.ToLower(strings.TrimSpace(uName))
				groupsByUserLower[key] = append(groupsByUserLower[key], gName)
			}
		}
		for i := range users {
			if grps, ok := groupsByUserLower[strings.ToLower(strings.TrimSpace(users[i].Username))]; ok {
				users[i].Groups = grps
			}
		}
	}
	return users, nil
}

// DeleteAPIUser deletes a user from TableAPIUsers and cleans up group/ACL references.
func (s *APIServer) DeleteAPIUser(ctx context.Context, username string) error {
	trimmed := strings.TrimSpace(username)
	table := resolveTableName(s.dialect, TableAPIUsers)
	query := buildSQL("DELETE FROM ", table, " WHERE username = ", Placeholder(s.dialect, 1))
	res, err := s.db.ExecContext(ctx, query, trimmed)
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		return ErrArtifactNotFound
	}
	s.CleanupUserReferences(ctx, trimmed)
	return nil
}
