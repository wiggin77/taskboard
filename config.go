package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Config struct {
	Listen           string       `json:"listen"`
	TLSListen        string       `json:"tls_listen,omitempty"`
	TLSDir           string       `json:"tls_dir,omitempty"`
	RevokedCerts     []string     `json:"revoked_certs,omitempty"`
	AllowedHosts     []string     `json:"allowed_hosts,omitempty"`
	PollInterval     Duration     `json:"poll_interval"`
	ManualRefresh    bool         `json:"manual_refresh,omitempty"`
	RefreshTimeout   Duration     `json:"refresh_timeout"`
	ProjectKeys      []string     `json:"project_keys"`
	MergedPRDays     int          `json:"merged_pr_days"`
	DoneDays         int          `json:"done_days"`
	AttachCommand    []string     `json:"attach_command,omitempty"`
	TmuxSession      string       `json:"tmux_session,omitempty"`
	AgentCommand     string       `json:"agent_command,omitempty"`
	AgentResume      string       `json:"agent_resume_command,omitempty"`
	ReposDir         string       `json:"repos_dir,omitempty"`
	WorktreeDir      string       `json:"worktree_dir,omitempty"`
	WorktreeLinks    []string     `json:"worktree_links,omitempty"`
	Jira             JiraConfig   `json:"jira"`
	Repos            []RepoConfig `json:"repos"`
	GitHub           GitHubConfig `json:"github,omitzero"`
	EmbedSourcePages bool         `json:"embed_source_pages,omitempty"`

	keyRE *regexp.Regexp
}

// Defaults apply when a field is empty and are never written back, so the settings page shows each one as
// its field's placeholder rather than as a saved value.
const (
	defaultAgent       = "claude"
	defaultAgentResume = "claude --continue"
	defaultTmuxSession = "taskboard"
	defaultPlansDir    = "plans"
	defaultReposDir    = "~/src"
)

const (
	defaultJQL     = "assignee = currentUser() AND statusCategory != Done ORDER BY updated DESC"
	defaultDoneJQL = "assignee = currentUser()"
)

var orderByRE = regexp.MustCompile(`(?i)\border\s+by\b`)

type JiraConfig struct {
	BaseURL string `json:"base_url"`
	JQL     string `json:"jql"`
	DoneJQL string `json:"done_jql,omitempty"`
}

type GitHubConfig struct {
	Organizations         []string `json:"organizations,omitempty"`
	IgnoreAssignedAuthors []string `json:"ignore_assigned_authors,omitempty"`
}

// IsZero lets omitzero drop an empty github block, including one loaded with an empty organizations list.
func (g GitHubConfig) IsZero() bool {
	return len(g.Organizations) == 0 && len(g.IgnoreAssignedAuthors) == 0
}

type RepoConfig struct {
	Name       string `json:"name"`
	Path       string `json:"path,omitempty"`
	PlansDir   string `json:"plans_dir,omitempty"`
	BaseBranch string `json:"base_branch,omitempty"`

	root string
}

// Dir returns the local checkout folder. A relative path is inside the repos folder; an empty path means no checkout.
func (r RepoConfig) Dir() string {
	if r.Path == "" {
		return ""
	}
	p := expandHome(r.Path)
	if filepath.IsAbs(p) {
		return p
	}
	root := r.root
	if root == "" {
		root = resolveReposDir("")
	}
	return filepath.Join(root, p)
}

// reposDir returns the folder that holds repo checkouts.
func (c *Config) reposDir() string { return resolveReposDir(c.ReposDir) }

func resolveReposDir(dir string) string {
	if dir == "" {
		dir = defaultReposDir
	}
	return filepath.Clean(expandHome(dir))
}

// displayPath returns the form of a repo path the settings page shows: relative to the repos folder when the
// checkout is inside it, otherwise home-relative where possible.
func (c *Config) displayPath(p string) string {
	if p == "" {
		return ""
	}
	full := expandHome(p)
	if !filepath.IsAbs(full) {
		return p
	}
	rel, err := filepath.Rel(c.reposDir(), filepath.Clean(full))
	if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel
	}
	return shortenHome(full)
}

func expandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[1:])
}

func shortenHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~/" + rest
	}
	return p
}

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

func (d Duration) String() string {
	s := d.Duration.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := parseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parseConfig(b []byte) (*Config, error) {
	cfg := &Config{
		Listen:         "127.0.0.1:8484",
		PollInterval:   Duration{5 * time.Minute},
		RefreshTimeout: Duration{5 * time.Minute},
		MergedPRDays:   90,
		DoneDays:       30,
	}
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func SaveConfig(path string, cfg *Config) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return err
	}
	return writeFileAtomic(path, buf.Bytes())
}

// writeFileAtomic writes via a temp file and rename so a crash never leaves a truncated file. It keeps an existing file's mode.
func writeFileAtomic(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (c *Config) validate() error {
	if c.Jira.BaseURL == "" {
		return errors.New("jira.base_url is required")
	}
	c.Jira.BaseURL = strings.TrimRight(c.Jira.BaseURL, "/")
	if orderByRE.MatchString(c.Jira.DoneJQL) {
		return errors.New("jira.done_jql cannot have an ORDER BY clause")
	}
	if len(c.ProjectKeys) == 0 {
		return errors.New("project_keys must list at least one Jira project key")
	}
	if len(c.Repos) == 0 {
		return errors.New("repos must list at least one repository")
	}
	checkouts := map[string]string{}
	for i := range c.Repos {
		r := &c.Repos[i]
		if r.Name == "" {
			return fmt.Errorf("repos[%d].name is required", i)
		}
		if r.BaseBranch != "" && !strings.Contains(strings.Trim(r.BaseBranch, "/"), "/") {
			return fmt.Errorf("repos[%d].base_branch must name a remote branch, like origin/main", i)
		}
		if r.Path == "" {
			continue
		}
		// Worktrees and review checkouts are named after the folder; lower case because macOS disks ignore case.
		folder := strings.ToLower(checkoutName(*r))
		if other, ok := checkouts[folder]; ok {
			return fmt.Errorf("repos %s and %s both have a checkout folder named %s; rename one, since their worktrees would get the same names", other, r.Name, checkoutName(*r))
		}
		checkouts[folder] = r.Name
	}
	for i, org := range c.GitHub.Organizations {
		org = strings.TrimSpace(org)
		switch {
		case org == "":
			return fmt.Errorf("github.organizations[%d] is empty", i)
		case strings.Contains(org, "/"):
			return fmt.Errorf("github.organizations[%d]: %q must be an organization or user name, not owner/repo", i, org)
		case !ownerRE.MatchString(org):
			return fmt.Errorf("github.organizations[%d]: %q is not a GitHub organization or user name", i, org)
		}
		c.GitHub.Organizations[i] = org
	}
	for i, login := range c.GitHub.IgnoreAssignedAuthors {
		login = strings.TrimSpace(login)
		if !authorRE.MatchString(login) {
			return fmt.Errorf("github.ignore_assigned_authors[%d]: %q is not a GitHub login or app/name", i, login)
		}
		c.GitHub.IgnoreAssignedAuthors[i] = login
	}
	for i, serial := range c.RevokedCerts {
		c.RevokedCerts[i] = normalizeSerial(serial)
	}
	if strings.ContainsAny(c.TmuxSession, ":. ") {
		return errors.New("tmux_session cannot contain ':', '.' or spaces")
	}
	if c.WorktreeDir != "" && !filepath.IsAbs(expandHome(c.WorktreeDir)) {
		return errors.New("worktree_dir must be an absolute path or start with ~/")
	}
	if c.ReposDir != "" && !filepath.IsAbs(expandHome(c.ReposDir)) {
		return errors.New("repos_dir must be an absolute path or start with ~/")
	}
	for i := range c.Repos {
		c.Repos[i].root = c.reposDir()
	}
	for _, l := range c.WorktreeLinks {
		if !filepath.IsAbs(expandHome(l)) {
			return fmt.Errorf("worktree_links: %q must be an absolute path or start with ~/", l)
		}
	}
	if c.MergedPRDays < 1 {
		return errors.New("merged_pr_days must be at least 1")
	}
	if c.DoneDays < 1 {
		return errors.New("done_days must be at least 1")
	}
	if c.PollInterval.Duration < time.Minute {
		return errors.New("poll_interval must be at least 1m")
	}
	if c.RefreshTimeout.Duration < 10*time.Second {
		return errors.New("refresh_timeout must be at least 10s")
	}

	quoted := make([]string, len(c.ProjectKeys))
	for i, k := range c.ProjectKeys {
		quoted[i] = regexp.QuoteMeta(k)
	}
	re, err := regexp.Compile(`(?i)(?:^|[^a-z0-9])((?:` + strings.Join(quoted, "|") + `)-[0-9]+)(?:[^0-9]|$)`)
	if err != nil {
		return err
	}
	c.keyRE = re
	return nil
}

func (c *Config) findKey(s string) string {
	m := c.keyRE.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return strings.ToUpper(m[1])
}

func (c *Config) issueURL(key string) string {
	return c.Jira.BaseURL + "/browse/" + key
}

func normalizeSerial(s string) string {
	return strings.ToLower(strings.NewReplacer(":", "", " ", "").Replace(strings.TrimSpace(s)))
}

// tlsDir resolves tls_dir, default "certs", relative to the config file's folder.
func (c *Config) tlsDir(configPath string) string {
	dir := expandHome(c.TLSDir)
	if dir == "" {
		dir = "certs"
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(configPath), dir)
	}
	return dir
}

// refreshSeconds is the delay for the page's no-script reload, 0 for none.
func (c *Config) refreshSeconds() int {
	if c.ManualRefresh {
		return 0
	}
	return int(c.PollInterval.Seconds())
}

func (c *Config) jql() string {
	if strings.TrimSpace(c.Jira.JQL) == "" {
		return defaultJQL
	}
	return c.Jira.JQL
}

// doneJQL is wrapped in parentheses so an OR in the configured query can't escape the Done and date filters.
func (c *Config) doneJQL() string {
	mine := strings.TrimSpace(c.Jira.DoneJQL)
	if mine == "" {
		mine = defaultDoneJQL
	}
	return fmt.Sprintf("(%s) AND statusCategory = Done AND resolved >= -%dd", mine, c.DoneDays)
}

func (c *Config) assignedSearch() string {
	q := "assignee:@me -author:@me"
	for _, login := range c.GitHub.IgnoreAssignedAuthors {
		q += " -author:" + login
	}
	return q
}

// searchScope limits a PR search to the owners in github.organizations and to any configured repo outside them, so
// PRs that showsOther would drop anyway are never fetched. Repeated org: and repo: qualifiers match any of them.
// An empty github.organizations means every repo.
func (c *Config) searchScope() string {
	if len(c.GitHub.Organizations) == 0 {
		return ""
	}
	var parts []string
	for _, org := range c.GitHub.Organizations {
		parts = append(parts, "org:"+org)
	}
	for _, r := range c.Repos {
		if !c.showsOther(r.Name) {
			parts = append(parts, "repo:"+r.Name)
		}
	}
	return strings.Join(parts, " ")
}

func (c *Config) tmuxSession() string {
	if c.TmuxSession == "" {
		return defaultTmuxSession
	}
	return c.TmuxSession
}

// agent returns the command typed into a new window. An empty resume command falls back to the agent
// command when that was changed, since claude --continue would be wrong for another agent.
func (c *Config) agent(resume bool) string {
	switch {
	case resume && c.AgentResume != "":
		return c.AgentResume
	case resume && c.AgentCommand == "":
		return defaultAgentResume
	case c.AgentCommand == "":
		return defaultAgent
	}
	return c.AgentCommand
}

func (r RepoConfig) plansDir() string {
	if r.PlansDir == "" {
		return defaultPlansDir
	}
	return r.PlansDir
}

func (c *Config) repo(name string) (RepoConfig, bool) {
	for _, r := range c.Repos {
		if strings.EqualFold(r.Name, name) {
			return r, true
		}
	}
	return RepoConfig{}, false
}

var ownerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)

// authorRE accepts app/name too, which is how GitHub search names an app's PRs, such as app/cursor.
var authorRE = regexp.MustCompile(`^(app/)?[A-Za-z0-9][A-Za-z0-9-]*$`)

// showsOther reports whether a repo outside repos may appear under Other repos. An empty github.organizations shows every repo.
func (c *Config) showsOther(repo string) bool {
	if len(c.GitHub.Organizations) == 0 {
		return true
	}
	owner, _, _ := strings.Cut(repo, "/")
	return slices.ContainsFunc(c.GitHub.Organizations, func(org string) bool { return strings.EqualFold(org, owner) })
}

func (c *Config) hasRepo(name string) bool {
	return slices.ContainsFunc(c.Repos, func(r RepoConfig) bool { return strings.EqualFold(r.Name, name) })
}
