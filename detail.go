package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Details are fetched when someone opens a task, never by a refresh. One acli call and one gh call fill
// everything the detail pane shows, and detailTTL bounds how long the answer is reused.
const (
	detailTTL     = 5 * time.Minute
	detailTimeout = 45 * time.Second
	maxComments   = 20
	maxTextRunes  = 8000
	maxPlanBytes  = 256 << 10
)

type JiraDetail struct {
	Key         string        `json:"key"`
	Status      string        `json:"status"`
	Done        bool          `json:"done"`
	Priority    string        `json:"priority,omitempty"`
	Assignee    string        `json:"assignee,omitempty"`
	Reporter    string        `json:"reporter,omitempty"`
	Labels      []string      `json:"labels,omitempty"`
	Updated     string        `json:"updated,omitempty"`
	Description string        `json:"description,omitempty"`
	Subtasks    []JiraSubtask `json:"subtasks,omitempty"`
	Comments    []JiraComment `json:"comments,omitempty"`
	CommentsAll int           `json:"commentsAll,omitempty"`
}

type JiraSubtask struct {
	Key     string `json:"key"`
	Summary string `json:"summary"`
	Status  string `json:"status"`
	Done    bool   `json:"done"`
}

type JiraComment struct {
	Author  string `json:"author"`
	Created string `json:"created,omitempty"`
	Body    string `json:"body"`
}

type jiraStatusJSON struct {
	Name           string `json:"name"`
	StatusCategory struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

type jiraPerson struct {
	DisplayName string `json:"displayName"`
}

type jiraDetailJSON struct {
	Key    string `json:"key"`
	Fields struct {
		Updated     string                 `json:"updated"`
		Status      jiraStatusJSON         `json:"status"`
		Priority    *struct{ Name string } `json:"priority"`
		Assignee    *jiraPerson            `json:"assignee"`
		Reporter    *jiraPerson            `json:"reporter"`
		Labels      []string               `json:"labels"`
		Description json.RawMessage        `json:"description"`
		Subtasks    []struct {
			Key    string `json:"key"`
			Fields struct {
				Summary string         `json:"summary"`
				Status  jiraStatusJSON `json:"status"`
			} `json:"fields"`
		} `json:"subtasks"`
		Comment struct {
			Total    int `json:"total"`
			Comments []struct {
				Author  *jiraPerson     `json:"author"`
				Body    json.RawMessage `json:"body"`
				Created string          `json:"created"`
			} `json:"comments"`
		} `json:"comment"`
	} `json:"fields"`
}

func parseJiraDetail(out []byte) (JiraDetail, error) {
	var raw jiraDetailJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return JiraDetail{}, err
	}
	f := raw.Fields
	d := JiraDetail{
		Key:         raw.Key,
		Status:      f.Status.Name,
		Done:        f.Status.StatusCategory.Key == "done",
		Labels:      f.Labels,
		Updated:     jiraTime(f.Updated),
		Description: adfText(f.Description),
	}
	if f.Priority != nil {
		d.Priority = f.Priority.Name
	}
	if f.Assignee != nil {
		d.Assignee = f.Assignee.DisplayName
	}
	if f.Reporter != nil {
		d.Reporter = f.Reporter.DisplayName
	}
	for _, s := range f.Subtasks {
		d.Subtasks = append(d.Subtasks, JiraSubtask{Key: s.Key, Summary: s.Fields.Summary, Status: s.Fields.Status.Name, Done: s.Fields.Status.StatusCategory.Key == "done"})
	}
	comments := f.Comment.Comments
	d.CommentsAll = max(f.Comment.Total, len(comments))
	if len(comments) > maxComments {
		comments = comments[len(comments)-maxComments:]
	}
	for _, c := range comments {
		jc := JiraComment{Created: jiraTime(c.Created), Body: adfText(c.Body)}
		if c.Author != nil {
			jc.Author = c.Author.DisplayName
		}
		d.Comments = append(d.Comments, jc)
	}
	return d, nil
}

func jiraTime(s string) string {
	t, err := time.Parse(jiraTimeLayout, s)
	if err != nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func jiraView(ctx context.Context, key string) (JiraDetail, error) {
	out, err := runCmd(ctx, "", "acli", "jira", "workitem", "view", key,
		"--fields", "summary,status,priority,assignee,reporter,labels,description,subtasks,comment,updated", "--json")
	if err != nil {
		return JiraDetail{}, err
	}
	return parseJiraDetail(out)
}

type adfNode struct {
	Type    string         `json:"type"`
	Text    string         `json:"text"`
	Attrs   map[string]any `json:"attrs"`
	Content []adfNode      `json:"content"`
}

var blankLines = regexp.MustCompile(`\n{3,}`)

// adfText flattens an Atlassian Document Format body, or a plain string, to text that keeps paragraphs and list items.
func adfText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return clipText(strings.TrimSpace(s))
	}
	var n adfNode
	if json.Unmarshal(raw, &n) != nil {
		return ""
	}
	var b strings.Builder
	n.write(&b)
	return clipText(strings.TrimSpace(blankLines.ReplaceAllString(b.String(), "\n\n")))
}

func clipText(s string) string {
	if r := []rune(s); len(r) > maxTextRunes {
		return string(r[:maxTextRunes]) + "…"
	}
	return s
}

func (n adfNode) attr(name string) string {
	s, _ := n.Attrs[name].(string)
	return s
}

func (n adfNode) write(b *strings.Builder) {
	switch n.Type {
	case "text":
		b.WriteString(n.Text)
	case "hardBreak":
		b.WriteByte('\n')
	case "mention", "emoji":
		b.WriteString(cmpOr(n.attr("text"), n.attr("shortName")))
	case "inlineCard":
		b.WriteString(n.attr("url"))
	case "rule":
		b.WriteString("---\n\n")
	case "listItem":
		var inner strings.Builder
		for _, c := range n.Content {
			c.write(&inner)
		}
		b.WriteString("- " + strings.TrimSpace(inner.String()) + "\n")
	case "paragraph", "heading", "codeBlock":
		for _, c := range n.Content {
			c.write(b)
		}
		b.WriteString("\n\n")
	case "doc", "bulletList", "orderedList", "blockquote", "panel", "table", "tableRow", "tableCell", "tableHeader":
		for _, c := range n.Content {
			c.write(b)
		}
		if n.Type != "doc" {
			b.WriteByte('\n')
		}
	default:
		for _, c := range n.Content {
			c.write(b)
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type PRDetail struct {
	Title     string       `json:"title"`
	State     string       `json:"state"`
	Draft     bool         `json:"draft"`
	Branch    string       `json:"branch"`
	Base      string       `json:"base"`
	Files     int          `json:"files"`
	Additions int          `json:"additions"`
	Deletions int          `json:"deletions"`
	Review    string       `json:"review,omitempty"`
	Updated   string       `json:"updated,omitempty"`
	Checks    []PRCheck    `json:"checks,omitempty"`
	Reviewers []PRReviewer `json:"reviewers,omitempty"`
}

// PRCheck.State is one of ok, fail, run or skip.
type PRCheck struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url,omitempty"`
}

// PRReviewer.State is one of approved, changes, commented, dismissed or pending.
type PRReviewer struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type ghDetailCheck struct {
	TypeName    string    `json:"__typename"`
	Name        string    `json:"name"`
	Context     string    `json:"context"`
	Workflow    string    `json:"workflowName"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	State       string    `json:"state"`
	DetailsURL  string    `json:"detailsUrl"`
	TargetURL   string    `json:"targetUrl"`
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt"`
}

type ghDetailPR struct {
	Title          string    `json:"title"`
	State          string    `json:"state"`
	IsDraft        bool      `json:"isDraft"`
	HeadRefName    string    `json:"headRefName"`
	BaseRefName    string    `json:"baseRefName"`
	ChangedFiles   int       `json:"changedFiles"`
	Additions      int       `json:"additions"`
	Deletions      int       `json:"deletions"`
	ReviewDecision string    `json:"reviewDecision"`
	UpdatedAt      time.Time `json:"updatedAt"`
	LatestReviews  []struct {
		Author struct {
			Login string `json:"login"`
		} `json:"author"`
		State string `json:"state"`
	} `json:"latestReviews"`
	ReviewRequests []struct {
		Login string `json:"login"`
		Name  string `json:"name"`
		Slug  string `json:"slug"`
	} `json:"reviewRequests"`
	StatusCheckRollup []ghDetailCheck `json:"statusCheckRollup"`
}

func parsePRDetail(out []byte) (PRDetail, error) {
	var raw ghDetailPR
	if err := json.Unmarshal(out, &raw); err != nil {
		return PRDetail{}, err
	}
	d := PRDetail{
		Title: raw.Title, State: raw.State, Draft: raw.IsDraft, Branch: raw.HeadRefName, Base: raw.BaseRefName,
		Files: raw.ChangedFiles, Additions: raw.Additions, Deletions: raw.Deletions, Review: raw.ReviewDecision,
	}
	if !raw.UpdatedAt.IsZero() {
		d.Updated = raw.UpdatedAt.Format(time.RFC3339)
	}
	for _, c := range raw.StatusCheckRollup {
		d.Checks = append(d.Checks, c.check())
	}
	reviewed := map[string]bool{}
	for _, r := range raw.LatestReviews {
		name := r.Author.Login
		reviewed[name] = true
		d.Reviewers = append(d.Reviewers, PRReviewer{Name: name, State: reviewState(r.State)})
	}
	for _, r := range raw.ReviewRequests {
		name := cmpOr(r.Login, cmpOr(r.Name, r.Slug))
		if name != "" && !reviewed[name] {
			d.Reviewers = append(d.Reviewers, PRReviewer{Name: name, State: "pending"})
		}
	}
	return d, nil
}

func reviewState(s string) string {
	switch s {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes"
	case "DISMISSED":
		return "dismissed"
	case "COMMENTED":
		return "commented"
	}
	return "pending"
}

func (c ghDetailCheck) check() PRCheck {
	out := PRCheck{Name: cmpOr(c.Name, c.Context), URL: cmpOr(c.DetailsURL, c.TargetURL)}
	if c.Workflow != "" && c.Name != "" {
		out.Name = c.Workflow + " / " + c.Name
	}
	if c.TypeName == "StatusContext" {
		switch c.State {
		case "SUCCESS":
			out.State = "ok"
		case "FAILURE", "ERROR":
			out.State = "fail"
		default:
			out.State, out.Detail = "run", "pending"
		}
		return out
	}
	if c.Status != "COMPLETED" {
		out.State, out.Detail = "run", strings.ToLower(strings.ReplaceAll(c.Status, "_", " "))
		return out
	}
	switch c.Conclusion {
	case "SUCCESS":
		out.State = "ok"
	case "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
		out.State = "fail"
	default:
		out.State, out.Detail = "skip", strings.ToLower(strings.ReplaceAll(c.Conclusion, "_", " "))
	}
	if !c.StartedAt.IsZero() && c.CompletedAt.After(c.StartedAt) {
		out.Detail = checkDuration(c.CompletedAt.Sub(c.StartedAt))
	}
	return out
}

func checkDuration(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh %dm", s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	}
	return strconv.Itoa(s) + "s"
}

func prView(ctx context.Context, repo string, number int) (PRDetail, error) {
	out, err := runCmd(ctx, "", "gh", "pr", "view", strconv.Itoa(number), "--repo", repo, "--json",
		"title,state,isDraft,headRefName,baseRefName,changedFiles,additions,deletions,reviewDecision,latestReviews,reviewRequests,statusCheckRollup,updatedAt")
	if err != nil {
		return PRDetail{}, err
	}
	return parsePRDetail(out)
}

type PlanDetail struct {
	Approved bool       `json:"approved"`
	URL      string     `json:"url"`
	GitHub   string     `json:"github,omitempty"`
	Steps    []PlanStep `json:"steps,omitempty"`
}

type PlanStep struct {
	Text string `json:"text"`
	Done bool   `json:"done"`
}

var planStepRE = regexp.MustCompile(`^\s*[-*]\s+\[([ xX])\]\s+(.+)$`)

func parsePlanSteps(content []byte) []PlanStep {
	var steps []PlanStep
	sc := bufio.NewScanner(strings.NewReader(string(content)))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if m := planStepRE.FindStringSubmatch(sc.Text()); m != nil {
			steps = append(steps, PlanStep{Text: strings.TrimSpace(m[2]), Done: m[1] != " "})
		}
	}
	return steps
}

// planDetail reads the plan file, which is local and cheap, so it is not cached.
func planDetail(key string, p *Plan) *PlanDetail {
	if p == nil {
		return nil
	}
	d := &PlanDetail{Approved: p.Approved, URL: "/plan/" + key, GitHub: p.GitHubURL()}
	if f, err := os.Open(p.Path); err == nil {
		defer f.Close()
		buf := make([]byte, maxPlanBytes)
		n, _ := f.Read(buf)
		d.Steps = parsePlanSteps(buf[:n])
	}
	return d
}

type TaskDetail struct {
	Jira      *JiraDetail `json:"jira,omitempty"`
	JiraError string      `json:"jiraError,omitempty"`
	PR        *PRDetail   `json:"pr,omitempty"`
	PRError   string      `json:"prError,omitempty"`
	Plan      *PlanDetail `json:"plan,omitempty"`
	Fetched   string      `json:"fetched"`
}

// ttlCache keeps one value per key. A value is reused until it is older than ttl or the caller's stamp
// changes, and callers asking for the same key at the same time share one load. Errors are not kept.
type ttlCache[V any] struct {
	ttl time.Duration
	now func() time.Time

	mu sync.Mutex
	m  map[string]*cacheEntry[V]
}

type cacheEntry[V any] struct {
	stamp string
	at    time.Time
	val   V
	err   error
	done  chan struct{}
}

func newTTLCache[V any](ttl time.Duration) *ttlCache[V] {
	return &ttlCache[V]{ttl: ttl, now: time.Now, m: map[string]*cacheEntry[V]{}}
}

func (c *ttlCache[V]) get(key, stamp string, load func() (V, error)) (V, error) {
	c.mu.Lock()
	if e := c.m[key]; e != nil && e.stamp == stamp {
		if done := e.done; done != nil {
			c.mu.Unlock()
			<-done
			return e.val, e.err
		}
		if e.err == nil && c.now().Sub(e.at) < c.ttl {
			v := e.val
			c.mu.Unlock()
			return v, nil
		}
	}
	e := &cacheEntry[V]{stamp: stamp, done: make(chan struct{})}
	c.m[key] = e
	for k, old := range c.m {
		if old.done == nil && c.now().Sub(old.at) > 2*c.ttl {
			delete(c.m, k)
		}
	}
	c.mu.Unlock()

	e.val, e.err = load()

	c.mu.Lock()
	e.at = c.now()
	close(e.done)
	e.done = nil
	if e.err != nil && c.m[key] == e {
		delete(c.m, key)
	}
	c.mu.Unlock()
	return e.val, e.err
}

type detailCache struct {
	jira *ttlCache[JiraDetail]
	pr   *ttlCache[PRDetail]
}

func newDetailCache() detailCache {
	return detailCache{jira: newTTLCache[JiraDetail](detailTTL), pr: newTTLCache[PRDetail](detailTTL)}
}

// detailRequest names what to fetch for one task or PR row. A stamp changes when the row's source data
// changes, which drops the cached answer before detailTTL runs out.
type detailRequest struct {
	jiraKey   string
	jiraStamp string
	repo      string
	number    int
	prStamp   string
	plan      *Plan
	planKey   string
}

func stamp(t time.Time, extra string) string {
	return t.UTC().Format(time.RFC3339Nano) + "/" + extra
}

// detailFor finds the task or PR row with this ID in the snapshot.
func (b *Board) detailFor(id string) (detailRequest, bool) {
	snap := b.Snapshot()
	for _, t := range snap.Tasks {
		if t.Key != id {
			continue
		}
		req := detailRequest{plan: t.Plan, planKey: t.Key}
		if !t.NoTicket && !t.JiraMissing {
			req.jiraKey, req.jiraStamp = t.Key, stamp(t.Updated, "")
		}
		if t.PR != nil {
			req.repo, req.number, req.prStamp = t.PR.Repo, t.PR.Number, stamp(t.PR.UpdatedAt, t.PR.HeadSHA)
		}
		return req, true
	}
	for _, links := range [][]PRLink{snap.Reviews, snap.OtherPRs} {
		for _, l := range links {
			if l.ID() != id {
				continue
			}
			req := detailRequest{repo: l.Repo, number: l.Number, prStamp: stamp(l.UpdatedAt, "")}
			if l.Key != "" {
				req.jiraKey, req.jiraStamp = l.Key, stamp(l.UpdatedAt, "")
			}
			return req, true
		}
	}
	return detailRequest{}, false
}

// Detail fetches the Jira and GitHub halves at the same time. One failing leaves the other's data in place.
func (b *Board) Detail(req detailRequest) TaskDetail {
	var d TaskDetail
	var wg sync.WaitGroup
	if req.jiraKey != "" {
		wg.Go(func() {
			j, err := b.details.jira.get(req.jiraKey, req.jiraStamp, func() (JiraDetail, error) {
				ctx, cancel := context.WithTimeout(context.Background(), detailTimeout)
				defer cancel()
				return b.loadJira(ctx, req.jiraKey)
			})
			if err != nil {
				d.JiraError = err.Error()
				return
			}
			d.Jira = &j
		})
	}
	if req.repo != "" {
		wg.Go(func() {
			p, err := b.details.pr.get(req.repo+"#"+strconv.Itoa(req.number), req.prStamp, func() (PRDetail, error) {
				ctx, cancel := context.WithTimeout(context.Background(), detailTimeout)
				defer cancel()
				return b.loadPR(ctx, req.repo, req.number)
			})
			if err != nil {
				d.PRError = err.Error()
				return
			}
			d.PR = &p
		})
	}
	wg.Wait()
	d.Plan = planDetail(req.planKey, req.plan)
	d.Fetched = time.Now().Format(time.RFC3339)
	return d
}
