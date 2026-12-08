package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/SummerTea/agentkit"

	_ "github.com/lib/pq"
)

// TestSQLStorePostgresLive verifies SQLStore (sessions, messages, checkpoints, audit_logs)
// against a real PostgreSQL instance when AGENTKIT_TEST_PG_DSN is set.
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
		_, _ = db.ExecContext(cleanCtx, fmt.Sprintf("DROP TABLE IF EXISTS %saudit_logs, %smessages, %ssessions, %scheckpoints", prefix, prefix, prefix, prefix))
	})

	store, err := agentkit.NewSQLStore(db, agentkit.DialectPostgres, prefix)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	if err := store.InitSchema(ctx); err != nil {
		t.Fatalf("InitSchema(postgres): %v", err)
	}

	if err := store.AppendMessages(ctx, "pg-sess-1", "alice",
		agentkit.StoredMessage{ID: "m1", Role: "user", Content: "check pg"},
		agentkit.StoredMessage{ID: "m2", Role: "tool", Content: `{"ok":true}`, ToolCallID: "tc1", ToolName: "runtime_health", ToolArgs: `{}`},
		agentkit.StoredMessage{ID: "m3", Role: "assistant", Content: "pg ok", Reasoning: "checked health"},
	); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	if err := store.UpdateSessionMeta(ctx, "pg-sess-1", "alice", "gpt-4o", 420); err != nil {
		t.Fatalf("UpdateSessionMeta: %v", err)
	}

	sess, ok, err := store.GetSession(ctx, "pg-sess-1")
	if err != nil || !ok || len(sess.Messages) != 3 {
		t.Fatalf("GetSession: ok=%v err=%v sess=%+v", ok, err, sess)
	}
	if sess.Messages[0].Seq != 1 || sess.Messages[2].Seq != 3 || sess.Messages[2].Reasoning != "checked health" {
		t.Fatalf("unexpected seq/reasoning: %+v", sess.Messages)
	}
	if sess.Model != "gpt-4o" || sess.TotalTokens != 420 {
		t.Fatalf("unexpected session meta: model=%q tokens=%d", sess.Model, sess.TotalTokens)
	}

	if err := store.AppendAudit(ctx, agentkit.AuditEvent{
		SessionID: "pg-sess-1",
		Actor:     agentkit.Actor{ID: "alice", Name: "Alice", Roles: []string{"sre"}},
		Action:    "tool.call",
		ToolName:  "runtime_health",
		ToolArgs:  `{}`,
		Model:     "gpt-4o",
		Status:    "ok",
		Duration:  14 * time.Millisecond,
	}); err != nil {
		t.Fatalf("AppendAudit: %v", err)
	}
	logs, err := store.ListAudits(ctx, agentkit.AuditQuery{ActorID: "alice", Limit: 10})
	if err != nil || len(logs) != 1 || logs[0].ToolName != "runtime_health" {
		t.Fatalf("ListAudits: err=%v logs=%+v", err, logs)
	}

	if err := store.DeleteSession(ctx, "pg-sess-1", "bob"); !errors.Is(err, agentkit.ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	if err := store.Set(ctx, "cp-pg-1", []byte("v2")); err != nil {
		t.Fatalf("Checkpoint Set: %v", err)
	}
	if cp, ok, err := store.Get(ctx, "cp-pg-1"); err != nil || !ok || string(cp) != "v2" {
		t.Fatalf("Checkpoint Get: ok=%v err=%v data=%q", ok, err, string(cp))
	}
	if err := store.DeleteSession(ctx, "pg-sess-1", "alice"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
}
