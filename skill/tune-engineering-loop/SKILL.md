---
name: tune-engineering-loop
description: Use when the user asks to make Claude faster/cheaper, review how sessions went, "tune my setup", improve CLAUDE.md or skills from real usage, or asks where tokens/time go across sessions or subagents. Reads measured session history through claude-stats and turns it into concrete edits to CLAUDE.md, skills, pattern files and subagent definitions.
---

# Tune the engineering loop from measured session history

Edits to CLAUDE.md and skills should come from evidence, not guesses. `claude-stats`
reads every Claude Code transcript in `~/.claude/projects` (main threads and
subagents) and reports where time and tokens actually went.

## Getting the data

Prefer the MCP tools (server `claude-stats`). All take `days` / `since` / `until`
/ `project`; windows cut by when events happened, so a long session only
contributes the days inside the window.

- `efficiency_insights` — the starting point. Totals, slowest and most
  error-prone tools and Bash commands (with error samples), files re-read
  across sessions, skill usage, subagent cost per type, interrupts,
  compactions, cache hit rate, and `hints`.
- `compare_periods {at, days}` — before/after a change, as rates per active
  hour, plus the shell commands whose time moved most. Use it first when a
  fix was made recently, and to check your own fixes later.
- `find_commands {match, sort}` — the real Bash calls behind a pattern, with
  duration and error output. Use it before writing any rule about a command.
- `subagent_runs {type, sort: tokens|active|errors|wait}` — individual runs:
  requests, waiting/babysitting calls, compactions, peak context, and which
  tools' results filled the context.
- `interrupts` — what Claude was doing at each interrupt and what the user
  said next.
- `list_sessions`, `get_session {id}` — session lists and full detail.

Without the MCP server, the CLI prints the same JSON: `claude-stats insights`,
`compare --at DATE`, `commands --match RE`, `subagent-runs`, `interrupts`,
`sessions`, `session ID` (flags `--days`, `--since`, `--until`, `--project`).

## Procedure

1. **Measure.** Call `efficiency_insights` for the last 14 days (narrow with
   `project` when working in one repo). Note the totals as the baseline.
   Before blaming anything, look for fixes already in place: the project's
   CLAUDE.md, its `.claude/settings.json` hooks, and the git log of both. If a
   fix landed inside the window, run `compare_periods` at that date and judge
   only what is still costly after it.
2. **Pick the 3 biggest costs**, ranked by minutes or tokens lost, not by count.
   Typical ones and where the fix goes:

   | Signal | Likely fix | Where |
   |---|---|---|
   | Bash command with high error rate (read `errorSamples`) | the correct invocation, flags, cwd, env | project CLAUDE.md |
   | Slow build/test command run many times | the fast/filtered variant (`go test ./pkg/x -run Y`, `dotnet test --filter`, incremental build) | project CLAUDE.md |
   | `(wait loop …)` / `sleep` time | rule: one foreground command with a long timeout, or background + notify — never poll | global CLAUDE.md |
   | Tool errors like "File has not been read yet" | workflow rule (read before write) | global CLAUDE.md |
   | Same file re-read across many sessions | put its key facts in CLAUDE.md or a `~/.claude/patterns/` file | project CLAUDE.md / pattern |
   | Subagent type with high avg tokens or tool error rate | tighten its brief template or agent definition; or do that work inline | agent definition / skill |
   | Skill used often in long or interrupted sessions | read those sessions; fix the skill's step that misleads | the skill |
   | Many interrupts | open `mostInterruptedSessions` with `get_session` and read what came right before each interrupt in the transcript | CLAUDE.md rule |
   | Many compactions / huge peak context | delegate wide reads to subagents; split work into sessions | CLAUDE.md rule |

3. **Confirm the cause before writing.** Use the drill-down tools, not ad-hoc
   scripts: `find_commands` for a command, `subagent_runs` for subagent cost,
   `interrupts` for interrupts. Open a session (`get_session`) only when those
   are not enough. A hint is a pointer, not a diagnosis. If you do need a new
   analysis, add it to claude-stats rather than writing a one-off script.
4. **Write the smallest durable fix.** One or two lines per issue, phrased as an
   instruction with the reason. Prefer the most specific scope: project
   CLAUDE.md > skill > global CLAUDE.md. Don't duplicate a rule that already
   exists — tighten it instead. Show the user the proposed diff of any global
   file (`~/.claude/CLAUDE.md`, skills) and get a yes before editing it.
5. **Record the baseline** (date, window, the numbers you are trying to move) in
   your reply, so the next run can check it with `compare_periods` at the
   date of the change. Under ~3 active hours after the change is noise.

## Reading the numbers

- `activeSecs` merges all threads' events and drops gaps over 5 minutes, so it
  is time something was happening, not time the window was open.
- Tool `secs` is call → result time. For `AskUserQuestion` it is the user's
  thinking time, not waste.
- `cacheRead` dominates token totals and is cheap; judge cost on `output`,
  `input` and `cacheWrite`, and use `cacheHitRate` to spot context churn.
- Interrupts are not all errors: when `userSaidNext` adds information or scope,
  the user was steering. Only corrections call for a rule.
- `subagentTokenShare` is not bad by itself — parallel subagents that keep the
  main context small are the point. Flag a type only if its runs are expensive
  relative to what they return, or error a lot.
