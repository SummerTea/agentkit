# Embedded Release Guard Instructions (Single-Binary AGENTS.md)

- This workspace context is loaded from Go `embed.FS` (`Config.WorkspaceFS`), requiring zero external files on disk.
- Always follow `/release-audit` steps before approving a production rollout.
- Cite exact health, latency, and error-rate metrics observed from tools.
