package agentkit

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMemoryStoreCRUDCheckpointsAndAudit(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	if err := store.AppendMessages(ctx, "s1", "alice",
		StoredMessage{ID: "m1", Role: "user", Content: "hello"},
		StoredMessage{ID: "m2", Role: "assistant", Content: "world", Reasoning: "thinking..."},
	); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	_ = store.UpdateSessionMeta(ctx, "s1", "alice", "deepseek-chat", 321)

	sess, ok, err := store.GetSession(ctx, "s1")
	if err != nil || !ok || len(sess.Messages) != 2 {
		t.Fatalf("GetSession: ok=%v err=%v sess=%+v", ok, err, sess)
	}
	if sess.Messages[0].Seq != 1 || sess.Messages[1].Seq != 2 {
		t.Fatalf("expected monotonic seq 1,2, got %d,%d", sess.Messages[0].Seq, sess.Messages[1].Seq)
	}
	if sess.Model != "deepseek-chat" || sess.TotalTokens != 321 {
		t.Fatalf("expected updated session meta, got model=%q tokens=%d", sess.Model, sess.TotalTokens)
	}

	list, err := store.ListSessions(ctx, "alice")
	if err != nil || len(list) != 1 || list[0].ID != "s1" || list[0].Title != "hello" {
		t.Fatalf("ListSessions(alice): err=%v list=%+v", err, list)
	}

	// Cross-actor delete must fail with ErrForbidden.
	if err := store.DeleteSession(ctx, "s1", "bob"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-actor delete, got %v", err)
	}
	if err := store.DeleteSession(ctx, "s1", "alice"); err != nil {
		t.Fatalf("DeleteSession(alice): %v", err)
	}
	if _, ok, _ := store.GetSession(ctx, "s1"); ok {
		t.Fatal("expected session s1 to be deleted")
	}

	// Checkpoint round-trip.
	if err := store.Set(ctx, "cp-1", []byte("state-bytes")); err != nil {
		t.Fatalf("Checkpoint Set: %v", err)
	}
	got, ok, err := store.Get(ctx, "cp-1")
	if err != nil || !ok || string(got) != "state-bytes" {
		t.Fatalf("Checkpoint Get: ok=%v err=%v got=%q", ok, err, string(got))
	}

	// AuditStore round-trip + filtering.
	_ = store.AppendAudit(ctx, AuditEvent{
		SessionID: "s1",
		Actor:     Actor{ID: "alice", Name: "Alice"},
		Action:    "tool.call",
		ToolName:  "read_file",
		ToolArgs:  `{"path":"go.mod"}`,
		Status:    "ok",
		Duration:  12 * time.Millisecond,
	})
	_ = store.AppendAudit(ctx, AuditEvent{
		SessionID: "s2",
		Actor:     Actor{ID: "bob"},
		Action:    "run.finish",
		Model:     "gpt-4o",
		Status:    "ok",
	})

	aliceLogs, err := store.ListAudits(ctx, AuditQuery{ActorID: "alice"})
	if err != nil || len(aliceLogs) != 1 || aliceLogs[0].ToolName != "read_file" {
		t.Fatalf("ListAudits(alice): err=%v logs=%+v", err, aliceLogs)
	}
	allLogs, err := store.ListAudits(ctx, AuditQuery{Limit: 10})
	if err != nil || len(allLogs) != 2 || allLogs[0].Actor.ID != "bob" {
		t.Fatalf("expected newest-first audit ordering, got %+v", allLogs)
	}
}

func TestSQLStoreDialectRebindAndUnsupported(t *testing.T) {
	pg := &SQLStore{dialect: DialectPostgres}
	gotPG := pg.rebind("SELECT * FROM t WHERE a = ? AND b = ? AND c = ?")
	wantPG := "SELECT * FROM t WHERE a = $1 AND b = $2 AND c = $3"
	if gotPG != wantPG {
		t.Fatalf("postgres rebind: got %q, want %q", gotPG, wantPG)
	}

	sqlite := &SQLStore{dialect: DialectSQLite}
	gotSQLite := sqlite.rebind("SELECT * FROM t WHERE a = ? AND b = ?")
	if gotSQLite != "SELECT * FROM t WHERE a = ? AND b = ?" {
		t.Fatalf("sqlite rebind mutated query: %q", gotSQLite)
	}

	if _, err := NewSQLStore(&sql.DB{}, SQLDialect("mysql"), "p_"); err == nil {
		t.Fatal("expected unsupported mysql dialect to fail")
	}

	if inferDialect("pgx/v5") != DialectPostgres || inferDialect("postgres") != DialectPostgres {
		t.Fatal("expected pgx/postgres to infer DialectPostgres")
	}
	if inferDialect("sqlite3") != DialectSQLite || inferDialect("modernc.org/sqlite") != DialectSQLite {
		t.Fatal("expected sqlite drivers to infer DialectSQLite")
	}
}

// --- Zero-dep stdlib mock SQL driver to test SQLStore DDL, migrations, and queries ---

type sqlRecord struct {
	mu      sync.Mutex
	queries []string
}

var (
	mockDriversMu sync.Mutex
	mockDrivers   = map[string]*sqlRecord{}
)

type spyDriver struct{ rec *sqlRecord }

func (d *spyDriver) Open(_ string) (driver.Conn, error) { return &spyConn{rec: d.rec}, nil }

type spyConn struct{ rec *sqlRecord }

func (c *spyConn) Prepare(query string) (driver.Stmt, error) {
	return &spyStmt{rec: c.rec, query: query}, nil
}
func (c *spyConn) Close() error              { return nil }
func (c *spyConn) Begin() (driver.Tx, error) { return &spyTx{}, nil }
func (c *spyConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.rec.mu.Lock()
	c.rec.queries = append(c.rec.queries, query)
	c.rec.mu.Unlock()
	return driver.RowsAffected(1), nil
}
func (c *spyConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.rec.mu.Lock()
	c.rec.queries = append(c.rec.queries, query)
	c.rec.mu.Unlock()
	if strings.Contains(strings.ToUpper(query), "COALESCE(MAX(SEQ)") {
		return &singleIntRows{}, nil
	}
	return &emptyRows{}, nil
}

type spyTx struct{}

func (t *spyTx) Commit() error   { return nil }
func (t *spyTx) Rollback() error { return nil }

type spyStmt struct {
	rec   *sqlRecord
	query string
}

func (s *spyStmt) Close() error  { return nil }
func (s *spyStmt) NumInput() int { return -1 }
func (s *spyStmt) Exec(_ []driver.Value) (driver.Result, error) {
	s.rec.mu.Lock()
	s.rec.queries = append(s.rec.queries, s.query)
	s.rec.mu.Unlock()
	return driver.RowsAffected(1), nil
}
func (s *spyStmt) Query(_ []driver.Value) (driver.Rows, error) {
	s.rec.mu.Lock()
	s.rec.queries = append(s.rec.queries, s.query)
	s.rec.mu.Unlock()
	return &emptyRows{}, nil
}

type emptyRows struct{}

func (r *emptyRows) Columns() []string           { return []string{"c"} }
func (r *emptyRows) Close() error                { return nil }
func (r *emptyRows) Next(_ []driver.Value) error { return io.EOF }

type singleIntRows struct{ done bool }

func (r *singleIntRows) Columns() []string { return []string{"v"} }
func (r *singleIntRows) Close() error      { return nil }
func (r *singleIntRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(0)
	return nil
}

func openSpyDB(t *testing.T) (*sql.DB, *sqlRecord) {
	t.Helper()
	name := fmt.Sprintf("spy_%d", time.Now().UnixNano())
	rec := &sqlRecord{}
	mockDriversMu.Lock()
	mockDrivers[name] = rec
	mockDriversMu.Unlock()
	sql.Register(name, &spyDriver{rec: rec})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, rec
}

func TestSQLStoreInitSchemaAndAuditSQL(t *testing.T) {
	// 1. Postgres: emits TIMESTAMPTZ/BYTEA, indexes, and $1..$17 placeholders.
	pgDB, pgRec := openSpyDB(t)
	pgStore, err := NewSQLStore(pgDB, DialectPostgres, "ak_")
	if err != nil {
		t.Fatal(err)
	}
	if err := pgStore.InitSchema(context.Background()); err != nil {
		t.Fatalf("pg InitSchema: %v", err)
	}
	joinedPG := strings.Join(pgRec.queries, "\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS ak_sessions",
		"CREATE TABLE IF NOT EXISTS ak_messages",
		"attachments_json TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE ak_messages ADD COLUMN IF NOT EXISTS attachments_json TEXT NOT NULL DEFAULT ''",
		"CREATE TABLE IF NOT EXISTS ak_checkpoints",
		"CREATE TABLE IF NOT EXISTS ak_audit_logs",
		"TIMESTAMPTZ",
		"BYTEA",
		"CREATE INDEX IF NOT EXISTS idx_ak_messages_session_seq",
	} {
		if !strings.Contains(joinedPG, want) {
			t.Fatalf("expected postgres DDL %q in:\n%s", want, joinedPG)
		}
	}

	pgRec.mu.Lock()
	pgRec.queries = nil
	pgRec.mu.Unlock()
	if err := pgStore.AppendAudit(context.Background(), AuditEvent{
		SessionID: "s1",
		Actor:     Actor{ID: "u1", Name: "User", Roles: []string{"sre"}},
		Action:    "tool.call",
		ToolName:  "read_file",
		ToolArgs:  `{"path":"go.mod"}`,
		Status:    "ok",
		Duration:  5 * time.Millisecond,
	}); err != nil {
		t.Fatalf("AppendAudit: %v", err)
	}
	if !strings.Contains(pgRec.queries[0], "$17") {
		t.Fatalf("expected $1..$17 rebound query, got %s", pgRec.queries[0])
	}

	// 2. SQLite: emits TIMESTAMP/BLOB and indexes.
	sqDB, sqRec := openSpyDB(t)
	sqStore, err := NewSQLStore(sqDB, DialectSQLite, "sq_")
	if err != nil {
		t.Fatal(err)
	}
	if err := sqStore.InitSchema(context.Background()); err != nil {
		t.Fatalf("sqlite InitSchema: %v", err)
	}
	joinedSQ := strings.Join(sqRec.queries, "\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS sq_sessions",
		"attachments_json TEXT NOT NULL DEFAULT ''",
		"PRAGMA table_info(sq_messages)",
		"ALTER TABLE sq_messages ADD COLUMN attachments_json TEXT NOT NULL DEFAULT ''",
		"TIMESTAMP",
		"BLOB",
		"CREATE INDEX IF NOT EXISTS idx_sq_audit_logs_session",
	} {
		if !strings.Contains(joinedSQ, want) {
			t.Fatalf("expected sqlite DDL %q in:\n%s", want, joinedSQ)
		}
	}

	// 3. Postgres AppendMessages and ReplaceMessages write attachments_json via $1..$11.
	pgRec.mu.Lock()
	pgRec.queries = nil
	pgRec.mu.Unlock()
	attMsg := StoredMessage{
		ID:      "m-att-1",
		Role:    "user",
		Content: "hello",
		Attachments: []StoredAttachment{{
			ID:        "att-1",
			Path:      ".agentkit/uploads/u1/s1/clip.wav",
			Name:      "clip.wav",
			MediaType: "audio/wav",
			Kind:      "audio",
			SizeBytes: 64,
		}},
	}
	if err := pgStore.AppendMessages(context.Background(), "s1", "u1", attMsg); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	if err := pgStore.ReplaceMessages(context.Background(), "s1", "u1", attMsg); err != nil {
		t.Fatalf("ReplaceMessages: %v", err)
	}
	insertCount := 0
	for _, q := range pgRec.queries {
		if strings.Contains(q, "INSERT INTO ak_messages") && strings.Contains(q, "attachments_json") && strings.Contains(q, "$11") {
			insertCount++
		}
	}
	if insertCount != 2 {
		t.Fatalf("expected 2 11-column ak_messages INSERT queries with attachments_json, got %d in:\n%s", insertCount, strings.Join(pgRec.queries, "\n"))
	}
}

func TestCheckpointDeleteAndPrune(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryStore()
	if err := mem.Set(ctx, "cp-1", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := mem.Set(ctx, "cp-2", []byte("two")); err != nil {
		t.Fatal(err)
	}
	mem.mu.Lock()
	mem.checkpointTimes["cp-1"] = time.Now().UTC().Add(-2 * time.Hour)
	mem.mu.Unlock()

	n, err := mem.PruneCheckpoints(ctx, time.Now().UTC().Add(-1*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("PruneCheckpoints mem failed: n=%d err=%v", n, err)
	}
	if _, ok, _ := mem.Get(ctx, "cp-1"); ok {
		t.Fatal("expected cp-1 pruned from memory store")
	}
	if err := mem.Delete(ctx, "cp-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := mem.Get(ctx, "cp-2"); ok {
		t.Fatal("expected cp-2 deleted from memory store")
	}

	pgDB, pgRec := openSpyDB(t)
	pgStore, err := NewSQLStore(pgDB, DialectPostgres, "ak_")
	if err != nil {
		t.Fatal(err)
	}
	if err := pgStore.Delete(ctx, "cp-x"); err != nil {
		t.Fatalf("pg Delete: %v", err)
	}
	if _, err := pgStore.PruneCheckpoints(ctx, time.Now().UTC()); err != nil {
		t.Fatalf("pg PruneCheckpoints: %v", err)
	}
	joined := strings.Join(pgRec.queries, "\n")
	if !strings.Contains(joined, "DELETE FROM ak_checkpoints WHERE id = $1") ||
		!strings.Contains(joined, "DELETE FROM ak_checkpoints WHERE updated_at < $1") {
		t.Fatalf("expected SQLStore delete & prune queries, got:\n%s", joined)
	}
}
