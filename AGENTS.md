# AgentKit Workspace Guide (AGENTS.md)

This repository is `agentkit`, a domain-agnostic embeddable Go Web Agent SDK built on CloudWeGo Eino and Vercel AI SDK UI Message Stream v1 (`@assistant-ui/react-ai-sdk`).

## Conventions
- Root `package agentkit` MUST only import Go standard library packages and `github.com/SummerTea/agentkit/internal/*`.
- Prefer calling read-only diagnostic and workspace tools (`runtime_*`, `read_file`, `list_dir`, `find_files`, `grep_search`, `run_cmd`) before answering codebase or runtime questions.
- Report exact file paths, line numbers, and observed metrics; never fabricate outputs.

## Key Directories
- `agent.go`, `config.go`, `tool.go`, `prompt.go`, `security.go`, `store.go`, `workspace.go`: Public SDK API.
- `internal/engine/`: Eino ADK runner, tool guardrails, and LLM summarization.
- `internal/datastream/`: Vercel AI SDK UI Message Stream v1 (`x-vercel-ai-ui-message-stream: v1`) SSE framing and event types.
- `internal/server/`: Standard `net/http.Handler`, auth, quotas, session APIs, and auto-compaction.
- `tools/`: Optional pluggable toolkits (`runtime`, `fs`, `exec`).
- `ui/`: Embedded React + Vite SPA (`//go:embed all:ui/dist`).
- `docs/`: Integration guide (`docs/integration.md`) and real-world case study library (`docs/cases/`).
