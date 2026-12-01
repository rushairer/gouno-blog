# Notification diagnostic read boundary

The repository-root AGENTS.md remains authoritative.

- Agent and Workflow failure notifications can contain historical or mixed-version infrastructure diagnostics. Community notification reads and Analytics AI alert reads must share the Notification domain's exact-type body projection for `ai_run_failed` and `ai_workflow_failed`. Stored strings do not establish trusted writer provenance. Use fixed summaries and direct operators to existing Run details for typed diagnostics; preserve empty bodies, links, identity, read state, counts and other notification types.
- Never rewrite historical notification rows or use this presentation boundary to change authorization, dispatch, recovery or replay behavior. Preserve source records and errors on internal paths; do not return a partial unprojected result on storage failure.
