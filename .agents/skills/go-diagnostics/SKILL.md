---
name: go-diagnostics
description: Run a structured Go service health and repository check using runtime_stats, runtime_gc_stats, runtime_health, and git status. Use when asked to diagnose the service, check health, inspect goroutines/memory, or audit workspace state.
---

# Go Service Diagnostics Checklist

Follow these steps in order and report exact numbers concisely:

1. Call `runtime_stats` to collect Go version, goroutine count, heap allocation (`heap_alloc_mb`, `heap_inuse_mb`), and CPU count.
2. Call `runtime_gc_stats` to inspect total GC pause time and recent pause quantiles.
3. Call `runtime_health` to confirm uptime and liveness.
4. If the user also asks about repository state, call `run_cmd` with `command: "git"`, `args: ["status", "-s"]`.
5. Present a compact summary table with key metrics and highlight any anomaly (e.g., goroutines > 500 or heap > 512 MB).
