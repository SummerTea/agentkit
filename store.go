package agentkit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StoredAttachment holds lightweight metadata and a storage reference for a message attachment.
// Raw binary or base64 media payloads are never stored in SessionStore.
type StoredAttachment struct {
	ID         string `json:"id,omitempty"`
	Path       string `json:"path"`
	Name       string `json:"name,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	Kind       string `json:"kind,omitempty"` // "image" | "audio" | "file"
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Transcript string `json:"transcript,omitempty"`
}

// StoredMessage represents a single persisted conversation message.
type StoredMessage struct {
	ID          string             `json:"id"`
	Seq         int                `json:"seq,omitempty"`
	Role        string             `json:"role"`
	Content     string             `json:"content"`
	Reasoning   string             `json:"reasoning,omitempty"`
	Attachments []StoredAttachment `json:"attachments,omitempty"`
	ToolCallID  string             `json:"toolCallId,omitempty"`
	ToolName    string             `json:"toolName,omitempty"`
	ToolArgs    string             `json:"toolArgs,omitempty"`
	CreatedAt   time.Time          `json:"createdAt"`
}

func cloneStoredMessage(msg StoredMessage) StoredMessage {
	if len(msg.Attachments) > 0 {
		msg.Attachments = append([]StoredAttachment(nil), msg.Attachments...)
	}
	return msg
}

func marshalStoredAttachments(atts []StoredAttachment) (string, error) {
	if len(atts) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(atts)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func unmarshalStoredAttachments(raw string) ([]StoredAttachment, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return nil, nil
	}
	var atts []StoredAttachment
	if err := json.Unmarshal([]byte(trimmed), &atts); err != nil {
		return nil, err
	}
	return atts, nil
}

// Session represents a persisted conversation thread belonging to an Actor.
type Session struct {
	ID          string          `json:"id"`
	ActorID     string          `json:"actorId"`
	Title       string          `json:"title,omitempty"`
	Model       string          `json:"model,omitempty"`
	TotalTokens int             `json:"totalTokens,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	Messages    []StoredMessage `json:"messages,omitempty"`
}

func deriveSessionTitle(msgs []StoredMessage) string {
	for _, m := range msgs {
		if strings.EqualFold(m.Role, "user") {
			content := strings.TrimSpace(m.Content)
			if idx := strings.LastIndex(content, "\n\n[附件: "); idx > 0 && strings.HasSuffix(content, "]") {
				content = strings.TrimSpace(content[:idx])
			}
			if title := truncateTitle(content); title != "" {
				return title
			}
			if len(m.Attachments) > 0 {
				att := m.Attachments[0]
				if title := truncateTitle(att.Transcript); title != "" {
					return title
				}
				label := strings.TrimSpace(att.Name)
				if label == "" && att.Path != "" {
					label = path.Base(att.Path)
				}
				prefix := "[附件] "
				switch strings.ToLower(strings.TrimSpace(att.Kind)) {
				case "image":
					prefix = "[图片] "
				case "audio":
					prefix = "[音频] "
				}
				if title := truncateTitle(prefix + label); title != "" {
					return title
				}
			}
		}
	}
	return ""
}

func truncateTitle(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", " "))
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) > 42 {
		return string(runes[:42]) + "…"
	}
	return s
}

// SessionStore persists conversation sessions and messages.
type SessionStore interface {
	GetSession(ctx context.Context, sessionID string) (*Session, bool, error)
	AppendMessages(ctx context.Context, sessionID, actorID string, msgs ...StoredMessage) error
	ReplaceMessages(ctx context.Context, sessionID, actorID string, msgs ...StoredMessage) error
	ListSessions(ctx context.Context, actorID string) ([]*Session, error)
	DeleteSession(ctx context.Context, sessionID, actorID string) error
	Close() error
}

// CheckpointStore persists interrupt/resume state for HITL approval and interactive forms.
type CheckpointStore interface {
	Get(ctx context.Context, checkpointID string) ([]byte, bool, error)
	Set(ctx context.Context, checkpointID string, data []byte) error
}

// CheckpointCleaner is an optional interface implemented by MemoryStore and SQLStore
// so resolved or expired HITL checkpoints can be deleted without leaking storage.
type CheckpointCleaner interface {
	Delete(ctx context.Context, checkpointID string) error
	PruneCheckpoints(ctx context.Context, olderThan time.Time) (int64, error)
}

// AuditQuery filters audit log entries when querying AuditStore.
type AuditQuery struct {
	ActorID   string
	SessionID string
	Action    string
	Limit     int
	Offset    int
}

// AuditStore persists and queries structured audit events.
type AuditStore interface {
	AppendAudit(ctx context.Context, event AuditEvent) error
	ListAudits(ctx context.Context, query AuditQuery) ([]AuditEvent, error)
}

type sessionMetaStore interface {
	UpdateSessionMeta(ctx context.Context, sessionID, actorID, model string, totalTokens int) error
}

const maxMemoryAuditEntries = 2000

// MemoryStore is a concurrency-safe in-memory implementation of SessionStore,
// CheckpointStore, and AuditStore.
type MemoryStore struct {
	mu              sync.RWMutex
	sessions        map[string]*Session
	checkpoints     map[string][]byte
	checkpointTimes map[string]time.Time
	audits          []AuditEvent
}

// NewMemoryStore creates an isolated in-memory store instance.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions:        make(map[string]*Session),
		checkpoints:     make(map[string][]byte),
		checkpointTimes: make(map[string]time.Time),
	}
}

func (m *MemoryStore) GetSession(_ context.Context, sessionID string) (*Session, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return nil, false, nil
	}
	cp := *s
	if cp.Title == "" {
		cp.Title = deriveSessionTitle(s.Messages)
	}
	cp.Messages = make([]StoredMessage, len(s.Messages))
	for i, msg := range s.Messages {
		cp.Messages[i] = cloneStoredMessage(msg)
	}
	return &cp, true, nil
}

func (m *MemoryStore) AppendMessages(_ context.Context, sessionID, actorID string, msgs ...StoredMessage) error {
	if sessionID == "" {
		return errors.New("agentkit: sessionID is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	s, ok := m.sessions[sessionID]
	if ok && actorID != "" && s.ActorID != actorID {
		return ErrForbidden
	}
	if !ok {
		s = &Session{
			ID:        sessionID,
			ActorID:   actorID,
			CreatedAt: now,
			UpdatedAt: now,
		}
		m.sessions[sessionID] = s
	}
	maxSeq := 0
	for _, existing := range s.Messages {
		if existing.Seq > maxSeq {
			maxSeq = existing.Seq
		}
	}
	if maxSeq == 0 {
		maxSeq = len(s.Messages)
	}
	for i, msg := range msgs {
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = now
		}
		if msg.Seq <= 0 {
			msg.Seq = maxSeq + i + 1
		}
		s.Messages = append(s.Messages, cloneStoredMessage(msg))
	}
	if s.Title == "" {
		s.Title = deriveSessionTitle(s.Messages)
	}
	s.UpdatedAt = now
	return nil
}

func (m *MemoryStore) ReplaceMessages(_ context.Context, sessionID, actorID string, msgs ...StoredMessage) error {
	if sessionID == "" {
		return errors.New("agentkit: sessionID is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	s, ok := m.sessions[sessionID]
	if ok && actorID != "" && s.ActorID != actorID {
		return ErrForbidden
	}
	if !ok {
		s = &Session{
			ID:        sessionID,
			ActorID:   actorID,
			CreatedAt: now,
		}
		m.sessions[sessionID] = s
	}
	replaced := make([]StoredMessage, len(msgs))
	for i, msg := range msgs {
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = now
		}
		if msg.Seq <= 0 {
			msg.Seq = i + 1
		}
		replaced[i] = cloneStoredMessage(msg)
	}
	s.Messages = replaced
	if s.Title == "" {
		s.Title = deriveSessionTitle(s.Messages)
	}
	s.UpdatedAt = now
	return nil
}

func (m *MemoryStore) UpdateSessionMeta(_ context.Context, sessionID, actorID, model string, totalTokens int) error {
	if sessionID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return nil
	}
	if actorID != "" && s.ActorID != "" && s.ActorID != actorID {
		return ErrForbidden
	}
	if model != "" {
		s.Model = model
	}
	if totalTokens > 0 {
		s.TotalTokens = totalTokens
	}
	s.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *MemoryStore) ListSessions(_ context.Context, actorID string) ([]*Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*Session, 0)
	for _, s := range m.sessions {
		if actorID != "" && s.ActorID != actorID {
			continue
		}
		cp := *s
		if cp.Title == "" {
			cp.Title = deriveSessionTitle(s.Messages)
		}
		cp.Messages = nil // summary list omits full history
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func (m *MemoryStore) DeleteSession(_ context.Context, sessionID, actorID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return nil
	}
	if actorID != "" && s.ActorID != actorID {
		return ErrForbidden
	}
	delete(m.sessions, sessionID)
	return nil
}

func (m *MemoryStore) Close() error { return nil }

func (m *MemoryStore) Get(_ context.Context, checkpointID string) ([]byte, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	b, ok := m.checkpoints[checkpointID]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), b...), true, nil
}

func (m *MemoryStore) Set(_ context.Context, checkpointID string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(data) == 0 {
		delete(m.checkpoints, checkpointID)
		delete(m.checkpointTimes, checkpointID)
		return nil
	}
	m.checkpoints[checkpointID] = append([]byte(nil), data...)
	m.checkpointTimes[checkpointID] = time.Now().UTC()
	return nil
}

func (m *MemoryStore) Delete(_ context.Context, checkpointID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.checkpoints, checkpointID)
	delete(m.checkpointTimes, checkpointID)
	return nil
}

func (m *MemoryStore) PruneCheckpoints(_ context.Context, olderThan time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var removed int64
	for id, ts := range m.checkpointTimes {
		if ts.Before(olderThan) {
			delete(m.checkpoints, id)
			delete(m.checkpointTimes, id)
			removed++
		}
	}
	return removed, nil
}

func (m *MemoryStore) AppendAudit(_ context.Context, event AuditEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if event.ID == "" {
		event.ID = nextAuditID()
	}
	if event.DurationMs == 0 && event.Duration > 0 {
		event.DurationMs = event.Duration.Milliseconds()
	}
	m.audits = append(m.audits, event)
	if len(m.audits) > maxMemoryAuditEntries {
		drop := len(m.audits) - maxMemoryAuditEntries
		m.audits = append([]AuditEvent(nil), m.audits[drop:]...)
	}
	return nil
}

func (m *MemoryStore) ListAudits(_ context.Context, query AuditQuery) ([]AuditEvent, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}

	var matched []AuditEvent
	for i := len(m.audits) - 1; i >= 0; i-- {
		ev := m.audits[i]
		if query.ActorID != "" && ev.Actor.ID != query.ActorID {
			continue
		}
		if query.SessionID != "" && ev.SessionID != query.SessionID {
			continue
		}
		if query.Action != "" && ev.Action != query.Action {
			continue
		}
		matched = append(matched, ev)
	}
	if offset >= len(matched) {
		return []AuditEvent{}, nil
	}
	end := offset + limit
	if end > len(matched) {
		end = len(matched)
	}
	out := make([]AuditEvent, end-offset)
	copy(out, matched[offset:end])
	return out, nil
}

// SQLDialect identifies the SQL placeholder and DDL dialect for SQLStore.
type SQLDialect string

const (
	// DialectSQLite uses `?` placeholders, BLOB, and TIMESTAMP.
	DialectSQLite SQLDialect = "sqlite"
	// DialectPostgres uses `$1, $2, ...` placeholders, BYTEA, and TIMESTAMPTZ.
	DialectPostgres SQLDialect = "postgres"
)

func inferDialect(driver string) SQLDialect {
	d := strings.ToLower(strings.TrimSpace(driver))
	switch {
	case d == "postgres" || d == "pq" || strings.Contains(d, "postgres") || strings.Contains(d, "pgx"):
		return DialectPostgres
	case d == "sqlite" || d == "sqlite3" || strings.Contains(d, "sqlite"):
		return DialectSQLite
	default:
		return ""
	}
}

// SQLStore implements SessionStore, CheckpointStore, and AuditStore backed by a standard *sql.DB.
// Supports PostgreSQL and SQLite without pulling any driver or ORM dependency into agentkit.
type SQLStore struct {
	db          *sql.DB
	dialect     SQLDialect
	tablePrefix string
}

// NewSQLStore constructs a SQLStore for DialectPostgres or DialectSQLite
// (defaulting to DialectSQLite when dialect is empty) with default tablePrefix "agentkit_".
func NewSQLStore(db *sql.DB, dialect SQLDialect, tablePrefix string) (*SQLStore, error) {
	if db == nil {
		return nil, errors.New("agentkit: *sql.DB is required")
	}
	if dialect == "" {
		dialect = DialectSQLite
	}
	switch dialect {
	case DialectSQLite, DialectPostgres:
	default:
		return nil, fmt.Errorf("agentkit: unsupported SQL dialect %q (supported: postgres, sqlite)", dialect)
	}
	if tablePrefix == "" {
		tablePrefix = "agentkit_"
	}
	return &SQLStore{db: db, dialect: dialect, tablePrefix: tablePrefix}, nil
}

// Dialect returns the configured SQLDialect.
func (s *SQLStore) Dialect() SQLDialect { return s.dialect }

func (s *SQLStore) rebind(query string) string {
	if s.dialect != DialectPostgres {
		return query
	}
	var sb strings.Builder
	sb.Grow(len(query) + 16)
	argIdx := 1
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(argIdx))
			argIdx++
		} else {
			sb.WriteByte(query[i])
		}
	}
	return sb.String()
}

// InitSchema creates sessions, messages, checkpoints, audit_logs tables and indexes if missing.
func (s *SQLStore) InitSchema(ctx context.Context) error {
	tsType := "TIMESTAMP"
	blobType := "BLOB"
	if s.dialect == DialectPostgres {
		tsType = "TIMESTAMPTZ"
		blobType = "BYTEA"
	}

	tableDDL := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %ssessions (
			id VARCHAR(128) PRIMARY KEY,
			actor_id VARCHAR(128) NOT NULL,
			title VARCHAR(256) NOT NULL DEFAULT '',
			model VARCHAR(128) NOT NULL DEFAULT '',
			total_tokens INTEGER NOT NULL DEFAULT 0,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, s.tablePrefix, tsType, tsType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %smessages (
			id VARCHAR(128) PRIMARY KEY,
			session_id VARCHAR(128) NOT NULL,
			seq INTEGER NOT NULL DEFAULT 0,
			role VARCHAR(32) NOT NULL,
			content TEXT NOT NULL,
			reasoning TEXT NOT NULL DEFAULT '',
			attachments_json TEXT NOT NULL DEFAULT '',
			tool_call_id VARCHAR(128) NOT NULL DEFAULT '',
			tool_name VARCHAR(128) NOT NULL DEFAULT '',
			tool_args TEXT NOT NULL DEFAULT '',
			created_at %s NOT NULL
		)`, s.tablePrefix, tsType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %scheckpoints (
			id VARCHAR(128) PRIMARY KEY,
			data %s NOT NULL,
			updated_at %s NOT NULL
		)`, s.tablePrefix, blobType, tsType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %saudit_logs (
			id VARCHAR(128) PRIMARY KEY,
			session_id VARCHAR(128) NOT NULL DEFAULT '',
			run_id VARCHAR(128) NOT NULL DEFAULT '',
			actor_id VARCHAR(128) NOT NULL DEFAULT '',
			actor_name VARCHAR(128) NOT NULL DEFAULT '',
			actor_roles TEXT NOT NULL DEFAULT '',
			action VARCHAR(64) NOT NULL,
			tool_name VARCHAR(128) NOT NULL DEFAULT '',
			tool_args TEXT NOT NULL DEFAULT '',
			model VARCHAR(128) NOT NULL DEFAULT '',
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			status VARCHAR(32) NOT NULL,
			duration_ms BIGINT NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			created_at %s NOT NULL
		)`, s.tablePrefix, tsType),
	}
	for _, stmt := range tableDDL {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}

	indexDDL := []string{
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%ssessions_actor_updated ON %ssessions (actor_id, updated_at)`, s.tablePrefix, s.tablePrefix),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%smessages_session_seq ON %smessages (session_id, seq, created_at)`, s.tablePrefix, s.tablePrefix),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%scheckpoints_updated ON %scheckpoints (updated_at)`, s.tablePrefix, s.tablePrefix),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%saudit_logs_created ON %saudit_logs (created_at)`, s.tablePrefix, s.tablePrefix),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%saudit_logs_actor_created ON %saudit_logs (actor_id, created_at)`, s.tablePrefix, s.tablePrefix),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%saudit_logs_session ON %saudit_logs (session_id, created_at)`, s.tablePrefix, s.tablePrefix),
	}
	for _, stmt := range indexDDL {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return s.ensureMessagesAttachmentsColumn(ctx)
}

func (s *SQLStore) ensureMessagesAttachmentsColumn(ctx context.Context) error {
	table := s.tablePrefix + "messages"
	if s.dialect == DialectPostgres {
		_, err := s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS attachments_json TEXT NOT NULL DEFAULT ''`, table))
		return err
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	hasCol := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if strings.EqualFold(name, "attachments_json") {
			hasCol = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if hasCol {
		return nil
	}
	_, err = s.db.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN attachments_json TEXT NOT NULL DEFAULT ''`, table))
	return err
}

func (s *SQLStore) GetSession(ctx context.Context, sessionID string) (*Session, bool, error) {
	var sess Session
	err := s.db.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT id, actor_id, title, model, total_tokens, created_at, updated_at FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&sess.ID, &sess.ActorID, &sess.Title, &sess.Model, &sess.TotalTokens, &sess.CreatedAt, &sess.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	rows, err := s.db.QueryContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT id, seq, role, content, reasoning, attachments_json, tool_call_id, tool_name, tool_args, created_at FROM %smessages WHERE session_id = ? ORDER BY seq ASC, created_at ASC`, s.tablePrefix)),
		sessionID,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	for rows.Next() {
		var msg StoredMessage
		var attJSON sql.NullString
		if err := rows.Scan(&msg.ID, &msg.Seq, &msg.Role, &msg.Content, &msg.Reasoning, &attJSON, &msg.ToolCallID, &msg.ToolName, &msg.ToolArgs, &msg.CreatedAt); err != nil {
			return nil, false, err
		}
		atts, err := unmarshalStoredAttachments(attJSON.String)
		if err != nil {
			return nil, false, fmt.Errorf("agentkit: decode message attachments: %w", err)
		}
		msg.Attachments = atts
		sess.Messages = append(sess.Messages, msg)
	}
	if sess.Title == "" {
		sess.Title = deriveSessionTitle(sess.Messages)
	}
	return &sess, true, rows.Err()
}

func (s *SQLStore) AppendMessages(ctx context.Context, sessionID, actorID string, msgs ...StoredMessage) error {
	if sessionID == "" {
		return errors.New("agentkit: sessionID is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	derivedTitle := deriveSessionTitle(msgs)

	var owner, existingTitle string
	err = tx.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT actor_id, title FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&owner, &existingTitle)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`INSERT INTO %ssessions (id, actor_id, title, model, total_tokens, created_at, updated_at) VALUES (?, ?, ?, '', 0, ?, ?)`, s.tablePrefix)),
			sessionID, actorID, derivedTitle, now, now,
		); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		if actorID != "" && owner != actorID {
			return ErrForbidden
		}
		newTitle := existingTitle
		if newTitle == "" {
			newTitle = derivedTitle
		}
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`UPDATE %ssessions SET title = ?, updated_at = ? WHERE id = ?`, s.tablePrefix)),
			newTitle, now, sessionID,
		); err != nil {
			return err
		}
	}

	var maxSeq int
	if err := tx.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT COALESCE(MAX(seq), 0) FROM %smessages WHERE session_id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&maxSeq); err != nil {
		return err
	}

	insertMsg := s.rebind(fmt.Sprintf(`INSERT INTO %smessages (id, session_id, seq, role, content, reasoning, attachments_json, tool_call_id, tool_name, tool_args, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.tablePrefix))
	for i, msg := range msgs {
		id := msg.ID
		if id == "" {
			id = fmt.Sprintf("%s-%d-%d", sessionID, now.UnixNano(), i)
		}
		seq := msg.Seq
		if seq <= 0 {
			seq = maxSeq + i + 1
		}
		ts := msg.CreatedAt
		if ts.IsZero() {
			ts = now
		}
		attJSON, err := marshalStoredAttachments(msg.Attachments)
		if err != nil {
			return fmt.Errorf("agentkit: encode message attachments: %w", err)
		}
		if _, err := tx.ExecContext(ctx, insertMsg, id, sessionID, seq, msg.Role, msg.Content, msg.Reasoning, attJSON, msg.ToolCallID, msg.ToolName, msg.ToolArgs, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLStore) ReplaceMessages(ctx context.Context, sessionID, actorID string, msgs ...StoredMessage) error {
	if sessionID == "" {
		return errors.New("agentkit: sessionID is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	var owner, existingTitle string
	err = tx.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT actor_id, title FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&owner, &existingTitle)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`INSERT INTO %ssessions (id, actor_id, title, model, total_tokens, created_at, updated_at) VALUES (?, ?, ?, '', 0, ?, ?)`, s.tablePrefix)),
			sessionID, actorID, deriveSessionTitle(msgs), now, now,
		); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		if actorID != "" && owner != actorID {
			return ErrForbidden
		}
		newTitle := existingTitle
		if newTitle == "" {
			newTitle = deriveSessionTitle(msgs)
		}
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`UPDATE %ssessions SET title = ?, updated_at = ? WHERE id = ?`, s.tablePrefix)),
			newTitle, now, sessionID,
		); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`DELETE FROM %smessages WHERE session_id = ?`, s.tablePrefix)),
		sessionID,
	); err != nil {
		return err
	}

	insertMsg := s.rebind(fmt.Sprintf(`INSERT INTO %smessages (id, session_id, seq, role, content, reasoning, attachments_json, tool_call_id, tool_name, tool_args, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.tablePrefix))
	for i, msg := range msgs {
		id := msg.ID
		if id == "" {
			id = fmt.Sprintf("%s-c-%d-%d", sessionID, now.UnixNano(), i)
		}
		seq := msg.Seq
		if seq <= 0 {
			seq = i + 1
		}
		ts := msg.CreatedAt
		if ts.IsZero() {
			ts = now.Add(time.Duration(i) * time.Millisecond)
		}
		attJSON, err := marshalStoredAttachments(msg.Attachments)
		if err != nil {
			return fmt.Errorf("agentkit: encode message attachments: %w", err)
		}
		if _, err := tx.ExecContext(ctx, insertMsg, id, sessionID, seq, msg.Role, msg.Content, msg.Reasoning, attJSON, msg.ToolCallID, msg.ToolName, msg.ToolArgs, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpdateSessionMeta updates the stored model name and latest token usage on a session.
func (s *SQLStore) UpdateSessionMeta(ctx context.Context, sessionID, actorID, model string, totalTokens int) error {
	if sessionID == "" {
		return nil
	}
	var setParts []string
	var args []any
	if model != "" {
		setParts = append(setParts, "model = ?")
		args = append(args, model)
	}
	if totalTokens > 0 {
		setParts = append(setParts, "total_tokens = ?")
		args = append(args, totalTokens)
	}
	if len(setParts) == 0 {
		return nil
	}
	setParts = append(setParts, "updated_at = ?")
	args = append(args, time.Now().UTC(), sessionID)

	query := fmt.Sprintf(`UPDATE %ssessions SET %s WHERE id = ?`, s.tablePrefix, strings.Join(setParts, ", "))
	if actorID != "" {
		query += ` AND actor_id = ?`
		args = append(args, actorID)
	}
	_, err := s.db.ExecContext(ctx, s.rebind(query), args...)
	return err
}

func (s *SQLStore) ListSessions(ctx context.Context, actorID string) ([]*Session, error) {
	const defaultListSessionsLimit = 500
	query := fmt.Sprintf(
		`SELECT s.id, s.actor_id, CASE WHEN s.title <> '' THEN s.title ELSE COALESCE((SELECT SUBSTR(m.content, 1, 200) FROM %smessages m WHERE m.session_id = s.id AND m.role = 'user' ORDER BY m.seq ASC, m.created_at ASC LIMIT 1), '') END, s.model, s.total_tokens, s.created_at, s.updated_at FROM %ssessions s`,
		s.tablePrefix, s.tablePrefix,
	)
	var args []any
	if actorID != "" {
		query += ` WHERE s.actor_id = ?`
		args = append(args, actorID)
	}
	query += fmt.Sprintf(` ORDER BY s.updated_at DESC LIMIT %d`, defaultListSessionsLimit)

	rows, err := s.db.QueryContext(ctx, s.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Session
	for rows.Next() {
		var sess Session
		var titleRaw string
		if err := rows.Scan(&sess.ID, &sess.ActorID, &titleRaw, &sess.Model, &sess.TotalTokens, &sess.CreatedAt, &sess.UpdatedAt); err != nil {
			return nil, err
		}
		sess.Title = truncateTitle(titleRaw)
		out = append(out, &sess)
	}
	return out, rows.Err()
}

func (s *SQLStore) DeleteSession(ctx context.Context, sessionID, actorID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var owner string
	err = tx.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT actor_id FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if actorID != "" && owner != actorID {
		return ErrForbidden
	}

	if _, err := tx.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`DELETE FROM %smessages WHERE session_id = ?`, s.tablePrefix)),
		sessionID,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`DELETE FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) Close() error {
	// Caller owns *sql.DB lifecycle unless opened via DatabaseConfig.
	return nil
}

func (s *SQLStore) Get(ctx context.Context, checkpointID string) ([]byte, bool, error) {
	var data []byte
	err := s.db.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT data FROM %scheckpoints WHERE id = ?`, s.tablePrefix)),
		checkpointID,
	).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (s *SQLStore) Set(ctx context.Context, checkpointID string, data []byte) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(
			`INSERT INTO %scheckpoints (id, data, updated_at) VALUES (?, ?, ?) ON CONFLICT (id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
			s.tablePrefix,
		)),
		checkpointID, data, now,
	)
	return err
}

// Delete removes a single persisted checkpoint row by ID.
func (s *SQLStore) Delete(ctx context.Context, checkpointID string) error {
	_, err := s.db.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`DELETE FROM %scheckpoints WHERE id = ?`, s.tablePrefix)),
		checkpointID,
	)
	return err
}

// PruneCheckpoints deletes checkpoints whose updated_at is older than olderThan.
func (s *SQLStore) PruneCheckpoints(ctx context.Context, olderThan time.Time) (int64, error) {
	res, err := s.db.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`DELETE FROM %scheckpoints WHERE updated_at < ?`, s.tablePrefix)),
		olderThan.UTC(),
	)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// AppendAudit inserts an AuditEvent into the audit_logs table.
func (s *SQLStore) AppendAudit(ctx context.Context, event AuditEvent) error {
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	id := event.ID
	if id == "" {
		id = nextAuditID()
	}
	durMs := event.DurationMs
	if durMs == 0 && event.Duration > 0 {
		durMs = event.Duration.Milliseconds()
	}
	rolesJSON := ""
	if len(event.Actor.Roles) > 0 {
		if b, err := json.Marshal(event.Actor.Roles); err == nil {
			rolesJSON = string(b)
		}
	}

	query := s.rebind(fmt.Sprintf(
		`INSERT INTO %saudit_logs (id, session_id, run_id, actor_id, actor_name, actor_roles, action, tool_name, tool_args, model, prompt_tokens, completion_tokens, total_tokens, status, duration_ms, error, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.tablePrefix,
	))
	_, err := s.db.ExecContext(ctx, query,
		id, event.SessionID, event.RunID,
		event.Actor.ID, event.Actor.Name, rolesJSON,
		event.Action, event.ToolName, event.ToolArgs, event.Model,
		event.PromptTokens, event.CompletionTokens, event.TotalTokens,
		event.Status, durMs, event.Err, ts,
	)
	return err
}

// ListAudits queries persisted audit log entries newest-first.
func (s *SQLStore) ListAudits(ctx context.Context, query AuditQuery) ([]AuditEvent, error) {
	limit := query.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := query.Offset
	if offset < 0 {
		offset = 0
	}

	var conds []string
	var args []any
	if query.ActorID != "" {
		conds = append(conds, "actor_id = ?")
		args = append(args, query.ActorID)
	}
	if query.SessionID != "" {
		conds = append(conds, "session_id = ?")
		args = append(args, query.SessionID)
	}
	if query.Action != "" {
		conds = append(conds, "action = ?")
		args = append(args, query.Action)
	}

	q := fmt.Sprintf(
		`SELECT id, session_id, run_id, actor_id, actor_name, actor_roles, action, tool_name, tool_args, model, prompt_tokens, completion_tokens, total_tokens, status, duration_ms, error, created_at FROM %saudit_logs`,
		s.tablePrefix,
	)
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AuditEvent, 0)
	for rows.Next() {
		var ev AuditEvent
		var rolesRaw string
		if err := rows.Scan(
			&ev.ID, &ev.SessionID, &ev.RunID,
			&ev.Actor.ID, &ev.Actor.Name, &rolesRaw,
			&ev.Action, &ev.ToolName, &ev.ToolArgs, &ev.Model,
			&ev.PromptTokens, &ev.CompletionTokens, &ev.TotalTokens,
			&ev.Status, &ev.DurationMs, &ev.Err, &ev.Timestamp,
		); err != nil {
			return nil, err
		}
		ev.Duration = time.Duration(ev.DurationMs) * time.Millisecond
		if rolesRaw != "" {
			var roles []string
			if json.Unmarshal([]byte(rolesRaw), &roles) == nil {
				ev.Actor.Roles = roles
			}
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
