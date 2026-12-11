# Sanitized agy 1.5.25 ACP fixtures

`initialize-1.5.25.json` preserves capability shapes observed in the phase-0
`tmp/agysafe/e.log` and `tmp/acpprobe/probe2.py` probes. No personal data, tokens,
workspace paths, conversation IDs or account details are retained. The helper
agent uses synthetic IDs/content and reproduces permission-before-MCP ordering,
completed-tool cancellation, no-replay resume and token/context usage shapes.
