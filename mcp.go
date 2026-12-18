package main

// A minimal MCP server over stdio (newline-delimited JSON-RPC 2.0), so Claude
// can query its own session history. Register it with:
//
//	claude mcp add --scope user claude-stats -- claude-stats mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var filterProps = map[string]any{
	"days":    map[string]any{"type": "integer", "description": "Only events in the last N calendar days, today included. 0 = no limit. Default 14."},
	"since":   map[string]any{"type": "string", "description": "Only events on or after this local date, YYYY-MM-DD."},
	"until":   map[string]any{"type": "string", "description": "Only events before this local date, YYYY-MM-DD."},
	"project": map[string]any{"type": "string", "description": "Project name (last folder of the cwd) or a substring of the cwd. Omit for all projects."},
}

func props(extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range filterProps {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

var mcpTools = []map[string]any{
	{
		"name": "efficiency_insights",
		"description": "Where Claude Code sessions lose time and tokens: slowest and most error-prone tools and Bash commands (with error samples), files re-read over and over, skill usage, subagent cost per type, interrupts, context compactions, cache hit rate, plus rule-of-thumb hints. " +
			"Use it to decide what to add to or change in CLAUDE.md, skills, pattern files and subagent definitions so the engineering loop gets faster.",
		"inputSchema": map[string]any{"type": "object", "properties": props(nil)},
	},
	{
		"name":        "list_sessions",
		"description": "Recent Claude Code sessions, newest first: title, project, model, tokens (main thread vs subagents), active and wall time, prompt/tool/subagent counts, and whether it is live now.",
		"inputSchema": map[string]any{"type": "object", "properties": props(map[string]any{
			"limit": map[string]any{"type": "integer", "description": "Max sessions to return. Default 25."},
			"sort":  map[string]any{"type": "string", "enum": []string{"recent", "tokens", "active"}, "description": "Sort order. Default recent."},
		})},
	},
	{
		"name": "compare_periods",
		"description": "Check whether a change (a CLAUDE.md rule, a hook, a skill edit) moved the numbers: the `days` before `at` vs from `at` on, " +
			"as rates per active hour (tokens, output, errors, interrupts, compactions) plus the shell commands whose time per hour moved most.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"at"}, "properties": map[string]any{
			"at":      map[string]any{"type": "string", "description": "Date the change took effect, YYYY-MM-DD."},
			"days":    map[string]any{"type": "integer", "description": "Days on each side. Default 14."},
			"project": filterProps["project"],
		}},
	},
	{
		"name":        "find_commands",
		"description": "The actual Bash calls behind a pattern from efficiency_insights (e.g. '(wait loop', 'cargo build', 'python3 -'), with duration, errors and error output, grouped and sampled. Use it to see what a slow or failing command was really doing before writing a rule about it.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"match"}, "properties": props(map[string]any{
			"match": map[string]any{"type": "string", "description": "Regex over the command text or its group key."},
			"sort":  map[string]any{"type": "string", "enum": []string{"slowest", "recent", "errors"}, "description": "Default slowest."},
			"limit": map[string]any{"type": "integer", "description": "Samples to return. Default 20."},
		})},
	},
	{
		"name":        "subagent_runs",
		"description": "Individual subagent runs ranked by cost: tokens, active minutes, requests, tool errors, waiting/babysitting calls, compactions, peak context, and which tools' results filled the context. Use it to decide whether a brief, an agent definition or a split would make subagents cheaper.",
		"inputSchema": map[string]any{"type": "object", "properties": props(map[string]any{
			"type":  map[string]any{"type": "string", "description": "Only this agent type, e.g. general-purpose."},
			"sort":  map[string]any{"type": "string", "enum": []string{"tokens", "active", "errors", "wait"}, "description": "Default tokens."},
			"limit": map[string]any{"type": "integer", "description": "Runs to return. Default 15."},
		})},
	},
	{
		"name":        "interrupts",
		"description": "Every time the user interrupted Claude: what Claude was doing just before and what the user said next. Corrections there are the best source of CLAUDE.md rules; new information or scope means the user was steering.",
		"inputSchema": map[string]any{"type": "object", "properties": props(map[string]any{
			"limit": map[string]any{"type": "integer", "description": "Events to return, newest first. Default 30."},
		})},
	},
	{
		"name":        "get_session",
		"description": "One session in detail: the main thread and every subagent (type, description, tokens, active time, per-tool calls/errors/seconds, Bash commands, skills, interrupts, compactions, peak context).",
		"inputSchema": map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
			"id": map[string]any{"type": "string", "description": "Session id from list_sessions."},
		}},
	},
}

func runMCP(st *store) {
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	out := json.NewEncoder(os.Stdout)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			var req rpcReq
			if json.Unmarshal(line, &req) == nil {
				if resp := handleRPC(st, req); resp != nil {
					out.Encode(resp)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func handleRPC(st *store, req rpcReq) map[string]any {
	if len(req.ID) == 0 {
		return nil // notification
	}
	reply := func(result any, e *rpcErr) map[string]any {
		r := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if e != nil {
			r["error"] = e
		} else {
			r["result"] = result
		}
		return r
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return reply(map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "claude-stats", "version": version},
			"instructions": "Stats about the user's own Claude Code sessions, read from ~/.claude/projects. " +
				"Call efficiency_insights to find what slows the engineering loop down, then improve CLAUDE.md, skills or subagent definitions to fix it.",
		}, nil)
	case "ping":
		return reply(map[string]any{}, nil)
	case "tools/list":
		return reply(map[string]any{"tools": mcpTools}, nil)
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return reply(nil, &rpcErr{-32602, err.Error()})
		}
		result, err := callTool(st, p.Name, p.Arguments)
		if err != nil {
			return reply(map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": err.Error()}}}, nil)
		}
		b, _ := json.MarshalIndent(result, "", " ")
		return reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(b)}}}, nil)
	}
	return reply(nil, &rpcErr{-32601, "method not found: " + req.Method})
}

type toolArgs struct {
	Days    *int   `json:"days"`
	Since   string `json:"since"`
	Until   string `json:"until"`
	At      string `json:"at"`
	Match   string `json:"match"`
	Type    string `json:"type"`
	Project string `json:"project"`
	Limit   int    `json:"limit"`
	Sort    string `json:"sort"`
	ID      string `json:"id"`
}

func (a toolArgs) filter() Filter {
	days := 14
	if a.Days != nil {
		days = *a.Days
	}
	if a.Since != "" && a.Days == nil {
		days = 0
	}
	return Filter{Days: days, Since: a.Since, Until: a.Until, Project: a.Project}
}

func callTool(st *store, name string, raw json.RawMessage) (any, error) {
	var a toolArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
	}
	switch name {
	case "efficiency_insights":
		return buildInsights(st.load(), a.filter()), nil
	case "list_sessions":
		return listSessions(st.load(), a.filter(), a.Sort, a.Limit), nil
	case "compare_periods":
		days := 14
		if a.Days != nil {
			days = *a.Days
		}
		return compare(st.load(), a.At, days, a.Project)
	case "find_commands":
		return commands(st.load(), a.filter(), a.Match, a.Sort, a.Limit)
	case "subagent_runs":
		return subagentRuns(st.load(), a.filter(), a.Type, a.Sort, a.Limit), nil
	case "interrupts":
		return interrupts(st.load(), a.filter(), a.Limit), nil
	case "get_session":
		for _, s := range st.load() {
			if s.ID == a.ID {
				return s, nil
			}
		}
		return nil, fmt.Errorf("no session with id %q", a.ID)
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

func listSessions(all []*Session, f Filter, order string, limit int) []sessionRow {
	rows := overview(f.apply(all)).Sessions
	switch order {
	case "tokens":
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Tokens.Total() > rows[j].Tokens.Total() })
	case "active":
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].ActiveSecs > rows[j].ActiveSecs })
	}
	if limit <= 0 {
		limit = 25
	}
	return top(rows, limit)
}
