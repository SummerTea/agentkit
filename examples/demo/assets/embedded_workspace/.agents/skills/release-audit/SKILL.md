---
name: release-audit
description: Run a pre-release readiness check using runtime health, cluster status, and active alerts.
---

# Release Audit Steps

1. Inspect live runtime status with `runtime_health` and `system_info`.
2. Check active critical alerts via `list_recent_alerts`.
3. Inspect core services (`payments`, `gateway`, `auth`) via `query_service_status`.
4. Summarize Go/No-Go recommendation clearly with observed metrics.
