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
	ID           string               `json:"id"`
	AgentType    string               `json:"agentType,omitempty"`
	Description  string               `json:"description,omitempty"`
	Start        time.Time            `json:"start"`
	End          time.Time            `json:"end"`
	WallSecs     float64              `json:"wallSecs"`
	ActiveSecs   float64              `json:"activeSecs"`
	Tokens       Tokens               `json:"tokens"`
	Requests     int                  `json:"requests"`
	ToolCalls    int                  `json:"toolCalls"`
	Tools        map[string]*ToolStat `json:"tools"`
	Bash         map[string]*ToolStat `json:"bash,omitempty"`
	Skills       map[string]int       `json:"skills,omitempty"`
	Models       map[string]int       `json:"models"`
	Prompts      int                  `json:"prompts"`
	Interrupts   int                  `json:"interrupts"`
	Compactions  int                  `json:"compactions"`
	APIErrors    int                  `json:"apiErrors"`
	PeakContext  int64                `json:"peakContext"`
	Reads        map[string]int       `json:"-"`
	ContextIn    map[string]int64     `json:"contextIn"` // est. tokens each tool's results added to context
	Commands     []CmdRun             `json:"-"`
	InterruptLog []*InterruptEvent    `json:"-"`
	Daily        map[string]Tokens    `json:"-"`
	stamps       []time.Time
	days         map[string]*Thread // the same stats split by local calendar day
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

	own       *Thread            // records written by this session itself
	inherited map[string]*Thread // records a fork copied from each parent session

	// Rolled up over main + subagents.
	Tokens     Tokens  `json:"tokens"`
	ActiveSecs float64 `json:"activeSecs"`
	WallSecs   float64 `json:"wallSecs"`
	ToolCalls  int     `json:"toolCalls"`
	Model      string  `json:"model"`
}

// CmdRun is one Bash call.
type CmdRun struct {
	At      time.Time `json:"at"`
	Key     string    `json:"key"`
	Command string    `json:"command"`
	Secs    float64   `json:"secs"`
	Error   bool      `json:"error"`
	Output  string    `json:"errorOutput,omitempty"`
	Thread  string    `json:"-"`
}

// InterruptEvent is the user stopping Claude mid-turn: what Claude was doing
// and what the user said next.
type InterruptEvent struct {
	At     time.Time `json:"at"`
	Before string    `json:"claudeWasDoing"`
	After  string    `json:"userSaidNext"`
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
	Pattern  string `json:"pattern"`
	URL      string `json:"url"`
	Query    string `json:"query"`
	Desc     string `json:"description"`
}

type record struct {
	SessionID   string          `json:"sessionId"`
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
	cmd        string
	at         time.Time
	day        string
}

type parser struct {
	id       string
	day      string             // local day of the latest timestamped record
	days     map[string]*Thread // stats are kept per day so queries can window by event time
	info     threadInfo
	msgUsage map[string]usage
	msgModel map[string]string
	msgDay   map[string]string
	pending  map[string]pendingTool
	agents   map[string]agentMeta // subagent id -> type/description, from Agent calls
	// A fork copies its parent's history into its own file, keeping the
	// parent's sessionId. Those records go to a child parser per parent so
	// the store can count them exactly once across all forks.
	own      string
	children map[string]*parser

	lastAction string          // what Claude did most recently, for interrupt context
	awaitNext  *InterruptEvent // interrupt waiting for the user's next words
}

func newParser(threadID, own string) *parser {
	return &parser{
		own:  own,
		id:   threadID,
		days: map[string]*Thread{},
		// Streaming writes the same assistant message once per content block,
		// so usage is keyed by message id and the last copy wins.
		msgUsage: map[string]usage{},
		msgModel: map[string]string{},
		msgDay:   map[string]string{},
		pending:  map[string]pendingTool{},
		agents:   map[string]agentMeta{},
	}
}

// parseThread reads one JSONL transcript. own is the id of the session the
// file belongs to; records stamped with another session id are returned
// separately, keyed by that id.
func parseThread(path, own string) (*Thread, threadInfo, map[string]agentMeta, map[string]*Thread, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, threadInfo{}, nil, nil, err
	}
	defer f.Close()

	p := newParser(strings.TrimSuffix(filepath.Base(path), ".jsonl"), own)
	if own != "" {
		p.children = map[string]*parser{}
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
			return nil, p.info, nil, nil, err
		}
	}
	inherited := map[string]*Thread{}
	for sid, c := range p.children {
		inherited[sid] = c.finish()
		for id, m := range c.agents {
			p.agents[id] = m
		}
	}
	return p.finish(), p.info, p.agents, inherited, nil
}

func newThread(id string) *Thread {
	return &Thread{
		ID:        id,
		Tools:     map[string]*ToolStat{},
		Bash:      map[string]*ToolStat{},
		Skills:    map[string]int{},
		Models:    map[string]int{},
		Reads:     map[string]int{},
		Daily:     map[string]Tokens{},
		ContextIn: map[string]int64{},
	}
}

// at is the stats bucket for one day.
func (p *parser) at(day string) *Thread {
	t := p.days[day]
	if t == nil {
		t = newThread(p.id)
		p.days[day] = t
	}
	return t
}

func (p *parser) finish() *Thread {
	// Calls that never got a result (interrupted, still running) still count.
	for _, pt := range p.pending {
		t := p.at(pt.day)
		t.tool(pt.name).Calls++
		if pt.bash != "" {
			t.bash(pt.bash).Calls++
		}
	}
	for id, u := range p.msgUsage {
		day := p.msgDay[id]
		t := p.at(day)
		tok := Tokens{u.Input, u.Output, u.CacheRead, u.CacheWrite}
		t.Tokens.Add(tok)
		if ctx := u.Input + u.CacheRead + u.CacheWrite; ctx > t.PeakContext {
			t.PeakContext = ctx
		}
		d := t.Daily[day]
		d.Add(tok)
		t.Daily[day] = d
		t.Requests++
		if m := p.msgModel[id]; m != "" && m != "<synthetic>" {
			t.Models[m]++
		}
	}
	all := make([]*Thread, 0, len(p.days))
	for _, t := range p.days {
		t.settle()
		all = append(all, t)
	}
	whole := combine(newThread(p.id), all...)
	whole.days = p.days
	return whole
}

// settle derives the time fields from the event stamps.
func (t *Thread) settle() {
	t.ActiveSecs = activeSecs(t.stamps)
	if len(t.stamps) > 0 {
		t.Start, t.End = t.stamps[0], t.stamps[len(t.stamps)-1]
		t.WallSecs = t.End.Sub(t.Start).Seconds()
	}
}

// combine returns a new thread with base's identity and the sum of base and
// extra, day buckets included.
func combine(base *Thread, extra ...*Thread) *Thread {
	t := newThread(base.ID)
	t.AgentType, t.Description = base.AgentType, base.Description
	for _, o := range append([]*Thread{base}, extra...) {
		t.Tokens.Add(o.Tokens)
		t.Requests += o.Requests
		t.ToolCalls += o.ToolCalls
		t.Prompts += o.Prompts
		t.Interrupts += o.Interrupts
		t.Compactions += o.Compactions
		t.APIErrors += o.APIErrors
		t.PeakContext = max(t.PeakContext, o.PeakContext)
		for k, v := range o.Tools {
			t.tool(k).merge(v)
		}
		for k, v := range o.Bash {
			t.bash(k).merge(v)
		}
		for k, n := range o.Skills {
			t.Skills[k] += n
		}
		for k, n := range o.Models {
			t.Models[k] += n
		}
		for k, n := range o.Reads {
			t.Reads[k] += n
		}
		for k, n := range o.ContextIn {
			t.ContextIn[k] += n
		}
		t.Commands = append(t.Commands, o.Commands...)
		t.InterruptLog = append(t.InterruptLog, o.InterruptLog...)
		for k, v := range o.Daily {
			d := t.Daily[k]
			d.Add(v)
			t.Daily[k] = d
		}
		t.stamps = append(t.stamps, o.stamps...)
		for day, dt := range o.days {
			if t.days == nil {
				t.days = map[string]*Thread{}
			}
			if t.days[day] == nil {
				t.days[day] = combine(dt)
			} else {
				t.days[day] = combine(t.days[day], dt)
			}
		}
	}
	t.stamps = append([]time.Time(nil), t.stamps...)
	t.settle()
	return t
}

// window is the part of t that happened on local days in [from, to)
// (YYYY-MM-DD; an empty bound is open), or nil if nothing did.
func window(t *Thread, from, to string) *Thread {
	var in []*Thread
	for day, dt := range t.days {
		if day == "" || day < from || (to != "" && day >= to) {
			continue
		}
		in = append(in, dt)
	}
	if len(in) == 0 {
		return nil
	}
	w := combine(newThread(t.ID), in...)
	w.AgentType, w.Description = t.AgentType, t.Description
	return w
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
	var rec record
	if json.Unmarshal(line, &rec) != nil {
		return
	}
	if p.children != nil && rec.SessionID != "" && rec.SessionID != p.own {
		c := p.children[rec.SessionID]
		if c == nil {
			c = newParser(p.id, rec.SessionID)
			p.children[rec.SessionID] = c
		}
		c.line(line)
		return
	}
	ts, tsErr := time.Parse(time.RFC3339Nano, rec.Timestamp)
	if tsErr == nil {
		p.day = ts.Local().Format("2006-01-02")
	}
	t := p.at(p.day)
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
			p.msgDay[key] = p.day
		}
		var blocks []block
		if json.Unmarshal(m.Content, &blocks) != nil {
			return
		}
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				p.lastAction = "said: " + clip(b.Text, 160)
			}
			if b.Type != "tool_use" {
				continue
			}
			if _, dup := p.pending[b.ID]; dup {
				continue
			}
			t.ToolCalls++
			var in toolInput
			json.Unmarshal(b.Input, &in)
			pt := pendingTool{name: b.Name, at: ts, day: p.day}
			p.lastAction = b.Name + ": " + clip(in.summary(b.Input), 160)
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
				pt.cmd = clip(in.Command, 400)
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
			p.interrupt(t, ts)
		} else if !rec.IsMeta && !strings.HasPrefix(s, "<") {
			t.Prompts++
			p.prompt(s)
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
				p.interrupt(t, ts)
			} else if !rec.IsMeta && !strings.HasPrefix(b.Text, "<") {
				prompt = true
				p.prompt(b.Text)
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
	t := p.at(pt.day)
	stats := []*ToolStat{t.tool(pt.name)}
	if pt.bash != "" {
		stats = append(stats, t.bash(pt.bash))
	}
	secs := 0.0
	if !pt.at.IsZero() && !at.IsZero() && at.After(pt.at) {
		secs = at.Sub(pt.at).Seconds()
	}
	sample := ""
	if b.IsError {
		sample = errorText(b.Content)
	}
	t.ContextIn[pt.name] += resultTokens(b.Content)
	if pt.bash != "" {
		t.Commands = append(t.Commands, CmdRun{At: pt.at, Key: pt.bash, Command: pt.cmd, Secs: secs, Error: b.IsError, Output: sample, Thread: p.id})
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
	own := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	main, info, launched, inherited, err := parseThread(path, own)
	if err != nil {
		return nil, err
	}
	s := &Session{
		ID:        own,
		Project:   projectName(filepath.Base(filepath.Dir(path)), info.cwd),
		Cwd:       info.cwd,
		Branch:    info.branch,
		Title:     info.title,
		Main:      main,
		own:       main,
		inherited: inherited,
	}
	if info.customTitle != "" {
		s.Title = info.customTitle
	}

	subDir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	files, _ := filepath.Glob(filepath.Join(subDir, "*.jsonl"))
	for _, f := range files {
		sub, _, _, _, err := parseThread(f, "")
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

func (p *parser) interrupt(t *Thread, at time.Time) {
	t.Interrupts++
	ev := &InterruptEvent{At: at, Before: p.lastAction}
	t.InterruptLog = append(t.InterruptLog, ev)
	p.awaitNext = ev
}

func (p *parser) prompt(text string) {
	if p.awaitNext != nil {
		p.awaitNext.After = clip(text, 300)
		p.awaitNext = nil
	}
}

// summary is a one-line description of a tool call's input.
func (in toolInput) summary(raw json.RawMessage) string {
	for _, s := range []string{in.Command, in.FilePath, in.Skill, in.Desc, in.Pattern, in.URL, in.Query} {
		if s != "" {
			return s
		}
	}
	return string(raw)
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// resultTokens estimates the tokens a tool result adds to context
// (~4 characters a token; an image is about 1,600).
func resultTokens(raw json.RawMessage) int64 {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return int64(len(s) / 4)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return int64(len(raw) / 4)
	}
	var n int64
	for _, b := range blocks {
		if b.Type == "image" {
			n += 1600
		} else {
			n += int64(len(b.Text) / 4)
		}
	}
	return n
}
