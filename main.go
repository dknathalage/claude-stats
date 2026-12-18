// claude-stats opens a local dashboard of Claude Code sessions: token usage per
// session and per subagent, time spent, tools and models used.
package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

const version = "0.1.0"

const usageText = `claude-stats — token usage and time spent across Claude Code sessions and subagents.

Usage:
  claude-stats [dashboard]   open the live web dashboard (default)
  claude-stats summary       print a table of recent sessions
  claude-stats insights      print efficiency insights as JSON (for Claude / scripts)
  claude-stats sessions      print sessions as JSON
  claude-stats session ID    print one session, with its subagents, as JSON
  claude-stats compare --at YYYY-MM-DD [--days N]
                             before/after a change: rates per active hour, shell time movers
  claude-stats commands --match REGEX [--sort slowest|recent|errors]
                             the actual Bash calls behind a pattern, with timing and errors
  claude-stats subagent-runs [--type T] [--sort tokens|active|errors|wait]
                             costliest subagent runs: waiting calls, what filled their context
  claude-stats interrupts    what Claude was doing at each interrupt, and what the user said next
  claude-stats mcp           run as an MCP server on stdio

Flags (any subcommand):
`

func main() {
	home, _ := os.UserHomeDir()
	cmd := "dashboard"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}

	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	root := fs.String("root", filepath.Join(home, ".claude", "projects"), "Claude Code projects directory")
	port := fs.Int("port", 0, "dashboard: port to serve on (0 picks a free one)")
	noOpen := fs.Bool("no-open", false, "dashboard: do not open the browser")
	live := fs.Duration("live", 5*time.Minute, "a session with activity this recent counts as current")
	days := fs.Int("days", 14, "only events in the last N calendar days, today included (0 = no limit)")
	project := fs.String("project", "", "only sessions whose project name or cwd matches")
	since := fs.String("since", "", "only events on or after this local date (YYYY-MM-DD)")
	until := fs.String("until", "", "only events before this local date (YYYY-MM-DD)")
	limit := fs.Int("limit", 0, "max rows (default depends on the command)")
	order := fs.String("sort", "", "sort order (see each command)")
	at := fs.String("at", "", "compare: the date the change took effect (YYYY-MM-DD)")
	match := fs.String("match", ".", "commands: regex over the command text or its group key")
	agentType := fs.String("type", "", "subagent-runs: only this agent type")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, usageText)
		fs.PrintDefaults()
	}
	// allow `session ID -flags` as well as `session -flags ID`
	var positional []string
	for len(args) > 0 {
		fs.Parse(args)
		args = fs.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}

	st := &store{root: *root, live: *live, cache: map[string]*cached{}}
	f := Filter{Days: *days, Since: *since, Until: *until, Project: *project}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")

	switch cmd {
	case "dashboard", "serve":
		serve(st, *port, !*noOpen)
	case "summary":
		start := time.Now()
		printSummary(f.apply(st.load()), time.Since(start))
	case "insights":
		enc.Encode(buildInsights(st.load(), f))
	case "sessions":
		enc.Encode(listSessions(st.load(), f, *order, *limit))
	case "session":
		if len(positional) == 0 {
			log.Fatal("usage: claude-stats session ID")
		}
		res, err := callTool(st, "get_session", json.RawMessage(fmt.Sprintf("{%q:%q}", "id", positional[0])))
		if err != nil {
			log.Fatal(err)
		}
		enc.Encode(res)
	case "compare":
		c, err := compare(st.load(), *at, *days, *project)
		if err != nil {
			log.Fatal(err)
		}
		enc.Encode(c)
	case "commands":
		r, err := commands(st.load(), f, *match, *order, *limit)
		if err != nil {
			log.Fatal(err)
		}
		enc.Encode(r)
	case "subagent-runs":
		enc.Encode(subagentRuns(st.load(), f, *agentType, *order, *limit))
	case "interrupts":
		enc.Encode(interrupts(st.load(), f, *limit))
	case "mcp":
		runMCP(st)
	case "help", "-h", "--help":
		fs.Usage()
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		fs.Usage()
		os.Exit(2)
	}
}

func filterFrom(r *http.Request) Filter {
	q := r.URL.Query()
	days, _ := strconv.Atoi(q.Get("days"))
	return Filter{Days: days, Since: q.Get("since"), Until: q.Get("until"), Project: q.Get("project")}
}

func serve(st *store, port int, open bool) {
	log.Printf("scanning %s ...", st.root)
	start := time.Now()
	n := len(st.load())
	log.Printf("indexed %d sessions in %s", n, time.Since(start).Round(time.Millisecond))

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(dashboardHTML)
	})
	mux.HandleFunc("/api/overview", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, overview(filterFrom(r).apply(st.load())))
	})
	mux.HandleFunc("/api/insights", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, buildInsights(st.load(), filterFrom(r)))
	})
	mux.HandleFunc("/api/sessions", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		writeJSON(w, listSessions(st.load(), filterFrom(r), r.URL.Query().Get("sort"), limit))
	})
	mux.HandleFunc("/api/session", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		for _, s := range st.load() {
			if s.ID == id {
				writeJSON(w, s)
				return
			}
		}
		http.NotFound(w, r)
	})

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		log.Fatal(err)
	}
	url := "http://" + ln.Addr().String() + "/"
	log.Printf("dashboard at %s  (Ctrl+C to stop)", url)
	if open {
		openBrowser(url)
	}
	log.Fatal(http.Serve(ln, mux))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("could not open browser: %v", err)
	}
}

// ---- store: parse transcripts once, re-parse only the ones that changed ----

type cached struct {
	stamp   string
	session *Session
}

type store struct {
	root  string
	live  time.Duration
	mu    sync.Mutex
	cache map[string]*cached
}

// fingerprint changes whenever the session file or any of its subagent files change.
func fingerprint(path string) string {
	var b strings.Builder
	add := func(p string) {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%d:%d;", fi.Size(), fi.ModTime().UnixNano())
		}
	}
	add(path)
	subs, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "*.jsonl"))
	for _, s := range subs {
		add(s)
	}
	return b.String()
}

func (st *store) load() []*Session {
	st.mu.Lock()
	defer st.mu.Unlock()

	paths, _ := filepath.Glob(filepath.Join(st.root, "*", "*.jsonl"))
	type job struct{ path, stamp string }
	var jobs []job
	seen := map[string]bool{}
	for _, p := range paths {
		seen[p] = true
		fp := fingerprint(p)
		if c, ok := st.cache[p]; ok && c.stamp == fp {
			continue
		}
		jobs = append(jobs, job{p, fp})
	}
	for p := range st.cache {
		if !seen[p] {
			delete(st.cache, p)
		}
	}

	results := make([]*cached, len(jobs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.NumCPU())
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, j job) {
			defer wg.Done()
			defer func() { <-sem }()
			if s, err := parseSession(j.path, st.live); err == nil {
				results[i] = &cached{j.stamp, s}
			}
		}(i, j)
	}
	wg.Wait()
	for i, j := range jobs {
		if results[i] != nil {
			st.cache[j.path] = results[i]
		}
	}

	// History a fork copied from its parent is counted by the parent when its
	// transcript is on disk, otherwise by exactly one fork (the lowest id).
	onDisk := map[string]bool{}
	for _, c := range st.cache {
		onDisk[c.session.ID] = true
	}
	owner := map[string]string{}
	for _, c := range st.cache {
		for sid := range c.session.inherited {
			if !onDisk[sid] && (owner[sid] == "" || c.session.ID < owner[sid]) {
				owner[sid] = c.session.ID
			}
		}
	}

	out := make([]*Session, 0, len(st.cache))
	for _, c := range st.cache {
		var extra []*Thread
		for sid, t := range c.session.inherited {
			if owner[sid] == c.session.ID {
				extra = append(extra, t)
			}
		}
		s := *c.session // copy: earlier callers may still hold the previous one
		s.Main = combine(s.own, extra...)
		s.rollup(st.live)
		if s.Tokens.Total() == 0 {
			continue // empty or never-answered sessions
		}
		out = append(out, &s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].End.After(out[j].End) })
	return out
}

// ---- overview payload ----

type sessionRow struct {
	ID         string  `json:"id"`
	Project    string  `json:"project"`
	Title      string  `json:"title"`
	Branch     string  `json:"branch"`
	Model      string  `json:"model"`
	Start      string  `json:"start"`
	End        string  `json:"end"`
	Live       bool    `json:"live"`
	Tokens     Tokens  `json:"tokens"`
	MainTokens Tokens  `json:"mainTokens"`
	SubTokens  Tokens  `json:"subTokens"`
	Subagents  int     `json:"subagents"`
	ToolCalls  int     `json:"toolCalls"`
	Prompts    int     `json:"prompts"`
	ActiveSecs float64 `json:"activeSecs"`
	WallSecs   float64 `json:"wallSecs"`
}

type dayRow struct {
	Day    string `json:"day"`
	Tokens Tokens `json:"tokens"`
}

type groupRow struct {
	Name       string  `json:"name"`
	Count      int     `json:"count"`
	Tokens     Tokens  `json:"tokens"`
	ActiveSecs float64 `json:"activeSecs"`
}

type overviewPayload struct {
	Generated  time.Time    `json:"generated"`
	Sessions   []sessionRow `json:"sessions"`
	Daily      []dayRow     `json:"daily"`
	AgentTypes []groupRow   `json:"agentTypes"`
	Projects   []groupRow   `json:"projects"`
}

func overview(sessions []*Session) overviewPayload {
	p := overviewPayload{Generated: time.Now()}
	daily := map[string]Tokens{}
	agents := map[string]*groupRow{}
	projects := map[string]*groupRow{}
	group := func(m map[string]*groupRow, name string) *groupRow {
		if m[name] == nil {
			m[name] = &groupRow{Name: name}
		}
		return m[name]
	}
	addDaily := func(t *Thread) {
		for d, tok := range t.Daily {
			x := daily[d]
			x.Add(tok)
			daily[d] = x
		}
	}

	for _, s := range sessions {
		row := sessionRow{
			ID: s.ID, Project: s.Project, Title: s.Title, Branch: s.Branch, Model: s.Model,
			Start: s.Start.Format(time.RFC3339), End: s.End.Format(time.RFC3339), Live: s.Live,
			Tokens: s.Tokens, MainTokens: s.Main.Tokens, Subagents: len(s.Subagents),
			ToolCalls: s.ToolCalls, Prompts: s.Main.Prompts, ActiveSecs: s.ActiveSecs, WallSecs: s.WallSecs,
		}
		addDaily(s.Main)
		m := group(agents, "main thread")
		m.Count++
		m.Tokens.Add(s.Main.Tokens)
		m.ActiveSecs += s.Main.ActiveSecs
		for _, sub := range s.Subagents {
			row.SubTokens.Add(sub.Tokens)
			addDaily(sub)
			g := group(agents, sub.AgentType)
			g.Count++
			g.Tokens.Add(sub.Tokens)
			g.ActiveSecs += sub.ActiveSecs
		}
		pr := group(projects, s.Project)
		pr.Count++
		pr.Tokens.Add(s.Tokens)
		pr.ActiveSecs += s.ActiveSecs
		p.Sessions = append(p.Sessions, row)
	}

	for d, t := range daily {
		if d != "" {
			p.Daily = append(p.Daily, dayRow{d, t})
		}
	}
	sort.Slice(p.Daily, func(i, j int) bool { return p.Daily[i].Day < p.Daily[j].Day })
	p.AgentTypes = sortedGroups(agents)
	p.Projects = sortedGroups(projects)
	return p
}

func sortedGroups(m map[string]*groupRow) []groupRow {
	out := make([]groupRow, 0, len(m))
	for _, g := range m {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tokens.Total() > out[j].Tokens.Total() })
	return out
}

// ---- text summary ----

func printSummary(sessions []*Session, took time.Duration) {
	var total Tokens
	var active float64
	fmt.Printf("%-3s %-17s %-22s %-40s %10s %8s %5s\n", "", "LAST ACTIVE", "PROJECT", "TITLE", "TOKENS", "ACTIVE", "SUBS")
	for _, s := range sessions {
		total.Add(s.Tokens)
		active += s.ActiveSecs
		live := ""
		if s.Live {
			live = "●"
		}
		fmt.Printf("%-3s %-17s %-22s %-40s %10s %8s %5d\n", live, s.End.Local().Format("2006-01-02 15:04"),
			trunc(s.Project, 22), trunc(s.Title, 40), human(s.Tokens.Total()), dur(s.ActiveSecs), len(s.Subagents))
	}
	fmt.Printf("\n%d sessions · %s tokens (%s out) · %s active · scanned in %s\n",
		len(sessions), human(total.Total()), human(total.Output), dur(active), took.Round(time.Millisecond))
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func human(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

func dur(secs float64) string {
	d := time.Duration(secs) * time.Second
	if d >= time.Hour {
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}
