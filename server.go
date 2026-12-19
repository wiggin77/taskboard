package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

//go:embed templates/*.html
var templateFS embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"ageTone":            func(t time.Time) string { return ageTone(t, time.Now()) },
	"dateLabel":          func(t time.Time) string { return dateLabel(t, time.Now()) },
	"isToday":            func(t time.Time) bool { return isToday(t, time.Now()) },
	"iso":                func(t time.Time) string { return t.Format(time.RFC3339) },
	"slug":               slug,
	"join":               strings.Join,
	"shortHome":          shortenHome,
	"taskControls":       taskControls,
	"prControls":         prControls,
	"row":                func(t Task, d indexData) taskRow { return taskRow{t, d} },
	"prRow":              func(l PRLink, d indexData, canAdd bool) prRow { return prRow{l, d, canAdd} },
	"repoRow":            func(r RepoRow, d indexData) repoRow { return repoRow{r, d} },
	"settingsRepo":       settingsRepo,
	"repoControls":       repoControls,
	"repoWindowControls": repoWindowControls,
	"extVersion":         extensionVersion,
}).ParseFS(templateFS, "templates/*.html"))

func slug(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), " ", "-")
}

func ageTone(t, now time.Time) string {
	switch age := now.Sub(t); {
	case age > 7*24*time.Hour:
		return "old"
	case age > 2*24*time.Hour:
		return "stale"
	}
	return "fresh"
}

func isToday(t, now time.Time) bool {
	ty, tm, td := t.In(now.Location()).Date()
	ny, nm, nd := now.Date()
	return ty == ny && tm == nm && td == nd
}

// For today it returns just "today"; templates add the time so the browser can format it.
func dateLabel(t, now time.Time) string {
	switch {
	case isToday(t, now):
		return "today"
	case t.In(now.Location()).Year() == now.Year():
		return t.In(now.Location()).Format("Jan 2")
	}
	return t.In(now.Location()).Format("Jan 2, 2006")
}

type server struct {
	board      *Board
	configPath string
	listen     string
	tlsListen  string
	tlsDir     string
	certDir    string

	mu   sync.Mutex
	busy map[string]bool

	// cfgMu serializes read-modify-write changes to the config file.
	cfgMu    sync.Mutex
	certsMu  sync.Mutex
	pairings pairings
}

const (
	sectionReviews    = "Reviews"
	sectionOtherRepos = "Other repos"
	sectionRepos      = "Repo sessions"
)

var sectionOrder = []string{groupNeedsYou, sectionReviews, groupWaiting, groupInProgress, groupCleanup, groupEpics, groupNotStarted, sectionRepos, sectionOtherRepos, groupPlans, groupDone}

type section struct {
	Name   string
	Legend bool
	Tasks  []Task
	Epics  []EpicGroup
	PRs    []PRLink
	CanAdd bool
	Repos  []RepoRow
}

// Count leaves out the repo rows themselves, so Repo sessions counts open windows.
func (s section) Count() int {
	n := len(s.Tasks) + len(s.Epics) + len(s.PRs)
	for _, r := range s.Repos {
		n += len(r.Windows)
	}
	return n
}

type taskRow struct {
	Task
	Page indexData
}

type prRow struct {
	PRLink
	Page   indexData
	CanAdd bool
}

type repoRow struct {
	RepoRow
	Page indexData
}

type navItem struct {
	Name  string
	Count int
	Tone  string
}

type indexData struct {
	Sections       []section
	Nav            []navItem
	Errors         []string
	Notices        []string
	AsOf           []string
	Updated        time.Time
	Refreshing     bool
	Version        string
	RefreshSeconds int
	Native         bool
	CanAct         bool
	Stations       []string
	Highlights     []string
	Highlighted    map[string]bool
	EpicGroups     map[string]bool
}

// controls says which session buttons a row shows; an empty ID shows none. Native buttons open a terminal
// on the taskboard machine; web ones open the browser terminal.
type controls struct {
	ID       string
	Group    string
	Path     string
	Session  bool
	Native   bool
	Web      bool
	Stop     bool
	Start    string
	WebStart string
	Clean    string
	Repo     string
	Clone    string
	Jira     string
}

func taskControls(t Task, d indexData) controls {
	id := t.SessionID()
	c := controls{ID: id, Group: t.Key, Session: t.Session != nil, WebStart: "/term/" + id + "?start=1"}
	if d.CanAct && t.NoTicket && t.PR != nil && t.Stage != StageDone {
		c.Jira = "Create Jira ticket"
	}
	if t.NoCheckout && t.PR != nil && t.Session == nil && t.Worktree == nil && (t.CanStart() || t.NoTicket && t.Stage != StageDone) {
		if d.CanAct {
			c.Repo, c.Clone = t.PR.Repo, "Clone repo"
		}
		return c
	}
	if c.Session {
		c.Native, c.Web, c.Stop = d.Native, d.CanAct, d.CanAct
	} else if d.CanAct && t.CanStart() {
		c.Native, c.Web = d.Native, true
		c.Start = "Start session"
		if t.Worktree != nil {
			c.Start = "Resume session"
		}
	}
	if d.CanAct && t.NeedsCleanup() {
		c.Clean = "Clean up: close the session, remove the worktree and branch"
		if t.removableWorktree() == nil {
			c.Clean = "Clean up: close the session"
		}
	}
	return c
}

func prControls(p PRLink, d indexData) controls {
	if p.ReviewName == "" {
		return controls{}
	}
	c := controls{ID: p.ReviewName, Group: p.Group(), Path: "/review", Repo: p.Repo, WebStart: "/term/" + p.ReviewName + "?start=1"}
	if p.NoCheckout {
		if d.CanAct {
			c.Clone = "Clone repo"
		}
		return c
	}
	var wt *Worktree
	if p.Review != nil {
		c.Session, wt = p.Review.Session != nil, p.Review.Worktree
	}
	if c.Session {
		c.Native, c.Web, c.Stop = d.Native, d.CanAct, d.CanAct
	} else if d.CanAct && p.Role != RoleLeftover {
		c.Native, c.Web = d.Native, true
		c.Start = "Start review"
		if wt != nil {
			c.Start = "Resume review"
		}
	}
	if d.CanAct && p.Review != nil {
		c.Clean = "Clean up: close the session and remove the review worktree"
	}
	return c
}

func repoControls(r RepoRow, d indexData) controls {
	if !d.CanAct {
		return controls{}
	}
	return controls{ID: r.Name, Group: r.Checkout, Path: "/repo", Native: d.Native, Web: true, Start: "New session", WebStart: "/repo/term/" + r.Name}
}

func repoWindowControls(w Session, d indexData) controls {
	return controls{ID: w.Name, Group: w.Name, Path: "/repo", Session: true, Native: d.Native, Web: d.CanAct, Stop: d.CanAct}
}

type settingsData struct {
	Config     *Config
	ConfigPath string
	Listen     string
	TLSListen  string
	NewRepo    repoField
	Remote     remoteAccessData
}

// repoField is a repo with the path as the settings page shows it.
type repoField struct {
	RepoConfig
	Path string
}

func settingsRepo(c *Config, r RepoConfig) repoField {
	return repoField{RepoConfig: r, Path: c.displayPath(r.Path)}
}

type planData struct {
	Task        Task
	FrontMatter []planField
	Content     template.HTML
	Hash        string
	CanAct      bool
}

type planField struct{ Key, Value string }

func (d planData) Status() string {
	for _, f := range d.FrontMatter {
		if f.Key == "status" {
			return f.Value
		}
	}
	return ""
}

var planMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM))

// Goldmark leaves out raw HTML and unsafe link schemes unless told otherwise, which keeps plan files from running script on this origin.
func renderMarkdown(src []byte) (template.HTML, error) {
	var buf bytes.Buffer
	if err := planMarkdown.Convert(src, &buf); err != nil {
		return "", err
	}
	return template.HTML(buf.String()), nil
}

// splitFrontMatter returns the "key: value" lines of a leading --- block and the Markdown after it;
// other lines in the block, such as YAML list items, are appended to the field before them.
func splitFrontMatter(src []byte) ([]planField, []byte) {
	first, rest, ok := bytes.Cut(src, []byte("\n"))
	if !ok || string(bytes.TrimSpace(first)) != "---" {
		return nil, src
	}
	var fields []planField
	for len(rest) > 0 {
		var raw []byte
		raw, rest, _ = bytes.Cut(rest, []byte("\n"))
		line := strings.TrimSpace(string(raw))
		if line == "---" {
			return fields, rest
		}
		k, v, ok := strings.Cut(line, ":")
		switch {
		case line == "":
		case ok && k != "" && !strings.ContainsAny(k, " \t-"):
			fields = append(fields, planField{k, strings.Trim(strings.TrimSpace(v), `"'`)})
		case len(fields) > 0:
			f := &fields[len(fields)-1]
			f.Value = strings.TrimSpace(f.Value + " " + line)
		}
	}
	return nil, src
}

func newServer(board *Board, configPath string) http.Handler {
	cfg := board.Config()
	s := &server{board: board, configPath: configPath, listen: cfg.Listen, tlsListen: cfg.TLSListen, tlsDir: cfg.TLSDir, certDir: cfg.tlsDir(configPath), busy: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /version", s.version)
	mux.HandleFunc("GET /plan/{key}", s.plan)
	mux.HandleFunc("POST /approve/{key}", s.planStatusHandler(planApproved))
	mux.HandleFunc("POST /backlog/{key}", s.planStatusHandler(planBacklog))
	mux.HandleFunc("POST /attach/{key}", s.attach)
	mux.HandleFunc("POST /start/{key}", s.start)
	mux.HandleFunc("POST /stop/{key}", s.stop)
	mux.HandleFunc("POST /cleanup/{key}", s.cleanup)
	mux.HandleFunc("POST /review/attach/{name}", s.reviewAttach)
	mux.HandleFunc("POST /review/start/{name}", s.reviewStart)
	mux.HandleFunc("POST /review/stop/{name}", s.reviewStop)
	mux.HandleFunc("POST /review/cleanup/{name}", s.reviewCleanup)
	mux.HandleFunc("POST /repo/attach/{name}", s.repoAttach)
	mux.HandleFunc("POST /repo/start/{repo...}", s.repoStart)
	mux.HandleFunc("POST /repo/stop/{name}", s.repoStop)
	mux.HandleFunc("GET /repo/term/{repo...}", s.repoTermPage)
	mux.HandleFunc("POST /refresh", s.refresh)
	mux.HandleFunc("POST /highlight", s.highlight)
	mux.HandleFunc("POST /repos/add", s.addRepo)
	mux.HandleFunc("POST /repos/clone", s.cloneRepo)
	mux.HandleFunc("POST /jira/create", s.createJira)
	mux.HandleFunc("GET /term/{id}", s.termPage)
	mux.HandleFunc("GET /term/{id}/ws", s.termSocket)
	mux.HandleFunc("GET /static/{file}", s.static)
	mux.HandleFunc("GET /extension", s.extensionPage)
	mux.HandleFunc("GET /extension/files.json", s.extensionFilesJSON)
	mux.HandleFunc("GET /"+extensionZipName, s.extensionDownload)
	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("POST /settings", s.saveSettings)
	mux.HandleFunc("POST /certs", s.createCerts)
	mux.HandleFunc("POST /certs/revoke", s.revokeCert)
	mux.HandleFunc("POST /devices", s.addDevice)
	mux.HandleFunc("GET /devices/{code}", s.deviceStatus)
	mux.HandleFunc("POST /devices/{code}/cancel", s.cancelDevice)
	mux.HandleFunc("GET /pair/{code}", s.pairOpen)
	mux.HandleFunc("GET /pair/{code}/{secret}/{$}", s.pairPage)
	mux.HandleFunc("GET /pair/{code}/{secret}/{file}", s.pairFile)
	return s.checkHost(s.requireCert(mux))
}

// requireCert keeps devices without a valid client certificate on the TLS listener to pairing; the handshake
// lets them in only so they can get one.
func (s *server) requireCert(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := path.Clean(r.URL.Path)
		if r.TLS != nil && s.accessOf(r) == viewer && !strings.HasPrefix(p, "/pair/") && !strings.HasPrefix(p, "/static/") {
			http.Error(w, "This device has no taskboard client certificate. Add it under Settings > Remote access on a device that has one.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Rejecting unknown hostnames blocks DNS rebinding on the plain listener. TLS requests skip it: a browser
// only completes the handshake for names in the server certificate, which a rebinding attacker can't use.
func (s *server) checkHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			next.ServeHTTP(w, r)
			return
		}
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		host = strings.Trim(host, "[]")
		if host != "localhost" && net.ParseIP(host) == nil && !slices.Contains(s.board.Config().AllowedHosts, host) {
			http.Error(w, "unknown host "+host+"; add it to allowed_hosts", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	cfg := s.board.Config()
	s.board.Viewed()
	snap := s.board.Snapshot()
	byGroup := map[string][]Task{}
	for _, t := range snap.Tasks {
		byGroup[taskGroup(t)] = append(byGroup[taskGroup(t)], t)
	}
	data := indexData{
		Errors:         snap.Errors,
		Notices:        snap.Notices,
		AsOf:           snap.AsOf,
		Updated:        snap.Updated,
		RefreshSeconds: cfg.refreshSeconds(),
		Refreshing:     s.board.Refreshing(),
		Version:        snap.Version,
		Native:         len(cfg.AttachCommand) > 0 && s.accessOf(r) == local,
		CanAct:         s.accessOf(r) >= remote,
		Stations:       stations,
		Highlights:     s.board.highlights.list(),
		Highlighted:    map[string]bool{},
		EpicGroups:     map[string]bool{},
	}
	for _, id := range data.Highlights {
		data.Highlighted[id] = true
	}
	for _, e := range snap.Epics {
		data.EpicGroups[e.Task.Key] = true
	}
	legend := true
	for _, name := range sectionOrder {
		sec := section{Name: name, Tasks: byGroup[name]}
		switch name {
		case groupEpics:
			sec = section{Name: name, Epics: snap.Epics}
		case sectionReviews:
			sec = section{Name: name, PRs: snap.Reviews}
		case sectionOtherRepos:
			sec = section{Name: name, PRs: snap.OtherPRs, CanAdd: data.CanAct}
		case sectionRepos:
			sec = section{Name: name, Repos: snap.Repos}
		}
		if sec.Count() == 0 && !(data.CanAct && len(sec.Repos) > 0) {
			continue
		}
		if sec.PRs == nil && sec.Repos == nil {
			sec.Legend, legend = legend, false
		}
		data.Sections = append(data.Sections, sec)
		item := navItem{Name: name, Count: sec.Count()}
		if name == groupNeedsYou {
			item.Tone = "needs"
		}
		data.Nav = append(data.Nav, item)
	}
	if data.Refreshing {
		data.RefreshSeconds = 5
	}
	render(w, r, "index.html", data)
}

func updatedLabel(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func (s *server) version(w http.ResponseWriter, r *http.Request) {
	s.board.Viewed()
	snap := s.board.Snapshot()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{
		"version":    snap.Version,
		"updated":    updatedLabel(snap.Updated),
		"refreshing": s.board.Refreshing(),
		"highlights": s.board.highlights.list(),
	})
}

// highlight sets rather than toggles, so two devices clicking at once can't undo each other.
func (s *server) highlight(w http.ResponseWriter, r *http.Request) {
	if !s.allowAction(w, r) {
		return
	}
	id, on := r.FormValue("id"), r.FormValue("on") == "1"
	snap := s.board.Snapshot()
	present := boardIDs(snap)
	if on && !present[id] {
		http.Error(w, id+" is not on the board", http.StatusNotFound)
		return
	}
	if snap.Updated.IsZero() || len(snap.Errors) > 0 || len(snap.AsOf) > 0 {
		present = nil
	}
	list, err := s.board.highlights.set(id, on, present)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"highlights": list})
}

func (s *server) plan(w http.ResponseWriter, r *http.Request) {
	t, ok := s.board.Task(r.PathValue("key"))
	if !ok || t.Plan == nil {
		http.NotFound(w, r)
		return
	}
	content, err := os.ReadFile(t.Plan.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fields, body := splitFrontMatter(content)
	html, err := renderMarkdown(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	render(w, r, "plan.html", planData{Task: t, FrontMatter: fields, Content: html, Hash: planHash(content), CanAct: s.accessOf(r) >= remote})
}

func planHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// planStatusHandler takes the hash of the plan the page showed, so a plan the agent rewrote since can't be approved unread.
func (s *server) planStatusHandler(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, t, release, ok := s.action(w, r)
		if !ok {
			return
		}
		defer release()
		if t.Plan == nil {
			http.Error(w, t.Key+" has no plan", http.StatusNotFound)
			return
		}
		content, err := os.ReadFile(t.Plan.Path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if planHash(content) != r.FormValue("hash") {
			http.Error(w, "The plan has changed since this page loaded. Reload it and review it again.", http.StatusConflict)
			return
		}
		if planStatus(content) != status {
			if err := os.WriteFile(t.Plan.Path, setPlanStatus(content, status), 0o644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		ctx, cancel := actionContext()
		defer cancel()
		s.board.LocalChanged(ctx)
		w.WriteHeader(http.StatusNoContent)
	}
}

// The custom header forces a CORS preflight, which this server never answers, so other sites cannot trigger it.
func (s *server) attach(w http.ResponseWriter, r *http.Request) {
	if !s.allowNative(w, r) {
		return
	}
	t, ok := s.board.SessionTask(r.PathValue("key"))
	if !ok || t.Session == nil {
		http.NotFound(w, r)
		return
	}
	s.openNative(w, t.Session.Target)
}

func (s *server) reviewAttach(w http.ResponseWriter, r *http.Request) {
	if !s.allowNative(w, r) {
		return
	}
	l, ok := s.board.Review(r.PathValue("name"))
	if !ok || l.Review == nil || l.Review.Session == nil {
		http.NotFound(w, r)
		return
	}
	s.openNative(w, l.Review.Session.Target)
}

func (s *server) repoAttach(w http.ResponseWriter, r *http.Request) {
	if !s.allowNative(w, r) {
		return
	}
	win, ok := s.board.RepoWindow(r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.openNative(w, win.Target)
}

// Native terminals open on the taskboard machine, so only a browser on that machine may ask for one.
func (s *server) allowNative(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Taskboard") != "1" || s.accessOf(r) != local || len(s.board.Config().AttachCommand) == 0 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func (s *server) openNative(w http.ResponseWriter, target string) {
	if err := runAttach(s.board.Config(), target); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func runAttach(cfg *Config, target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	linked, err := openLinked(ctx, target)
	if err != nil {
		return err
	}
	args := make([]string, len(cfg.AttachCommand))
	for i, a := range cfg.AttachCommand {
		args[i] = strings.ReplaceAll(a, "{target}", linked)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = withoutEnv(os.Environ(), "TMUX")
	if err := startCommand(cmd); err != nil {
		closeLinked(linked)
		return err
	}
	return nil
}

// startCommand is replaced in tests, which never run real commands.
var startCommand = func(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func (s *server) allowAction(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Taskboard") != "1" || s.accessOf(r) < remote {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// claim stops a double click from running the same action twice at once.
func (s *server) claim(w http.ResponseWriter, id string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] {
		http.Error(w, "already working on "+id, http.StatusLocked)
		return nil, false
	}
	s.busy[id] = true
	return func() {
		s.mu.Lock()
		delete(s.busy, id)
		s.mu.Unlock()
	}, true
}

func (s *server) action(w http.ResponseWriter, r *http.Request) (*Config, Task, func(), bool) {
	if !s.allowAction(w, r) {
		return nil, Task{}, nil, false
	}
	t, ok := s.board.SessionTask(r.PathValue("key"))
	if !ok {
		http.NotFound(w, r)
		return nil, Task{}, nil, false
	}
	release, ok := s.claim(w, t.Key)
	return s.board.Config(), t, release, ok
}

func (s *server) reviewAction(w http.ResponseWriter, r *http.Request) (*Config, PRLink, func(), bool) {
	if !s.allowAction(w, r) {
		return nil, PRLink{}, nil, false
	}
	l, ok := s.board.Review(r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return nil, PRLink{}, nil, false
	}
	release, ok := s.claim(w, l.ReviewName)
	return s.board.Config(), l, release, ok
}

// Actions use their own context because a page reload must not abort a half-made worktree.
func actionContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), actionTimeout)
}

func (s *server) start(w http.ResponseWriter, r *http.Request) {
	cfg, t, release, ok := s.action(w, r)
	if !ok {
		return
	}
	defer release()
	if !t.CanStart() && t.Session == nil {
		http.Error(w, t.Key+" is "+strings.ToLower(t.StageLabel())+", so there is nothing to start", http.StatusConflict)
		return
	}
	ctx, cancel := actionContext()
	defer cancel()
	t, err := liveTask(ctx, cfg, t)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	target := ""
	if t.Session != nil {
		target = t.Session.Target
	} else {
		branches, err := listBranches(ctx, cfg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cfg := checkedOut(cfg)
		plan, err := startPlan(cfg, t, branches)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if plan.Mode == StartNew {
			branch := strings.TrimSpace(r.FormValue("branch"))
			if branch == "" {
				writeJSON(w, http.StatusConflict, plan)
				return
			}
			if err := chooseNew(cfg, &plan, t.Key, r.FormValue("repo"), branch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		target, err = startSession(ctx, cfg, t, plan)
		s.board.LocalChanged(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	s.startDone(w, r, cfg, target)
}

func (s *server) startDone(w http.ResponseWriter, r *http.Request, cfg *Config, target string) {
	writeJSON(w, http.StatusOK, map[string]any{"target": target, "opened": s.openIfAsked(r, cfg, target)})
}

func (s *server) openIfAsked(r *http.Request, cfg *Config, target string) bool {
	return r.FormValue("open") == "terminal" && s.accessOf(r) == local && len(cfg.AttachCommand) > 0 &&
		runAttach(cfg, target) == nil
}

func (s *server) stop(w http.ResponseWriter, r *http.Request) {
	cfg, t, release, ok := s.action(w, r)
	if !ok {
		return
	}
	defer release()
	if t.Session == nil {
		http.Error(w, t.Key+" has no session", http.StatusNotFound)
		return
	}
	ctx, cancel := actionContext()
	defer cancel()
	t, err := liveTask(ctx, cfg, t)
	if err == nil && t.Session != nil {
		err = stopSession(ctx, t.Session)
	}
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) cleanup(w http.ResponseWriter, r *http.Request) {
	cfg, t, release, ok := s.action(w, r)
	if !ok {
		return
	}
	defer release()
	if !t.NeedsCleanup() {
		http.Error(w, t.Key+" is not done, so taskboard will not clean it up", http.StatusConflict)
		return
	}
	ctx, cancel := actionContext()
	defer cancel()
	t, err := liveTask(ctx, cfg, t)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rm, err := cleanup(ctx, cfg, t, r.FormValue("force") == "1")
	if errors.Is(err, errUnsafe) {
		writeJSON(w, http.StatusConflict, rm)
		return
	}
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, rm)
}

func (s *server) reviewStart(w http.ResponseWriter, r *http.Request) {
	cfg, l, release, ok := s.reviewAction(w, r)
	if !ok {
		return
	}
	defer release()
	if l.Role == RoleLeftover {
		http.Error(w, l.Repo+" #"+strconv.Itoa(l.Number)+" is no longer awaiting your review", http.StatusConflict)
		return
	}
	ctx, cancel := actionContext()
	defer cancel()
	l, err := liveReview(ctx, cfg, l)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	target, err := startReview(ctx, cfg, l)
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.startDone(w, r, cfg, target)
}

func (s *server) reviewStop(w http.ResponseWriter, r *http.Request) {
	cfg, l, release, ok := s.reviewAction(w, r)
	if !ok {
		return
	}
	defer release()
	if l.Review == nil || l.Review.Session == nil {
		http.Error(w, l.ReviewName+" has no session", http.StatusNotFound)
		return
	}
	ctx, cancel := actionContext()
	defer cancel()
	l, err := liveReview(ctx, cfg, l)
	if err == nil && l.Review != nil && l.Review.Session != nil {
		err = stopSession(ctx, l.Review.Session)
	}
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) reviewCleanup(w http.ResponseWriter, r *http.Request) {
	cfg, l, release, ok := s.reviewAction(w, r)
	if !ok {
		return
	}
	defer release()
	if l.Review == nil {
		http.Error(w, l.ReviewName+" has no worktree or session to clean up", http.StatusNotFound)
		return
	}
	ctx, cancel := actionContext()
	defer cancel()
	l, err := liveReview(ctx, cfg, l)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rm, err := cleanupReview(ctx, cfg, l, r.FormValue("force") == "1")
	if errors.Is(err, errUnsafe) {
		writeJSON(w, http.StatusConflict, rm)
		return
	}
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, rm)
}

// repoStart answers a request without a name with a suggested one, for the page to ask with.
func (s *server) repoStart(w http.ResponseWriter, r *http.Request) {
	if !s.allowAction(w, r) {
		return
	}
	cfg := s.board.Config()
	repo, ok := cfg.repo(r.PathValue("repo"))
	if !ok || repo.Path == "" {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		writeJSON(w, http.StatusConflict, map[string]string{"mode": "repo", "repo": repo.Name, "checkout": checkoutName(repo), "name": repoSessionName(time.Now())})
		return
	}
	plan, window, err := repoSession(cfg, repo, name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	release, ok := s.claim(w, window)
	if !ok {
		return
	}
	defer release()
	ctx, cancel := actionContext()
	defer cancel()
	target, err := startRepoSession(ctx, cfg, plan, window)
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"target": target, "opened": s.openIfAsked(r, cfg, target), "id": window})
}

func (s *server) repoStop(w http.ResponseWriter, r *http.Request) {
	if !s.allowAction(w, r) {
		return
	}
	name := r.PathValue("name")
	if _, ok := s.board.RepoWindow(name); !ok {
		http.NotFound(w, r)
		return
	}
	release, ok := s.claim(w, name)
	if !ok {
		return
	}
	defer release()
	ctx, cancel := actionContext()
	defer cancel()
	var err error
	if win, ok := liveRepoWindow(ctx, s.board.Config(), name); ok {
		err = stopSession(ctx, &win)
	}
	s.board.LocalChanged(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Same CORS-preflight guard as attach, so other sites cannot make this server spend API calls.
func (s *server) refresh(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Taskboard") != "1" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.board.Refresh()
	w.WriteHeader(http.StatusNoContent)
}

// Settings can change commands taskboard runs, so viewers cannot open them.
func (s *server) settings(w http.ResponseWriter, r *http.Request) {
	if s.accessOf(r) < remote {
		http.Error(w, "settings need a browser on the taskboard machine or a client certificate", http.StatusForbidden)
		return
	}
	cfg := s.board.Config()
	render(w, r, "settings.html", settingsData{Config: cfg, NewRepo: settingsRepo(cfg, RepoConfig{}), ConfigPath: s.configPath, Listen: s.listen, TLSListen: s.tlsListen, Remote: s.remoteAccess()})
}

func (s *server) saveSettings(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Taskboard") != "1" || s.accessOf(r) < remote {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cfg, err := parseConfig(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.cfgMu.Lock()
	err = SaveConfig(s.configPath, cfg)
	if err == nil {
		s.board.SetConfig(cfg)
	}
	s.cfgMu.Unlock()
	if err != nil {
		http.Error(w, "save "+s.configPath+": "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	restart := cfg.Listen != s.listen || cfg.TLSListen != s.tlsListen || cfg.TLSDir != s.tlsDir
	json.NewEncoder(w).Encode(map[string]bool{"restart": restart})
}

type access int

const (
	viewer access = iota
	remote
	local
)

// accessOf: local is a browser on this machine using the plain listener; remote is one presenting a
// client certificate on the TLS listener, re-checked here so revoking cuts off kept-alive connections.
func (s *server) accessOf(r *http.Request) access {
	if r.TLS != nil {
		if len(r.TLS.VerifiedChains) > 0 && !isRevoked(s.board.Config().RevokedCerts, r.TLS.PeerCertificates[0]) {
			return remote
		}
		return viewer
	}
	if isLoopback(r) {
		return local
	}
	return viewer
}

func isLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func render(w http.ResponseWriter, r *http.Request, name string, data any) {
	renderStatus(w, r, http.StatusOK, name, data)
}

func renderStatus(w http.ResponseWriter, r *http.Request, code int, name string, data any) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Vary", "Accept-Encoding")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.WriteHeader(code)
		w.Write(buf.Bytes())
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(code)
	gz := gzip.NewWriter(w)
	gz.Write(buf.Bytes())
	gz.Close()
}

// addRepo adds a repo listed under Other repos to repos, cloning its checkout into repos_dir when missing.
func (s *server) addRepo(w http.ResponseWriter, r *http.Request) {
	if !s.allowAction(w, r) {
		return
	}
	name := r.FormValue("repo")
	rc, dir, err := addRepoPlan(s.board.Config(), s.board.Snapshot(), name)
	switch {
	case errors.Is(err, errNotListed):
		http.Error(w, name+" is not under Other repos", http.StatusNotFound)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	release, ok := s.claim(w, "repo:"+name)
	if !ok {
		return
	}
	defer release()
	// A page reload must not abort a clone.
	ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
	defer cancel()
	cloned, err := ensureCheckout(ctx, name, dir)
	if errors.Is(err, errCheckoutMismatch) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	cfg := s.board.Config()
	if cfg.hasRepo(name) {
		http.Error(w, name+" is already in your repos", http.StatusConflict)
		return
	}
	// repos_dir can change while the clone runs; the entry must still name the folder that was cloned.
	if filepath.Join(cfg.reposDir(), rc.Path) != dir {
		rc.Path = shortenHome(dir)
	}
	next, err := withRepo(cfg, rc)
	if err == nil {
		err = SaveConfig(s.configPath, next)
	}
	if err != nil {
		http.Error(w, "save "+s.configPath+": "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.board.SetConfig(next)
	writeJSON(w, http.StatusOK, map[string]any{"repo": name, "path": shortenHome(dir), "cloned": cloned})
}

// cloneRepo clones a repo in repos into its configured folder when that folder is missing.
func (s *server) cloneRepo(w http.ResponseWriter, r *http.Request) {
	if !s.allowAction(w, r) {
		return
	}
	name := r.FormValue("repo")
	rc, ok := s.board.Config().repo(name)
	if !ok || rc.Path == "" {
		http.Error(w, name+" has no configured folder", http.StatusNotFound)
		return
	}
	if !repoNameRE.MatchString(rc.Name) {
		http.Error(w, rc.Name+" is not an owner/repo name", http.StatusBadRequest)
		return
	}
	release, ok := s.claim(w, "repo:"+rc.Name)
	if !ok {
		return
	}
	defer release()
	// A page reload must not abort a clone.
	ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
	defer cancel()
	dir := rc.Dir()
	cloned, err := ensureCheckout(ctx, rc.Name, dir)
	switch {
	case errors.Is(err, errCheckoutMismatch):
		http.Error(w, err.Error(), http.StatusConflict)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.board.LocalChanged(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"repo": rc.Name, "path": shortenHome(dir), "cloned": cloned})
}

func (s *server) createJira(w http.ResponseWriter, r *http.Request) {
	if !s.allowAction(w, r) {
		return
	}
	t, ok := s.board.Task(r.FormValue("id"))
	if !ok || !t.NoTicket || t.PR == nil {
		http.NotFound(w, r)
		return
	}
	cfg := s.board.Config()
	project := cfg.ProjectKeys[0]
	if p := r.FormValue("project"); p != "" {
		if !slices.Contains(cfg.ProjectKeys, p) {
			http.Error(w, p+" is not in project_keys", http.StatusBadRequest)
			return
		}
		project = p
	}
	release, ok := s.claim(w, t.Key)
	if !ok {
		return
	}
	defer release()
	ctx, cancel := actionContext()
	defer cancel()
	key, err := createJiraIssue(ctx, cfg, project, *t.PR)
	if key != "" {
		s.board.LocalChanged(context.Background())
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": key, "url": cfg.issueURL(key)})
}
