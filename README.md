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
| `claude-stats mcp` | MCP server on stdio for Claude |

HTTP API (while the dashboard runs, 127.0.0.1 only): `/api/overview`,
`/api/insights`, `/api/sessions`, `/api/session?id=` — all accept `days` and `project`.

## Let Claude use it

```
claude mcp add --scope user claude-stats -- "$(command -v claude-stats)" mcp
git clone https://github.com/dknathalage/claude-stats && cp -r claude-stats/skill/tune-engineering-loop ~/.claude/skills/
```

Then ask Claude to "tune my engineering loop". The skill makes it measure with
`efficiency_insights`, confirm causes in the transcripts, and propose small
edits to CLAUDE.md, skills and agent definitions.

Everything stays local: the dashboard binds to 127.0.0.1 and nothing is sent anywhere.
