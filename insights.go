package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Filter narrows the sessions a query looks at. Time bounds cut by when
// events happened, not by session: a long session contributes only the days
// that fall inside the window.
type Filter struct {
	Days    int    // only the last N calendar days, today included; 0 = no limit
	Since   string // YYYY-MM-DD, inclusive
	Until   string // YYYY-MM-DD, exclusive
	Project string // matches project name or a substring of the cwd
}

func (f Filter) bounds() (from, to string) {
	from, to = f.Since, f.Until
	if f.Days > 0 {
		d := time.Now().AddDate(0, 0, -(f.Days - 1)).Format("2006-01-02")
		if d > from {
			from = d
		}
	}
	return from, to
}

func (f Filter) describe() string {
	from, to := f.bounds()
	w := "all time"
	switch {
	case from != "" && to != "":
		w = from + " to " + to + " (exclusive)"
	case from != "":
		w = "since " + from
	case to != "":
		w = "before " + to
	}
	if f.Project != "" {
		w += ", project " + f.Project
	}
	return w
}

func (f Filter) apply(sessions []*Session) []*Session {
	from, to := f.bounds()
	p := strings.ToLower(f.Project)
	var out []*Session
	for _, s := range sessions {
		if p != "" && strings.ToLower(s.Project) != p && !strings.Contains(strings.ToLower(s.Cwd), p) {
			continue
		}
		if from == "" && to == "" {
			out = append(out, s)
			continue
		}
		ns := *s
		ns.Main = window(s.Main, from, to)
		ns.Subagents = nil
		for _, sub := range s.Subagents {
			if w := window(sub, from, to); w != nil {
				ns.Subagents = append(ns.Subagents, w)
			}
		}
		if ns.Main == nil {
			if len(ns.Subagents) == 0 {
				continue
			}
			ns.Main = newThread(s.Main.ID)
		}
		ns.Start, ns.End = time.Time{}, time.Time{}
		ns.rollup(0)
		ns.Live = s.Live
		out = append(out, &ns)
	}
	return out
}

type namedStat struct {
	Name      string   `json:"name"`
	Calls     int      `json:"calls"`
	Errors    int      `json:"errors"`
	ErrorRate float64  `json:"errorRate"`
	Secs      float64  `json:"secs"`
	AvgSecs   float64  `json:"avgSecs"`
	Samples   []string `json:"errorSamples,omitempty"`
}

type skillRow struct {
	Name     string `json:"name"`
	Uses     int    `json:"uses"`
	Sessions int    `json:"sessions"`
}

type rereadRow struct {
	Path     string `json:"path"`
	Reads    int    `json:"reads"`
	Wasted   int    `json:"wastedReads"`
	Sessions int    `json:"sessions"`
}

type agentTypeRow struct {
	Name          string  `json:"name"`
	Runs          int     `json:"runs"`
	Tokens        int64   `json:"tokens"`
	OutputTokens  int64   `json:"outputTokens"`
	AvgTokens     int64   `json:"avgTokensPerRun"`
	AvgActiveSecs float64 `json:"avgActiveSecs"`
	ToolCalls     int     `json:"toolCalls"`
	ToolErrors    int     `json:"toolErrors"`
}

type sessionRef struct {
	ID         string  `json:"id"`
	Project    string  `json:"project"`
	Title      string  `json:"title"`
	End        string  `json:"end"`
	Tokens     int64   `json:"tokens"`
	ActiveSecs float64 `json:"activeSecs"`
	Value      float64 `json:"value"`
}

// Insights is the payload Claude reads to decide what to change in its skills
// and CLAUDE.md. Every list is sorted worst-first and capped.
type Insights struct {
	Window string `json:"window"`
	Totals struct {
		Sessions        int     `json:"sessions"`
		Prompts         int     `json:"prompts"`
		Tokens          Tokens  `json:"tokens"`
		TotalTokens     int64   `json:"totalTokens"`
		ActiveSecs      float64 `json:"activeSecs"`
		ToolCalls       int     `json:"toolCalls"`
		ToolErrors      int     `json:"toolErrors"`
		Interrupts      int     `json:"interrupts"`
		Compactions     int     `json:"compactions"`
		APIErrors       int     `json:"apiErrors"`
		TokensPerPrompt int64   `json:"tokensPerPrompt"`
		OutputPerPrompt int64   `json:"outputTokensPerPrompt"`
		SubagentShare   float64 `json:"subagentTokenShare"`
		CacheHitRate    float64 `json:"cacheHitRate"`
	} `json:"totals"`
	ToolsByTime     []namedStat    `json:"toolsByTime"`
	ToolsByErrors   []namedStat    `json:"toolsByErrors"`
	BashCommands    []namedStat    `json:"bashCommands"`
	Skills          []skillRow     `json:"skills"`
	Rereads         []rereadRow    `json:"rereadFiles"`
	AgentTypes      []agentTypeRow `json:"agentTypes"`
	MostInterrupted []sessionRef   `json:"mostInterruptedSessions"`
	MostCompacted   []sessionRef   `json:"mostCompactedSessions"`
	Heaviest        []sessionRef   `json:"heaviestSessions"`
	Hints           []string       `json:"hints"`
}

func buildInsights(all []*Session, f Filter) Insights {
	sessions := f.apply(all)
	var in Insights
	in.Window = f.describe()

	tools := map[string]*ToolStat{}
	bash := map[string]*ToolStat{}
	skills := map[string]*skillRow{}
	reads := map[string]*rereadRow{}
	agents := map[string]*agentTypeRow{}
	var subTokens int64
	var interrupted, compacted, heavy []sessionRef

	merge := func(dst map[string]*ToolStat, src map[string]*ToolStat) {
		for k, v := range src {
			if dst[k] == nil {
				dst[k] = &ToolStat{}
			}
			dst[k].merge(v)
		}
	}

	T := &in.Totals
	for _, s := range sessions {
		T.Sessions++
		T.Tokens.Add(s.Tokens)
		T.ActiveSecs += s.ActiveSecs
		T.Prompts += s.Main.Prompts
		ref := sessionRef{ID: s.ID, Project: s.Project, Title: s.Title, End: s.End.Format(time.RFC3339),
			Tokens: s.Tokens.Total(), ActiveSecs: s.ActiveSecs}

		sessSkills := map[string]bool{}
		sessReads := map[string]bool{}
		interrupts, compactions := 0, 0
		for i, t := range s.threads() {
			T.ToolCalls += t.ToolCalls
			T.Interrupts += t.Interrupts
			T.Compactions += t.Compactions
			T.APIErrors += t.APIErrors
			interrupts += t.Interrupts
			compactions += t.Compactions
			merge(tools, t.Tools)
			merge(bash, t.Bash)
			for k, n := range t.Skills {
				if skills[k] == nil {
					skills[k] = &skillRow{Name: k}
				}
				skills[k].Uses += n
				sessSkills[k] = true
			}
			for p, n := range t.Reads {
				if reads[p] == nil {
					reads[p] = &rereadRow{Path: p}
				}
				reads[p].Reads += n
				reads[p].Wasted += n - 1
				sessReads[p] = true
			}
			if i == 0 {
				continue
			}
			subTokens += t.Tokens.Total()
			a := agents[t.AgentType]
			if a == nil {
				a = &agentTypeRow{Name: t.AgentType}
				agents[t.AgentType] = a
			}
			a.Runs++
			a.Tokens += t.Tokens.Total()
			a.OutputTokens += t.Tokens.Output
			a.AvgActiveSecs += t.ActiveSecs
			a.ToolCalls += t.ToolCalls
			for _, ts := range t.Tools {
				a.ToolErrors += ts.Errors
			}
		}
		for k := range sessSkills {
			skills[k].Sessions++
		}
		for p := range sessReads {
			reads[p].Sessions++
		}
		if interrupts > 0 {
			r := ref
			r.Value = float64(interrupts)
			interrupted = append(interrupted, r)
		}
		if compactions > 0 {
			r := ref
			r.Value = float64(compactions)
			compacted = append(compacted, r)
		}
		r := ref
		r.Value = float64(ref.Tokens)
		heavy = append(heavy, r)
	}

	for _, ts := range tools {
		T.ToolErrors += ts.Errors
	}
	T.TotalTokens = T.Tokens.Total()
	if T.Prompts > 0 {
		T.TokensPerPrompt = T.TotalTokens / int64(T.Prompts)
		T.OutputPerPrompt = T.Tokens.Output / int64(T.Prompts)
	}
	if T.TotalTokens > 0 {
		T.SubagentShare = round(float64(subTokens) / float64(T.TotalTokens))
	}
	if denom := T.Tokens.Input + T.Tokens.CacheRead + T.Tokens.CacheWrite; denom > 0 {
		T.CacheHitRate = round(float64(T.Tokens.CacheRead) / float64(denom))
	}

	stats := toNamed(tools)
	in.ToolsByTime = top(sortBy(stats, func(a, b namedStat) bool { return a.Secs > b.Secs }), 15)
	errs := filterNamed(stats, func(n namedStat) bool { return n.Errors > 0 })
	in.ToolsByErrors = top(sortBy(errs, func(a, b namedStat) bool { return a.Errors > b.Errors }), 15)
	in.BashCommands = top(sortBy(toNamed(bash), func(a, b namedStat) bool { return a.Secs > b.Secs }), 25)

	for _, s := range skills {
		in.Skills = append(in.Skills, *s)
	}
	sort.Slice(in.Skills, func(i, j int) bool { return in.Skills[i].Uses > in.Skills[j].Uses })

	for _, r := range reads {
		if r.Wasted > 0 {
			in.Rereads = append(in.Rereads, *r)
		}
	}
	sort.Slice(in.Rereads, func(i, j int) bool { return in.Rereads[i].Wasted > in.Rereads[j].Wasted })
	in.Rereads = top(in.Rereads, 20)

	for _, a := range agents {
		a.AvgTokens = a.Tokens / int64(a.Runs)
		a.AvgActiveSecs = round(a.AvgActiveSecs / float64(a.Runs))
		in.AgentTypes = append(in.AgentTypes, *a)
	}
	sort.Slice(in.AgentTypes, func(i, j int) bool { return in.AgentTypes[i].Tokens > in.AgentTypes[j].Tokens })

	byValue := func(rs []sessionRef) []sessionRef {
		sort.Slice(rs, func(i, j int) bool { return rs[i].Value > rs[j].Value })
		return top(rs, 10)
	}
	in.MostInterrupted = byValue(interrupted)
	in.MostCompacted = byValue(compacted)
	in.Heaviest = byValue(heavy)
	in.Hints = hints(&in)
	return in
}

// hints are rule-of-thumb flags; they point at where to look, not at the fix.
func hints(in *Insights) []string {
	var h []string
	T := in.Totals
	if T.Sessions == 0 {
		return []string{"no sessions in this window"}
	}
	for _, t := range in.ToolsByErrors {
		if t.Calls >= 10 && t.ErrorRate >= 0.15 {
			h = append(h, fmt.Sprintf("%s fails %.0f%% of %d calls — look at the error samples; a CLAUDE.md note or a skill step may prevent the repeat.", t.Name, t.ErrorRate*100, t.Calls))
		}
	}
	for _, b := range in.BashCommands {
		if strings.HasPrefix(b.Name, "(wait loop") || b.Name == "sleep" {
			if b.Calls >= 5 {
				h = append(h, fmt.Sprintf("%s: %d runs, %.0f min spent polling — prefer one foreground command with a long timeout, or a background run that notifies on exit; write that rule into CLAUDE.md.", b.Name, b.Calls, b.Secs/60))
			}
			continue
		}
		if b.Calls >= 5 && b.ErrorRate >= 0.25 {
			h = append(h, fmt.Sprintf("`%s` fails %.0f%% of %d runs — document the right invocation (flags, cwd, env) in CLAUDE.md.", b.Name, b.ErrorRate*100, b.Calls))
		}
		if b.Calls >= 5 && b.AvgSecs >= 60 {
			h = append(h, fmt.Sprintf("`%s` averages %.0fs over %d runs (%.0f min total) — consider a narrower/faster variant (filtered tests, incremental build) and say so in CLAUDE.md.", b.Name, b.AvgSecs, b.Calls, b.Secs/60))
		}
	}
	for _, r := range in.Rereads {
		if r.Sessions >= 3 && r.Wasted >= 6 && !isImage(r.Path) {
			h = append(h, fmt.Sprintf("%s was re-read %d extra times across %d sessions — its key facts may belong in CLAUDE.md or a pattern file.", r.Path, r.Wasted, r.Sessions))
		}
	}
	if T.Sessions >= 5 && float64(T.Interrupts)/float64(T.Sessions) >= 0.5 {
		h = append(h, fmt.Sprintf("%d interrupts over %d sessions — read the most-interrupted sessions to find what Claude keeps getting wrong, then write it down as a rule.", T.Interrupts, T.Sessions))
	}
	if T.Compactions > 0 {
		h = append(h, fmt.Sprintf("%d context compactions — long sessions lose detail; delegate wide reads to subagents or split work into sessions.", T.Compactions))
	}
	if T.SubagentShare >= 0.6 {
		h = append(h, fmt.Sprintf("subagents use %.0f%% of all tokens — check agentTypes for runs that cost more than their result is worth.", T.SubagentShare*100))
	}
	if T.CacheHitRate > 0 && T.CacheHitRate < 0.7 {
		h = append(h, fmt.Sprintf("prompt-cache hit rate is %.0f%% — frequent context resets or CLAUDE.md churn defeat the cache.", T.CacheHitRate*100))
	}
	for _, a := range in.AgentTypes {
		if a.Runs >= 3 && a.ToolCalls > 0 && float64(a.ToolErrors)/float64(a.ToolCalls) >= 0.2 {
			h = append(h, fmt.Sprintf("subagent type %q hits tool errors on %.0f%% of calls — its prompt or definition likely lacks context.", a.Name, 100*float64(a.ToolErrors)/float64(a.ToolCalls)))
		}
	}
	if len(h) == 0 {
		h = append(h, "nothing crosses the alert thresholds in this window")
	}
	return h
}

func toNamed(m map[string]*ToolStat) []namedStat {
	out := make([]namedStat, 0, len(m))
	for k, v := range m {
		n := namedStat{Name: k, Calls: v.Calls, Errors: v.Errors, Secs: round(v.Secs), Samples: v.Samples}
		if v.Calls > 0 {
			n.ErrorRate = round(float64(v.Errors) / float64(v.Calls))
			n.AvgSecs = round(v.Secs / float64(v.Calls))
		}
		out = append(out, n)
	}
	return out
}

func sortBy(s []namedStat, less func(a, b namedStat) bool) []namedStat {
	out := append([]namedStat(nil), s...)
	sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}

func filterNamed(s []namedStat, keep func(namedStat) bool) []namedStat {
	var out []namedStat
	for _, n := range s {
		if keep(n) {
			out = append(out, n)
		}
	}
	return out
}

func top[T any](s []T, n int) []T {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func round(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }

func isImage(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".pdf":
		return true
	}
	return false
}
