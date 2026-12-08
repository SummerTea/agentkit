# agentkit

Domain-agnostic, embeddable Go Web Agent SDK built on CloudWeGo Eino (`adk.ChatModelAgent`), Vercel AI SDK UI Message Stream v1 (`x-vercel-ai-ui-message-stream: v1`), and an embedded `assistant-ui` (`@assistant-ui/react` + `@assistant-ui/react-ai-sdk`) React SPA (`//go:embed`).

Think of it like `net/http/pprof`, but for operational and domain AI assistants: mount `agent.Handler()` on any Go HTTP server to get both a standard `POST /api/chat` Data Stream backend and an out-of-the-box Web UI with zero frontend build coupling.

## Highlights

- **Zero Framework Coupling**: Public API uses only Go standard library types (`net/http.Handler`, `context.Context`, `*sql.DB`, `encoding/json`). Eino internals stay encapsulated inside `internal/engine/`.
- **Multi-Instance Safe**: No package-level singletons; mount multiple isolated `agentkit.New(...)` instances on different path prefixes in one Go process.
- **3 Integration Modes**:
  1. **Standalone Web UI**: Open `/_agent/` directly (auto-redirects `/_agent` -> `/_agent/`, relative `./assets/...` and `./api/...` paths work behind any reverse proxy).
  2. **Same-Origin `iframe` + `postMessage` Bridge**: Push and refresh `authToken` (`Authorization: Bearer ...`), `theme` (`light`/`dark`), and `context` (`PageContext`) dynamically from Vue/React/HTML hosts, with strict origin checking.
  3. **Headless API Mode**: Set `UI.DisableUI: true` to expose only `POST /api/chat` (AI SDK UI Message Stream v1) and session REST APIs (`/api/sessions`, `/api/sessions/{id}`, `/api/sessions/{id}/compact`).
- **Production Guardrails**: Fail-closed `ActorResolver`, per-actor concurrency & rate limits (`429`), `MaxSteps` loop cap, `ToolTimeout`, `DefaultRedactor()` before LLM & storage, UTF-8-safe `MaxToolOutputBytes` truncation, V1 fail-closed blocking for `RequireConfirm()` tools, `AuditHook`, and `CheckpointStore` reserved for Phase 2 human confirmation.
- **Persistence**: `MemoryStore` (default) and pure `*sql.DB` `SQLStore` supporting **PostgreSQL** (`DialectPostgres`), **SQLite** (`DialectSQLite`), and **MySQL** (`DialectMySQL`).

## Quick Start (`net/http`)

```go
agent, err := agentkit.New(agentkit.Config{
	Name: "ops-copilot",
	LLM: agentkit.LLMConfig{
		BaseURL: os.Getenv("AGENTKIT_LLM_BASE_URL"),
		APIKey:  os.Getenv("AGENTKIT_LLM_API_KEY"),
		Model:   os.Getenv("AGENTKIT_LLM_MODEL"),
	},
	UI: agentkit.UIConfig{
		Title:   "Ops Copilot",
		Welcome: "Ask about runtime metrics or registered tools.",
	},
	ActorResolver: func(ctx context.Context, r *http.Request) (agentkit.Actor, error) {
		// Validate cookie or Bearer token; return error to reject (fail-closed 401).
		return agentkit.Actor{ID: "user-1", Name: "Operator"}, nil
	},
})
if err != nil {
	log.Fatal(err)
}

agent.RegisterTools(runtimetools.All()...)

mux := http.NewServeMux()
h := http.StripPrefix("/_agent", agent.Handler())
mux.Handle("/_agent", h)
mux.Handle("/_agent/", h)
```

### Mounting in Gin / Echo / Reverse Proxy

- **Gin**: `r.Any("/_agent/*path", gin.WrapH(http.StripPrefix("/_agent", agent.Handler())))` and `r.GET("/_agent", gin.WrapH(http.StripPrefix("/_agent", agent.Handler())))`
- **Echo**: `e.Any("/_agent/*", echo.WrapHandler(http.StripPrefix("/_agent", agent.Handler())))`
- **Nginx Reverse Proxy**: Disable response buffering so SSE tokens stream immediately:
  ```nginx
  location /_agent/ {
      proxy_pass http://127.0.0.1:8080/_agent/;
      proxy_http_version 1.1;
      proxy_set_header Connection "";
      proxy_buffering off;
      proxy_cache off;
      proxy_read_timeout 300s;
  }
  ```

## SQL Persistence (PostgreSQL & SQLite)

```go
// PostgreSQL (*sql.DB opened with pgx/v5/stdlib or lib/pq)
store, err := agentkit.NewSQLStoreWithDialect(pgDB, agentkit.DialectPostgres, "agentkit_")
if err != nil {
	log.Fatal(err)
}
if err := store.InitSchema(ctx); err != nil {
	log.Fatal(err)
}

// SQLite (*sql.DB opened with sqlite3 / modernc.org/sqlite)
sqliteStore, err := agentkit.NewSQLStoreWithDialect(sqliteDB, agentkit.DialectSQLite, "agentkit_")
```

Pass `SessionStore: store` and `CheckpointStore: store` in `agentkit.Config`.

## `iframe` `postMessage` Bridge Protocol

When embedded inside a host page, the UI posts `{ type: "agentkit:ready" }` to `window.parent` (using same-origin by default, or `?allowedOrigin=https://host.example`). The host can push updates anytime:

```js
iframe.contentWindow.postMessage({
  type: "agentkit:init", // or "agentkit:auth" / "agentkit:theme" / "agentkit:context"
  token: "your-bearer-token",
  theme: "dark",
  context: { page: "gateway-routes", tenant: "acme-prod" },
}, window.location.origin);
```

## Development & Testing

```bash
# Build embedded UI (Vite + React + assistant-ui)
make build-ui

# Run full unit test suite with race detector
make test

# Run live PostgreSQL SQLStore test (auto-cleans temporary tables)
AGENTKIT_TEST_PG_DSN="postgres://user:pass@127.0.0.1:5432/dbname?sslmode=disable" \
  go test -v -race -run TestSQLStorePostgresLive .

# Run live LLM + Data Stream + tool-calling integration test
AGENTKIT_TEST_BASE_URL="https://.../v1" \
AGENTKIT_TEST_API_KEY="sk-..." \
AGENTKIT_TEST_MODEL="model-name" \
  go test -v -race -run TestLiveLLMIntegration .
```
