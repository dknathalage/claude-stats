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
	"days":    map[string]any{"type": "integer", "description": "Only sessions active in the last N days. 0 = all time. Default 14."},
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
	return Filter{Days: days, Project: a.Project}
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
