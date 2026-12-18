package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// activeGap is the longest pause between two events that still counts as
// "active" time. Longer pauses are treated as the user being away.
const activeGap = 5 * time.Minute

type Tokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
}

func (t *Tokens) Add(o Tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
}

func (t Tokens) Total() int64 { return t.Input + t.Output + t.CacheRead + t.CacheWrite }

// ToolStat is how often a tool (or Bash command) ran, failed, and how long it
// took between the call and its result.
type ToolStat struct {
	Calls   int      `json:"calls"`
	Errors  int      `json:"errors"`
	Secs    float64  `json:"secs"`
	Samples []string `json:"errorSamples,omitempty"`
}

func (a *ToolStat) merge(b *ToolStat) {
	a.Calls += b.Calls
	a.Errors += b.Errors
	a.Secs += b.Secs
	for _, s := range b.Samples {
		if len(a.Samples) < 3 {
			a.Samples = append(a.Samples, s)
		}
	}
}

// Thread is the stats for one transcript: the main session or one subagent.
type Thread struct {
	ID          string               `json:"id"`
	AgentType   string               `json:"agentType,omitempty"`
	Description string               `json:"description,omitempty"`
	Start       time.Time            `json:"start"`
	End         time.Time            `json:"end"`
	WallSecs    float64              `json:"wallSecs"`
	ActiveSecs  float64              `json:"activeSecs"`
	Tokens      Tokens               `json:"tokens"`
	Requests    int                  `json:"requests"`
	ToolCalls   int                  `json:"toolCalls"`
	Tools       map[string]*ToolStat `json:"tools"`
	Bash        map[string]*ToolStat `json:"bash,omitempty"`
	Skills      map[string]int       `json:"skills,omitempty"`
	Models      map[string]int       `json:"models"`
	Prompts     int                  `json:"prompts"`
	Interrupts  int                  `json:"interrupts"`
	Compactions int                  `json:"compactions"`
	APIErrors   int                  `json:"apiErrors"`
	PeakContext int64                `json:"peakContext"`
	Reads       map[string]int       `json:"-"`
	Daily       map[string]Tokens    `json:"-"`
	stamps      []time.Time
}

type Session struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Cwd       string    `json:"cwd"`
	Branch    string    `json:"branch"`
	Title     string    `json:"title"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Live      bool      `json:"live"`
	Main      *Thread   `json:"main"`
	Subagents []*Thread `json:"subagents"`

	// Rolled up over main + subagents.
	Tokens     Tokens  `json:"tokens"`
	ActiveSecs float64 `json:"activeSecs"`
	WallSecs   float64 `json:"wallSecs"`
	ToolCalls  int     `json:"toolCalls"`
	Model      string  `json:"model"`
}

type usage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

type block struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Text      string          `json:"text"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

type toolInput struct {
	Skill    string `json:"skill"`
	FilePath string `json:"file_path"`
	Command  string `json:"command"`
	Subagent string `json:"subagent_type"`
	Desc     string `json:"description"`
}

type record struct {
	Type        string          `json:"type"`
	Subtype     string          `json:"subtype"`
	Timestamp   string          `json:"timestamp"`
	Cwd         string          `json:"cwd"`
	GitBranch   string          `json:"gitBranch"`
	AiTitle     string          `json:"aiTitle"`
	CustomTitle string          `json:"customTitle"`
	Summary     string          `json:"summary"`
	IsMeta      bool            `json:"isMeta"`
	ToolResult  json.RawMessage `json:"toolUseResult"`
	Message     *struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Usage   *usage          `json:"usage"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type threadInfo struct {
	cwd, branch, title, customTitle string
}

type pendingTool struct {
	name, bash string
	agent      agentMeta // for Agent/Task calls
	at         time.Time
}

type parser struct {
	t        *Thread
	info     threadInfo
	msgUsage map[string]usage
	msgModel map[string]string
	msgDay   map[string]string
	pending  map[string]pendingTool
	agents   map[string]agentMeta // subagent id -> type/description, from Agent calls
}

// parseThread reads one JSONL transcript.
func parseThread(path string) (*Thread, threadInfo, error) {
	t, info, _, err := parseThreadAgents(path)
	return t, info, err
}

// parseThreadAgents also returns what the thread's Agent calls say about the
// subagents they launched; older logs have no .meta.json for them.
func parseThreadAgents(path string) (*Thread, threadInfo, map[string]agentMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, threadInfo{}, nil, err
	}
	defer f.Close()

	p := &parser{
		t: &Thread{
			ID:     strings.TrimSuffix(filepath.Base(path), ".jsonl"),
			Tools:  map[string]*ToolStat{},
			Bash:   map[string]*ToolStat{},
			Skills: map[string]int{},
			Models: map[string]int{},
			Reads:  map[string]int{},
			Daily:  map[string]Tokens{},
		},
		// Streaming writes the same assistant message once per content block,
		// so usage is keyed by message id and the last copy wins.
		msgUsage: map[string]usage{},
		msgModel: map[string]string{},
		msgDay:   map[string]string{},
		pending:  map[string]pendingTool{},
		agents:   map[string]agentMeta{},
	}

	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			p.line(line)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, p.info, nil, err
		}
	}

	t := p.t
	// Calls that never got a result (interrupted, still running) still count.
	for _, pt := range p.pending {
		t.tool(pt.name).Calls++
		if pt.bash != "" {
			t.bash(pt.bash).Calls++
		}
	}
	for id, u := range p.msgUsage {
		tok := Tokens{u.Input, u.Output, u.CacheRead, u.CacheWrite}
		t.Tokens.Add(tok)
		if ctx := u.Input + u.CacheRead + u.CacheWrite; ctx > t.PeakContext {
			t.PeakContext = ctx
		}
		d := t.Daily[p.msgDay[id]]
		d.Add(tok)
		t.Daily[p.msgDay[id]] = d
		t.Requests++
		if m := p.msgModel[id]; m != "" && m != "<synthetic>" {
			t.Models[m]++
		}
	}
	t.ActiveSecs = activeSecs(t.stamps)
	if len(t.stamps) > 0 {
		t.Start, t.End = t.stamps[0], t.stamps[len(t.stamps)-1]
		t.WallSecs = t.End.Sub(t.Start).Seconds()
	}
	return t, p.info, p.agents, nil
}

func (t *Thread) tool(name string) *ToolStat {
	if t.Tools[name] == nil {
		t.Tools[name] = &ToolStat{}
	}
	return t.Tools[name]
}

func (t *Thread) bash(cmd string) *ToolStat {
	if t.Bash[cmd] == nil {
		t.Bash[cmd] = &ToolStat{}
	}
	return t.Bash[cmd]
}

func (p *parser) line(line []byte) {
	t := p.t
	var rec record
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	switch rec.Type {
	case "ai-title":
		p.info.title = rec.AiTitle
		return
	case "custom-title":
		p.info.customTitle = rec.CustomTitle
		return
	case "summary":
		if p.info.title == "" {
			p.info.title = rec.Summary
		}
		return
	case "system":
		switch rec.Subtype {
		case "compact_boundary":
			t.Compactions++
		case "api_error":
			t.APIErrors++
		}
		return
	case "user", "assistant":
	default:
		return
	}

	ts, tsErr := time.Parse(time.RFC3339Nano, rec.Timestamp)
	if tsErr == nil {
		t.stamps = append(t.stamps, ts)
	}
	if rec.Cwd != "" {
		p.info.cwd = rec.Cwd
	}
	if rec.GitBranch != "" {
		p.info.branch = rec.GitBranch
	}
	if rec.Message == nil {
		return
	}
	m := rec.Message

	if rec.Type == "assistant" {
		key := m.ID
		if key == "" {
			key = rec.Timestamp
		}
		if m.Usage != nil {
			p.msgUsage[key] = *m.Usage
			p.msgModel[key] = m.Model
			if tsErr == nil {
				p.msgDay[key] = ts.Local().Format("2006-01-02")
			}
		}
		var blocks []block
		if json.Unmarshal(m.Content, &blocks) != nil {
			return
		}
		for _, b := range blocks {
			if b.Type != "tool_use" {
				continue
			}
			if _, dup := p.pending[b.ID]; dup {
				continue
			}
			t.ToolCalls++
			var in toolInput
			json.Unmarshal(b.Input, &in)
			pt := pendingTool{name: b.Name, at: ts}
			switch b.Name {
			case "Skill":
				if in.Skill != "" {
					t.Skills[in.Skill]++
				}
			case "Read":
				if in.FilePath != "" {
					t.Reads[in.FilePath]++
				}
			case "Bash":
				pt.bash = bashKey(in.Command)
			case "Agent", "Task":
				pt.agent = agentMeta{AgentType: in.Subagent, Description: in.Desc}
				if pt.agent.AgentType == "" {
					pt.agent.AgentType = "general-purpose"
				}
			}
			p.pending[b.ID] = pt
		}
		return
	}

	// User records carry real prompts, tool results and interrupt markers.
	c := m.Content
	if len(c) > 0 && c[0] == '"' {
		var s string
		if json.Unmarshal(c, &s) != nil {
			return
		}
		if strings.HasPrefix(s, "[Request interrupted") {
			t.Interrupts++
		} else if !rec.IsMeta && !strings.HasPrefix(s, "<") {
			t.Prompts++
		}
		return
	}
	var blocks []block
	if json.Unmarshal(c, &blocks) != nil {
		return
	}
	prompt := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			if pt, ok := p.pending[b.ToolUseID]; ok && pt.agent.AgentType != "" && len(rec.ToolResult) > 0 {
				var r struct {
					AgentID string `json:"agentId"`
				}
				if json.Unmarshal(rec.ToolResult, &r) == nil && r.AgentID != "" {
					p.agents[r.AgentID] = pt.agent
				}
			}
			p.result(b, ts)
		case "text":
			if strings.HasPrefix(b.Text, "[Request interrupted") {
				t.Interrupts++
			} else if !rec.IsMeta && !strings.HasPrefix(b.Text, "<") {
				prompt = true
			}
		}
	}
	if prompt {
		t.Prompts++
	}
}

func (p *parser) result(b block, at time.Time) {
	pt, ok := p.pending[b.ToolUseID]
	if !ok {
		return
	}
	delete(p.pending, b.ToolUseID)
	stats := []*ToolStat{p.t.tool(pt.name)}
	if pt.bash != "" {
		stats = append(stats, p.t.bash(pt.bash))
	}
	secs := 0.0
	if !pt.at.IsZero() && !at.IsZero() && at.After(pt.at) {
		secs = at.Sub(pt.at).Seconds()
	}
	sample := ""
	if b.IsError {
		sample = errorText(b.Content)
	}
	for _, s := range stats {
		s.Calls++
		s.Secs += secs
		if b.IsError {
			s.Errors++
			if len(s.Samples) < 3 && sample != "" {
				s.Samples = append(s.Samples, sample)
			}
		}
	}
}

func errorText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		var blocks []block
		if json.Unmarshal(raw, &blocks) == nil {
			for _, b := range blocks {
				if b.Text != "" {
					s = b.Text
					break
				}
			}
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// bashKey groups commands by program and subcommand, e.g. "go test", "git status".
// Leading `cd dir &&` and env assignments are dropped; shell loops that wait on
// something get their own buckets so polling shows up as one line.
func bashKey(cmd string) string {
	fields := strings.Fields(cmd)
	for len(fields) > 0 {
		f := fields[0]
		if f == "cd" || f == "pushd" {
			i := 1
			for i < len(fields) && fields[i] != "&&" && fields[i] != ";" && !strings.HasSuffix(fields[i], ";") {
				i++
			}
			if i >= len(fields)-1 {
				return "cd"
			}
			fields = fields[i+1:]
			continue
		}
		if strings.Contains(f, "=") && !strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "=") {
			fields = fields[1:]
			continue
		}
		break
	}
	if len(fields) == 0 {
		return "(empty)"
	}
	switch fields[0] {
	case "until", "while":
		return "(wait loop: " + fields[0] + ")"
	case "for":
		return "(for loop)"
	case "sleep":
		return "sleep"
	}
	key := filepath.Base(fields[0])
	if len(fields) > 1 {
		sub := fields[1]
		if !strings.HasPrefix(sub, "-") && !strings.ContainsAny(sub, "/.\"'$|&;<>=") && len(sub) < 24 {
			key += " " + sub
		}
	}
	return key
}

type agentMeta struct {
	AgentType   string `json:"agentType"`
	Description string `json:"description"`
}

func parseSession(path string, liveWindow time.Duration) (*Session, error) {
	main, info, launched, err := parseThreadAgents(path)
	if err != nil {
		return nil, err
	}
	s := &Session{
		ID:      main.ID,
		Project: projectName(filepath.Base(filepath.Dir(path)), info.cwd),
		Cwd:     info.cwd,
		Branch:  info.branch,
		Title:   info.title,
		Main:    main,
	}
	if info.customTitle != "" {
		s.Title = info.customTitle
	}

	subDir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	files, _ := filepath.Glob(filepath.Join(subDir, "*.jsonl"))
	for _, f := range files {
		sub, _, err := parseThread(f)
		if err != nil || sub.Tokens.Total() == 0 {
			continue
		}
		sub.ID = strings.TrimPrefix(sub.ID, "agent-")
		if b, err := os.ReadFile(strings.TrimSuffix(f, ".jsonl") + ".meta.json"); err == nil {
			var m agentMeta
			if json.Unmarshal(b, &m) == nil {
				sub.AgentType, sub.Description = m.AgentType, m.Description
			}
		}
		if sub.AgentType == "" {
			if m, ok := launched[sub.ID]; ok {
				sub.AgentType, sub.Description = m.AgentType, m.Description
			} else {
				sub.AgentType = "unknown"
			}
		}
		s.Subagents = append(s.Subagents, sub)
	}
	sort.Slice(s.Subagents, func(i, j int) bool { return s.Subagents[i].Start.Before(s.Subagents[j].Start) })

	s.rollup(liveWindow)
	return s, nil
}

func (s *Session) threads() []*Thread { return append([]*Thread{s.Main}, s.Subagents...) }

func (s *Session) rollup(liveWindow time.Duration) {
	all := s.threads()
	s.Tokens, s.ToolCalls = Tokens{}, 0
	models := map[string]int{}
	for _, t := range all {
		s.Tokens.Add(t.Tokens)
		s.ToolCalls += t.ToolCalls
		if !t.Start.IsZero() && (s.Start.IsZero() || t.Start.Before(s.Start)) {
			s.Start = t.Start
		}
		if t.End.After(s.End) {
			s.End = t.End
		}
		for m, n := range t.Models {
			models[m] += n
		}
	}
	s.ActiveSecs = mergedActive(all)
	if !s.Start.IsZero() {
		s.WallSecs = s.End.Sub(s.Start).Seconds()
	}
	best := 0
	for m, n := range models {
		if n > best || (n == best && m < s.Model) {
			s.Model, best = m, n
		}
	}
	s.Live = time.Since(s.End) < liveWindow
}

// activeSecs sorts the stamps in place and sums every gap no longer than activeGap.
func activeSecs(stamps []time.Time) float64 {
	sort.Slice(stamps, func(i, j int) bool { return stamps[i].Before(stamps[j]) })
	var secs float64
	for i := 1; i < len(stamps); i++ {
		if gap := stamps[i].Sub(stamps[i-1]); gap <= activeGap {
			secs += gap.Seconds()
		}
	}
	return secs
}

// mergedActive is wall-clock time in which any thread was working. Subagents
// often run in parallel with each other and the main thread, so their own
// active times are not summed.
func mergedActive(all []*Thread) float64 {
	var stamps []time.Time
	for _, t := range all {
		stamps = append(stamps, t.stamps...)
	}
	return activeSecs(stamps)
}

// projectName prefers the last path element of the working directory.
func projectName(dir, cwd string) string {
	if cwd != "" {
		return filepath.Base(cwd)
	}
	return dir
}
