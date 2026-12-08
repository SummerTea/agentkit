package agentkit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StoredMessage represents a single persisted conversation message.
type StoredMessage struct {
	ID         string    `json:"id"`
	Role       string    `json:"role"`
	Content    string    `json:"content"`
	ToolCallID string    `json:"toolCallId,omitempty"`
	ToolName   string    `json:"toolName,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// Session represents a persisted conversation thread belonging to an Actor.
type Session struct {
	ID        string          `json:"id"`
	ActorID   string          `json:"actorId"`
	Title     string          `json:"title,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
	Messages  []StoredMessage `json:"messages,omitempty"`
}

func deriveSessionTitle(msgs []StoredMessage) string {
	for _, m := range msgs {
		if strings.EqualFold(m.Role, "user") {
			return truncateTitle(m.Content)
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

// CheckpointStore persists interrupt/resume checkpoints for Phase 2 human-in-the-loop
// confirmation (matching Eino ADK's CheckPointStore contract without leaking Eino types).
type CheckpointStore interface {
	Get(ctx context.Context, checkpointID string) ([]byte, bool, error)
	Set(ctx context.Context, checkpointID string, data []byte) error
}

// MemoryStore is a concurrency-safe in-memory implementation of both SessionStore and CheckpointStore.
type MemoryStore struct {
	mu          sync.RWMutex
	sessions    map[string]*Session
	checkpoints map[string][]byte
}

// NewMemoryStore creates an isolated in-memory store instance.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions:    make(map[string]*Session),
		checkpoints: make(map[string][]byte),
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
	cp.Messages = append([]StoredMessage(nil), s.Messages...)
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
	if !ok {
		s = &Session{
			ID:        sessionID,
			ActorID:   actorID,
			CreatedAt: now,
			UpdatedAt: now,
		}
		m.sessions[sessionID] = s
	}
	for _, msg := range msgs {
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = now
		}
		s.Messages = append(s.Messages, msg)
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
		replaced[i] = msg
	}
	s.Messages = replaced
	s.UpdatedAt = now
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

	m.checkpoints[checkpointID] = append([]byte(nil), data...)
	return nil
}

// SQLDialect identifies the SQL placeholder and DDL dialect for SQLStore.
type SQLDialect string

const (
	// DialectSQLite uses `?` placeholders, BLOB, and TIMESTAMP (also works with MySQL).
	DialectSQLite SQLDialect = "sqlite"
	// DialectPostgres uses `$1, $2, ...` placeholders, BYTEA, and TIMESTAMPTZ.
	DialectPostgres SQLDialect = "postgres"
	// DialectMySQL uses `?` placeholders, LONGBLOB, and DATETIME(6).
	DialectMySQL SQLDialect = "mysql"
)

// SQLStore implements SessionStore and CheckpointStore backed by a standard *sql.DB.
// Supports PostgreSQL, SQLite, and MySQL without pulling any driver or ORM dependency into agentkit.
type SQLStore struct {
	db          *sql.DB
	dialect     SQLDialect
	tablePrefix string
}

// NewSQLStore constructs a SQLStore using DialectSQLite by default.
// For PostgreSQL, use NewSQLStoreWithDialect(db, DialectPostgres, tablePrefix).
func NewSQLStore(db *sql.DB, tablePrefix string) (*SQLStore, error) {
	return NewSQLStoreWithDialect(db, DialectSQLite, tablePrefix)
}

// NewSQLStoreWithDialect constructs a SQLStore for the specified SQL dialect (PostgreSQL, SQLite, or MySQL).
func NewSQLStoreWithDialect(db *sql.DB, dialect SQLDialect, tablePrefix string) (*SQLStore, error) {
	if db == nil {
		return nil, errors.New("agentkit: *sql.DB is required")
	}
	if dialect == "" {
		dialect = DialectSQLite
	}
	switch dialect {
	case DialectSQLite, DialectPostgres, DialectMySQL:
	default:
		return nil, fmt.Errorf("agentkit: unsupported SQL dialect %q", dialect)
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

// InitSchema creates the sessions, messages, and checkpoints tables if they do not exist.
func (s *SQLStore) InitSchema(ctx context.Context) error {
	tsType := "TIMESTAMP"
	blobType := "BLOB"
	switch s.dialect {
	case DialectPostgres:
		tsType = "TIMESTAMPTZ"
		blobType = "BYTEA"
	case DialectMySQL:
		tsType = "DATETIME(6)"
		blobType = "LONGBLOB"
	}

	stmts := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %ssessions (
			id VARCHAR(128) PRIMARY KEY,
			actor_id VARCHAR(128) NOT NULL,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, s.tablePrefix, tsType, tsType),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %smessages (
			id VARCHAR(128) PRIMARY KEY,
			session_id VARCHAR(128) NOT NULL,
			role VARCHAR(32) NOT NULL,
			content TEXT NOT NULL,
			tool_call_id VARCHAR(128) NOT NULL DEFAULT '',
			tool_name VARCHAR(128) NOT NULL DEFAULT '',
			created_at %s NOT NULL
		)`, s.tablePrefix, tsType),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS idx_%smessages_session_created ON %smessages (session_id, created_at)`, s.tablePrefix, s.tablePrefix),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %scheckpoints (
			id VARCHAR(128) PRIMARY KEY,
			data %s NOT NULL,
			updated_at %s NOT NULL
		)`, s.tablePrefix, blobType, tsType),
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLStore) GetSession(ctx context.Context, sessionID string) (*Session, bool, error) {
	var sess Session
	err := s.db.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT id, actor_id, created_at, updated_at FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&sess.ID, &sess.ActorID, &sess.CreatedAt, &sess.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	rows, err := s.db.QueryContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT id, role, content, tool_call_id, tool_name, created_at FROM %smessages WHERE session_id = ? ORDER BY created_at ASC`, s.tablePrefix)),
		sessionID,
	)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	for rows.Next() {
		var msg StoredMessage
		if err := rows.Scan(&msg.ID, &msg.Role, &msg.Content, &msg.ToolCallID, &msg.ToolName, &msg.CreatedAt); err != nil {
			return nil, false, err
		}
		sess.Messages = append(sess.Messages, msg)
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
	res, err := tx.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`UPDATE %ssessions SET updated_at = ? WHERE id = ?`, s.tablePrefix)),
		now, sessionID,
	)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`INSERT INTO %ssessions (id, actor_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, s.tablePrefix)),
			sessionID, actorID, now, now,
		); err != nil {
			return err
		}
	}

	insertMsg := s.rebind(fmt.Sprintf(`INSERT INTO %smessages (id, session_id, role, content, tool_call_id, tool_name, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, s.tablePrefix))
	for i, msg := range msgs {
		id := msg.ID
		if id == "" {
			id = fmt.Sprintf("%s-%d-%d", sessionID, now.UnixNano(), i)
		}
		ts := msg.CreatedAt
		if ts.IsZero() {
			ts = now
		}
		if _, err := tx.ExecContext(ctx, insertMsg, id, sessionID, msg.Role, msg.Content, msg.ToolCallID, msg.ToolName, ts); err != nil {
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
	var owner string
	err = tx.QueryRowContext(
		ctx,
		s.rebind(fmt.Sprintf(`SELECT actor_id FROM %ssessions WHERE id = ?`, s.tablePrefix)),
		sessionID,
	).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`INSERT INTO %ssessions (id, actor_id, created_at, updated_at) VALUES (?, ?, ?, ?)`, s.tablePrefix)),
			sessionID, actorID, now, now,
		); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		if actorID != "" && owner != actorID {
			return ErrForbidden
		}
		if _, err := tx.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`UPDATE %ssessions SET updated_at = ? WHERE id = ?`, s.tablePrefix)),
			now, sessionID,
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

	insertMsg := s.rebind(fmt.Sprintf(`INSERT INTO %smessages (id, session_id, role, content, tool_call_id, tool_name, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, s.tablePrefix))
	for i, msg := range msgs {
		id := msg.ID
		if id == "" {
			id = fmt.Sprintf("%s-c-%d-%d", sessionID, now.UnixNano(), i)
		}
		ts := msg.CreatedAt
		if ts.IsZero() {
			ts = now.Add(time.Duration(i) * time.Millisecond)
		}
		if _, err := tx.ExecContext(ctx, insertMsg, id, sessionID, msg.Role, msg.Content, msg.ToolCallID, msg.ToolName, ts); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLStore) ListSessions(ctx context.Context, actorID string) ([]*Session, error) {
	query := fmt.Sprintf(
		`SELECT s.id, s.actor_id, s.created_at, s.updated_at, COALESCE((SELECT m.content FROM %smessages m WHERE m.session_id = s.id AND m.role = 'user' ORDER BY m.created_at ASC LIMIT 1), '') FROM %ssessions s`,
		s.tablePrefix, s.tablePrefix,
	)
	var args []any
	if actorID != "" {
		query += ` WHERE s.actor_id = ?`
		args = append(args, actorID)
	}
	query += ` ORDER BY s.updated_at DESC`

	rows, err := s.db.QueryContext(ctx, s.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Session
	for rows.Next() {
		var sess Session
		var firstUser string
		if err := rows.Scan(&sess.ID, &sess.ActorID, &sess.CreatedAt, &sess.UpdatedAt, &firstUser); err != nil {
			return nil, err
		}
		sess.Title = truncateTitle(firstUser)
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
	// Caller owns *sql.DB lifecycle; do not close it unexpectedly.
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
	res, err := s.db.ExecContext(
		ctx,
		s.rebind(fmt.Sprintf(`UPDATE %scheckpoints SET data = ?, updated_at = ? WHERE id = ?`, s.tablePrefix)),
		data, now, checkpointID,
	)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		_, err = s.db.ExecContext(
			ctx,
			s.rebind(fmt.Sprintf(`INSERT INTO %scheckpoints (id, data, updated_at) VALUES (?, ?, ?)`, s.tablePrefix)),
			checkpointID, data, now,
		)
		return err
	}
	return nil
}
