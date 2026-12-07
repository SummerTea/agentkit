package agentkit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

func TestMemoryStoreCRUDAndCheckpoints(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()

	if err := store.AppendMessages(ctx, "s1", "alice",
		StoredMessage{ID: "m1", Role: "user", Content: "hello"},
		StoredMessage{ID: "m2", Role: "assistant", Content: "world"},
	); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}

	sess, ok, err := store.GetSession(ctx, "s1")
	if err != nil || !ok || len(sess.Messages) != 2 {
		t.Fatalf("GetSession: ok=%v err=%v sess=%+v", ok, err, sess)
	}

	list, err := store.ListSessions(ctx, "alice")
	if err != nil || len(list) != 1 || list[0].ID != "s1" {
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
}

func TestSQLStoreDialectRebind(t *testing.T) {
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
}

// TestSQLStorePostgresLive verifies SQLStore against a real PostgreSQL instance
// when AGENTKIT_TEST_PG_DSN is set (e.g. postgres://user:pass@127.0.0.1:5432/db?sslmode=disable).
// Uses an isolated temporary table prefix and drops all test tables in t.Cleanup.
func TestSQLStorePostgresLive(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("AGENTKIT_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("skipping live PostgreSQL test: set AGENTKIT_TEST_PG_DSN")
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("sql.Open(postgres): %v", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("postgres ping failed: %v", err)
	}

	prefix := fmt.Sprintf("ak_test_%d_", time.Now().UnixNano()%1_000_000)
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = db.ExecContext(cleanCtx, fmt.Sprintf("DROP TABLE IF EXISTS %smessages, %ssessions, %scheckpoints", prefix, prefix, prefix))
	})

	store, err := NewSQLStoreWithDialect(db, DialectPostgres, prefix)
	if err != nil {
		t.Fatalf("NewSQLStoreWithDialect: %v", err)
	}
	if err := store.InitSchema(ctx); err != nil {
		t.Fatalf("InitSchema(postgres): %v", err)
	}

	// Append and read back session messages.
	if err := store.AppendMessages(ctx, "pg-sess-1", "alice",
		StoredMessage{ID: "m1", Role: "user", Content: "check pg"},
		StoredMessage{ID: "m2", Role: "assistant", Content: "pg ok"},
	); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	if err := store.AppendMessages(ctx, "pg-sess-1", "alice",
		StoredMessage{ID: "m3", Role: "user", Content: "second turn"},
	); err != nil {
		t.Fatalf("AppendMessages(2): %v", err)
	}

	sess, ok, err := store.GetSession(ctx, "pg-sess-1")
	if err != nil || !ok {
		t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	if sess.ActorID != "alice" || len(sess.Messages) != 3 {
		t.Fatalf("unexpected session: %+v", sess)
	}

	list, err := store.ListSessions(ctx, "alice")
	if err != nil || len(list) != 1 || list[0].ID != "pg-sess-1" {
		t.Fatalf("ListSessions: err=%v list=%+v", err, list)
	}

	// Cross-actor delete denied.
	if err := store.DeleteSession(ctx, "pg-sess-1", "bob"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}

	// Checkpoint upsert (insert then update).
	if err := store.Set(ctx, "cp-pg-1", []byte("v1")); err != nil {
		t.Fatalf("Checkpoint Set v1: %v", err)
	}
	if err := store.Set(ctx, "cp-pg-1", []byte("v2")); err != nil {
		t.Fatalf("Checkpoint Set v2: %v", err)
	}
	cpData, cpOK, err := store.Get(ctx, "cp-pg-1")
	if err != nil || !cpOK || string(cpData) != "v2" {
		t.Fatalf("Checkpoint Get: ok=%v err=%v data=%q", cpOK, err, string(cpData))
	}

	// Owner delete succeeds.
	if err := store.DeleteSession(ctx, "pg-sess-1", "alice"); err != nil {
		t.Fatalf("DeleteSession(alice): %v", err)
	}
	if _, ok, err := store.GetSession(ctx, "pg-sess-1"); err != nil || ok {
		t.Fatalf("expected session deleted, ok=%v err=%v", ok, err)
	}
}
