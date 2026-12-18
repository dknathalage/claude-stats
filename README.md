# claude-stats

Dashboard and API over your Claude Code session history (`~/.claude/projects`):
tokens per session and per subagent, active vs wall time, tools, skills, Bash
commands, errors, interrupts and compactions — current sessions show as live.

```
go install github.com/dknathalage/claude-stats@latest
```

Requires Go 1.26+. No dependencies beyond the standard library.

| Command | What it does |
|---|---|
| `claude-stats` | open the web dashboard (auto-refreshes every 15 s) |
| `claude-stats summary --days 7` | table of sessions in the terminal |
| `claude-stats insights --days 14 [--project X]` | efficiency insights as JSON |
| `claude-stats sessions --sort tokens` | sessions as JSON |
| `claude-stats session <id>` | one session + subagents as JSON |
| `claude-stats compare --at 2026-12-17` | before/after a change, rates per active hour |
| `claude-stats commands --match 'cargo build'` | the actual Bash calls behind a pattern |
| `claude-stats subagent-runs --sort wait` | costliest subagent runs and what filled their context |
| `claude-stats interrupts` | what Claude was doing at each interrupt, what you said next |
| `claude-stats mcp` | MCP server on stdio for Claude (all of the above as tools) |

Every command takes `--days N`, `--since DATE`, `--until DATE` and `--project NAME`.
Time filters cut by when events happened, not by session.
History that a forked session copies from its parent is counted once.

HTTP API (while the dashboard runs, 127.0.0.1 only): `/api/overview`,
`/api/insights`, `/api/sessions`, `/api/session?id=` — all accept `days`, `since`, `until` and `project`.

## Let Claude use it

```
claude mcp add --scope user claude-stats -- "$(command -v claude-stats)" mcp
git clone https://github.com/dknathalage/claude-stats && cp -r claude-stats/skill/tune-engineering-loop ~/.claude/skills/
```

Then ask Claude to "tune my engineering loop". The skill makes it measure with
`efficiency_insights`, confirm causes in the transcripts, and propose small
edits to CLAUDE.md, skills and agent definitions.

Everything stays local: the dashboard binds to 127.0.0.1 and nothing is sent anywhere.
