package main

// Drill-down analyses: the questions that come after efficiency_insights
// points somewhere. Each one used to be an ad-hoc script over the JSONL files.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---- compare: did a change move the numbers? ----

type periodStats struct {
	Window          string             `json:"window"`
	Sessions        int                `json:"sessions"`
	ActiveHours     float64            `json:"activeHours"`
	Prompts         int                `json:"prompts"`
	TokensPerHour   float64            `json:"tokensPerActiveHour"`
	OutputPerHour   float64            `json:"outputTokensPerActiveHour"`
	OutputPerPrompt float64            `json:"outputTokensPerPrompt"`
	ToolErrorRate   float64            `json:"toolErrorRate"`
	InterruptsPerH  float64            `json:"interruptsPerActiveHour"`
	CompactionsPerH float64            `json:"compactionsPerActiveHour"`
	SubagentShare   float64            `json:"subagentTokenShare"`
	BashMinPerHour  map[string]float64 `json:"-"`
}

type metricChange struct {
	Metric string  `json:"metric"`
	Before float64 `json:"before"`
	After  float64 `json:"after"`
	Change string  `json:"change"`
}

type Comparison struct {
	At      string         `json:"at"`
	Before  periodStats    `json:"before"`
	After   periodStats    `json:"after"`
	Metrics []metricChange `json:"metrics"`
	// Shell command time per active hour, biggest movers first.
	Bash []metricChange `json:"bashMinutesPerActiveHour"`
	Note string         `json:"note"`
}

func period(all []*Session, f Filter) periodStats {
	in := buildInsights(all, f)
	T := in.Totals
	h := T.ActiveSecs / 3600
	ps := periodStats{Window: in.Window, Sessions: T.Sessions, ActiveHours: round(h), Prompts: T.Prompts,
		SubagentShare: T.SubagentShare, BashMinPerHour: map[string]float64{}}
	if h > 0 {
		ps.TokensPerHour = round(float64(T.TotalTokens) / h)
		ps.OutputPerHour = round(float64(T.Tokens.Output) / h)
		ps.InterruptsPerH = round(float64(T.Interrupts) / h)
		ps.CompactionsPerH = round(float64(T.Compactions) / h)
	}
	if T.Prompts > 0 {
		ps.OutputPerPrompt = round(float64(T.Tokens.Output) / float64(T.Prompts))
	}
	if T.ToolCalls > 0 {
		ps.ToolErrorRate = round(float64(T.ToolErrors) / float64(T.ToolCalls))
	}
	if h > 0 {
		// all Bash keys, not just the capped list in insights
		sums := map[string]float64{}
		for _, s := range f.apply(all) {
			for _, t := range s.threads() {
				for k, v := range t.Bash {
					sums[k] += v.Secs
				}
			}
		}
		for k, secs := range sums {
			ps.BashMinPerHour[k] = round(secs / 60 / h)
		}
	}
	return ps
}

func change(name string, a, b float64) metricChange {
	c := "n/a"
	if a != 0 {
		c = fmt.Sprintf("%+.0f%%", (b-a)/a*100)
	} else if b != 0 {
		c = "new"
	}
	return metricChange{name, a, b, c}
}

// compare contrasts the `days` days before `at` with the days from `at` on
// (to today, or `days` days if that is sooner). Rates are per active hour so
// periods of different length compare.
func compare(all []*Session, at string, days int, project string) (Comparison, error) {
	t, err := time.ParseInLocation("2006-01-02", at, time.Local)
	if err != nil {
		return Comparison{}, fmt.Errorf("at must be YYYY-MM-DD: %v", err)
	}
	if days <= 0 {
		days = 14
	}
	before := Filter{Since: t.AddDate(0, 0, -days).Format("2006-01-02"), Until: at, Project: project}
	after := Filter{Since: at, Until: t.AddDate(0, 0, days).Format("2006-01-02"), Project: project}
	c := Comparison{At: at, Before: period(all, before), After: period(all, after)}
	b, a := c.Before, c.After
	c.Metrics = []metricChange{
		change("tokensPerActiveHour", b.TokensPerHour, a.TokensPerHour),
		change("outputTokensPerActiveHour", b.OutputPerHour, a.OutputPerHour),
		change("outputTokensPerPrompt", b.OutputPerPrompt, a.OutputPerPrompt),
		change("toolErrorRate", b.ToolErrorRate, a.ToolErrorRate),
		change("interruptsPerActiveHour", b.InterruptsPerH, a.InterruptsPerH),
		change("compactionsPerActiveHour", b.CompactionsPerH, a.CompactionsPerH),
		change("subagentTokenShare", b.SubagentShare, a.SubagentShare),
	}
	keys := map[string]bool{}
	for k := range b.BashMinPerHour {
		keys[k] = true
	}
	for k := range a.BashMinPerHour {
		keys[k] = true
	}
	for k := range keys {
		x, y := b.BashMinPerHour[k], a.BashMinPerHour[k]
		if x >= 0.5 || y >= 0.5 {
			c.Bash = append(c.Bash, change(k, x, y))
		}
	}
	sort.Slice(c.Bash, func(i, j int) bool {
		di := c.Bash[i].After - c.Bash[i].Before
		dj := c.Bash[j].After - c.Bash[j].Before
		return abs(di) > abs(dj)
	})
	c.Bash = top(c.Bash, 20)
	if a.ActiveHours < 3 {
		c.Note = fmt.Sprintf("only %.1f active hours after %s: treat changes as noise until there is more data", a.ActiveHours, at)
	}
	return c, nil
}

func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

// ---- commands: what exactly were those Bash calls? ----

type commandRow struct {
	CmdRun
	Session string `json:"session"`
	Project string `json:"project"`
	Agent   string `json:"agent"`
}

type CommandReport struct {
	Match     string       `json:"match"`
	Window    string       `json:"window"`
	Runs      int          `json:"runs"`
	Errors    int          `json:"errors"`
	TotalMins float64      `json:"totalMinutes"`
	ByKey     []namedStat  `json:"byKey"`
	Samples   []commandRow `json:"samples"`
}

// commands lists Bash calls whose text or group key matches the regex.
// order: "slowest" (default), "recent" or "errors".
func commands(all []*Session, f Filter, match, order string, limit int) (CommandReport, error) {
	re, err := regexp.Compile(match)
	if err != nil {
		return CommandReport{}, fmt.Errorf("bad match regex: %v", err)
	}
	rep := CommandReport{Match: match, Window: f.describe()}
	var rows []commandRow
	keys := map[string]*ToolStat{}
	for _, s := range f.apply(all) {
		for _, t := range s.threads() {
			for _, c := range t.Commands {
				if !re.MatchString(c.Command) && !re.MatchString(c.Key) {
					continue
				}
				rows = append(rows, commandRow{c, s.ID, s.Project, agentName(t)})
				rep.Runs++
				rep.TotalMins += c.Secs / 60
				k := keys[c.Key]
				if k == nil {
					k = &ToolStat{}
					keys[c.Key] = k
				}
				k.Calls++
				k.Secs += c.Secs
				if c.Error {
					rep.Errors++
					k.Errors++
					if len(k.Samples) < 2 && c.Output != "" {
						k.Samples = append(k.Samples, c.Output)
					}
				}
			}
		}
	}
	rep.TotalMins = round(rep.TotalMins)
	rep.ByKey = top(sortBy(toNamed(keys), func(a, b namedStat) bool { return a.Secs > b.Secs }), 15)
	switch order {
	case "recent":
		sort.Slice(rows, func(i, j int) bool { return rows[i].At.After(rows[j].At) })
	case "errors":
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Error && !rows[j].Error })
	default:
		sort.Slice(rows, func(i, j int) bool { return rows[i].Secs > rows[j].Secs })
	}
	if limit <= 0 {
		limit = 20
	}
	rep.Samples = top(rows, limit)
	for i := range rep.Samples {
		rep.Samples[i].Secs = round(rep.Samples[i].Secs)
	}
	return rep, nil
}

func agentName(t *Thread) string {
	if t.AgentType == "" {
		return "main thread"
	}
	return t.AgentType
}

// ---- subagent runs: which ones were expensive, and why? ----

// waitTools are calls that only wait on or babysit other work.
var waitTools = map[string]bool{"TaskStop": true, "TaskOutput": true, "Monitor": true}

func isWaitBash(key string) bool {
	return strings.HasPrefix(key, "(wait loop") || key == "sleep" || strings.HasPrefix(key, "pgrep") ||
		key == "ps" || strings.HasPrefix(key, "pkill") || strings.HasPrefix(key, "kill")
}

type subagentRun struct {
	Session     string        `json:"session"`
	Project     string        `json:"project"`
	ID          string        `json:"id"`
	Type        string        `json:"type"`
	Description string        `json:"description"`
	Start       time.Time     `json:"start"`
	Tokens      int64         `json:"tokens"`
	Output      int64         `json:"outputTokens"`
	ActiveMins  float64       `json:"activeMinutes"`
	Requests    int           `json:"requests"`
	ToolCalls   int           `json:"toolCalls"`
	ToolErrors  int           `json:"toolErrors"`
	WaitCalls   int           `json:"waitCalls"` // wait loops, sleep, ps/pgrep/kill, TaskStop/TaskOutput/Monitor
	Compactions int           `json:"compactions"`
	PeakContext int64         `json:"peakContext"`
	ContextIn   []namedTokens `json:"contextInByTool"`
	TopBash     []namedStat   `json:"topBashByTime"`
}

type namedTokens struct {
	Name   string `json:"name"`
	Tokens int64  `json:"estTokens"`
}

type SubagentReport struct {
	Window       string        `json:"window"`
	Runs         int           `json:"runs"`
	Tokens       int64         `json:"tokens"`
	TopShare     float64       `json:"topRunsTokenShare"`
	WithCompacts int           `json:"runsThatCompacted"`
	Rows         []subagentRun `json:"top"`
}

// subagentRuns ranks individual subagent runs. order: "tokens" (default),
// "active", "errors" or "wait".
func subagentRuns(all []*Session, f Filter, agentType, order string, limit int) SubagentReport {
	rep := SubagentReport{Window: f.describe()}
	var rows []subagentRun
	for _, s := range f.apply(all) {
		for _, t := range s.Subagents {
			if agentType != "" && !strings.EqualFold(t.AgentType, agentType) {
				continue
			}
			r := subagentRun{Session: s.ID, Project: s.Project, ID: t.ID, Type: t.AgentType, Description: t.Description,
				Start: t.Start, Tokens: t.Tokens.Total(), Output: t.Tokens.Output, ActiveMins: round(t.ActiveSecs / 60),
				Requests: t.Requests, ToolCalls: t.ToolCalls, Compactions: t.Compactions, PeakContext: t.PeakContext}
			for name, ts := range t.Tools {
				r.ToolErrors += ts.Errors
				if waitTools[name] {
					r.WaitCalls += ts.Calls
				}
			}
			for k, b := range t.Bash {
				if isWaitBash(k) {
					r.WaitCalls += b.Calls
				}
			}
			for k, n := range t.ContextIn {
				r.ContextIn = append(r.ContextIn, namedTokens{k, n})
			}
			sort.Slice(r.ContextIn, func(i, j int) bool { return r.ContextIn[i].Tokens > r.ContextIn[j].Tokens })
			r.ContextIn = top(r.ContextIn, 6)
			r.TopBash = top(sortBy(toNamed(t.Bash), func(a, b namedStat) bool { return a.Secs > b.Secs }), 5)
			for i := range r.TopBash {
				r.TopBash[i].Samples = nil
			}
			rows = append(rows, r)
			rep.Runs++
			rep.Tokens += r.Tokens
			if r.Compactions > 0 {
				rep.WithCompacts++
			}
		}
	}
	switch order {
	case "active":
		sort.Slice(rows, func(i, j int) bool { return rows[i].ActiveMins > rows[j].ActiveMins })
	case "errors":
		sort.Slice(rows, func(i, j int) bool { return rows[i].ToolErrors > rows[j].ToolErrors })
	case "wait":
		sort.Slice(rows, func(i, j int) bool { return rows[i].WaitCalls > rows[j].WaitCalls })
	default:
		sort.Slice(rows, func(i, j int) bool { return rows[i].Tokens > rows[j].Tokens })
	}
	if limit <= 0 {
		limit = 15
	}
	rows = top(rows, limit)
	var topTok int64
	for _, r := range rows {
		topTok += r.Tokens
	}
	if rep.Tokens > 0 {
		rep.TopShare = round(float64(topTok) / float64(rep.Tokens))
	}
	rep.Rows = rows
	return rep
}

// ---- interrupts: what was Claude doing when the user stopped it? ----

type interruptRow struct {
	InterruptEvent
	Session string `json:"session"`
	Project string `json:"project"`
	Title   string `json:"title"`
	Agent   string `json:"agent"`
}

type InterruptReport struct {
	Window  string         `json:"window"`
	Count   int            `json:"count"`
	Events  []interruptRow `json:"events"`
	Reading string         `json:"howToRead"`
}

func interrupts(all []*Session, f Filter, limit int) InterruptReport {
	rep := InterruptReport{Window: f.describe(),
		Reading: "userSaidNext is the best evidence of why: a correction means Claude went the wrong way (write a rule); " +
			"new information or scope means the user was steering (no rule needed); an empty value means they stopped without saying."}
	var rows []interruptRow
	for _, s := range f.apply(all) {
		for _, t := range s.threads() {
			for _, e := range t.InterruptLog {
				rows = append(rows, interruptRow{*e, s.ID, s.Project, s.Title, agentName(t)})
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].At.After(rows[j].At) })
	rep.Count = len(rows)
	if limit <= 0 {
		limit = 30
	}
	rep.Events = top(rows, limit)
	return rep
}
