package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"software.sslmate.com/src/go-pkcs12"
)

func TestMain(m *testing.M) {
	runCommand = func(_ context.Context, _ string, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("test ran %s %s without a fake", name, strings.Join(args, " "))
	}
	startCommand = func(cmd *exec.Cmd) error {
		return fmt.Errorf("test started %s without a fake", strings.Join(cmd.Args, " "))
	}
	attachPTY = func(linked string) (*os.File, func(), error) {
		return nil, nil, fmt.Errorf("test attached to %s without a fake", linked)
	}
	os.Exit(m.Run())
}

type cmdCall struct {
	Dir  string
	Name string
	Args []string
}

func (c cmdCall) String() string { return c.Name + " " + strings.Join(c.Args, " ") }

type fakeCmds struct {
	mu     sync.Mutex
	calls  []cmdCall
	handle func(cmdCall) ([]byte, error)
}

// fakeCommands answers runCmd with handle for the rest of the test and records every call.
func fakeCommands(t *testing.T, handle func(cmdCall) ([]byte, error)) *fakeCmds {
	t.Helper()
	f := &fakeCmds{handle: handle}
	prev := runCommand
	runCommand = func(_ context.Context, dir, name string, args ...string) ([]byte, error) {
		c := cmdCall{dir, name, args}
		f.mu.Lock()
		f.calls = append(f.calls, c)
		f.mu.Unlock()
		return f.handle(c)
	}
	t.Cleanup(func() { runCommand = prev })
	return f
}

func (f *fakeCmds) ran() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.String()
	}
	return out
}

func (f *fakeCmds) ranMatching(prefix string) []string {
	var out []string
	for _, c := range f.ran() {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeCmds) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg := &Config{
		PollInterval:   Duration{time.Minute},
		RefreshTimeout: Duration{5 * time.Minute},
		MergedPRDays:   90,
		DoneDays:       30,
		ProjectKeys:    []string{"MM"},
		Jira:           JiraConfig{BaseURL: "https://example.atlassian.net/"},
		Repos:          []RepoConfig{{Name: "mattermost/mattermost"}},
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestFindKey(t *testing.T) {
	cfg := testConfig(t)
	cases := map[string]string{
		"MM-1234-fix-sync":         "MM-1234",
		"feature/mm-42_shared":     "MM-42",
		"[MM-7] Fix thing":         "MM-7",
		"UTF-8 handling":           "",
		"master":                   "",
		"XMM-12 is not our prefix": "",
	}
	for in, want := range cases {
		if got := cfg.findKey(in); got != want {
			t.Errorf("findKey(%q) = %q, want %q", in, got, want)
		}
	}
	if got := cfg.issueURL("MM-1"); got != "https://example.atlassian.net/browse/MM-1" {
		t.Errorf("issueURL = %q", got)
	}
}

func TestRollupCI(t *testing.T) {
	cases := []struct {
		name   string
		checks []ghCheck
		want   CIState
	}{
		{"none", nil, CINone},
		{"passing", []ghCheck{{TypeName: "CheckRun", Status: "COMPLETED", Conclusion: "SUCCESS"}, {TypeName: "StatusContext", State: "SUCCESS"}}, CIPassing},
		{"skipped counts as passing", []ghCheck{{TypeName: "CheckRun", Status: "COMPLETED", Conclusion: "SKIPPED"}}, CIPassing},
		{"pending run", []ghCheck{{TypeName: "CheckRun", Status: "IN_PROGRESS"}}, CIPending},
		{"pending status", []ghCheck{{TypeName: "StatusContext", State: "PENDING"}}, CIPending},
		{"failure beats pending", []ghCheck{{TypeName: "CheckRun", Status: "IN_PROGRESS"}, {TypeName: "CheckRun", Status: "COMPLETED", Conclusion: "FAILURE"}}, CIFailing},
		{"status error", []ghCheck{{TypeName: "StatusContext", State: "ERROR"}}, CIFailing},
	}
	for _, c := range cases {
		if got := rollupCI(c.checks); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestStageFor(t *testing.T) {
	cases := []struct {
		name string
		task Task
		want Stage
	}{
		{"ticket only", Task{}, StageTicket},
		{"draft plan", Task{Plan: &Plan{}}, StagePlanning},
		{"draft plan with session", Task{Plan: &Plan{}, Session: &Session{}}, StagePlanning},
		{"approved plan with session", Task{Plan: &Plan{Approved: true}, Session: &Session{}}, StageCoding},
		{"backlog plan with session", Task{Plan: &Plan{Backlog: true}, Session: &Session{}}, StagePlanBacklog},
		{"worktree only", Task{Worktree: &Worktree{}}, StageCoding},
		{"draft PR", Task{PR: &PR{State: "OPEN", Draft: true, CI: CIFailing}}, StageCoding},
		{"open PR", Task{PR: &PR{State: "OPEN", Review: "REVIEW_REQUIRED", CI: CIPassing}}, StageInReview},
		{"ci failing", Task{PR: &PR{State: "OPEN", Review: "APPROVED", CI: CIFailing}}, StageCIFailing},
		{"changes requested", Task{PR: &PR{State: "OPEN", Review: "CHANGES_REQUESTED", CI: CIPassing}}, StageChangesRequested},
		{"approved, checks running", Task{PR: &PR{State: "OPEN", Review: "APPROVED", CI: CIPending}}, StageInReview},
		{"ready", Task{PR: &PR{State: "OPEN", Review: "APPROVED", CI: CIPassing}}, StageReadyToMerge},
		{"approved, reviewer still requested", Task{PR: &PR{State: "OPEN", Review: "APPROVED", CI: CIPassing, ReviewerPending: true}}, StageInReview},
		{"your review requested", Task{PR: &PR{State: "OPEN", Review: "APPROVED", CI: CIPassing, ReviewRequested: true}}, StageReviewRequested},
		{"your review requested, ci failing", Task{PR: &PR{State: "OPEN", CI: CIFailing, ReviewRequested: true}}, StageCIFailing},
		{"assigned, changes requested", Task{PR: &PR{State: "OPEN", Review: "CHANGES_REQUESTED", CI: CIPassing, Assigned: true}}, StageAwaitingChanges},
		{"assigned, changes requested, review re-requested", Task{PR: &PR{State: "OPEN", Review: "CHANGES_REQUESTED", CI: CIPassing, Assigned: true, ReviewRequested: true}}, StageReviewRequested},
		{"merged, jira open", Task{PR: &PR{State: "MERGED"}}, StageMergedTicketOpen},
		{"merged, jira done", Task{PR: &PR{State: "MERGED"}, TicketDone: true}, StageDone},
		{"merged, jira not found", Task{PR: &PR{State: "MERGED"}, TicketMissing: true}, StageDone},
		{"merged, no ticket", Task{PR: &PR{State: "MERGED"}, NoTicket: true}, StageDone},
		{"merged, leftover worktree", Task{PR: &PR{State: "MERGED"}, TicketDone: true, Worktree: &Worktree{}}, StageCleanup},
		{"done ticket, open session", Task{TicketDone: true, Session: &Session{}}, StageCleanup},
		{"done ticket, main checkout on its branch", Task{TicketDone: true, Worktree: &Worktree{Main: true}}, StageDone},
		{"done ticket, main checkout and open session", Task{TicketDone: true, Worktree: &Worktree{Main: true}, Session: &Session{}}, StageCleanup},
		{"merged, jira open, leftover worktree", Task{PR: &PR{State: "MERGED"}, Worktree: &Worktree{}}, StageMergedTicketOpen},
		{"open PR, jira not found", Task{PR: &PR{State: "OPEN"}, TicketMissing: true}, StageInReview},
		{"open PR beats done ticket", Task{PR: &PR{State: "OPEN"}, TicketDone: true}, StageInReview},
	}
	for _, c := range cases {
		if got := stageFor(&c.task); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, stageInfo[got].label, stageInfo[c.want].label)
		}
	}
}

func TestBuildTasks(t *testing.T) {
	cfg := testConfig(t)
	now := time.Now()
	tasks := buildTasks(cfg, sources{
		issues: map[string]Ticket{
			"MM-1": {Key: "MM-1", Summary: "Ticket one", Status: "In Progress"},
			"MM-2": {Key: "MM-2", Summary: "Ticket two", Status: "To Do"},
		},
		prs: []PR{
			{Key: "MM-1", Number: 10, State: "MERGED", UpdatedAt: now},
			{Key: "MM-1", Number: 11, State: "OPEN", CI: CIFailing, UpdatedAt: now.Add(-time.Hour)},
			{Key: "MM-3", Number: 12, State: "OPEN", Title: "PR title fallback"},
			{Repo: "mattermost/logr", Number: 13, State: "OPEN", Title: "No ticket"},
		},
		plans: []Plan{
			{Key: "MM-2", ModTime: now.Add(-time.Hour), Approved: true},
			{Key: "MM-2", ModTime: now},
			{Key: "MM-99", ModTime: now},
		},
		sessions: []Session{{Key: "MM-2", Target: "work:1"}},
	}, now)

	if len(tasks) != 4 {
		t.Fatalf("got %d tasks, want 4: %+v", len(tasks), tasks)
	}
	want := []struct {
		key   string
		stage Stage
	}{{"MM-1", StageCIFailing}, {"MM-2", StagePlanning}, {"MM-3", StageInReview}, {"mattermost/logr#13", StageInReview}}
	for i, w := range want {
		if tasks[i].Key != w.key || tasks[i].Stage != w.stage {
			t.Errorf("tasks[%d] = %s %s, want %s %s", i, tasks[i].Key, tasks[i].StageLabel(), w.key, stageInfo[w.stage].label)
		}
	}
	if tasks[0].PR.Number != 11 {
		t.Errorf("MM-1 PR = %d, want open PR 11", tasks[0].PR.Number)
	}
	if tasks[1].Plan.Approved {
		t.Error("MM-2 should use the newest plan file")
	}
	if tasks[2].Summary != "PR title fallback" {
		t.Errorf("MM-3 summary = %q", tasks[2].Summary)
	}
	if k := tasks[3]; !k.NoTicket || k.DisplayKey() != "logr#13" || k.Summary != "No ticket" {
		t.Errorf("keyless task = %+v", k)
	}
}

func TestAssignedPRs(t *testing.T) {
	now := time.Now()
	tasks := buildTasks(testConfig(t), sources{
		issues: map[string]Ticket{
			"MM-1": {Key: "MM-1", Summary: "Part 2 delegated", Status: "In Progress"},
			"MM-2": {Key: "MM-2", Summary: "Delegated", Status: "In Progress"},
			"MM-3": {Key: "MM-3", Summary: "Both open", Status: "In Progress"},
		},
		prs: []PR{
			{Key: "MM-1", Number: 10, State: "MERGED", UpdatedAt: now},
			{Key: "MM-1", Number: 11, State: "OPEN", CI: CIFailing, UpdatedAt: now.Add(-time.Hour), Assigned: true},
			{Key: "MM-2", Number: 12, State: "OPEN", Review: "APPROVED", CI: CIPassing, Assigned: true},
			{Key: "MM-3", Number: 13, State: "OPEN", Draft: true, UpdatedAt: now.Add(-time.Hour)},
			{Key: "MM-3", Number: 14, State: "OPEN", CI: CIFailing, UpdatedAt: now, Assigned: true},
		},
	}, now)
	byKey := map[string]Task{}
	for _, task := range tasks {
		byKey[task.Key] = task
	}
	if task := byKey["MM-1"]; task.PR == nil || task.PR.Number != 11 || task.Stage != StageCIFailing {
		t.Errorf("MM-1 = PR %+v stage %s, want open assigned PR 11 with CI failing over merged authored PR 10", task.PR, task.StageLabel())
	}
	if task := byKey["MM-2"]; task.PR == nil || task.PR.Number != 12 || task.Stage != StageReadyToMerge {
		t.Errorf("MM-2 = PR %+v stage %s, want assigned PR 12 ready to merge", task.PR, task.StageLabel())
	}
	if task := byKey["MM-3"]; task.PR == nil || task.PR.Number != 14 || task.Stage != StageCIFailing {
		t.Errorf("MM-3 = PR %+v stage %s, want the newer assigned PR 14 with CI failing over a stale authored draft", task.PR, task.StageLabel())
	}
}

func TestAssignedSearch(t *testing.T) {
	cfg := testConfig(t)
	if got, want := cfg.assignedSearch(), "assignee:@me -author:@me"; got != want {
		t.Errorf("assignedSearch = %q, want %q", got, want)
	}
	cfg.GitHub.IgnoreAssignedAuthors = []string{"mattermost-build", "app/cursor"}
	if got, want := cfg.assignedSearch(), "assignee:@me -author:@me -author:mattermost-build -author:app/cursor"; got != want {
		t.Errorf("assignedSearch = %q, want %q", got, want)
	}
}

func TestGitHubResult(t *testing.T) {
	var resp struct {
		Data map[string]struct {
			Nodes []ghPRNode `json:"nodes"`
		} `json:"data"`
	}
	err := json.Unmarshal([]byte(`{"data": {
		"s0": {"nodes": [
			{"number": 1, "url": "u1", "state": "OPEN", "headRefName": "MM-1-x", "repository": {"nameWithOwner": "Mattermost/Mattermost"},
			 "commits": {"nodes": [{"commit": {"statusCheckRollup": {"contexts": {"nodes": [{"__typename": "StatusContext", "state": "FAILURE"}]}}}}]}},
			{"number": 2, "url": "u2", "state": "OPEN", "title": "Unrelated", "repository": {"nameWithOwner": "other/repo"}}
		]},
		"s1": {"nodes": [
			{"number": 3, "state": "OPEN", "headRefName": "MM-3-x", "repository": {"nameWithOwner": "mattermost/mattermost"},
			 "reviewRequests": {"nodes": [{"requestedReviewer": {"__typename": "User", "login": "Wiggin77"}}]}},
			{"number": 4, "state": "OPEN", "headRefName": "MM-4-x", "isCrossRepository": true, "repository": {"nameWithOwner": "mattermost/mattermost"},
			 "reviewRequests": {"nodes": [{"requestedReviewer": {"__typename": "Team"}}, {"requestedReviewer": {"__typename": "User", "login": "someone"}}]}}
		]},
		"s2": {"nodes": [
			{"number": 5, "state": "MERGED", "headRefName": "MM-5-x", "repository": {"nameWithOwner": "mattermost/mattermost"}},
			{"number": 5, "state": "MERGED", "headRefName": "MM-5-x", "repository": {"nameWithOwner": "mattermost/mattermost"}}
		]},
		"s3": {"nodes": [{"number": 6, "state": "MERGED", "headRefName": "MM-6-x", "repository": {"nameWithOwner": "mattermost/mattermost"}}]},
		"s4": {"nodes": [{"number": 7, "url": "u7", "state": "OPEN", "repository": {"nameWithOwner": "mattermost/mattermost"}, "author": {"login": "someone"},
			"headRefName": "feat/MM-71149-script", "body": "Targets MM-71902-stop-sync (#105).\n\nfixes: https://example.atlassian.net/browse/MM-71149"}]},
		"s5": {"nodes": []}
	}}`), &resp)
	if err != nil {
		t.Fatal(err)
	}
	found := make([][]ghPRNode, searchReviewed+1)
	for i := range found {
		found[i] = resp.Data[fmt.Sprintf("s%d", i)].Nodes
	}
	res := githubResult(testConfig(t), "wiggin77", found)

	type want struct {
		n                         int
		assigned, reviewRequested bool
	}
	var got []want
	for _, pr := range res.prs {
		if pr.Repo != "mattermost/mattermost" {
			t.Errorf("PR %d repo %q, want the configured name", pr.Number, pr.Repo)
		}
		if pr.Fork != (pr.Number == 4) {
			t.Errorf("PR %d Fork = %v", pr.Number, pr.Fork)
		}
		got = append(got, want{pr.Number, pr.Assigned, pr.ReviewRequested})
	}
	if w := []want{{1, false, false}, {5, false, false}, {3, true, true}, {4, true, false}, {6, true, false}}; !slices.Equal(got, w) {
		t.Errorf("task PRs %v, want %v: only configured repos, duplicates dropped, a review request counts only when it names you", got, w)
	}
	for _, pr := range res.prs {
		if want := pr.Number == 3 || pr.Number == 4; pr.ReviewerPending != want {
			t.Errorf("PR %d ReviewerPending = %v, want %v: only a request for a person counts", pr.Number, pr.ReviewerPending, want)
		}
	}
	if res.prs[0].CI != CIFailing || res.prs[0].Key != "MM-1" {
		t.Errorf("PR 1 = CI %v key %q, want failing MM-1", res.prs[0].CI, res.prs[0].Key)
	}
	if len(res.reviews) != 1 || res.reviews[0].Number != 7 || res.reviews[0].Author != "someone" {
		t.Errorf("reviews = %+v, want #7 by someone", res.reviews)
	} else if res.reviews[0].Key != "MM-71149" {
		t.Errorf("review key %q, want MM-71149 from the branch, not the base branch the body mentions first", res.reviews[0].Key)
	}
	if len(res.others) != 1 || res.others[0].Number != 2 || res.others[0].Role != RoleAuthor {
		t.Errorf("others = %+v, want your open PR #2 in other/repo", res.others)
	}
}

func TestGitHubResultPrefersFresherCopy(t *testing.T) {
	node := func(state string, updated int64) ghPRNode {
		var n ghPRNode
		n.Number, n.State, n.UpdatedAt = 1, state, time.Unix(updated, 0)
		n.Repository.NameWithOwner = "mattermost/mattermost"
		return n
	}
	found := make([][]ghPRNode, searchReviewed+1)
	found[searchMineOpen] = []ghPRNode{node("OPEN", 100)}
	found[searchMineMerged] = []ghPRNode{node("MERGED", 200)}
	if prs := githubResult(testConfig(t), "me", found).prs; len(prs) != 1 || prs[0].State != "MERGED" {
		t.Errorf("prs = %+v, want only the merged copy, since an older open copy can come from a search that fell back", prs)
	}
	found[searchMineMerged] = nil
	found[searchAssignedOpen] = []ghPRNode{node("OPEN", 300)}
	if prs := githubResult(testConfig(t), "me", found).prs; len(prs) != 1 || prs[0].UpdatedAt.Unix() != 300 || prs[0].Assigned {
		t.Errorf("prs = %+v, want the fresher copy, still counted as authored rather than assigned", prs)
	}
}

func TestPauseAfter(t *testing.T) {
	now := time.Now()
	b := NewBoard(testConfig(t))
	b.pauseAfter(context.Background(), fmt.Errorf("You have exceeded a secondary rate limit"), ghRate{}, now)
	if !b.ghPause.until.Equal(now.Add(time.Minute)) {
		t.Errorf("secondary limit: paused until %v, want a minute from now", b.ghPause.until)
	}
	b.ghPause = ghPause{}
	b.ghRate = ghRate{5000, 0, now.Add(20 * time.Minute)}
	b.pauseAfter(context.Background(), fmt.Errorf("API rate limit exceeded"), ghRate{}, now)
	if !b.ghPause.until.Equal(b.ghRate.ResetAt) {
		t.Errorf("budget used up: paused until %v, want the last reset GitHub reported, %v", b.ghPause.until, b.ghRate.ResetAt)
	}
}

func TestRunSearches(t *testing.T) {
	searches := []prSearch{
		{"is:pr is:open author:@me", 3, prOpen},
		{"is:pr is:open review-requested:@me", 100, prLink},
	}
	page := func(hasNext bool, cursor string, numbers ...int) string {
		var nodes []string
		for _, n := range numbers {
			nodes = append(nodes, fmt.Sprintf(`{"number": %d}`, n))
		}
		return fmt.Sprintf(`{"pageInfo": {"hasNextPage": %v, "endCursor": %q}, "nodes": [%s]}`, hasNext, cursor, strings.Join(nodes, ","))
	}
	var queries []string
	var varSets []map[string]string
	post := func(_ context.Context, query string, vars map[string]string) ([]byte, error) {
		queries, varSets = append(queries, query), append(varSets, vars)
		switch len(queries) {
		case 1:
			return nil, fmt.Errorf("HTTP 502")
		case 2:
			return []byte(`{"data": {"viewer": {"login": "wiggin77"}, "s0": ` + page(true, "c1", 1, 2) + `, "s1": ` + page(false, "", 3) + `}}`), nil
		default:
			return []byte(`{"data": {"viewer": {"login": "wiggin77"}, "s0": ` + page(true, "c2", 4) + `}}`), nil
		}
	}
	delay := graphQLRetryDelay
	graphQLRetryDelay = 0
	t.Cleanup(func() { graphQLRetryDelay = delay })
	res, err := runSearches(context.Background(), post, searches)
	if err != nil {
		t.Fatal(err)
	}
	if res.login != "wiggin77" || len(res.found[0]) != 3 || len(res.found[1]) != 1 || slices.Contains(res.failed, true) {
		t.Fatalf("login %q, found %d and %d PRs, failed %v, want wiggin77, 3 and 1, none failed", res.login, len(res.found[0]), len(res.found[1]), res.failed)
	}
	if len(queries) != 3 {
		t.Fatalf("%d requests, want 3: a retry, then a second page only for the search that has one, then stop at the limit", len(queries))
	}
	if !strings.Contains(queries[1], "...openPR") || !strings.Contains(queries[1], "fragment linkPR") || !strings.Contains(queries[1], "first: 100") {
		t.Errorf("first page query lacks a search or fragment:\n%s", queries[1])
	}
	if strings.Contains(queries[2], "s1:") || strings.Contains(queries[2], "fragment linkPR") || !strings.Contains(queries[2], "first: 1, after: $a0") {
		t.Errorf("second page should ask only for search 0's remaining 1, after its cursor, without unused fragments:\n%s", queries[2])
	}
	if varSets[2]["a0"] != "c1" || varSets[2]["q0"] != searches[0].query {
		t.Errorf("second page vars = %v", varSets[2])
	}
}

func TestRunSearchesStopsWithoutProgress(t *testing.T) {
	for _, c := range []struct {
		name  string
		pages []string
		want  int
	}{
		{"empty page", []string{`{"pageInfo": {"hasNextPage": true, "endCursor": "c1"}, "nodes": []}`}, 1},
		{"no cursor", []string{`{"pageInfo": {"hasNextPage": true, "endCursor": null}, "nodes": [{"number": 1}]}`}, 1},
		{"same cursor", []string{
			`{"pageInfo": {"hasNextPage": true, "endCursor": "c1"}, "nodes": [{"number": 1}]}`,
			`{"pageInfo": {"hasNextPage": true, "endCursor": "c1"}, "nodes": [{"number": 2}]}`,
		}, 2},
	} {
		requests := 0
		post := func(context.Context, string, map[string]string) ([]byte, error) {
			if requests == len(c.pages) {
				t.Fatalf("%s: request %d made after the search stopped moving", c.name, requests+1)
			}
			requests++
			return []byte(`{"data": {"viewer": {"login": "me"}, "s0": ` + c.pages[requests-1] + `}}`), nil
		}
		if _, err := runSearches(context.Background(), post, []prSearch{{"q", searchMax, prOpen}}); err != nil {
			t.Fatal(err)
		}
		if requests != c.want {
			t.Errorf("%s: %d requests, want %d", c.name, requests, c.want)
		}
	}
}

func TestRunSearchesPartialFailure(t *testing.T) {
	delay := graphQLRetryDelay
	graphQLRetryDelay = 0
	t.Cleanup(func() { graphQLRetryDelay = delay })
	searches := []prSearch{{"a", searchMax, prOpen}, {"b", searchMax, prLink}}
	requests := 0
	post := func(context.Context, string, map[string]string) ([]byte, error) {
		requests++
		return []byte(`{"data": {"viewer": {"login": "me"}, "rateLimit": {"limit": 5000, "remaining": 4000, "resetAt": "2026-11-10T01:00:00Z"},
			"s0": {"pageInfo": {"hasNextPage": false}, "nodes": [{"number": 1}, null]}, "s1": null},
			"errors": [{"message": "SAML enforcement blocks this"}]}`), fmt.Errorf("gh: exit status 1")
	}
	res, err := runSearches(context.Background(), post, searches)
	if err == nil || !strings.Contains(err.Error(), "SAML") {
		t.Errorf("err = %v, want the GraphQL error", err)
	}
	if requests != 1 {
		t.Errorf("%d requests, want 1: partial data isn't retried", requests)
	}
	if res.login != "me" || len(res.found[0]) != 1 || !slices.Equal(res.failed, []bool{false, true}) || res.rate.Remaining != 4000 {
		t.Errorf("login %q, found %d, failed %v, rate %+v: want the parts that came back kept, a PR you can't see skipped, and the null search failed", res.login, len(res.found[0]), res.failed, res.rate)
	}

	for _, c := range []struct {
		name string
		out  string
		err  error
		want string
	}{
		{"no data", `{"data": null}`, nil, "no data"},
		{"gh failed without GraphQL errors", `{"data": {"viewer": {"login": "me"}}}`, fmt.Errorf("gh: exit status 1"), "exit status 1"},
	} {
		post := func(context.Context, string, map[string]string) ([]byte, error) { return []byte(c.out), c.err }
		if _, err := postGraphQL(context.Background(), post, "q", nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", c.name, err, c.want)
		}
	}

	requests = 0
	post = func(context.Context, string, map[string]string) ([]byte, error) {
		requests++
		return nil, fmt.Errorf("gh: API rate limit exceeded for user ID 1")
	}
	res, err = runSearches(context.Background(), post, searches)
	if !isRateLimited(err) || requests != 1 || !slices.Equal(res.failed, []bool{true, true}) {
		t.Errorf("rate limited: err %v, %d requests, failed %v; want no retry and every search failed", err, requests, res.failed)
	}
}

func TestSearchFallback(t *testing.T) {
	old, now := time.Unix(1000, 0), time.Unix(2000, 0)
	prev := ghData{login: "me", found: [][]ghPRNode{{{Number: 1}}, {{Number: 2}}, nil}, at: []time.Time{old, old, {}}}
	res := searchResult{found: [][]ghPRNode{{{Number: 3}}, nil, nil}, failed: []bool{false, true, true}}
	d := res.withFallback(prev, now)
	if d.login != "me" || d.found[0][0].Number != 3 || d.found[1][0].Number != 2 || d.found[2] != nil {
		t.Errorf("found %v, login %q: want new results, then the last good ones for a failed search, and nothing where there were none", d.found, d.login)
	}
	if !slices.Equal(d.at, []time.Time{now, old, {}}) {
		t.Errorf("at %v", d.at)
	}
	if at := d.staleSince(now); !at.Equal(old) {
		t.Errorf("staleSince = %v, want %v", at, old)
	}
	fresh := searchResult{found: [][]ghPRNode{nil, nil, nil}, failed: []bool{false, false, false}}.withFallback(prev, now)
	if at := fresh.staleSince(now); !at.IsZero() {
		t.Errorf("fresh data staleSince = %v, want zero", at)
	}
	if d := res.withFallback(ghData{}, now); d.found[1] != nil || !d.staleSince(now).IsZero() {
		t.Errorf("first refresh: found %v; want nothing to fall back to", d.found)
	}
	partial := searchResult{found: [][]ghPRNode{nil, {{Number: 4}}, nil}, failed: []bool{false, true, true}}
	if d := partial.withFallback(ghData{}, now); len(d.found[1]) != 1 || !d.at[1].IsZero() {
		t.Errorf("first refresh, later page failed: found %v, at %v; want the pages that came back, not marked fresh", d.found, d.at)
	}
}

func TestPauseNotice(t *testing.T) {
	now := time.Date(2026, 11, 10, 14, 31, 0, 0, time.Local)
	p := ghPause{}.next(nil, ghRate{5000, 412, now.Add(33 * time.Minute).UTC()}, time.Time{}, now)
	if got, want := p.notice(), "GitHub paused until 15:04 (412 of 5,000 points left this hour)"; got != want {
		t.Errorf("notice = %q, want %q", got, want)
	}
	if got := asOf(now.Add(-30*time.Hour), now); got != now.Add(-30*time.Hour).Format("Jan 2 15:04") {
		t.Errorf("asOf a day ago = %q, want the date too", got)
	}
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("thousands(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestGitHubPause(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	reset := now.Add(40 * time.Minute)
	secondary := fmt.Errorf("gh: HTTP 403: You have exceeded a secondary rate limit")
	for _, c := range []struct {
		name      string
		prev      ghPause
		err       error
		rate      ghRate
		reset     time.Time
		wantUntil time.Time
	}{
		{"healthy", ghPause{}, nil, ghRate{5000, 4000, reset}, time.Time{}, time.Time{}},
		{"budget low", ghPause{}, nil, ghRate{5000, 499, reset}, time.Time{}, reset},
		{"budget low, reset passed", ghPause{}, nil, ghRate{5000, 499, now.Add(-time.Minute)}, time.Time{}, time.Time{}},
		{"other error", ghPause{}, fmt.Errorf("HTTP 502"), ghRate{}, time.Time{}, time.Time{}},
		{"secondary limit", ghPause{}, secondary, ghRate{}, time.Time{}, now.Add(time.Minute)},
		{"secondary limit again", ghPause{backoff: 20 * time.Minute}, secondary, ghRate{}, time.Time{}, now.Add(30 * time.Minute)},
		{"hourly limit", ghPause{}, fmt.Errorf("API rate limit exceeded"), ghRate{}, reset, reset},
		{"hourly limit, reset unknown", ghPause{}, fmt.Errorf("API rate limit exceeded"), ghRate{}, time.Time{}, now.Add(15 * time.Minute)},
	} {
		if got := c.prev.next(c.err, c.rate, c.reset, now); !got.until.Equal(c.wantUntil) {
			t.Errorf("%s: paused until %v, want %v", c.name, got.until, c.wantUntil)
		}
	}
	backedOff := ghPause{backoff: 2 * time.Minute}
	if got := backedOff.next(fmt.Errorf("HTTP 502"), ghRate{}, time.Time{}, now); got.backoff != 2*time.Minute {
		t.Errorf("failed request: backoff %v, want it kept", got.backoff)
	}
	if got := backedOff.next(nil, ghRate{5000, 4000, reset}, time.Time{}, now); got.backoff != 0 {
		t.Errorf("answered request: backoff %v, want it reset", got.backoff)
	}
}

func TestViewPRs(t *testing.T) {
	links := []PRLink{
		{Repo: "mattermost/mattermost", Number: 5, URL: "u5"},
		{Repo: "mattermost/gone", Number: 6, URL: "u6"},
	}
	var gotQuery string
	var gotVars map[string]string
	post := func(_ context.Context, query string, vars map[string]string) ([]byte, error) {
		gotQuery, gotVars = query, vars
		return []byte(`{"data": {"v0": {"pullRequest": {"title": "MM-9 Fix", "url": "https://github.com/mattermost/mattermost/pull/5",
			"headRefName": "MM-8-fix", "body": "Follows MM-7", "state": "MERGED", "author": {"login": "someone"}}}, "v1": null}, "errors": [{"message": "Could not resolve to a Repository"}]}`), fmt.Errorf("gh: exit status 1")
	}
	found, err := viewGitHub(context.Background(), post, testConfig(t), links, nil)
	views, gone := found.prs, found.gonePRs
	if err == nil {
		t.Error("want the failed lookup reported")
	}
	if len(gone) != 1 || !gone["u6"] {
		t.Errorf("gone = %v, want the PR GitHub couldn't resolve", gone)
	}
	if !strings.Contains(gotQuery, "pullRequest(number: 5)") || !strings.Contains(gotQuery, "headRefName") || gotVars["ov1"] != "mattermost" || gotVars["nv1"] != "gone" {
		t.Errorf("query %s vars %v", gotQuery, gotVars)
	}
	v, ok := views["u5"]
	if len(views) != 1 || !ok || v.State != "MERGED" || v.Author != "someone" || v.Key != "MM-8" || v.TicketURL != "https://example.atlassian.net/browse/MM-8" || v.URL != "https://github.com/mattermost/mattermost/pull/5" {
		t.Errorf("views = %+v", views)
	}
}

func TestCIBeyondFirstChecks(t *testing.T) {
	node := func(truncated bool, state string) ghPRNode {
		var n ghPRNode
		js := fmt.Sprintf(`{"commits": {"nodes": [{"commit": {"statusCheckRollup": {"state": %q, "contexts": {
			"pageInfo": {"hasNextPage": %v}, "nodes": [{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"}]}}}}]}}`, state, truncated)
		if err := json.Unmarshal([]byte(js), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	cfg := testConfig(t)
	for _, c := range []struct {
		truncated bool
		state     string
		want      CIState
	}{
		{false, "FAILURE", CIPassing},
		{true, "FAILURE", CIFailing},
		{true, "PENDING", CIPending},
		{true, "", CIPassing},
	} {
		if got := node(c.truncated, c.state).pr(cfg, "a/b").CI; got != c.want {
			t.Errorf("truncated %v, state %q: CI %v, want %v (GitHub's state only stands in for checks past the first 100)", c.truncated, c.state, got, c.want)
		}
	}
}

func TestReviewRowsForTaskPRs(t *testing.T) {
	links := []PRLink{
		{Repo: "Mattermost/Mattermost", Number: 12, Role: RoleRequested},
		{Repo: "mattermost/mattermost", Number: 13, Role: RoleRequested},
		{Repo: "mattermost/logr", Number: 12, Role: RoleReviewed},
		{Repo: "mattermost/mattermost", Number: 14, Role: RoleReviewed},
		{Repo: "mattermost/mattermost", Number: 15, Role: RoleRequested, Review: &Review{Worktree: &Worktree{}}},
		{Repo: "mattermost/mattermost", Number: 16, Role: RoleRequested},
		{Repo: "mattermost/mattermost", Number: 17, Role: RoleRequested},
		{Repo: "mattermost/mattermost", Number: 18, Role: RoleRequested, Review: &Review{Worktree: &Worktree{}}},
	}
	prs := []PR{
		{Repo: "mattermost/mattermost", Number: 12},
		{Repo: "mattermost/mattermost", Number: 13},
		{Repo: "mattermost/mattermost", Number: 14},
		{Repo: "mattermost/mattermost", Number: 15},
		{Repo: "mattermost/mattermost", Number: 16, Draft: true, ReviewRequested: true},
		{Repo: "mattermost/mattermost", Number: 17, Draft: true},
		{Repo: "mattermost/mattermost", Number: 18},
	}

	tasks := []Task{{PR: &prs[0]}, {PR: &prs[2]}, {PR: &prs[3]}, {PR: &prs[4]}, {PR: &prs[5]}, {PR: &prs[6], NoTicket: true}}
	numbers := func(links []PRLink) []int {
		var got []int
		for _, l := range links {
			got = append(got, l.Number)
		}
		return got
	}
	if got, want := numbers(withoutTaskPRs(slices.Clone(links), tasks, "wiggin77")), []int{13, 12, 15, 16}; !slices.Equal(got, want) {
		t.Errorf("rows kept %v, want %v: drop rows for PRs a task shows, keep other PRs' rows, rows with a review session (unless the task is ticketless) and drafts requesting you", got, want)
	}
	leftovers := []PRLink{{Repo: "Mattermost/Mattermost", Number: 18}, {Repo: "mattermost/mattermost", Number: 19}, {Repo: "mattermost/mattermost", Number: 20}}
	keyed := []PR{prs[6], {Repo: "mattermost/mattermost", Number: 19, Key: "MM-19"}}
	if got, want := numbers(withoutPRSessions(leftovers, keyed)), []int{19, 20}; !slices.Equal(got, want) {
		t.Errorf("leftovers kept %v, want %v: a ticketless PR's task shows its session", got, want)
	}
	if got, want := numbers(withoutTaskPRs(slices.Clone(links), tasks, "")), numbers(links); !slices.Equal(got, want) {
		t.Errorf("rows kept %v, want all %v while the GitHub login is unknown", got, want)
	}
}

func TestParseWorktrees(t *testing.T) {
	out := []byte("worktree /src/mm\nHEAD abc\nbranch refs/heads/master\n\nworktree /src/mm-wt/MM-5\nHEAD def\nbranch refs/heads/MM-5-fix\n\nworktree /src/detached\nHEAD 123\ndetached\n\nworktree /src/mm-wt/MM-6\nHEAD 456\nbranch refs/heads/MM-6-gone\nprunable gitdir file points to non-existent location\n")
	wts := parseWorktrees(out)
	if len(wts) != 4 {
		t.Fatalf("got %d worktrees", len(wts))
	}
	if wts[1].Path != "/src/mm-wt/MM-5" || wts[1].Branch != "MM-5-fix" {
		t.Errorf("worktree 1 = %+v", wts[1])
	}
	if wts[2].Branch != "" {
		t.Errorf("detached worktree branch = %q", wts[2].Branch)
	}
	if !wts[0].Main || wts[1].Main || wts[2].Main {
		t.Error("only the first worktree is the main checkout")
	}
	if wts[1].Missing || !wts[3].Missing || wts[3].Branch != "MM-6-gone" {
		t.Errorf("only a prunable worktree is missing: %+v, %+v", wts[1], wts[3])
	}
}

func TestListWorktreesKeys(t *testing.T) {
	cfg, r := localConfig(t)
	path := func(suffix string) string { return worktreePath(cfg, r, suffix) }
	l := &fakeLocal{worktrees: []fakeWorktree{
		{path: r.Path, branch: "master"},
		{path: path("MM-1"), branch: "MM-1-fix"},
		{path: path("MM-2"), branch: "cursor/bc-1234"},
		{path: path("MM-3"), branch: "MM-4-other"},
		{path: path("MM-5-extra"), branch: "spike"},
		{path: path("pr7"), branch: "fix-import"},
		{path: filepath.Join(t.TempDir(), "elsewhere-MM-6"), branch: "fix"},
	}}
	fakeCommands(t, l.handle)
	wts, err := listWorktrees(t.Context(), cfg, r)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, wt := range wts {
		got = append(got, wt.Key)
	}
	if want := []string{"", "MM-1", "MM-2", "MM-4", "", "", ""}; !slices.Equal(got, want) {
		t.Errorf("keys = %q, want %q: a branch without a key falls back to the ticket's folder name", got, want)
	}
}

func TestPlanStatus(t *testing.T) {
	cases := map[string]string{
		"---\nstatus: approved\n---\n# Plan":       "approved",
		"---\ntitle: x\nstatus: \"Approved\"\n---": "approved",
		"---\nstatus: Backlog\n---\n":              "backlog",
		"---\nstatus: draft\n---\n":                "draft",
		"# Plan\nstatus: approved\n":               "",
		"---\ntitle: x\n---\nstatus: approved\n":   "",
		"":                                         "",
	}
	for in, want := range cases {
		if got := planStatus([]byte(in)); got != want {
			t.Errorf("planStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSetPlanStatus(t *testing.T) {
	cases := map[string]string{
		"# Plan\n":                        "---\nstatus: approved\n---\n# Plan\n",
		"":                                "---\nstatus: approved\n---\n",
		"---\nstatus: draft\n---\n# Plan": "---\nstatus: approved\n---\n# Plan",
		"---\ntitle: x\nstatus: \"Draft\"\n---\n": "---\ntitle: x\nstatus: approved\n---\n",
		"---\ntitle: x\n---\nstatus: draft\n":     "---\nstatus: approved\ntitle: x\n---\nstatus: draft\n",
		"---\r\nstatus: draft\r\n---\r\nbody":     "---\r\nstatus: approved\r\n---\r\nbody",
		"---\nstatus: draft\n":                    "---\nstatus: approved\n---\n---\nstatus: draft\n",
	}
	for in, want := range cases {
		got := setPlanStatus([]byte(in), planApproved)
		if string(got) != want {
			t.Errorf("setPlanStatus(%q) = %q, want %q", in, got, want)
		}
		if planStatus(got) != planApproved {
			t.Errorf("setPlanStatus(%q) is not approved", in)
		}
	}
	if got := setPlanStatus([]byte("---\nstatus: approved\n---\n"), planBacklog); string(got) != "---\nstatus: backlog\n---\n" {
		t.Errorf("backlog = %q", got)
	}
}

func TestApproveEndpoint(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "MM-1.md")
	draft := []byte("---\nstatus: draft\n---\n# Plan\n")
	if err := os.WriteFile(plan, draft, 0o644); err != nil {
		t.Fatal(err)
	}
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Tasks:   []Task{{Key: "MM-1", Stage: StagePlanning, Plan: &Plan{Key: "MM-1", Path: plan}}, {Key: "MM-2", Stage: StageTicket}},
		Updated: time.Now(),
	}
	h := newServer(board, "")
	do := func(path, remote, hash string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(url.Values{"hash": {hash}}.Encode()))
		req.Host = "localhost"
		req.RemoteAddr = remote
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Taskboard", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	const local = "127.0.0.1:1234"
	hash := planHash(draft)
	page := func(remote string) string {
		req := httptest.NewRequest("GET", "/plan/MM-1", nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("plan page: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if p := page(local); !strings.Contains(p, `id="approve"`) || !strings.Contains(p, hash) {
		t.Error("local plan page should offer Approve with the plan's hash")
	}
	if strings.Contains(page("192.0.2.1:1234"), `id="approve"`) {
		t.Error("a viewer should not get the Approve button")
	}
	if code := do("/approve/MM-1", "192.0.2.1:1234", hash); code != http.StatusForbidden {
		t.Errorf("viewer: %d, want 403", code)
	}
	if code := do("/approve/MM-2", local, hash); code != http.StatusNotFound {
		t.Errorf("no plan: %d, want 404", code)
	}
	if code := do("/approve/MM-1", local, planHash([]byte("older"))); code != http.StatusConflict {
		t.Errorf("changed plan: %d, want 409", code)
	}
	if code := do("/approve/MM-1", local, hash); code != http.StatusNoContent {
		t.Fatalf("approve: %d, want 204", code)
	}
	approved, _ := os.ReadFile(plan)
	if planStatus(approved) != planApproved {
		t.Errorf("plan not approved: %q", approved)
	}
	board.snap.Tasks[0].Plan.Approved = true
	if p := page(local); strings.Contains(p, `id="approve"`) || !strings.Contains(p, `id="backlog"`) {
		t.Error("an approved plan's page should offer Backlog but not Approve")
	}
	if code := do("/backlog/MM-1", local, planHash(approved)); code != http.StatusNoContent {
		t.Fatalf("backlog: %d, want 204", code)
	}
	if got, _ := os.ReadFile(plan); planStatus(got) != planBacklog {
		t.Errorf("plan not in backlog: %q", got)
	}
}

func TestParseWindows(t *testing.T) {
	cfg := testConfig(t)
	out := []byte("tb-1a2b:0\tMM-1\t@0\t1\t\nwork:0\tMM-1\t@0\t\t\nwork:1\tnotes\t@1\t\t\nmine:1\tnotes\t@1\t\t\nwork:2\tmattermost-x\t@2\t\tmattermost/mattermost\n")
	got := parseWindows(cfg, out)
	if len(got) != 3 || got[0].Target != "work:0" || got[0].Key != "MM-1" || got[1].Target != "work:1" || got[1].Key != "" || got[1].Repo != "" {
		t.Errorf("windows = %+v; want each window once, from unmarked sessions", got)
	}
	if len(got) == 3 && got[2].Repo != "mattermost/mattermost" {
		t.Errorf("repo session window = %+v, want its repo from the marker", got[2])
	}
	if got := parseWindows(cfg, []byte("work:0\tnotes\t@0\t\t\nwork:1\tMM-2\t@1\t\t\n")); len(got) != 2 || got[1].Key != "MM-2" {
		t.Errorf("the last window must not be dropped: %+v", got)
	}
}

func TestRepoSession(t *testing.T) {
	cfg := testConfig(t)
	cfg.WorktreeDir = "/wt"
	r := RepoConfig{Name: "mattermost/mattermost", Path: "/src/mattermost"}
	p, window, err := repoSession(cfg, r, "fix-flaky.test_2")
	if err != nil {
		t.Fatal(err)
	}
	want := StartPlan{Mode: StartNew, Repo: r.Name, Path: "/wt/mattermost-fix-flaky.test_2", Branch: "fix-flaky.test_2"}
	if !reflect.DeepEqual(p, want) || window != "mattermost-fix-flaky.test_2" {
		t.Errorf("plan = %+v, window %q; want %+v, mattermost-fix-flaky.test_2", p, window, want)
	}
	for _, name := range []string{"", "-x", ".x", "a/b", "a b", "a:b", strings.Repeat("a", maxBranchLen+1), "mm-123-x", "pr12"} {
		if _, _, err := repoSession(cfg, r, name); err == nil {
			t.Errorf("repoSession(%q) should fail", name)
		}
	}
}

func TestRepoRows(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{{Name: "o/b", Path: "/src/b"}, {Name: "o/remote"}, {Name: "o/a", Path: "/src/a"}}
	windows := []Session{
		{Name: "a-one", Repo: "o/a"},
		{Name: "a-hand", Target: "work:1"},
		{Name: "gone-x", Repo: "o/gone"},
		{Name: "a-two", Repo: "O/A"},
	}
	got := repoRows(cfg, windows)
	if len(got) != 2 || got[0].Name != "o/b" || got[0].Checkout != "b" || len(got[0].Windows) != 0 || got[1].Name != "o/a" {
		t.Fatalf("rows = %+v; want the local repos in config order", got)
	}
	if len(got[1].Windows) != 2 || got[1].Windows[0].Name != "a-one" || got[1].Windows[1].Name != "a-two" {
		t.Errorf("o/a windows = %+v; want only its marked windows", got[1].Windows)
	}
}

func TestStaleLinked(t *testing.T) {
	now := time.Unix(10_000, 0)
	out := []byte("work\t\t0\t100\ntb-old\t1\t0\t100\ntb-attached\t1\t1\t100\ntb-new\t1\t0\t9990\n")
	if got := staleLinked(out, now); !slices.Equal(got, []string{"tb-old"}) {
		t.Errorf("stale = %v, want only the old unattached linked session", got)
	}
}

func TestCheckHost(t *testing.T) {
	cfg := testConfig(t)
	cfg.AllowedHosts = []string{"ubuntu.tail1234.ts.net"}
	h := (&server{board: NewBoard(cfg)}).checkHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	cases := map[string]int{
		"localhost:8484":             http.StatusOK,
		"127.0.0.1:8484":             http.StatusOK,
		"[::1]:8484":                 http.StatusOK,
		"192.168.1.20:8484":          http.StatusOK,
		"ubuntu.tail1234.ts.net":     http.StatusOK,
		"evil.example.com:8484":      http.StatusForbidden,
		"localhost.evil.example.com": http.StatusForbidden,
	}
	for host, want := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("host %s: got %d, want %d", host, rec.Code, want)
		}
	}
}

func TestDecodeIssues(t *testing.T) {
	out := []byte(`[{"changelog":null,"fields":{"status":{"id":"6","name":"Closed","statusCategory":{"id":3,"key":"done","name":"Done"}},"summary":"Plugin fix"},"id":"154491","key":"MM-71003","names":null},
{"fields":{"status":{"name":"In Progress","statusCategory":{"key":"indeterminate"}},"summary":"Other"},"key":"MM-2"}]`)
	issues, err := decodeIssues(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []Ticket{
		{Key: "MM-71003", Summary: "Plugin fix", Status: "Closed", Done: true},
		{Key: "MM-2", Summary: "Other", Status: "In Progress"},
	}
	if len(issues) != len(want) {
		t.Fatalf("got %d issues", len(issues))
	}
	for i := range want {
		if issues[i] != want[i] {
			t.Errorf("issues[%d] = %+v, want %+v", i, issues[i], want[i])
		}
	}
}

func TestMergePRLinks(t *testing.T) {
	pr := func(repo string, n, updated int) ghPRNode {
		var r ghPRNode
		r.Repository.NameWithOwner = repo
		r.Number = n
		r.URL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, n)
		r.UpdatedAt = time.Unix(int64(updated), 0)
		return r
	}
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{{Name: "mattermost/mattermost"}}
	found := [3][]ghPRNode{
		RoleRequested: {pr("mattermost/mattermost", 1, 1), pr("other/repo", 2, 3)},
		RoleAuthor:    {pr("mattermost/mattermost", 3, 9), pr("Other/Repo", 4, 2)},
		RoleReviewed:  {pr("mattermost/mattermost", 1, 1), pr("Mattermost/Mattermost", 5, 5), pr("other/repo", 6, 4), pr("mattermost/mattermost", 7, 2)},
	}
	found[RoleRequested][0].Title = "MM-10 Fix the thing"
	found[RoleRequested][0].Body = "Ticket: https://example.atlassian.net/browse/MM-11"
	found[RoleReviewed][1].Body = "#### Ticket Link\nhttps://example.atlassian.net/browse/MM-12"
	reviews, others := splitPRLinks(cfg, mergePRLinks(cfg, found))

	type want struct {
		n    int
		role Role
	}
	check := func(name string, got []PRLink, want []want) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %d links, want %d", name, len(got), len(want))
		}
		for i, w := range want {
			if got[i].Number != w.n || got[i].Role != w.role {
				t.Errorf("%s[%d] = #%d role %d, want #%d role %d", name, i, got[i].Number, got[i].Role, w.n, w.role)
			}
		}
	}
	check("reviews", reviews, []want{{1, RoleRequested}, {5, RoleReviewed}, {7, RoleReviewed}})
	for i, key := range []string{"MM-10", "MM-12", ""} {
		if reviews[i].Key != key {
			t.Errorf("reviews[%d].Key = %q, want %q", i, reviews[i].Key, key)
		}
	}
	if want := cfg.issueURL("MM-10"); reviews[0].TicketURL != want {
		t.Errorf("reviews[0].TicketURL = %q, want %q", reviews[0].TicketURL, want)
	}
	if reviews[2].TicketURL != "" {
		t.Errorf("reviews[2].TicketURL = %q, want none", reviews[2].TicketURL)
	}
	check("others", others, []want{{2, RoleRequested}, {4, RoleAuthor}, {6, RoleReviewed}})
}

func TestPRKeys(t *testing.T) {
	cfg := testConfig(t)
	for _, c := range []struct {
		name, branch, title, body string
		link, task                string
	}{
		{"branch over a key the body mentions first", "feat/MM-71149-script-history-sync", "feat(history): add a script",
			"Targets `MM-71902-cross-guard-stop` (#105).\n\n## Jira ticket\n\nfixes: https://example.atlassian.net/browse/MM-71149", "MM-71149", "MM-71149"},
		{"branch over title", "MM-1-fix", "MM-2 Fix the thing", "MM-3", "MM-1", "MM-1"},
		{"title when the branch has none", "patch-1", "[MM-2] Fix the thing", "MM-3", "MM-2", "MM-2"},
		{"title when the branch has another project's key", "UTF-8-fix", "MM-2 Fix", "", "MM-2", "MM-2"},
		{"body only for links", "main", "Fix the thing", "Ticket: https://example.atlassian.net/browse/MM-3", "MM-3", ""},
		{"first key in the body", "", "", "Targets `MM-71902-stop` (#105).\nfixes: MM-71149", "MM-71902", ""},
		{"lower case", "feature/mm-42_shared", "", "", "MM-42", "MM-42"},
		{"none", "main", "Fix the thing", "See UTF-8", "", ""},
	} {
		var n ghPRNode
		n.HeadRefName, n.Title, n.Body = c.branch, c.title, c.body
		var l PRLink
		l.setKey(cfg, n)
		if l.Key != c.link {
			t.Errorf("%s: link key %q, want %q", c.name, l.Key, c.link)
		}
		wantURL := ""
		if c.link != "" {
			wantURL = cfg.issueURL(c.link)
		}
		if l.TicketURL != wantURL {
			t.Errorf("%s: link TicketURL %q, want %q", c.name, l.TicketURL, wantURL)
		}
		if got := n.pr(cfg, "a/b").Key; got != c.task {
			t.Errorf("%s: task PR key %q, want %q", c.name, got, c.task)
		}
	}
}

func TestPRFragmentsFetchKeyFields(t *testing.T) {
	for kind, f := range prFragments {
		if prKind(kind) == issueKind {
			continue
		}
		fields := strings.Fields(f.fields)
		for _, want := range []string{"headRefName", "title"} {
			if !slices.Contains(fields, want) {
				t.Errorf("fragment %s lacks %s, which PR keys come from", f.name, want)
			}
		}
		if prKind(kind) != prMerged && !slices.Contains(fields, "body") {
			t.Errorf("fragment %s lacks body, which link keys fall back to", f.name)
		}
	}
}

func TestSplitPRLinksOtherOrgs(t *testing.T) {
	link := func(repo string, n int, role Role) PRLink {
		return PRLink{Repo: repo, Number: n, Role: role}
	}
	links := []PRLink{
		link("mattermost/mattermost", 1, RoleRequested),
		link("mattermost-community/x", 2, RoleRequested),
		link("acme/y", 3, RoleReviewed),
		link("other/repo", 4, RoleRequested),
		link("other/repo", 5, RoleAuthor),
		link("other/repo", 6, RoleReviewed),
		link("mattermost/mattermost", 7, RoleAuthor),
	}
	numbers := func(ls []PRLink) []int {
		var out []int
		for _, l := range ls {
			out = append(out, l.Number)
		}
		return out
	}
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{{Name: "mattermost/mattermost"}}

	reviews, others := splitPRLinks(cfg, links)
	if want := []int{1}; !slices.Equal(numbers(reviews), want) {
		t.Errorf("reviews = %v, want %v", numbers(reviews), want)
	}
	if want := []int{2, 3, 4, 5, 6}; !slices.Equal(numbers(others), want) {
		t.Errorf("empty github.organizations: others = %v, want %v", numbers(others), want)
	}

	cfg.GitHub.Organizations = []string{"mattermost-community", "Acme"}
	reviews, others = splitPRLinks(cfg, links)
	if want := []int{1}; !slices.Equal(numbers(reviews), want) {
		t.Errorf("reviews with github.organizations = %v, want %v (configured repos are never filtered)", numbers(reviews), want)
	}
	if want := []int{2, 3}; !slices.Equal(numbers(others), want) {
		t.Errorf("others with github.organizations = %v, want %v", numbers(others), want)
	}
}

func TestShowsOther(t *testing.T) {
	for _, c := range []struct {
		orgs []string
		repo string
		want bool
	}{
		{nil, "any/repo", true},
		{[]string{"mattermost"}, "mattermost/mattermost", true},
		{[]string{"mattermost"}, "Mattermost/mattermost", true},
		{[]string{"Mattermost"}, "mattermost/mattermost", true},
		{[]string{"mattermost"}, "mattermost-x/repo", false},
		{[]string{"mattermost"}, "x-mattermost/repo", false},
		{[]string{"mattermost"}, "other/mattermost", false},
		{[]string{"mattermost"}, "mattermost", true},
		{[]string{"a", "b"}, "b/repo", true},
	} {
		cfg := &Config{GitHub: GitHubConfig{Organizations: c.orgs}}
		if got := cfg.showsOther(c.repo); got != c.want {
			t.Errorf("showsOther(%v, %q) = %v, want %v", c.orgs, c.repo, got, c.want)
		}
	}
}

func TestIgnoreAssignedAuthorsConfig(t *testing.T) {
	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"},"repos":[{"name":"a/b"}]`
	cfg, err := parseConfig([]byte(`{` + base + `,"github":{"ignore_assigned_authors":[" mattermost-build ","app/cursor"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"mattermost-build", "app/cursor"}; !slices.Equal(cfg.GitHub.IgnoreAssignedAuthors, want) {
		t.Errorf("github.ignore_assigned_authors = %q, want %q", cfg.GitHub.IgnoreAssignedAuthors, want)
	}
	for _, bad := range []string{`[""]`, `["a b"]`, `["@me"]`, `["a/b"]`, `["app/"]`, `["x -author:y"]`} {
		_, err := parseConfig([]byte(`{` + base + `,"github":{"ignore_assigned_authors":` + bad + `}}`))
		if err == nil || !strings.Contains(err.Error(), "github.ignore_assigned_authors") {
			t.Errorf("github.ignore_assigned_authors %s: error = %v, want one naming github.ignore_assigned_authors", bad, err)
		}
	}
	path := filepath.Join(t.TempDir(), "taskboard.json")
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), "ignore_assigned_authors") {
		t.Errorf("a github block with only ignore_assigned_authors was not saved:\n%s", raw)
	}
}

func TestOtherOrgsConfig(t *testing.T) {
	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"},"repos":[{"name":"a/b"}]`
	cfg, err := parseConfig([]byte(`{` + base + `,"github":{"organizations":["mattermost","  mattermost-community "]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"mattermost", "mattermost-community"}; !slices.Equal(cfg.GitHub.Organizations, want) {
		t.Errorf("github.organizations = %q, want %q", cfg.GitHub.Organizations, want)
	}
	for _, bad := range []string{`["a/b"]`, `["a b"]`, `[""]`, `["ok","  "]`, `["@mattermost"]`, `["github.com"]`, `["mattermost."]`, `["-x"]`, `["a\u00a0b"]`} {
		_, err := parseConfig([]byte(`{` + base + `,"github":{"organizations":` + bad + `}}`))
		if err == nil || !strings.Contains(err.Error(), "github.organizations") {
			t.Errorf("github.organizations %s: error = %v, want one naming github.organizations", bad, err)
		}
	}

	path := filepath.Join(t.TempDir(), "taskboard.json")
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(saved.GitHub.Organizations, cfg.GitHub.Organizations) {
		t.Errorf("round trip github.organizations = %q, want %q", saved.GitHub.Organizations, cfg.GitHub.Organizations)
	}
	for _, empty := range [][]string{nil, {}} {
		cfg.GitHub.Organizations = empty
		if err := SaveConfig(path, cfg); err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "github") {
			t.Errorf("an empty github block (%#v) should not be saved:\n%s", empty, raw)
		}
	}
}

func TestConfigMarshalGitHub(t *testing.T) {
	marshal := func(cfg *Config) map[string]json.RawMessage {
		t.Helper()
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	t.Run("nil organizations leave out github", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.GitHub = GitHubConfig{}
		if raw, ok := marshal(cfg)["github"]; ok {
			t.Errorf("github = %s, want the key left out", raw)
		}
	})
	t.Run("empty organizations leave out github", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.GitHub = GitHubConfig{Organizations: []string{}}
		if raw, ok := marshal(cfg)["github"]; ok {
			t.Errorf("github = %s, want the key left out", raw)
		}
	})
	t.Run("organizations are written", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.GitHub = GitHubConfig{Organizations: []string{"mattermost", "mattermost-community"}}
		raw, ok := marshal(cfg)["github"]
		if !ok {
			t.Fatal("github key missing")
		}
		if got, want := string(raw), `{"organizations":["mattermost","mattermost-community"]}`; got != want {
			t.Errorf("github = %s, want %s", got, want)
		}
	})
	t.Run("other fields are unchanged", func(t *testing.T) {
		cfg := testConfig(t)
		with := marshal(cfg)
		cfg.GitHub = GitHubConfig{Organizations: []string{"mattermost"}}
		without := marshal(cfg)
		delete(without, "github")
		if !reflect.DeepEqual(with, without) {
			t.Errorf("adding organizations changed other keys:\n%v\n%v", with, without)
		}
		for _, key := range []string{"listen", "jira", "repos"} {
			if _, ok := with[key]; !ok {
				t.Errorf("key %q missing", key)
			}
		}
	})
	t.Run("an encoder that keeps HTML characters is honored", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.Jira.JQL = "a & b < c"
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(cfg); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), "a & b < c") {
			t.Errorf("output escapes HTML characters: %s", buf.String())
		}
	})
	t.Run("a value config marshals like a pointer", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.GitHub = GitHubConfig{Organizations: []string{"mattermost"}}
		byPtr, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		byValue, err := json.Marshal(*cfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(byPtr) != string(byValue) {
			t.Errorf("pointer and value output differ:\n%s\n%s", byPtr, byValue)
		}
	})
}

func TestTaskOrderNewestFirst(t *testing.T) {
	now := time.Now()
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	tasks := buildTasks(testConfig(t), sources{
		issues: map[string]Ticket{
			"MM-1": {Key: "MM-1", Updated: ago(1)},
			"MM-2": {Key: "MM-2", Updated: ago(48)},
			"MM-3": {Key: "MM-3"},
			"MM-4": {Key: "MM-4", Updated: ago(100)},
			"MM-5": {Key: "MM-5", Updated: ago(2)},
		},
		prs: []PR{
			{Key: "MM-4", State: "OPEN", UpdatedAt: ago(3)},
			{Key: "MM-5", State: "OPEN", UpdatedAt: ago(200)},
		},
	}, now)
	var got []string
	for _, task := range tasks {
		got = append(got, task.Key)
	}
	want := []string{"MM-5", "MM-4", "MM-1", "MM-2", "MM-3"}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if !tasks[1].Updated.Equal(ago(3)) {
		t.Errorf("MM-4 updated = %v, want the newer PR time", tasks[1].Updated)
	}
}

func TestAgeTone(t *testing.T) {
	now := time.Now()
	tests := map[time.Duration]string{
		time.Hour:          "fresh",
		47 * time.Hour:     "fresh",
		49 * time.Hour:     "stale",
		7 * 24 * time.Hour: "stale",
		8 * 24 * time.Hour: "old",
	}
	for age, want := range tests {
		if got := ageTone(now.Add(-age), now); got != want {
			t.Errorf("ageTone(%v) = %s, want %s", age, got, want)
		}
	}
}

func TestDateLabel(t *testing.T) {
	now := time.Date(2026, 10, 31, 15, 0, 0, 0, time.UTC)
	tests := []struct {
		t    time.Time
		want string
	}{
		{time.Date(2026, 10, 31, 9, 5, 0, 0, time.UTC), "today"},
		{time.Date(2026, 10, 30, 23, 0, 0, 0, time.UTC), "Oct 30"},
		{time.Date(2024, 8, 6, 12, 0, 0, 0, time.UTC), "Aug 6, 2024"},
	}
	for _, tt := range tests {
		if got := dateLabel(tt.t, now); got != tt.want {
			t.Errorf("dateLabel(%v) = %q, want %q", tt.t, got, tt.want)
		}
	}
}

func TestJiraUpdatedParse(t *testing.T) {
	var raw jiraIssueJSON
	if err := json.Unmarshal([]byte(`{"key":"MM-1","fields":{"updated":"2026-10-27T06:51:35.697-0700"}}`), &raw); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 10, 27, 13, 51, 35, 697e6, time.UTC)
	if got := raw.issue().Updated; !got.Equal(want) {
		t.Errorf("updated = %v, want %v", got, want)
	}
}

func TestDoneWindow(t *testing.T) {
	now := time.Now()
	daysAgo := func(d int) time.Time { return now.AddDate(0, 0, -d) }
	tasks := buildTasks(testConfig(t), sources{
		issues: map[string]Ticket{
			"MM-1": {Key: "MM-1", Done: true, Updated: daysAgo(1)},
			"MM-2": {Key: "MM-2", Done: true, Updated: daysAgo(1)},
			"MM-3": {Key: "MM-3", Done: true, Updated: daysAgo(90)},
			"MM-4": {Key: "MM-4", Done: true, Updated: daysAgo(5)},
			"MM-5": {Key: "MM-5", Done: true, Updated: daysAgo(90)},
			"MM-6": {Key: "MM-6", Done: true, Updated: daysAgo(3)},
		},
		resolved: map[string]bool{"MM-6": true},
		prs: []PR{
			{Key: "MM-1", State: "MERGED", MergedAt: daysAgo(10), UpdatedAt: daysAgo(1)},
			{Key: "MM-2", State: "MERGED", MergedAt: daysAgo(40), UpdatedAt: daysAgo(1)},
			{Key: "MM-3", State: "MERGED", MergedAt: daysAgo(400)},
			{Key: "MM-6", State: "MERGED", MergedAt: daysAgo(60)},
		},
		worktrees: []Worktree{{Key: "MM-3", Path: "/src/mm-MM-3"}},
	}, now)
	got := map[string]Stage{}
	for _, task := range tasks {
		got[task.Key] = task.Stage
	}
	want := map[string]Stage{"MM-1": StageDone, "MM-3": StageCleanup, "MM-4": StageDone, "MM-6": StageDone}
	if !maps.Equal(got, want) {
		t.Errorf("stages = %v, want %v", got, want)
	}
}

func TestIdlePolling(t *testing.T) {
	b := NewBoard(testConfig(t))
	woke := func() bool {
		select {
		case <-b.wake:
			return true
		default:
			return false
		}
	}
	if _, ok := b.nextWait(); ok {
		t.Error("before any view: want no timer")
	}

	b.Viewed()
	if !woke() || !b.requested {
		t.Error("first view with no snapshot should request a refresh")
	}
	b.requested = false
	b.snap.Updated = time.Now()
	if got, ok := b.nextWait(); !ok || got > time.Minute || got < 50*time.Second {
		t.Errorf("after a view: wait %v %v, want about the poll interval", got, ok)
	}
	b.Viewed()
	if woke() {
		t.Error("a view while active should not wake the poll loop")
	}

	b.lastView = time.Now().Add(-idleAfter - time.Second)
	if _, ok := b.nextWait(); ok {
		t.Error("after idling: want no timer")
	}
	b.Viewed()
	if !woke() || b.requested {
		t.Error("a view after idling with recent data should wake the loop without requesting a refresh")
	}
	if got, ok := b.nextWait(); !ok || got > time.Minute {
		t.Errorf("back on screen: wait %v %v, want the rest of the poll interval", got, ok)
	}

	b.lastView = time.Now().Add(-idleAfter - time.Second)
	b.snap.Updated = time.Now().Add(-2 * time.Minute)
	b.Viewed()
	if !woke() || !b.requested {
		t.Error("a view after idling with stale data should request a refresh")
	}
	b.requested = false
	if got, ok := b.nextWait(); !ok || got != 0 {
		t.Errorf("stale data on screen: wait %v %v, want 0", got, ok)
	}
}

func TestWaitForRefresh(t *testing.T) {
	b := NewBoard(testConfig(t))
	b.snap.Updated = time.Now()
	b.lastView = time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan bool, 1)
	go func() { done <- b.waitForRefresh(ctx) }()

	b.mu.Lock()
	b.wakeLocked()
	b.mu.Unlock()
	select {
	case <-done:
		t.Fatal("a wake without a request should only re-arm the timer")
	case <-time.After(50 * time.Millisecond):
	}

	b.mu.Lock()
	b.requestLocked()
	b.mu.Unlock()
	select {
	case ok := <-done:
		if !ok {
			t.Error("a request should start a refresh")
		}
	case <-time.After(time.Second):
		t.Fatal("a request should end the wait")
	}

	go func() { done <- b.waitForRefresh(ctx) }()
	cancel()
	if <-done {
		t.Error("a cancelled wait should stop the loop")
	}
}

func TestManualRefresh(t *testing.T) {
	b := NewBoard(testConfig(t))
	b.Config().ManualRefresh = true
	b.Viewed()
	if len(b.wake) != 0 {
		t.Error("with manual_refresh a view should not wake the poll loop")
	}
	if _, ok := b.nextWait(); ok {
		t.Error("active with manual_refresh: want no timer")
	}
	if got := b.Config().refreshSeconds(); got != 0 {
		t.Errorf("manual_refresh: page reload every %ds, want none", got)
	}
	b.Refresh()
	if len(b.wake) != 1 {
		t.Error("Refresh should still wake the loop with manual_refresh")
	}
}

func TestPollConfig(t *testing.T) {
	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"},"repos":[{"name":"a/b"}]`
	cfg, err := parseConfig([]byte(`{` + base + `}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollInterval.Duration != 5*time.Minute || cfg.ManualRefresh {
		t.Errorf("defaults: poll %v manual %v, want 5m and automatic", cfg.PollInterval, cfg.ManualRefresh)
	}
	for _, ok := range []string{`"poll_interval":"1m"`, `"poll_interval":"1h","manual_refresh":true`, `"idle_poll_interval":"30m"`} {
		if _, err := parseConfig([]byte(`{` + base + `,` + ok + `}`)); err != nil {
			t.Errorf("config %s: %v", ok, err)
		}
	}
	for _, bad := range []string{`"poll_interval":"0s"`, `"poll_interval":"30s"`, `"poll_interval":"-1m"`} {
		if _, err := parseConfig([]byte(`{` + base + `,` + bad + `}`)); err == nil {
			t.Errorf("config %s should be rejected", bad)
		}
	}
}

func TestRefreshRequests(t *testing.T) {
	b := NewBoard(testConfig(t))
	b.snap.Updated = time.Now()
	b.lastView = time.Now()
	if b.Refreshing() {
		t.Error("an idle board with a snapshot should not report refreshing")
	}

	b.Refresh()
	if !b.Refreshing() || len(b.wake) != 1 {
		t.Error("Refresh should wake the loop and report refreshing")
	}

	b.running, b.requested = true, false
	<-b.wake
	b.lastView = time.Time{}
	b.Viewed()
	if b.requested {
		t.Error("a view during a refresh should not queue another")
	}
	b.Refresh()
	if b.requested || len(b.wake) != 0 {
		t.Error("Refresh during a refresh should not queue another")
	}
}

func TestSnapshotVersion(t *testing.T) {
	snap := Snapshot{Tasks: []Task{{Key: "MM-1", PR: &PR{Number: 1}}}, Updated: time.Now()}
	v := snapshotVersion(snap)
	snap.Updated = snap.Updated.Add(time.Minute)
	if got := snapshotVersion(snap); got != v {
		t.Error("version should ignore Updated")
	}
	snap.Tasks[0].PR = &PR{Number: 1}
	if got := snapshotVersion(snap); got != v {
		t.Error("version should depend on PR contents, not the pointer")
	}
	snap.Tasks[0].PR.CI = CIFailing
	if got := snapshotVersion(snap); got == v {
		t.Error("version should change when a task changes")
	}
	v = snapshotVersion(snap)
	snap.Repos = []RepoRow{{Name: "o/r", Windows: []Session{{Name: "r-x", Repo: "o/r"}}}}
	if got := snapshotVersion(snap); got == v {
		t.Error("version should change when a repo session opens")
	}
}

func TestIndexShowsStaleSources(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Updated: time.Now(),
		Notices: []string{"GitHub paused until 15:04 (412 of 5,000 points left this hour); PRs as of 14:05"},
		AsOf:    []string{"GitHub as of 14:05", "Jira as of 13:50"},
		Errors:  []string{"Jira search: acli: exit status 1"},
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	newServer(board, "").ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, want := range []string{
		`<div class="notices" role="status"><p>GitHub paused until 15:04 (412 of 5,000 points left this hour); PRs as of 14:05</p></div>`,
		`· GitHub as of 14:05, Jira as of 13:50</span>`,
		`Some sources failed. The board shows their last good data where it has it.`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
}

func TestIndexGzipAndVersion(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	h := newServer(board, "")

	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "localhost"
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "<title>taskboard</title>") {
		t.Error("gzipped body is not the board page")
	}
	<-board.wake

	board.lastView = time.Time{}
	req = httptest.NewRequest("GET", "/version", nil)
	req.Host = "localhost"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var v struct {
		Version    string `json:"version"`
		Updated    string `json:"updated"`
		Refreshing bool   `json:"refreshing"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("version body %q: %v", rec.Body.String(), err)
	}
	if v.Updated != "" || !v.Refreshing {
		t.Errorf("before the first refresh: %+v, want no time and refreshing", v)
	}
	select {
	case <-board.wake:
	default:
		t.Error("a version check should count as a view")
	}
}

func TestRefreshEndpoint(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	h := newServer(board, "")
	post := func(header bool) int {
		req := httptest.NewRequest("POST", "/refresh", nil)
		req.Host = "localhost"
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(false); code != http.StatusForbidden || len(board.wake) != 0 {
		t.Errorf("without the header: %d, want 403 and no refresh", code)
	}
	if code := post(true); code != http.StatusNoContent || len(board.wake) != 1 {
		t.Errorf("with the header: %d, want 204 and a refresh", code)
	}
}

func TestDurationString(t *testing.T) {
	for in, want := range map[time.Duration]string{
		0: "0s", 90 * time.Second: "1m30s", 2 * time.Minute: "2m", time.Hour: "1h", 90 * time.Minute: "1h30m",
	} {
		if got := (Duration{in}).String(); got != want {
			t.Errorf("Duration(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestSaveSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taskboard.json")
	cfg := testConfig(t)
	cfg.Listen = "127.0.0.1:8484"
	cfg.AttachCommand = []string{"sh", "-c", "a && b"}
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), `"a && b"`) {
		t.Errorf("saved config should keep & readable:\n%s", raw)
	}
	board := NewBoard(cfg)
	h := newServer(board, path)
	post := func(remote string, header bool, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/settings", strings.NewReader(body))
		req.Host = "localhost"
		req.RemoteAddr = remote
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	valid := `{"listen":"127.0.0.1:9000","poll_interval":"1h","project_keys":["MM","ABC"],
		"jira":{"base_url":"https://example.atlassian.net"},"repos":[{"name":"mattermost/logr"}]}`

	if rec := post("192.0.2.1:1234", true, valid); rec.Code != http.StatusForbidden {
		t.Errorf("non-loopback: %d, want 403", rec.Code)
	}
	if rec := post("127.0.0.1:1234", false, valid); rec.Code != http.StatusForbidden {
		t.Errorf("without the header: %d, want 403", rec.Code)
	}
	if rec := post("127.0.0.1:1234", true, `{"poll_interval":"1h"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid config: %d, want 400", rec.Code)
	}
	if board.Config() != cfg || len(board.wake) != 0 {
		t.Fatal("a rejected save should leave the config alone")
	}

	rec := post("127.0.0.1:1234", true, valid)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"restart":true`) {
		t.Fatalf("valid save: %d %s, want 200 asking for a restart", rec.Code, rec.Body)
	}
	got := board.Config()
	if got.PollInterval.Duration != time.Hour || got.findKey("abc-12") != "ABC-12" || got.Repos[0].plansDir() != "plans" {
		t.Errorf("live config not updated: %+v", got)
	}
	if len(board.wake) != 1 {
		t.Error("a save should request a refresh")
	}
	saved, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.PollInterval != got.PollInterval || saved.Listen != "127.0.0.1:9000" || saved.Repos[0].Name != "mattermost/logr" {
		t.Errorf("saved config = %+v", saved)
	}
}

func TestSettingsPage(t *testing.T) {
	cfg := testConfig(t)
	cfg.AttachCommand = []string{"tmux", "attach", "-t", "{target}"}
	cfg.GitHub.Organizations = []string{"mattermost", "acme"}
	h := newServer(NewBoard(cfg), "/tmp/taskboard.json")
	get := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/settings", nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("192.0.2.1:1234"); rec.Code != http.StatusForbidden {
		t.Errorf("non-loopback: %d, want 403", rec.Code)
	}
	rec := get("127.0.0.1:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback: %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`value="1m"`, ">tmux\nattach\n-t\n{target}</textarea>", `value="mattermost/mattermost"`, `value="MM"`, `id="orgs"`, `id="add-org"`, `<input data-field="name" placeholder="e.g. mattermost" value="acme"`, `name="auto_refresh" checked`, `name="repos_dir" placeholder="~/src"`} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page missing %q", want)
		}
	}
}

func TestHomePaths(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	for in, want := range map[string]string{
		"~":          "/home/me",
		"~/src/repo": "/home/me/src/repo",
		"~other/src": "~other/src",
		"/abs/path":  "/abs/path",
		"":           "",
	} {
		if got := expandHome(in); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"/home/me":          "~",
		"/home/me/src/repo": "~/src/repo",
		"/home/meow/src":    "/home/meow/src",
		"~/src":             "~/src",
		"":                  "",
	} {
		if got := shortenHome(in); got != want {
			t.Errorf("shortenHome(%q) = %q, want %q", in, got, want)
		}
	}
}

func sessionConfig(t *testing.T) *Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{
		{Name: "mattermost/mattermost", Path: "/src/mattermost"},
		{Name: "mattermost/logr"},
		{Name: "mattermost/mmetl", Path: "/src/mmetl/"},
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestStartPlan(t *testing.T) {
	cfg := sessionConfig(t)
	openPR := &PR{Repo: "mattermost/mmetl", Number: 7, State: "OPEN", Branch: "fix-import"}
	cases := []struct {
		name     string
		task     Task
		branches map[string][]string
		want     StartPlan
	}{
		{"existing worktree resumes", Task{Key: "MM-1", Worktree: &Worktree{Repo: "mattermost/mattermost", Path: "/wt/x", Branch: "MM-1-x"}, PR: openPR},
			nil, StartPlan{Mode: StartResume, Repo: "mattermost/mattermost", Path: "/wt/x", Branch: "MM-1-x"}},
		{"deleted worktree is restored in place", Task{Key: "MM-1", Worktree: &Worktree{Repo: "mattermost/mattermost", Path: "/wt/x", Branch: "MM-1-x", Missing: true}},
			map[string][]string{"mattermost/mattermost": {"MM-1-x"}}, StartPlan{Mode: StartRestore, Repo: "mattermost/mattermost", Path: "/wt/x", Branch: "MM-1-x"}},
		{"local branch", Task{Key: "MM-1"}, map[string][]string{"mattermost/mattermost": {"master", "mm-1-old"}},
			StartPlan{Mode: StartBranch, Repo: "mattermost/mattermost", Path: "/src/mattermost-MM-1", Branch: "mm-1-old"}},
		{"PR repo's branch wins", Task{Key: "MM-1", PR: openPR}, map[string][]string{"mattermost/mattermost": {"MM-1-a"}, "mattermost/mmetl": {"MM-1-b"}},
			StartPlan{Mode: StartBranch, Repo: "mattermost/mmetl", Path: "/src/mmetl-MM-1", Branch: "MM-1-b"}},
		{"branch for another key", Task{Key: "MM-1"}, map[string][]string{"mattermost/mattermost": {"MM-12-other"}},
			StartPlan{Mode: StartNew, Repo: "mattermost/mattermost", Path: "/src/mattermost-MM-1", Branch: "MM-1", Repos: []string{"mattermost/mattermost", "mattermost/mmetl"}}},
		{"open PR", Task{Key: "MM-1", PR: openPR}, nil,
			StartPlan{Mode: StartPR, Repo: "mattermost/mmetl", Path: "/src/mmetl-MM-1", Branch: "fix-import", PR: 7}},
		{"PR in a repo without a checkout", Task{Key: "MM-1", Summary: "Fix it", PR: &PR{Repo: "mattermost/logr", State: "OPEN"}}, nil,
			StartPlan{Mode: StartNew, Repo: "mattermost/mattermost", Path: "/src/mattermost-MM-1", Branch: "MM-1-fix-it", Repos: []string{"mattermost/mattermost", "mattermost/mmetl"}}},
	}
	for _, c := range cases {
		got, err := startPlan(cfg, c.task, c.branches)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
	}

	ticketless := Task{Key: "mattermost/mmetl#7", NoTicket: true, PR: openPR}
	branches := map[string][]string{"mattermost/mmetl": {"fix-import"}}
	if got, err := startPlan(cfg, ticketless, branches); err != nil || !reflect.DeepEqual(got, StartPlan{Mode: StartPR, Repo: "mattermost/mmetl", Path: "/src/mmetl-pr7", Branch: "fix-import", PR: 7}) {
		t.Errorf("ticketless PR: %+v, %v; want its PR checked out in a worktree named after it", got, err)
	}
	ticketless.PR = &PR{Repo: "mattermost/logr", Number: 3, State: "OPEN"}
	if _, err := startPlan(cfg, ticketless, nil); err == nil {
		t.Error("a ticketless PR in a repo without a checkout should be an error")
	}

	cfg.WorktreeDir = "/wt"
	if got, _ := startPlan(cfg, Task{Key: "MM-2"}, nil); got.Path != "/wt/mattermost-MM-2" {
		t.Errorf("with worktree_dir: path = %s", got.Path)
	}
	cfg.Repos = []RepoConfig{{Name: "mattermost/logr"}}
	if _, err := startPlan(cfg, Task{Key: "MM-2"}, nil); err == nil {
		t.Error("no local checkout should be an error")
	}
}

func TestTicketlessPRSessions(t *testing.T) {
	cfg := sessionConfig(t)
	s := sources{
		prs: []PR{
			{Repo: "mattermost/mmetl", Number: 7, State: "OPEN", Branch: "fix-import"},
			{Repo: "mattermost/mmetl", Number: 8, State: "OPEN"},
			{Repo: "mattermost/logr", Number: 3, State: "OPEN"},
		},
		worktrees: []Worktree{
			{Repo: "mattermost/mmetl", Path: "/src/mmetl", Branch: "master", Main: true},
			{Repo: "mattermost/mmetl", Path: "/src/mmetl-pr7", Branch: "fix-import"},
			{Repo: "mattermost/mattermost", Path: "/src/mattermost-pr8"},
		},
		sessions: []Session{
			{Name: "mmetl-pr7", Target: "w:1"},
			{Name: "mmetl-pr8", Repo: "mattermost/mmetl", Target: "w:2"},
			{Name: "notes", Target: "w:3"},
		},
	}
	tasks := buildTasks(cfg, s, time.Now())
	byKey := map[string]Task{}
	for _, task := range tasks {
		byKey[task.Key] = task
	}
	if len(tasks) != 3 {
		t.Fatalf("tasks = %+v, want one per PR and none for keyless windows", tasks)
	}
	if got := byKey["mattermost/mmetl#7"]; got.SessionID() != "mmetl-pr7" || got.Worktree == nil || got.Worktree.Path != "/src/mmetl-pr7" || got.Session == nil || got.Session.Target != "w:1" || got.CanStart() {
		t.Errorf("PR 7 should have its worktree and window: %+v", got)
	}
	if got := byKey["mattermost/mmetl#8"]; got.SessionID() != "mmetl-pr8" || got.Worktree != nil || got.Session != nil || !got.CanStart() {
		t.Errorf("PR 8 should be startable, with no other repo's worktree or repo session joined: %+v", got)
	}
	if got := byKey["mattermost/logr#3"]; got.SessionID() != "" || got.CanStart() {
		t.Errorf("a PR in a repo without a checkout cannot start a session: %+v", got)
	}
	onBranch := func(pr PR, wts []Worktree, windows []Session) Task {
		task := Task{NoTicket: true, PRSession: "mmetl-pr9", PR: &pr}
		task.attachPRSession(wts, windows)
		return task
	}
	pr9 := PR{Repo: "mattermost/mmetl", Number: 9, State: "OPEN", Branch: "chore/template"}
	wts := []Worktree{
		{Repo: "mattermost/mattermost", Path: "/src/mattermost-x", Branch: "chore/template"},
		{Repo: "mattermost/mmetl", Path: "/src/mmetl-template", Branch: "chore/template"},
	}
	windows := []Session{
		{Name: "mmetl-template", Repo: "mattermost/mattermost", Target: "w:1"},
		{Name: "mmetl-template", Repo: "mattermost/mmetl", Target: "w:2"},
	}
	if got := onBranch(pr9, wts, windows); got.Worktree == nil || got.Worktree.Path != "/src/mmetl-template" || got.Session == nil || got.Session.Target != "w:2" || got.CanStart() {
		t.Errorf("a worktree already on the PR's branch, and its repo session, should be joined: %+v", got)
	}
	named := append(slices.Clone(wts), Worktree{Repo: "mattermost/mmetl", Path: "/src/mmetl-pr9", Branch: "chore/template"})
	if got := onBranch(pr9, named, append(slices.Clone(windows), Session{Name: "mmetl-pr9", Target: "w:3"})); got.Worktree.Path != "/src/mmetl-pr9" || got.Session.Target != "w:3" {
		t.Errorf("the worktree and window named after the PR come first: %+v", got)
	}
	fork := pr9
	fork.Fork = true
	if got := onBranch(fork, wts, windows); got.Worktree != nil || got.Session != nil {
		t.Errorf("a fork's branch name says nothing about local branches: %+v", got)
	}

	merged := Task{NoTicket: true, PRSession: "mmetl-pr9", PR: &PR{State: "MERGED"}, Stage: StageInReview}
	if merged.CanStart() {
		t.Error("a merged ticketless PR should not start a session")
	}
}

func TestChooseNew(t *testing.T) {
	cfg := sessionConfig(t)
	p := StartPlan{Mode: StartNew, Repo: "mattermost/mattermost", Path: "/src/mattermost-MM-1"}
	if err := chooseNew(cfg, &p, "MM-1", "mattermost/mmetl", "mm-1-custom"); err != nil || p.Repo != "mattermost/mmetl" || p.Path != "/src/mmetl-MM-1" || p.Branch != "mm-1-custom" {
		t.Errorf("chooseNew = %v %+v", err, p)
	}
	for _, c := range []struct{ repo, branch string }{
		{"mattermost/logr", "MM-1-x"},
		{"other/repo", "MM-1-x"},
		{"", "MM-12-x"},
		{"", "fix-things"},
		{"", "-MM-1"},
	} {
		if err := chooseNew(cfg, &p, "MM-1", c.repo, c.branch); err == nil {
			t.Errorf("chooseNew(%q, %q) should fail", c.repo, c.branch)
		}
	}
}

func TestDefaultBranch(t *testing.T) {
	for _, c := range []struct{ summary, want string }{
		{"", "MM-1"},
		{"Fix the bug!", "MM-1-fix-the-bug"},
		{"  Ünïcode — and/or SPACES  ", "MM-1-n-code-and-or-spaces"},
		{"Make the plugin API return a useful error when the channel is archived", "MM-1-make-the-plugin-api-return-a-useful-error"},
		{strings.Repeat("x", 80), "MM-1-" + strings.Repeat("x", 45)},
	} {
		if got := defaultBranch("MM-1", c.summary); got != c.want || len(got) > maxBranchLen {
			t.Errorf("defaultBranch(%q) = %q, want %q", c.summary, got, c.want)
		}
	}
}

func TestRemovalCheck(t *testing.T) {
	status := []byte(" M server/app.go\n?? notes.txt\n")
	unpushed := []byte("abc123 WIP\n")
	merged := &PR{State: "MERGED", HeadSHA: "head1"}
	if r := removalCheck(nil, nil, "head1", nil); !r.Clean() {
		t.Errorf("clean worktree: %+v", r)
	}
	if r := removalCheck(status, nil, "head1", nil); r.Clean() || !slices.Equal(r.Uncommitted, []string{" M server/app.go", "?? notes.txt"}) {
		t.Errorf("dirty worktree: %+v", r)
	}
	if r := removalCheck(nil, unpushed, "head1", nil); r.Clean() || r.Unpushed[0] != "abc123 WIP" {
		t.Errorf("unpushed: %+v", r)
	}
	if r := removalCheck(nil, unpushed, "head1", merged); !r.Clean() {
		t.Errorf("HEAD is the merged PR's head, so nothing is unpushed: %+v", r)
	}
	if r := removalCheck(nil, unpushed, "head2", merged); r.Clean() {
		t.Error("commits after the merged head are unpushed")
	}
	if r := removalCheck(nil, unpushed, "head1", &PR{State: "OPEN", HeadSHA: "head1"}); r.Clean() {
		t.Error("only a merged PR vouches for deleted remote branches")
	}
	var many strings.Builder
	for i := range 25 {
		fmt.Fprintf(&many, "?? f%d\n", i)
	}
	if r := removalCheck([]byte(many.String()), nil, "", nil); len(r.Uncommitted) != maxListed+1 || r.Uncommitted[maxListed] != "and 5 more" {
		t.Errorf("long list = %d lines, last %q", len(r.Uncommitted), r.Uncommitted[len(r.Uncommitted)-1])
	}
}

func TestCleanupNeverRemovesMainCheckout(t *testing.T) {
	cfg := sessionConfig(t)
	task := Task{Key: "MM-1", Worktree: &Worktree{Repo: "mattermost/mattermost", Path: "/src/mattermost", Branch: "MM-1-x", Main: true}}
	if _, _, err := removeWorktree(t.Context(), cfg, task.Worktree, nil, nil, true); err == nil || !strings.Contains(err.Error(), "main checkout") {
		t.Errorf("removing the main checkout: %v", err)
	}
	if rm, err := cleanup(t.Context(), cfg, task, true); err != nil || rm.Kept != "" {
		t.Errorf("cleanup with the main checkout = %+v, %v, want it left alone", rm, err)
	}
}

func TestEnsureLinks(t *testing.T) {
	root := t.TempDir()
	dir := root + "/worktrees"
	enterprise := root + "/src/enterprise"
	for _, d := range []string{dir, enterprise, root + "/src/other/enterprise"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := ensureLinks(dir, []string{enterprise}); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(dir + "/enterprise"); err != nil || target != enterprise {
		t.Fatalf("link = %q, %v", target, err)
	}
	if err := ensureLinks(dir, []string{enterprise + "/"}); err != nil {
		t.Errorf("an existing link to the same place should be accepted: %v", err)
	}
	if err := ensureLinks(root+"/src", []string{enterprise}); err != nil {
		t.Errorf("linking a checkout into its own folder should be a no-op: %v", err)
	}
	if err := ensureLinks(dir, []string{root + "/src/other/enterprise"}); err == nil {
		t.Error("a name taken by a different target should be an error")
	}
	if err := ensureLinks(dir, []string{root + "/missing"}); err == nil {
		t.Error("a missing target should be an error")
	}
	if err := os.Symlink(root+"/gone", dir+"/gone"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root+"/src/gone", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureLinks(dir, []string{root + "/src/gone"}); err == nil {
		t.Error("a broken link in the way should be an error")
	}
}

func TestSessionEndpointGuards(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	board.snap.Tasks = []Task{
		{Key: "MM-1", Stage: StageTicket},
		{Key: "MM-2", Stage: StageCoding, Session: &Session{Key: "MM-2", Target: "work:1"}},
		{Key: "mattermost/logr#3", NoTicket: true, Stage: StageInReview},
	}
	h := newServer(board, "")
	post := func(path, remote string, header bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const local = "127.0.0.1:1234"
	cases := []struct {
		path, remote string
		header       bool
		want         int
	}{
		{"/start/MM-1", local, false, http.StatusForbidden},
		{"/start/MM-1", "192.0.2.1:1234", true, http.StatusForbidden},
		{"/stop/MM-2", local, false, http.StatusForbidden},
		{"/cleanup/MM-1", "192.0.2.1:1234", true, http.StatusForbidden},
		{"/start/MM-9", local, true, http.StatusNotFound},
		{"/start/mattermost%2Flogr%233", local, true, http.StatusNotFound},
		{"/stop/MM-1", local, true, http.StatusNotFound},
		{"/cleanup/MM-2", local, true, http.StatusConflict},
	}
	for _, c := range cases {
		if rec := post(c.path, c.remote, c.header); rec.Code != c.want {
			t.Errorf("POST %s from %s (header %v): %d %s, want %d", c.path, c.remote, c.header, rec.Code, strings.TrimSpace(rec.Body.String()), c.want)
		}
	}

	cfg.AgentCommand = "claude"
	board.snap.Tasks = append(board.snap.Tasks, Task{Key: "MM-4", Stage: StageDone})
	if rec := post("/start/MM-4", local, true); rec.Code != http.StatusConflict {
		t.Errorf("starting a done task: %d, want 409", rec.Code)
	}

	s := &server{board: board, busy: map[string]bool{"MM-1": true}}
	req := httptest.NewRequest("POST", "/start/MM-1", nil)
	req.RemoteAddr = local
	req.Header.Set("X-Taskboard", "1")
	req.SetPathValue("key", "MM-1")
	rec := httptest.NewRecorder()
	s.start(rec, req)
	if rec.Code != http.StatusLocked || !s.busy["MM-1"] {
		t.Errorf("action already running: %d, want 423 and the claim kept", rec.Code)
	}
}

func TestSessionConfig(t *testing.T) {
	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"}`
	cfg, err := parseConfig([]byte(`{` + base + `,"repos":[{"name":"a/b","base_branch":"upstream/main"}],"worktree_dir":"~/wt","worktree_links":["~/src/enterprise"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.tmuxSession() != "taskboard" {
		t.Errorf("tmux_session default = %q", cfg.tmuxSession())
	}
	if _, err := parseConfig([]byte(`{` + base + `,"repos":[{"name":"a/foo","path":"/src/a/foo"},{"name":"b/foo"},{"name":"c/foo"}]}`)); err != nil {
		t.Errorf("repos without a checkout can share a name: %v", err)
	}
	for _, bad := range []string{
		`"repos":[{"name":"a/b","base_branch":"main"}]`,
		`"repos":[{"name":"a/b"}],"tmux_session":"my:work"`,
		`"repos":[{"name":"a/b"}],"worktree_dir":"wt"`,
		`"repos":[{"name":"a/b"}],"repos_dir":"code"`,
		`"repos":[{"name":"a/b"}],"worktree_links":["enterprise"]`,
		`"repos":[{"name":"a/foo","path":"/src/a/foo"},{"name":"b/foo","path":"/src/b/Foo/"}]`,
	} {
		if _, err := parseConfig([]byte(`{` + base + `,` + bad + `}`)); err == nil {
			t.Errorf("config %s should be rejected", bad)
		}
	}
}

func TestParseReviewName(t *testing.T) {
	mm := RepoConfig{Name: "mattermost/mattermost", Path: "/src/mattermost"}
	weave := RepoConfig{Name: "mattermost/mattermost-plugin-weave", Path: "/src/mattermost-plugin-weave/"}
	if got := reviewName(weave, 297); got != "mattermost-plugin-weave-pr297" {
		t.Errorf("reviewName = %s", got)
	}
	for _, c := range []struct {
		repo RepoConfig
		name string
		want int
	}{
		{mm, "mattermost-pr39290", 39290},
		{mm, "mattermost-plugin-weave-pr297", 0},
		{weave, "mattermost-plugin-weave-pr297", 297},
		{mm, "mattermost-pr", 0},
		{mm, "mattermost-pr12x", 0},
		{mm, "mattermost-pr0", 0},
		{mm, "mattermost-MM-12", 0},
	} {
		if n, ok := parseReviewName(c.repo, c.name); n != c.want || ok != (c.want > 0) {
			t.Errorf("parseReviewName(%s, %s) = %d %v, want %d", c.repo.Name, c.name, n, ok, c.want)
		}
	}
}

func TestAttachReviews(t *testing.T) {
	cfg := sessionConfig(t)
	links := []PRLink{
		{Repo: "mattermost/mattermost", Number: 10, Role: RoleRequested},
		{Repo: "mattermost/mattermost", Number: 11, Role: RoleReviewed},
		{Repo: "mattermost/logr", Number: 12, Role: RoleRequested},
	}
	wts := []Worktree{
		{Repo: "mattermost/mattermost", Path: "/src/mattermost", Main: true},
		{Repo: "mattermost/mattermost", Path: "/wt/mattermost-pr10"},
		{Repo: "mattermost/mattermost", Path: "/wt/mattermost-pr99"},
		{Repo: "mattermost/mattermost", Path: "/wt/mattermost-MM-5", Branch: "MM-5-x", Key: "MM-5"},
	}
	windows := []Session{
		{Name: "mattermost-pr10", Target: "work:1"},
		{Name: "mmetl-pr3", Target: "work:2"},
		{Name: "MM-5", Key: "MM-5", Target: "work:3"},
	}
	got, leftovers := attachReviews(cfg, links, wts, windows)
	if r := got[0].Review; got[0].ReviewName != "mattermost-pr10" || r == nil || r.Worktree.Path != "/wt/mattermost-pr10" || r.Session.Target != "work:1" {
		t.Errorf("PR 10 = %+v", got[0])
	}
	if got[1].ReviewName != "mattermost-pr11" || got[1].Review != nil {
		t.Errorf("PR 11 should be startable with nothing attached: %+v", got[1])
	}
	if got[2].ReviewName != "" {
		t.Errorf("a repo without a checkout cannot be reviewed locally: %+v", got[2])
	}
	if len(leftovers) != 2 {
		t.Fatalf("leftovers = %+v", leftovers)
	}
	for _, l := range leftovers {
		if l.Role != RoleLeftover || l.Review == nil || !strings.Contains(l.URL, "/pull/") {
			t.Errorf("leftover = %+v", l)
		}
	}
	if leftovers[0].ReviewName != "mattermost-pr99" || leftovers[1].ReviewName != "mmetl-pr3" {
		t.Errorf("leftover names = %s, %s", leftovers[0].ReviewName, leftovers[1].ReviewName)
	}
}

func TestReviewCommand(t *testing.T) {
	cfg := testConfig(t)
	cfg.AgentCommand, cfg.AgentResume = "claude {key}", ""
	if got := keylessCommand(cfg, false); got != "claude " {
		t.Errorf("start: %q", got)
	}
	if got := keylessCommand(cfg, true); got != "claude " {
		t.Errorf("resume falls back to the agent command: %q", got)
	}
	cfg.AgentResume = "claude --continue"
	if got := keylessCommand(cfg, true); got != "claude --continue" {
		t.Errorf("resume: %q", got)
	}
}

func TestCheckedOut(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{
		{Name: "o/here", Path: dir},
		{Name: "o/gone", Path: filepath.Join(dir, "gone")},
		{Name: "o/nopath"},
	}
	got := checkedOut(cfg)
	if len(got.Repos) != 2 || got.Repos[0].Name != "o/here" || got.Repos[1].Name != "o/nopath" {
		t.Errorf("repos = %+v", got.Repos)
	}
	if len(cfg.Repos) != 3 {
		t.Errorf("cfg was changed: %+v", cfg.Repos)
	}
	if r := localRepos(got); len(r) != 1 || r[0].Name != "o/here" {
		t.Errorf("local repos = %+v", r)
	}
}

func TestControls(t *testing.T) {
	local := indexData{Native: true, CanAct: true}
	remote := indexData{CanAct: true}
	sess := &Session{Target: "work:1"}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket}, local); c.Start != "Start session" || !c.Native || !c.Web || c.Stop || c.Clean != "" {
		t.Errorf("not started task, local browser: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket}, remote); c.Start != "Start session" || c.Native || !c.Web {
		t.Errorf("not started task, remote browser gets only the browser terminal: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageCleanup, Session: sess}, local); c.Start != "" || !c.Session || !c.Stop || !c.Native || !c.Web || c.Clean == "" {
		t.Errorf("clean-up task with a session: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageCoding, Session: sess}, indexData{}); c.Native || c.Web || c.Stop || c.Start != "" {
		t.Errorf("viewer gets no actions: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket, PR: &PR{Repo: "o/mm"}, NoCheckout: true}, local); c.Clone != "Clone repo" || c.Repo != "o/mm" || c.Start != "" || c.Native || c.Web {
		t.Errorf("task with a missing checkout: %+v", c)
	}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageChangesRequested, PR: &PR{Repo: "o/mm"}, NoCheckout: true}, remote); c.Clone != "Clone repo" || c.Web {
		t.Errorf("PR without a ticket and a missing checkout: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket, PR: &PR{Repo: "o/mm"}, NoCheckout: true}, indexData{}); c.Clone != "" {
		t.Errorf("viewer gets no clone button: %+v", c)
	}
	if c := prControls(PRLink{Number: 1}, local); c.ID != "" {
		t.Errorf("PR without a local checkout: %+v", c)
	}
	if c := prControls(PRLink{ReviewName: "mm-pr1", Role: RoleRequested}, remote); c.Start != "Start review" || c.Path != "/review" || !c.Web || c.Native || c.Clean != "" {
		t.Errorf("new review, remote browser: %+v", c)
	}
	if c := prControls(PRLink{Repo: "o/mm", ReviewName: "mm-pr1", NoCheckout: true}, remote); c.Clone != "Clone repo" || c.Repo != "o/mm" || c.Start != "" || c.Web {
		t.Errorf("missing checkout: %+v", c)
	}
	if c := prControls(PRLink{ReviewName: "mm-pr1", NoCheckout: true}, indexData{}); c.Clone != "" {
		t.Errorf("viewer gets no clone button: %+v", c)
	}
	if c := prControls(PRLink{ReviewName: "mm-pr1", Role: RoleReviewed, Review: &Review{Worktree: &Worktree{}}}, local); c.Start != "Resume review" || c.Clean == "" {
		t.Errorf("review with a worktree: %+v", c)
	}
	if c := prControls(PRLink{ReviewName: "mm-pr1", Role: RoleLeftover, Review: &Review{Worktree: &Worktree{}}}, local); c.Start != "" || c.Clean == "" {
		t.Errorf("leftover review: %+v", c)
	}
	pr := &PR{Repo: "mattermost/mmetl", Number: 7, State: "OPEN"}
	if c := taskControls(Task{Key: "mattermost/mmetl#7", NoTicket: true, PRSession: "mmetl-pr7", PR: pr, Stage: StageInReview}, local); c.ID != "mmetl-pr7" || c.Start != "Start session" || c.WebStart != "/term/mmetl-pr7?start=1" || c.Group != "mattermost/mmetl#7" {
		t.Errorf("ticketless PR: %+v", c)
	}
	if c := taskControls(Task{Key: "mattermost/logr#3", NoTicket: true, PR: pr, Stage: StageInReview}, local); c.ID != "" {
		t.Errorf("ticketless PR without a local checkout: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket}, indexData{}); c.Group != "MM-1" {
		t.Errorf("task tab group: %+v", c)
	}
	if c := prControls(PRLink{Repo: "o/r", Number: 1, Key: "MM-2", ReviewName: "r-pr1", Role: RoleRequested}, remote); c.Group != "MM-2" {
		t.Errorf("review of a PR with a ticket joins the ticket's tab group: %+v", c)
	}
	if c := prControls(PRLink{Repo: "o/r", Number: 1, ReviewName: "r-pr1", Role: RoleRequested}, remote); c.Group != "o/r#1" {
		t.Errorf("review of a PR without a ticket: %+v", c)
	}
	row := RepoRow{Name: "o/r", Checkout: "r"}
	if c := repoControls(row, local); c.ID != "o/r" || c.Path != "/repo" || c.Start == "" || !c.Native || !c.Web || c.WebStart != "/repo/term/o/r" || c.Clean != "" {
		t.Errorf("repo row, local browser: %+v", c)
	}
	if c := repoControls(row, remote); c.Native || !c.Web {
		t.Errorf("repo row, remote browser gets only the browser terminal: %+v", c)
	}
	if c := repoControls(row, indexData{}); c.ID != "" {
		t.Errorf("viewer gets no repo actions: %+v", c)
	}
	win := Session{Name: "r-x", Repo: "o/r"}
	if c := repoWindowControls(win, local); c.ID != "r-x" || !c.Session || !c.Native || !c.Web || !c.Stop || c.Start != "" || c.Clean != "" {
		t.Errorf("repo window, local browser: %+v", c)
	}
	if c := repoWindowControls(win, indexData{}); c.Native || c.Web || c.Stop {
		t.Errorf("viewer gets no repo window actions: %+v", c)
	}
}

func TestRepoEndpointGuards(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{{Name: "o/local", Path: t.TempDir()}, {Name: "o/remote"}}
	cfg.AttachCommand = []string{"false"}
	board := NewBoard(cfg)
	board.snap.Repos = []RepoRow{{Name: "o/local", Checkout: "local"}}
	h := newServer(board, "")
	do := func(method, path, remote string, header bool, form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(form))
		req.Host = "localhost"
		req.RemoteAddr = remote
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const local = "127.0.0.1:1234"
	for _, c := range []struct {
		method, path, remote string
		header               bool
		form                 string
		want                 int
	}{
		{"POST", "/repo/start/o/local", local, false, "", http.StatusForbidden},
		{"POST", "/repo/start/o/local", "192.0.2.1:1234", true, "", http.StatusForbidden},
		{"POST", "/repo/start/o/remote", local, true, "", http.StatusNotFound},
		{"POST", "/repo/start/o%2Flocal", local, true, "", http.StatusConflict},
		{"POST", "/repo/start/o/local", local, true, "name=MM-1", http.StatusBadRequest},
		{"POST", "/repo/stop/local-x", local, true, "", http.StatusNotFound},
		{"POST", "/repo/attach/local-x", "192.0.2.1:1234", true, "", http.StatusForbidden},
		{"POST", "/repo/attach/local-x", local, true, "", http.StatusNotFound},
		{"GET", "/repo/term/o/local", "192.0.2.1:1234", false, "", http.StatusForbidden},
		{"GET", "/repo/term/o/remote", local, false, "", http.StatusNotFound},
		{"GET", "/repo/term/o/local", local, false, "", http.StatusOK},
		{"GET", "/term/local-x", local, false, "", http.StatusNotFound},
	} {
		if got := do(c.method, c.path, c.remote, c.header, c.form).Code; got != c.want {
			t.Errorf("%s %s from %s (header %v, %q): %d, want %d", c.method, c.path, c.remote, c.header, c.form, got, c.want)
		}
	}
	rec := do("POST", "/repo/start/o/local", local, true, "")
	var prompt map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &prompt); err != nil || prompt["mode"] != "repo" || prompt["repo"] != "o/local" || prompt["checkout"] != checkoutName(cfg.Repos[0]) || prompt["name"] == "" {
		t.Errorf("start without a name = %s, %v; want a prompt with a suggested name", rec.Body, err)
	}
	board.snap.Repos[0].Windows = []Session{{Name: "local-x", Repo: "o/local", Target: "work:3"}}
	if !boardIDs(board.snap)["local-x"] {
		t.Error("an open repo window should be highlightable")
	}
	if got := do("GET", "/term/local-x", local, false, "").Code; got != http.StatusOK {
		t.Errorf("GET /term/local-x for an open repo window: %d, want 200", got)
	}
	body := do("GET", "/", local, false, "").Body.String()
	for _, want := range []string{`id="repo-sessions"`, `data-start="o/local" data-path="/repo"`, `href="/repo/term/o/local"`, `data-id="local-x"`, `data-stop="local-x" data-path="/repo"`} {
		if !strings.Contains(body, want) {
			t.Errorf("board lacks %q", want)
		}
	}
}

func TestReviewEndpointGuards(t *testing.T) {
	cfg := testConfig(t)
	cfg.AgentCommand = "claude"
	board := NewBoard(cfg)
	board.snap.Reviews = []PRLink{
		{Repo: "mattermost/mattermost", Number: 1, ReviewName: "mattermost-pr1", Role: RoleRequested},
		{Repo: "mattermost/mattermost", Number: 2, ReviewName: "mattermost-pr2", Role: RoleLeftover, Review: &Review{}},
	}
	h := newServer(board, "")
	post := func(path, remote string, header bool) int {
		req := httptest.NewRequest("POST", path, nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	const local = "127.0.0.1:1234"
	for _, c := range []struct {
		path, remote string
		header       bool
		want         int
	}{
		{"/review/start/mattermost-pr1", local, false, http.StatusForbidden},
		{"/review/start/mattermost-pr1", "192.0.2.1:1234", true, http.StatusForbidden},
		{"/review/cleanup/mattermost-pr1", "192.0.2.1:1234", true, http.StatusForbidden},
		{"/review/start/mattermost-pr9", local, true, http.StatusNotFound},
		{"/review/start/mattermost-pr2", local, true, http.StatusConflict},
		{"/review/stop/mattermost-pr1", local, true, http.StatusNotFound},
		{"/review/cleanup/mattermost-pr1", local, true, http.StatusNotFound},
		{"/review/attach/mattermost-pr1", local, true, http.StatusForbidden},
	} {
		if got := post(c.path, c.remote, c.header); got != c.want {
			t.Errorf("POST %s from %s (header %v): %d, want %d", c.path, c.remote, c.header, got, c.want)
		}
	}
}

type testPKI struct {
	dir    string
	ca     *x509.Certificate
	caKey  crypto.Signer
	client tls.Certificate
	serial string
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	ca, caKey, err := newCA(now)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCertAndKey(dir, "ca", ca, caKey); err != nil {
		t.Fatal(err)
	}
	server, serverKey, err := issue(ca, caKey, serverTemplate([]string{"devbox", "100.64.0.5"}, now))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCertAndKey(dir, "server", server, serverKey); err != nil {
		t.Fatal(err)
	}
	cert, key, err := issue(ca, caKey, clientTemplate("laptop", now))
	if err != nil {
		t.Fatal(err)
	}
	return testPKI{dir: dir, ca: ca, caKey: caKey, client: tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key}, serial: serialHex(cert.SerialNumber)}
}

func TestCertificates(t *testing.T) {
	pki := newTestPKI(t)
	server, err := tls.LoadX509KeyPair(pki.dir+"/server.crt", pki.dir+"/server.key")
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(server.Certificate[0])
	roots := x509.NewCertPool()
	roots.AddCert(pki.ca)
	for _, host := range []string{"devbox", "100.64.0.5", "localhost", "127.0.0.1"} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host}); err != nil {
			t.Errorf("server certificate for %s: %v", host, err)
		}
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) > serverValidity+2*time.Hour {
		t.Errorf("server certificate valid for %v, longer than Apple allows", leaf.NotAfter.Sub(leaf.NotBefore))
	}
	client, _ := x509.ParseCertificate(pki.client.Certificate[0])
	if _, err := client.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("client certificate: %v", err)
	}
	p12, err := encodeP12(pki.client.PrivateKey.(*ecdsa.PrivateKey), client, pki.ca, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, cert, chain, err := pkcs12.DecodeChain(p12, "secret"); err != nil || !cert.Equal(client) || len(chain) != 1 || !chain[0].Equal(pki.ca) {
		t.Errorf("p12 round trip: %v", err)
	}
	if _, err := initCerts(pki.dir, []string{"devbox"}, time.Now()); err == nil {
		t.Error("certs init must not replace an existing CA")
	}
	for _, bad := range []string{"", "../x", ".hidden", "a/b", strings.Repeat("x", 65)} {
		if _, _, err := issueClient(pki.dir, bad, "secret", time.Now()); err == nil {
			t.Errorf("client name %q should be rejected", bad)
		}
	}
}

func TestTLSListener(t *testing.T) {
	pki := newTestPKI(t)
	cfg := testConfig(t)
	board := NewBoard(cfg)
	tlsConfig, err := serverTLS(pki.dir, func() []string { return board.Config().RevokedCerts })
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(newServer(board, ""))
	srv.TLS = tlsConfig
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(pki.ca)
	get := func(path string, withCert bool) (int, error) {
		tc := &tls.Config{RootCAs: roots}
		if withCert {
			tc.Certificates = []tls.Certificate{pki.client}
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: tc}}
		res, err := client.Get(srv.URL + path)
		if err != nil {
			return 0, err
		}
		res.Body.Close()
		return res.StatusCode, nil
	}
	if code, err := get("/settings", true); err != nil || code != http.StatusOK {
		t.Errorf("with a client certificate: %d %v, want 200 (remote access to settings)", code, err)
	}
	for _, path := range []string{"/", "/settings", "/version", "/plan/MM-1", "/term/MM-1", "/extension", "/" + extensionZipName} {
		if code, err := get(path, false); err != nil || code != http.StatusForbidden {
			t.Errorf("GET %s without a client certificate: %d %v, want 403", path, code, err)
		}
	}
	if code, err := get("/pair/AAAA-AAAA", false); err != nil || code != http.StatusNotFound {
		t.Errorf("pairing without a client certificate: %d %v, want 404 for an unknown code", code, err)
	}
	revoked := *cfg
	revoked.RevokedCerts = []string{pki.serial}
	board.SetConfig(&revoked)
	if _, err := get("/settings", true); err == nil {
		t.Error("a revoked certificate should be refused")
	}
}

func TestPairing(t *testing.T) {
	pki := newTestPKI(t)
	cfg := testConfig(t)
	cfg.TLSListen = "0.0.0.0:8443"
	cfg.TLSDir = pki.dir
	configPath := filepath.Join(t.TempDir(), "taskboard.json")
	board := NewBoard(cfg)
	tlsConfig, err := serverTLS(pki.dir, func() []string { return board.Config().RevokedCerts })
	if err != nil {
		t.Fatal(err)
	}
	handler := newServer(board, configPath)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = tlsConfig
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(pki.ca)
	clientWith := func(certs ...tls.Certificate) *http.Client {
		return &http.Client{
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: certs}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	trusted, device := clientWith(pki.client), clientWith()
	do := func(c *http.Client, method, path string, body any) (*http.Response, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, srv.URL+path, r)
		req.Header.Set("X-Taskboard", "1")
		res, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res, out
	}

	const passphrase = "purple tractor sings"
	for _, c := range []struct {
		client *http.Client
		body   any
		want   int
	}{
		{device, map[string]string{"name": "iphone", "passphrase": passphrase}, http.StatusForbidden},
		{trusted, map[string]string{"name": "iphone", "passphrase": "too short"}, http.StatusBadRequest},
		{trusted, map[string]string{"name": "../iphone", "passphrase": passphrase}, http.StatusBadRequest},
	} {
		if res, body := do(c.client, "POST", "/devices", c.body); res.StatusCode != c.want {
			t.Errorf("POST /devices %v: %d %s, want %d", c.body, res.StatusCode, body, c.want)
		}
	}
	res, body := do(trusted, "POST", "/devices", map[string]string{"name": "iphone", "passphrase": passphrase})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /devices: %d %s", res.StatusCode, body)
	}
	var added struct {
		Code, Display, Serial string
		Links                 []pairLink
	}
	if err := json.Unmarshal(body, &added); err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, l := range added.Links {
		urls = append(urls, l.URL)
		if !strings.HasPrefix(l.QR, "data:image/svg+xml;base64,") {
			t.Errorf("QR for %s: %.40q", l.Host, l.QR)
		}
	}
	want := []string{"https://devbox:8443/pair/" + added.Display, "https://100.64.0.5:8443/pair/" + added.Display}
	if !slices.Equal(urls, want) {
		t.Errorf("pairing links %q, want %q (no loopback names)", urls, want)
	}
	status := func() string {
		_, body := do(trusted, "GET", "/devices/"+added.Code, nil)
		var st struct{ State, By string }
		json.Unmarshal(body, &st)
		return st.State + " " + st.By
	}
	if got := status(); got != "waiting " {
		t.Errorf("status before the device opens the code: %q", got)
	}

	if res, _ := do(device, "GET", "/pair/WRONG000", nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown code: %d, want 404", res.StatusCode)
	}
	res, _ = do(device, "GET", "/pair/"+strings.ToLower(added.Display), nil)
	page := res.Header.Get("Location")
	if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(page, "/pair/"+added.Code+"/") {
		t.Fatalf("opening the code: %d to %q", res.StatusCode, page)
	}
	if res, _ := do(device, "GET", "/pair/"+added.Display, nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("a second open of the code: %d, want 404", res.StatusCode)
	}
	if got := status(); got != "opened 127.0.0.1" {
		t.Errorf("status after the device opens the code: %q", got)
	}
	if res, body := do(device, "GET", page, nil); res.StatusCode != http.StatusOK || !strings.Contains(string(body), "Add iphone to taskboard") {
		t.Errorf("pair page: %d", res.StatusCode)
	}
	chromebook, _ := http.NewRequest("GET", srv.URL+page, nil)
	chromebook.Header.Set("User-Agent", "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36")
	if res, err := device.Do(chromebook); err != nil {
		t.Error(err)
	} else {
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		first, _, _ := strings.Cut(string(body), "A different device or browser?")
		if !strings.Contains(first, "<h2>Chrome on Chromebook</h2>") || !strings.Contains(first, "Import and Bind") || strings.Contains(first, "Install a certificate") {
			t.Error("a Chromebook should get its own steps first, without Android's")
		}
	}
	for _, path := range []string{"/pair/" + added.Code + "/wrong/iphone.p12", page + "laptop.p12"} {
		if res, _ := do(device, "GET", path, nil); res.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, res.StatusCode)
		}
	}

	_, p12 := do(device, "GET", page+"iphone.p12", nil)
	key, cert, chain, err := pkcs12.DecodeChain(p12, passphrase)
	if err != nil {
		t.Fatalf("decode the device's .p12 with its passphrase: %v", err)
	}
	if cert.Subject.CommonName != "iphone" || serialHex(cert.SerialNumber) != added.Serial || len(chain) != 1 || !chain[0].Equal(pki.ca) {
		t.Errorf("device certificate %q serial %s, chain %d", cert.Subject.CommonName, serialHex(cert.SerialNumber), len(chain))
	}
	_, caPEM := do(device, "GET", page+"taskboard-ca.crt", nil)
	if onDisk, _ := os.ReadFile(filepath.Join(pki.dir, "ca.crt")); !bytes.Equal(caPEM, onDisk) {
		t.Error("taskboard-ca.crt differs from the CA")
	}
	res, profile := do(device, "GET", page+"taskboard.mobileconfig", nil)
	if ct := res.Header.Get("Content-Type"); ct != "application/x-apple-aspen-config" {
		t.Errorf("profile Content-Type %q", ct)
	}
	for _, want := range []string{"com.apple.security.root", "com.apple.security.pkcs12", base64.StdEncoding.EncodeToString(p12)} {
		if !bytes.Contains(profile, []byte(want)) {
			t.Errorf("profile lacks %.40q", want)
		}
	}
	if bytes.Contains(profile, []byte("<key>Password</key>")) {
		t.Error("the profile must not carry the passphrase")
	}

	paired := clientWith(tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key})
	if res, _ := do(paired, "GET", "/settings", nil); res.StatusCode != http.StatusOK {
		t.Errorf("settings with the paired certificate: %d, want 200", res.StatusCode)
	}
	res, body = do(trusted, "POST", "/certs/revoke", map[string]string{"serial": added.Serial})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d %s", res.StatusCode, body)
	}
	if saved, err := LoadConfig(configPath); err != nil || !slices.Contains(saved.RevokedCerts, added.Serial) {
		t.Errorf("revoked serial not saved: %v", err)
	}
	paired.CloseIdleConnections()
	if _, err := paired.Get(srv.URL + "/settings"); err == nil {
		t.Error("the revoked device certificate should be refused")
	}

	plain := httptest.NewRequest("GET", "/pair/"+added.Code, nil)
	plain.RemoteAddr = "127.0.0.1:5000"
	plain.Host = "127.0.0.1:8484"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, plain)
	if rec.Code != http.StatusNotFound {
		t.Errorf("pairing on the plain listener: %d, want 404", rec.Code)
	}
}

func TestPairPlatform(t *testing.T) {
	for _, c := range []struct{ ua, key, browser, device string }{
		{"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36", "chromeos", "Chrome", "Chromebook"},
		{"Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Mobile Safari/537.36", "android", "Chrome", "Android"},
		{"Mozilla/5.0 (Android 14; Mobile; rv:132.0) Gecko/132.0 Firefox/132.0", "android", "Firefox", "Android"},
		{"Mozilla/5.0 (Linux; Android 14; SM-S921B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/26.0 Chrome/122.0.0.0 Mobile Safari/537.36", "android", "Samsung Internet", "Android"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1", "ios", "Safari", "iPhone"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/130.0.6723.90 Mobile/15E148 Safari/604.1", "ios", "Chrome", "iPhone"},
		{"Mozilla/5.0 (iPad; CPU OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) FxiOS/132.0 Mobile/15E148 Safari/605.1.15", "ios", "Firefox", "iPad"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15", "mac", "Safari", "Mac"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36", "mac", "Chrome", "Mac"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 14.0; rv:132.0) Gecko/20100101 Firefox/132.0", "firefox", "Firefox", "Mac"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36 Edg/130.0.0.0", "windows", "Edge", "Windows"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:132.0) Gecko/20100101 Firefox/132.0", "firefox", "Firefox", "Windows"},
		{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36", "linux", "Chrome", "Linux"},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:132.0) Gecko/20100101 Firefox/132.0", "firefox", "Firefox", "Linux"},
		{"Go-http-client/1.1", "", "", ""},
	} {
		if key, browser, device := pairPlatform(c.ua); key != c.key || browser != c.browser || device != c.device {
			t.Errorf("pairPlatform(%.60q) = %q, %q, %q, want %q, %q, %q", c.ua, key, browser, device, c.key, c.browser, c.device)
		}
	}
	d := newPairData("pixel", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Mobile Safari/537.36")
	if d.Primary == nil || d.Primary.Key != "android" || d.Primary.Title != "Chrome on Android" || len(d.Others) != len(pairStepTitles)-1 {
		t.Errorf("pair data for Chrome on Android: %+v, %d others", d.Primary, len(d.Others))
	}
	if d := newPairData("x", "curl/8.0"); d.Primary != nil || len(d.Others) != len(pairStepTitles) {
		t.Errorf("an unknown browser should get every device's steps, none first")
	}
}

func TestPairings(t *testing.T) {
	var ps pairings
	now := time.Now()
	ps.add(&pairing{code: "ABCD1234", expires: now.Add(pairingTTL)}, now)
	ps.add(&pairing{code: "ZZZZ0000", expires: now.Add(pairingTTL)}, now)
	if _, ok := ps.open("abcd-l234", "x", now.Add(pairingTTL)); ok {
		t.Error("an expired code should not open")
	}
	ps.add(&pairing{code: "ABCD1234", expires: now.Add(pairingTTL)}, now)
	opened := now.Add(5 * time.Minute)
	secret, ok := ps.open("abcd-i234", "x", opened)
	if !ok {
		t.Fatal("a typed code with I for 1 and a dash should open")
	}
	if _, ok := ps.get("ABCD1234", secret, opened.Add(pairingTTL-time.Second)); !ok {
		t.Error("downloads should work for pairingTTL after the open")
	}
	if _, ok := ps.get("ABCD1234", secret, opened.Add(pairingTTL)); ok {
		t.Error("downloads should stop pairingTTL after the open")
	}
	ps.cancel("zzzz-oooo")
	if _, ok := ps.status("ZZZZ0000", now); ok {
		t.Error("a cancelled code should be gone")
	}
	code, err := newPairCode()
	if err != nil || len(code) != pairCodeLen || strings.Trim(code, pairAlphabet) != "" || normalizePairCode(displayPairCode(code)) != code {
		t.Errorf("newPairCode() = %q, %v", code, err)
	}
}

func TestCreateCerts(t *testing.T) {
	cfg := testConfig(t)
	cfg.TLSDir = filepath.Join(t.TempDir(), "certs")
	h := newServer(NewBoard(cfg), filepath.Join(t.TempDir(), "taskboard.json"))
	post := func(hosts string) int {
		req := httptest.NewRequest("POST", "/certs", strings.NewReader(`{"hosts":"`+hosts+`"}`))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Host = "127.0.0.1:8484"
		req.Header.Set("X-Taskboard", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(" , "); code != http.StatusBadRequest {
		t.Errorf("no hosts: %d, want 400", code)
	}
	if code := post("devbox, 100.64.0.9"); code != http.StatusOK {
		t.Fatalf("create: %d", code)
	}
	ca, _ := os.ReadFile(filepath.Join(cfg.TLSDir, "ca.crt"))
	if code := post("newname"); code != http.StatusOK {
		t.Fatalf("re-issue: %d", code)
	}
	if again, _ := os.ReadFile(filepath.Join(cfg.TLSDir, "ca.crt")); !bytes.Equal(ca, again) {
		t.Error("re-issuing the server certificate must keep the CA")
	}
	server, err := readCert(filepath.Join(cfg.TLSDir, "server.crt"))
	if err != nil || !slices.Equal(pairHosts(server), []string{"newname"}) {
		t.Errorf("re-issued server certificate names: %v", err)
	}
}

func TestMobileconfigEscapes(t *testing.T) {
	pki := newTestPKI(t)
	caPEM, _ := os.ReadFile(filepath.Join(pki.dir, "ca.crt"))
	d := xml.NewDecoder(bytes.NewReader(mobileconfig("a&b <c>", "1f", caPEM, []byte("p12"))))
	d.Strict = true
	for {
		if _, err := d.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("profile is not well-formed XML: %v", err)
		}
	}
}

func TestAccessOf(t *testing.T) {
	cfg := testConfig(t)
	s := &server{board: NewBoard(cfg)}
	cert := &x509.Certificate{SerialNumber: big.NewInt(0xabc)}
	req := func(remote string, state *tls.ConnectionState) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		r.TLS = state
		return r
	}
	verified := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	cases := []struct {
		name string
		r    *http.Request
		want access
	}{
		{"plain loopback", req("127.0.0.1:5000", nil), local},
		{"plain LAN", req("192.0.2.1:5000", nil), viewer},
		{"TLS with a verified client certificate", req("192.0.2.1:5000", verified), remote},
		{"TLS on loopback is still remote", req("127.0.0.1:5000", verified), remote},
		{"TLS without a verified chain", req("192.0.2.1:5000", &tls.ConnectionState{}), viewer},
	}
	for _, c := range cases {
		if got := s.accessOf(c.r); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	revoked := *cfg
	revoked.RevokedCerts = []string{"abc"}
	s.board.SetConfig(&revoked)
	if got := s.accessOf(req("192.0.2.1:5000", verified)); got != viewer {
		t.Errorf("revoked certificate on a kept-alive connection: %d, want viewer", got)
	}
}

func TestTerminalEndpoints(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	board.snap.Tasks = []Task{{Key: "MM-1", Summary: "Fix it", Stage: StageTicket}}
	board.snap.Reviews = []PRLink{{Repo: "mattermost/mattermost", Number: 7, ReviewName: "mattermost-pr7"}}
	srv := httptest.NewServer(newServer(board, ""))
	defer srv.Close()
	get := func(path string) (int, string) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	if code, body := get("/term/MM-1?start=1"); code != http.StatusOK || !strings.Contains(body, `"/start/MM-1"`) || !strings.Contains(body, "start();") {
		t.Errorf("task terminal page: %d", code)
	}
	if code, body := get("/term/mattermost-pr7"); code != http.StatusOK || !strings.Contains(body, `"/review/start/mattermost-pr7"`) || !strings.Contains(body, "connect();") {
		t.Errorf("review terminal page: %d", code)
	}
	if code, _ := get("/term/MM-9"); code != http.StatusNotFound {
		t.Errorf("unknown id: %d, want 404", code)
	}
	if code, _ := get("/static/xterm.js"); code != http.StatusOK {
		t.Errorf("xterm.js: %d", code)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/term/MM-1/ws"
	_, res, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://evil.example.com"}}})
	if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin upgrade: %v, want 403", err)
	}
	_, res, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/term/MM-9/ws", nil)
	if err == nil || res == nil || res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown id upgrade: %v, want 404", err)
	}

	viewer := httptest.NewRequest("GET", "/term/MM-1", nil)
	viewer.Host = "localhost"
	viewer.RemoteAddr = "192.0.2.1:5000"
	rec := httptest.NewRecorder()
	newServer(board, "").ServeHTTP(rec, viewer)
	if rec.Code != http.StatusForbidden {
		t.Errorf("viewer terminal page: %d, want 403", rec.Code)
	}
}

func TestAgentCommandDefault(t *testing.T) {
	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"},"repos":[{"name":"a/b"}]`
	for _, c := range []struct{ extra, agent, resume string }{
		{``, "claude", "claude --continue"},
		{`,"agent_command":"aider"`, "aider", "aider"},
		{`,"agent_resume_command":"claude -c"`, "claude", "claude -c"},
	} {
		cfg, err := parseConfig([]byte(`{` + base + c.extra + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if got, gotResume := cfg.agent(false), cfg.agent(true); got != c.agent || gotResume != c.resume {
			t.Errorf("%s: agent %q resume %q, want %q %q", c.extra, got, gotResume, c.agent, c.resume)
		}
	}
}

func TestCanResume(t *testing.T) {
	if got, _ := claudeProjectName("/home/me/src/my_repo.v2-MM-1"); got != "-home-me-src-my-repo-v2-MM-1" {
		t.Errorf("project name %q", got)
	}
	if _, ok := claudeProjectName("/" + strings.Repeat("a", 200)); ok {
		t.Error("over-long project name accepted")
	}

	base := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", base)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t)
	cfg.AgentCommand, cfg.AgentResume = "", ""
	if canResume(cfg, dir) {
		t.Error("resumed with no conversation")
	}
	cfg.AgentResume = "aider --restore"
	if !canResume(cfg, dir) {
		t.Error("custom resume command not trusted")
	}
	cfg.AgentResume = ""
	name, _ := claudeProjectName(dir)
	if err := os.MkdirAll(filepath.Join(base, "projects", name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "projects", name, "s.jsonl"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !canResume(cfg, dir) {
		t.Error("conversation not found")
	}
}

func TestDefaultsAreNotSaved(t *testing.T) {
	cfg, err := parseConfig([]byte(`{"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net","jql":"  "},"repos":[{"name":"a/b"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.jql() != defaultJQL || cfg.issueQuery() != defaultIssueQuery || cfg.tmuxSession() != "taskboard" || cfg.agent(false) != "claude" || cfg.Repos[0].plansDir() != "plans" {
		t.Errorf("defaults not applied: jql %q, session %q, agent %q, plans %q", cfg.jql(), cfg.tmuxSession(), cfg.agent(false), cfg.Repos[0].plansDir())
	}
	path := filepath.Join(t.TempDir(), "taskboard.json")
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	for _, def := range []string{"claude", `"taskboard"`, `"plans"`, "statusCategory", "done_jql", "repos_dir", "~/src", "@me", "github"} {
		if strings.Contains(string(raw), def) {
			t.Errorf("saved config contains the default %s; defaults belong in placeholders:\n%s", def, raw)
		}
	}
}

func TestDoneJQL(t *testing.T) {
	base := `"project_keys":["MM"],"done_days":7,"repos":[{"name":"a/b"}]`
	cfg, err := parseConfig([]byte(`{` + base + `,"jira":{"base_url":"https://x.atlassian.net"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.doneJQL(), "(assignee = currentUser()) AND statusCategory = Done AND resolved >= -7d"; got != want {
		t.Errorf("default doneJQL = %q, want %q", got, want)
	}
	cfg, err = parseConfig([]byte(`{` + base + `,"jira":{"base_url":"https://x.atlassian.net","done_jql":" assignee = currentUser() OR reporter = currentUser() "}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.doneJQL(), "(assignee = currentUser() OR reporter = currentUser()) AND statusCategory = Done AND resolved >= -7d"; got != want {
		t.Errorf("custom doneJQL = %q, want %q", got, want)
	}
	for _, order := range []string{"Order By updated", "order  BY updated", "ORDER\\nBY updated"} {
		_, err = parseConfig([]byte(`{` + base + `,"jira":{"base_url":"https://x.atlassian.net","done_jql":"assignee = currentUser() ` + order + `"}}`))
		if err == nil || !strings.Contains(err.Error(), "jira.done_jql") {
			t.Errorf("done_jql with %q: error = %v, want one naming jira.done_jql", order, err)
		}
	}
}

func TestHighlightsStore(t *testing.T) {
	path := highlightsPath(filepath.Join(t.TempDir(), "taskboard.json"))
	h, err := loadHighlights(path)
	if err != nil || len(h.list()) != 0 {
		t.Fatalf("missing file: %v %v, want empty", h.list(), err)
	}
	if _, err := h.set("MM-1", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.set("o/r#5", true, nil); err != nil {
		t.Fatal(err)
	}
	h, err = loadHighlights(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.list(); !slices.Equal(got, []string{"MM-1", "o/r#5"}) {
		t.Errorf("after reload: %v", got)
	}
	got, err := h.set("MM-2", true, map[string]bool{"MM-2": true, "o/r#5": true})
	if err != nil || !slices.Equal(got, []string{"MM-2", "o/r#5"}) {
		t.Errorf("set with a complete board: %v %v, want MM-1 pruned", got, err)
	}
	if got, _ := h.set("MM-2", false, nil); !slices.Equal(got, []string{"o/r#5"}) {
		t.Errorf("unset: %v", got)
	}
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadHighlights(path); err == nil {
		t.Error("invalid JSON should be an error")
	}
}

func TestHighlightEndpoint(t *testing.T) {
	board := NewBoard(testConfig(t))
	var err error
	if board.highlights, err = loadHighlights(highlightsPath(filepath.Join(t.TempDir(), "taskboard.json"))); err != nil {
		t.Fatal(err)
	}
	board.snap = Snapshot{
		Tasks:   []Task{{Key: "MM-1", Stage: StageTicket}, {Key: "MM-2", Stage: StageTicket}},
		Reviews: []PRLink{{Repo: "mattermost/logr", Number: 5, Role: RoleRequested}},
		Epics:   []EpicGroup{{Task: Task{Key: "MM-10", Epic: true}, Children: []EpicChild{{Task: Task{Key: "MM-40"}}}}},
		Updated: time.Now(),
	}
	h := newServer(board, "")
	do := func(method, path, remote string, header bool, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "localhost"
		req.RemoteAddr = remote
		if body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const local = "127.0.0.1:1234"
	if rec := do("POST", "/highlight", local, false, "id=MM-1&on=1"); rec.Code != http.StatusForbidden {
		t.Errorf("without the header: %d, want 403", rec.Code)
	}
	if rec := do("POST", "/highlight", "192.0.2.1:1234", true, "id=MM-1&on=1"); rec.Code != http.StatusForbidden {
		t.Errorf("viewer: %d, want 403", rec.Code)
	}
	if rec := do("POST", "/highlight", local, true, "id=MM-9&on=1"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id: %d, want 404", rec.Code)
	}
	board.highlights.ids["MM-gone"] = true
	board.snap.Errors = []string{"jira: down"}
	do("POST", "/highlight", local, true, "id=MM-2&on=1")
	if !board.highlights.ids["MM-gone"] {
		t.Error("an incomplete board should not prune highlights")
	}
	board.snap.Errors = nil
	rec := do("POST", "/highlight", local, true, "id=mattermost%2Flogr%235&on=1")
	var res struct{ Highlights []string }
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("highlight: %d %s", rec.Code, rec.Body.String())
	}
	if want := []string{"MM-2", "mattermost/logr#5"}; !slices.Equal(res.Highlights, want) {
		t.Errorf("highlights %v, want %v", res.Highlights, want)
	}
	if rec := do("POST", "/highlight", local, true, "id=MM-40&on=1"); rec.Code != http.StatusOK {
		t.Errorf("epic child: %d, want 200", rec.Code)
	}

	rec = do("GET", "/version", local, false, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || len(res.Highlights) != 3 {
		t.Errorf("version highlights: %s", rec.Body.String())
	}
	page := do("GET", "/", local, false, "").Body.String()
	if !strings.Contains(page, `highlighted" data-id="MM-2"`) || !strings.Contains(page, `highlighted" data-id="mattermost/logr#5"`) ||
		!strings.Contains(page, `highlighted" data-id="MM-40"`) {
		t.Error("index should mark highlighted task, review and epic child rows")
	}
	if strings.Contains(page, `highlighted" data-id="MM-1"`) {
		t.Error("MM-1 is not highlighted")
	}
	if !strings.Contains(page, "data-highlight") {
		t.Error("a local browser should get highlight toggles")
	}
	if page := do("GET", "/", "192.0.2.1:1234", false, "").Body.String(); strings.Contains(page, "data-highlight ") {
		t.Error("a viewer should not get highlight toggles")
	}
}

func TestReposDir(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"}`
	dirs := func(extra string) []string {
		t.Helper()
		cfg, err := parseConfig([]byte(`{` + base + extra + `,"repos":[{"name":"a/b","path":"mattermost"},{"name":"a/c","path":"~/src/other"},{"name":"a/d","path":"/abs/x"},{"name":"a/e"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range cfg.Repos {
			out = append(out, r.Dir())
		}
		return out
	}
	if got, want := dirs(""), []string{"/home/me/src/mattermost", "/home/me/src/other", "/abs/x", ""}; !slices.Equal(got, want) {
		t.Errorf("default repos_dir: %v, want %v", got, want)
	}
	if got, want := dirs(`,"repos_dir":"/code/"`), []string{"/code/mattermost", "/home/me/src/other", "/abs/x", ""}; !slices.Equal(got, want) {
		t.Errorf("repos_dir /code/: %v, want %v", got, want)
	}
	if got := (RepoConfig{Path: "x"}).Dir(); got != "/home/me/src/x" {
		t.Errorf("Dir without validate = %q", got)
	}
	_, err := parseConfig([]byte(`{` + base + `,"repos_dir":"code","repos":[{"name":"a/b"}]}`))
	if err == nil || !strings.Contains(err.Error(), "repos_dir") {
		t.Errorf("relative repos_dir error = %v", err)
	}
}

func TestDisplayPath(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	cfg := testConfig(t)
	for in, want := range map[string]string{
		"":                 "",
		"mattermost":       "mattermost",
		"../work/x":        "../work/x",
		"~/src/mattermost": "mattermost",
		"/home/me/src/a/b": "a/b",
		"~/src":            "~/src",
		"/opt/x":           "/opt/x",
		"~/work/x":         "~/work/x",
		"~/src/":           "~/src",
		"~/srcother/x":     "~/srcother/x",
	} {
		if got := cfg.displayPath(in); got != want {
			t.Errorf("displayPath(%q) = %q, want %q", in, got, want)
		}
	}
	cfg.ReposDir = "/code/"
	if got := cfg.displayPath("/code/x"); got != "x" {
		t.Errorf("custom repos_dir: %q", got)
	}
}

func TestSettingsPageShortPaths(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{{Name: "a/b", Path: "~/src/mattermost"}}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	h := newServer(NewBoard(cfg), "/tmp/taskboard.json")
	req := httptest.NewRequest("GET", "/settings", nil)
	req.Host = "localhost"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `data-field="path" placeholder="optional, e.g. repo or ~/src/repo" value="mattermost"`) {
		t.Errorf("settings page should show the short path:\n%s", rec.Body.String())
	}
}

func TestAddRepoPlan(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	cfg := testConfig(t)
	snap := Snapshot{OtherPRs: []PRLink{{Repo: "acme/widget", Number: 1}, {Repo: "acme/..", Number: 2}, {Repo: "mattermost/Mattermost", Number: 3}}}
	rc, dir, err := addRepoPlan(cfg, snap, "acme/widget")
	if err != nil || rc != (RepoConfig{Name: "acme/widget", Path: "widget"}) || dir != "/home/me/src/widget" {
		t.Errorf("listed: %+v %q %v", rc, dir, err)
	}
	for _, name := range []string{"acme/other", "acme/..", ""} {
		if _, _, err := addRepoPlan(cfg, snap, name); !errors.Is(err, errNotListed) {
			t.Errorf("%q: %v, want errNotListed", name, err)
		}
	}
	if _, _, err := addRepoPlan(cfg, snap, "mattermost/Mattermost"); !errors.Is(err, errManaged) {
		t.Errorf("managed with other case: %v, want errManaged", err)
	}
}

func TestRemoteMatches(t *testing.T) {
	for url, want := range map[string]bool{
		"https://github.com/acme/widget.git\n": true,
		"https://github.com/acme/widget":       true,
		"https://github.com/Acme/Widget/":      true,
		"git@github.com:acme/widget.git":       true,
		"ssh://git@github.com/acme/widget":     true,
		"https://github.com/other/widget.git":  false,
		"https://gitlab.com/acme/widget.git":   false,
		"git@gitlab.com:acme/widget.git":       false,
		"https://me@github.com/acme/widget":    true,
		"ssh://git@github.com:22/acme/widget":  true,
		"github.com/acme/widget":               false,
		"https://github.com/acme/big-widget":   false,
		"":                                     false,
	} {
		if got := remoteMatches(url, "acme/widget"); got != want {
			t.Errorf("remoteMatches(%q) = %v, want %v", url, got, want)
		}
	}
}

func TestWithRepo(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	cfg := testConfig(t)
	next, err := withRepo(cfg, RepoConfig{Name: "acme/widget", Path: "widget"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) != 1 || len(next.Repos) != 2 {
		t.Fatalf("repos: old %d, new %d", len(cfg.Repos), len(next.Repos))
	}
	if got := next.Repos[1].Dir(); got != "/home/me/src/widget" {
		t.Errorf("Dir = %q", got)
	}
	path := filepath.Join(t.TempDir(), "taskboard.json")
	if err := SaveConfig(path, next); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "repos_dir") || !strings.Contains(string(raw), `"path": "widget"`) {
		t.Errorf("saved config:\n%s", raw)
	}
}

func TestAddRepoEndpointGuards(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap.OtherPRs = []PRLink{{Repo: "acme/widget", Number: 1}, {Repo: "mattermost/mattermost", Number: 2}}
	s := &server{board: board, busy: map[string]bool{}}
	call := func(remote string, header bool, repo string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/repos/add", strings.NewReader("repo="+repo))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = remote
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		s.addRepo(rec, req)
		return rec
	}
	const local = "127.0.0.1:1234"
	for _, c := range []struct {
		remote string
		header bool
		repo   string
		want   int
	}{
		{local, false, "acme/widget", http.StatusForbidden},
		{"192.0.2.1:1234", true, "acme/widget", http.StatusForbidden},
		{local, true, "acme/unknown", http.StatusNotFound},
		{local, true, "mattermost/mattermost", http.StatusConflict},
	} {
		if rec := call(c.remote, c.header, c.repo); rec.Code != c.want {
			t.Errorf("%+v: %d %s, want %d", c, rec.Code, strings.TrimSpace(rec.Body.String()), c.want)
		}
	}
	s.busy["repo:acme/widget"] = true
	if rec := call(local, true, "acme/widget"); rec.Code != http.StatusLocked || !s.busy["repo:acme/widget"] {
		t.Errorf("add already running: %d, want 423 and the claim kept", rec.Code)
	}
}

func TestIndexAddRepoButton(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Reviews:  []PRLink{{Repo: "acme/widget", Number: 1, Role: RoleRequested}},
		OtherPRs: []PRLink{{Repo: "acme/widget", Number: 2, Role: RoleAuthor}},
		Updated:  time.Now(),
	}
	h := newServer(board, "")
	get := func(remote string) string {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if n := strings.Count(get("127.0.0.1:1234"), `data-add-repo="acme/widget"`); n != 1 {
		t.Errorf("local request has %d add buttons, want 1 (Other repos only)", n)
	}
	if strings.Contains(get("192.0.2.1:1234"), "data-add-repo=") {
		t.Error("a viewer should not get add buttons")
	}
}

func TestStaleClone(t *testing.T) {
	now := time.Now()
	old := now.Add(-cloneTimeout - time.Minute)
	for _, c := range []struct {
		name     string
		modified time.Time
		want     bool
	}{
		{".foo.clone-123", old, true},
		{".foo.clone-123", now.Add(-time.Minute), false},
		{".bar.clone-123", old, false},
		{"foo", old, false},
		{".foo.clone-123", now.Add(-cloneTimeout + time.Minute), false},
	} {
		if got := staleClone(c.name, "foo", c.modified, now); got != c.want {
			t.Errorf("staleClone(%q, age %v) = %v, want %v", c.name, now.Sub(c.modified), got, c.want)
		}
	}
}

func TestCreateJiraControls(t *testing.T) {
	local := indexData{CanAct: true}
	pr := &PR{Repo: "o/mm", Number: 5}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageChangesRequested, PR: pr}, local); c.Jira == "" {
		t.Error("a ticketless PR should offer Create Jira")
	}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageChangesRequested, PR: pr}, indexData{}); c.Jira != "" {
		t.Error("a viewer should not see Create Jira")
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket, PR: pr}, local); c.Jira != "" {
		t.Error("a task with a ticket should not offer Create Jira")
	}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageDone, PR: pr}, local); c.Jira != "" {
		t.Error("a done PR should not offer Create Jira")
	}
}

func TestParseCreatedKey(t *testing.T) {
	cfg := testConfig(t)
	for in, want := range map[string]string{`{"key":"MM-12"}`: "MM-12", "Created MM-13 ok": "MM-13"} {
		if got, err := parseCreatedKey(cfg, []byte(in)); err != nil || got != want {
			t.Errorf("parseCreatedKey(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := parseCreatedKey(cfg, []byte("nothing")); err == nil {
		t.Error("expected an error without a key")
	}
	if got := retitle("MM-1", "Fix it"); got != "MM-1 Fix it" {
		t.Errorf("retitle = %q", got)
	}
}

func TestDecodeEpicFields(t *testing.T) {
	out := []byte(`[{"key":"MM-10","fields":{"summary":"Epic","status":{"name":"Open"},"issuetype":{"name":"Epic","hierarchyLevel":1}}},
{"key":"MM-11","fields":{"summary":"Story","status":{"name":"Open"},"issuetype":{"name":"Story","hierarchyLevel":0},
 "parent":{"key":"MM-10","fields":{"summary":"Epic","issuetype":{"name":"Epic","hierarchyLevel":1}}},"assignee":{"displayName":"Jack"},
 "priority":{"id":"2","name":"High"}}},
{"key":"MM-12","fields":{"summary":"Subtask","status":{"name":"Open"},"issuetype":{"name":"Sub-task","hierarchyLevel":-1},"priority":{"name":"Unset"},
 "parent":{"key":"MM-11","fields":{"summary":"Story","issuetype":{"name":"Story","hierarchyLevel":0}}},"assignee":null}}]`)
	issues, err := decodeIssues(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []Ticket{
		{Key: "MM-10", Summary: "Epic", Status: "Open", Epic: true},
		{Key: "MM-11", Summary: "Story", Status: "Open", Parent: "MM-10", ParentSummary: "Epic", Assignee: "Jack", Priority: "High"},
		{Key: "MM-12", Summary: "Subtask", Status: "Open"},
	}
	if !slices.Equal(issues, want) {
		t.Errorf("issues = %+v, want %+v", issues, want)
	}
}

func TestChangedJQL(t *testing.T) {
	for _, c := range []struct {
		keys, epics []string
		want        string
	}{
		{[]string{"MM-1", "MM-2"}, nil, "(key in (MM-1,MM-2)) AND updated >= -7m"},
		{nil, []string{"MM-10"}, "(parent in (MM-10)) AND updated >= -7m"},
		{[]string{"MM-1"}, []string{"MM-10", "MM-20"}, "(key in (MM-1) OR parent in (MM-10,MM-20)) AND updated >= -7m"},
	} {
		if got := changedJQL(c.keys, c.epics, 7); got != c.want {
			t.Errorf("changedJQL(%v, %v) = %q, want %q", c.keys, c.epics, got, c.want)
		}
	}
}

func TestMoveChild(t *testing.T) {
	a := []Ticket{{Key: "MM-1"}, {Key: "MM-2"}}
	children := map[string][]Ticket{"MM-10": a, "MM-20": {{Key: "MM-3"}}}
	keys := func(epic string) []string {
		var ks []string
		for _, c := range children[epic] {
			ks = append(ks, c.Key)
		}
		return ks
	}

	moveChild(children, "MM-2", Ticket{Key: "MM-2", Summary: "Renamed", Parent: "MM-10"}, true)
	if got := keys("MM-10"); !slices.Equal(got, []string{"MM-2", "MM-1"}) || children["MM-10"][0].Summary != "Renamed" {
		t.Errorf("changed in place: MM-10 = %v, want MM-2 first with its new summary", children["MM-10"])
	}
	if a[0].Key != "MM-1" || a[1].Key != "MM-2" {
		t.Errorf("the old list was changed in place: %v", a)
	}

	moveChild(children, "MM-1", Ticket{Key: "MM-1", Parent: "MM-20"}, true)
	if !slices.Equal(keys("MM-10"), []string{"MM-2"}) || !slices.Equal(keys("MM-20"), []string{"MM-1", "MM-3"}) {
		t.Errorf("moved: %v", children)
	}

	moveChild(children, "MM-4", Ticket{Key: "MM-4", Parent: "MM-10"}, true)
	moveChild(children, "MM-5", Ticket{Key: "MM-5", Parent: "MM-99"}, true)
	if !slices.Equal(keys("MM-10"), []string{"MM-4", "MM-2"}) || len(children) != 2 {
		t.Errorf("new child of a cached epic, then of an epic not cached: %v", children)
	}

	moveChild(children, "MM-3", Ticket{}, false)
	moveChild(children, "MM-2", Ticket{Key: "MM-2"}, true)
	if !slices.Equal(keys("MM-20"), []string{"MM-1"}) || !slices.Equal(keys("MM-10"), []string{"MM-4"}) {
		t.Errorf("deleted, then moved out of every epic: %v", children)
	}
}

func TestBuildTasksEpicFields(t *testing.T) {
	cfg := testConfig(t)
	tasks := buildTasks(cfg, sources{issues: map[string]Ticket{
		"MM-10": {Key: "MM-10", Summary: "Epic", Epic: true},
		"MM-11": {Key: "MM-11", Summary: "Story", Parent: "MM-10", ParentSummary: "Epic"},
	}}, time.Now())
	byKey := map[string]Task{}
	for _, task := range tasks {
		byKey[task.Key] = task
	}
	if !byKey["MM-10"].Epic || byKey["MM-10"].Parent != "" {
		t.Errorf("epic = %+v", byKey["MM-10"])
	}
	if c := byKey["MM-11"]; c.Epic || c.Parent != "MM-10" || c.ParentSummary != "Epic" || c.ParentURL != cfg.issueURL("MM-10") {
		t.Errorf("child = %+v", c)
	}
}

func TestBuildEpics(t *testing.T) {
	cfg := testConfig(t)
	now := time.Now()
	tasks := buildTasks(cfg, sources{
		issues: map[string]Ticket{
			"MM-10": {Key: "MM-10", Summary: "Epic", Epic: true},
			"MM-11": {Key: "MM-11", Summary: "Coding", Parent: "MM-10", Updated: now},
			"MM-12": {Key: "MM-12", Summary: "Failing", Parent: "MM-10", Updated: now},
			"MM-13": {Key: "MM-13", Summary: "Not a child"},
			"MM-14": {Key: "MM-14", Summary: "Done mine", Parent: "MM-10", Done: true, Updated: now},
			"MM-20": {Key: "MM-20", Summary: "Done epic", Epic: true, Done: true, Updated: now},
		},
		prs:       []PR{{Key: "MM-12", State: "OPEN", CI: CIFailing}},
		worktrees: []Worktree{{Key: "MM-11", Path: "/src/mm-MM-11"}},
	}, now)
	children := map[string][]Ticket{
		"MM-10": {
			{Key: "MM-12", Summary: "Failing"},
			{Key: "MM-30", Summary: "Done theirs", Status: "Closed", Done: true, Assignee: "Jack"},
			{Key: "MM-31", Summary: "Open theirs", Status: "Open", Assignee: "Jack", Priority: "Highest"},
		},
		"MM-20": {{Key: "MM-32", Summary: "Never shown"}},
	}
	groups := buildEpics(cfg, tasks, children)
	if len(groups) != 1 || groups[0].Task.Key != "MM-10" {
		t.Fatalf("groups = %+v, want only the open epic MM-10", groups)
	}
	g := groups[0]
	var keys []string
	for _, c := range g.Children {
		keys = append(keys, c.Key)
	}
	if want := []string{"MM-12", "MM-11", "MM-31", "MM-14", "MM-30"}; !slices.Equal(keys, want) {
		t.Errorf("children = %v, want %v", keys, want)
	}
	if g.Open != 3 || g.Done != 2 {
		t.Errorf("open %d done %d, want 3 and 2", g.Open, g.Done)
	}
	if c := g.Children[0]; !c.OnBoard || c.StageLabel() != "CI failing" || c.Tone() != "fail" {
		t.Errorf("on-board child = %+v", c)
	}
	if c := g.Children[2]; c.OnBoard || c.Assignee != "Jack" || c.TicketURL != cfg.issueURL("MM-31") || c.Priority != "Highest" ||
		c.Stage != StageTicket || !c.CanStart() || c.Parent != "MM-10" {
		t.Errorf("off-board child = %+v", c)
	}
	if c := g.Children[4]; c.Stage != StageDone || c.CanStart() {
		t.Errorf("done off-board child = %+v, want done and not startable", c)
	}

	board := NewBoard(cfg)
	board.snap = Snapshot{Tasks: tasks, Epics: groups}
	if got, ok := board.Task("MM-31"); !ok || got.Key != "MM-31" || got.Summary != "Open theirs" {
		t.Errorf("Board.Task(MM-31) = %+v, %v, want the off-board child", got, ok)
	}
	if _, ok := board.Task("MM-32"); ok {
		t.Error("Board.Task found a child of a done epic")
	}
}

func TestTaskGroup(t *testing.T) {
	cases := []struct {
		task Task
		want string
	}{
		{Task{Key: "MM-1", Epic: true, Stage: StageTicket}, groupEpics},
		{Task{Key: "MM-2", Epic: true, Stage: StageInReview, PR: &PR{}}, groupWaiting},
		{Task{Key: "MM-3", Epic: true, Stage: StageDone, TicketDone: true}, groupDone},
		{Task{Key: "MM-4", Stage: StageTicket}, groupNotStarted},
	}
	for _, c := range cases {
		if got := taskGroup(c.task); got != c.want {
			t.Errorf("%s: group %q, want %q", c.task.Key, got, c.want)
		}
	}
}

func TestSectionOrder(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	board.snap = Snapshot{
		Tasks: []Task{
			{Key: "MM-1", Stage: StageCIFailing},
			{Key: "MM-2", Stage: StageInReview},
			{Key: "MM-3", Stage: StageCoding},
			{Key: "MM-4", Stage: StageCleanup},
			{Key: "MM-5", Stage: StageTicket},
			{Key: "MM-6", Stage: StageDone},
		},
		Epics:    []EpicGroup{{Task: Task{Key: "MM-7", Epic: true, Stage: StageTicket}}},
		Reviews:  []PRLink{{Repo: "a/b", Number: 1}},
		OtherPRs: []PRLink{{Repo: "c/d", Number: 2}},
		Updated:  time.Now(),
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "localhost"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	newServer(board, "").ServeHTTP(rec, req)
	page := rec.Body.String()
	order := []string{"Needs you", "Reviews", "Waiting on others", "In progress", "Needs clean-up", "Epics", "Not started", "Other repos", "Done"}
	last := -1
	for _, name := range order {
		i := strings.Index(page, `<section id="`+slug(name)+`"`)
		if i < last {
			t.Errorf("section %s is out of order", name)
		}
		last = i
	}
	for _, name := range order {
		sec := page[strings.Index(page, `<section id="`+slug(name)+`"`):]
		sec = strings.TrimSpace(sec[strings.Index(sec, ">")+1:])
		want := "<details open><summary>"
		switch name {
		case "Done":
			want = "<details><summary>"
		case "Epics":
			want = "<h2>"
		}
		if !strings.HasPrefix(sec, want) {
			t.Errorf("section %s should start with %s", name, want)
		}
	}
	nav := page[:strings.Index(page, "</nav>")]
	last = -1
	for _, name := range order {
		i := strings.Index(nav, `href="#`+slug(name)+`"`)
		if i < last {
			t.Errorf("nav link %s is out of order", name)
		}
		last = i
	}
}

func TestIndexPlansSection(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Tasks: []Task{
			{Key: "MM-1", Stage: StagePlanning, Plan: &Plan{Key: "MM-1"}},
			{Key: "MM-2", Stage: StagePlanBacklog, Plan: &Plan{Key: "MM-2", Backlog: true}},
			{Key: "MM-3", Stage: StageDone},
		},
		Updated: time.Now(),
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "localhost"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	newServer(board, "").ServeHTTP(rec, req)
	page := rec.Body.String()
	needs, plans, done := strings.Index(page, `id="needs-you"`), strings.Index(page, `id="plans"`), strings.Index(page, `id="done"`)
	if needs < 0 || plans < needs || done < plans {
		t.Fatalf("sections at %d, %d, %d; want Needs you, Plans, then Done", needs, plans, done)
	}
	if mm2 := strings.Index(page, `data-id="MM-2"`); mm2 < plans || mm2 > done {
		t.Error("a backlog plan should be in Plans")
	}
	if !strings.Contains(page, `Plan <span class="meta">backlog</span>`) {
		t.Error("a backlog plan's link should say so")
	}
}

func TestIndexEpics(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	tasks := buildTasks(cfg, sources{
		issues: map[string]Ticket{
			"MM-10": {Key: "MM-10", Summary: "Big epic", Epic: true},
			"MM-11": {Key: "MM-11", Summary: "My story", Parent: "MM-10", ParentSummary: "Big epic", Priority: "High"},
			"MM-12": {Key: "MM-12", Summary: "Orphan story", Parent: "MM-99", ParentSummary: "Someone's epic"},
		},
	}, time.Now())
	board.snap = Snapshot{
		Tasks:   tasks,
		Epics:   buildEpics(cfg, tasks, map[string][]Ticket{"MM-10": {{Key: "MM-40", Summary: "Their story", Status: "Open", Assignee: "Jack", Priority: "Highest"}}}),
		Updated: time.Now(),
	}
	h := newServer(board, "")
	get := func(remote string) string {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	page := get("127.0.0.1:1234")
	for _, want := range []string{
		`id="epic-MM-10"`,
		`<span class="badge">Epic</span>Big epic`,
		`href="#epic-MM-10" data-to-epic="MM-10"`,
		`href="` + cfg.issueURL("MM-99") + `"`,
		`data-goto="MM-11"`,
		`Open, Jack`,
		`href="#epics"`,
		`<span class="prio prio-high" title="Priority: High">High</span>My story`,
		`<span class="prio prio-top" title="Priority: Highest">Highest</span>Their story`,
		`href="/term/MM-40?start=1"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index is missing %s", want)
		}
	}
	notStarted := page[strings.Index(page, `id="not-started"`):]
	notStarted = notStarted[:strings.Index(notStarted, "</section>")]
	if strings.Contains(notStarted, `data-id="MM-10"`) {
		t.Error("an epic with no work of its own should not be in Not started")
	}
	if n := len(regexp.MustCompile(`<li class="task[^"]*" data-id="MM-11"`).FindAllString(page, -1)); n != 1 {
		t.Errorf("an on-board child has %d full rows, want 1", n)
	}
	if n := strings.Count(page, `href="/term/MM-11?start=1"`); n != 2 {
		t.Errorf("MM-11 has %d start buttons, want one in its row and one in its epic", n)
	}
	if viewer := get("192.0.2.1:1234"); !strings.Contains(viewer, `id="epic-MM-10"`) || strings.Contains(viewer, "data-highlight ") {
		t.Error("a viewer should see the epics read-only")
	}
}

func TestRenderMarkdown(t *testing.T) {
	got, err := renderMarkdown([]byte("# MM-1 plan\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n<script>alert(1)</script>\n\n[x](javascript:alert(1))\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	for _, want := range []string{"<h1", "MM-1 plan</h1>", "<table>", "<td>1</td>"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in %s", want, s)
		}
	}
	for _, bad := range []string{"<script", "javascript:"} {
		if strings.Contains(s, bad) {
			t.Errorf("unexpected %q in %s", bad, s)
		}
	}
}

func TestSplitFrontMatter(t *testing.T) {
	for _, tc := range []struct {
		in     string
		fields []planField
		body   string
	}{
		{"---\nstatus: approved\n---\nbody\n", []planField{{"status", "approved"}}, "body\n"},
		{"---\r\nstatus: \"draft\"\r\nreviewers:\r\n  - alice\r\n  - bob\r\n---\r\nbody", []planField{{"status", "draft"}, {"reviewers", "- alice - bob"}}, "body"},
		{"---\n---\nbody", nil, "body"},
		{"# title\n---\n", nil, "# title\n---\n"},
		{"---\nstatus: draft\n", nil, "---\nstatus: draft\n"},
	} {
		fields, body := splitFrontMatter([]byte(tc.in))
		if !slices.Equal(fields, tc.fields) || string(body) != tc.body {
			t.Errorf("splitFrontMatter(%q) = %q, %q, want %q, %q", tc.in, fields, body, tc.fields, tc.body)
		}
	}
}

func TestExtensionDownload(t *testing.T) {
	h := newServer(NewBoard(testConfig(t)), "")
	get := func(path, host string, tlsReq bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.Host = host
		if tlsReq {
			cert := &x509.Certificate{SerialNumber: big.NewInt(1)}
			req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s on %s: %d", path, host, rec.Code)
		}
		return rec
	}
	matches := func(manifest string) []string {
		t.Helper()
		var m struct {
			Version        string
			ContentScripts []struct{ Matches []string } `json:"content_scripts"`
		}
		if err := json.Unmarshal([]byte(manifest), &m); err != nil {
			t.Fatal(err)
		}
		if m.Version != extensionVersion() {
			t.Errorf("manifest version %q, want %q", m.Version, extensionVersion())
		}
		return m.ContentScripts[0].Matches
	}
	defaults := []string{"http://127.0.0.1/*", "http://localhost/*"}

	for _, c := range []struct {
		host string
		tls  bool
		want []string
	}{
		{"localhost:8080", false, defaults},
		{"127.0.0.1:8080", false, defaults},
		{"board.example:8443", true, append(slices.Clone(defaults), "https://board.example/*")},
		{"localhost:8443", true, append(slices.Clone(defaults), "https://localhost/*")},
		{"[::1]:8443", true, defaults},
	} {
		rec := get("/"+extensionZipName, c.host, c.tls)
		if ct := rec.Header().Get("Content-Type"); ct != "application/zip" {
			t.Fatalf("%s: Content-Type %q", c.host, ct)
		}
		zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		if err != nil {
			t.Fatal(err)
		}
		zipped := map[string]string{}
		for _, f := range zr.File {
			if f.Modified.Year() > time.Now().Year() {
				t.Errorf("%s dated %v", f.Name, f.Modified)
			}
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(rc)
			rc.Close()
			zipped[f.Name] = string(data)
		}
		for _, want := range []string{"manifest.json", "background.js", "content.js"} {
			if _, ok := zipped[want]; !ok {
				t.Errorf("%s: zip lacks %s at its root", c.host, want)
			}
		}
		if got := matches(zipped["manifest.json"]); !slices.Equal(got, c.want) {
			t.Errorf("%s: zip matches %v, want %v", c.host, got, c.want)
		}

		var files map[string]string
		if err := json.Unmarshal(get("/extension/files.json", c.host, c.tls).Body.Bytes(), &files); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(files, zipped) {
			t.Errorf("%s: files.json differs from the zip", c.host)
		}
	}

	for _, path := range []string{"/", "/extension"} {
		body := get(path, "localhost", false).Body.String()
		if !strings.Contains(body, `<meta name="taskboard-extension-version" content="`+extensionVersion()+`">`) {
			t.Errorf("%s lacks the extension version meta", path)
		}
	}
	if !strings.Contains(get("/extension", "localhost", false).Body.String(), "/"+extensionZipName) {
		t.Error("install page lacks the download link")
	}
}

func TestConfigTemplates(t *testing.T) {
	names := templateNames()
	if !slices.Contains(names, "basic") || !slices.Contains(names, "mattermost") {
		t.Fatalf("templates = %v", names)
	}
	for _, name := range names {
		data, err := configTemplate(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseConfig(data); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := configTemplate("nope"); err == nil {
		t.Error("unknown template accepted")
	}
}

func TestWriteNewConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taskboard.json")
	if err := writeNewConfig(path, []byte("one"), false); err != nil {
		t.Fatal(err)
	}
	if err := writeNewConfig(path, []byte("two"), false); err == nil {
		t.Error("overwrote an existing config without -force")
	}
	if err := writeNewConfig(path, []byte("three"), true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "three" {
		t.Errorf("config = %q, want three", b)
	}
}

func issueConfig(t *testing.T) *Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.Repos = append(cfg.Repos, RepoConfig{Name: "wiggin77/taskboard", IssueKey: " tb"})
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestIssueKeyConfig(t *testing.T) {
	cfg := issueConfig(t)
	if got := cfg.Repos[1].IssueKey; got != "TB" {
		t.Errorf("issue_key = %q, want it trimmed and upper-cased", got)
	}
	for in, want := range map[string]string{"tb-42-fix": "TB-42", "MM-1-x": "MM-1", "xTB-4": "", "TBX-4": ""} {
		if got := cfg.findKey(in); got != want {
			t.Errorf("findKey(%q) = %q, want %q", in, got, want)
		}
	}
	if repo, n, ok := cfg.issueRepo("TB-42"); !ok || repo != "wiggin77/taskboard" || n != 42 {
		t.Errorf("issueRepo(TB-42) = %q %d %v", repo, n, ok)
	}
	if _, _, ok := cfg.issueRepo("MM-42"); ok {
		t.Error("a Jira key is not an issue key")
	}
	for key, want := range map[string]string{
		"TB-42": "https://github.com/wiggin77/taskboard/issues/42",
		"MM-1":  "https://example.atlassian.net/browse/MM-1",
	} {
		if got := cfg.issueURL(key); got != want {
			t.Errorf("issueURL(%s) = %q, want %q", key, got, want)
		}
	}
	if cfg.tracker("TB-1") != trackerIssue || cfg.tracker("MM-1") != trackerJira {
		t.Error("tracker names the wrong tracker")
	}
	if got := cfg.issueKey("Wiggin77/Taskboard", 7); got != "TB-7" {
		t.Errorf("issueKey = %q, want TB-7 whatever the repo's case", got)
	}
	if got := cfg.issueKey("mattermost/mattermost", 7); got != "" {
		t.Errorf("issueKey for a repo without issue_key = %q", got)
	}

	base := `"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"},"repos":`
	for _, bad := range []string{
		`[{"name":"a/b","issue_key":"T-B"}]`,
		`[{"name":"a/b","issue_key":"1T"}]`,
		`[{"name":"a/b","issue_key":"mm"}]`,
		`[{"name":"a/b","issue_key":"TB"},{"name":"a/c","issue_key":"tb"}]`,
		`[{"name":"taskboard","issue_key":"TB"}]`,
	} {
		if _, err := parseConfig([]byte(`{` + base + bad + `}`)); err == nil || !strings.Contains(err.Error(), "repos[") {
			t.Errorf("%s: error = %v, want one naming the repo", bad, err)
		}
	}
	for _, bad := range []string{"is:open", "assignee:@me repo:a/c", "-is:pr", "label:x (state:closed)", "Closed:>2026-01-01", "type:issue"} {
		if _, err := parseConfig([]byte(`{` + base + `[{"name":"a/b"}],"github":{"issue_query":"` + bad + `"}}`)); err == nil || !strings.Contains(err.Error(), "github.issue_query") {
			t.Errorf("issue_query %q: error = %v, want one naming github.issue_query", bad, err)
		}
	}
	for _, ok := range []string{"involves:@me", "label:is:great", "author:@me sort:updated"} {
		if _, err := parseConfig([]byte(`{` + base + `[{"name":"a/b"}],"github":{"issue_query":"` + ok + `"}}`)); err != nil {
			t.Errorf("issue_query %q: %v", ok, err)
		}
	}
}

func TestIssueSearches(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	if n := len(prSearches(testConfig(t), now)); n != searchReviewed+1 {
		t.Errorf("%d searches without issue_key, want no issue searches", n)
	}
	searches := prSearches(issueConfig(t), now)
	if len(searches) != searchIssuesClosed+1 {
		t.Fatalf("%d searches, want the two issue searches added", len(searches))
	}
	if got := searches[searchIssuesOpen]; got.query != "is:issue is:open assignee:@me repo:wiggin77/taskboard" || got.kind != issueKind {
		t.Errorf("open issue search = %+v", got)
	}
	if got := searches[searchIssuesClosed].query; got != "is:issue is:closed assignee:@me repo:wiggin77/taskboard closed:>=2026-11-11" {
		t.Errorf("closed issue search = %q", got)
	}
	cfg := issueConfig(t)
	cfg.GitHub.IssueQuery = "  involves:@me label:mine "
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	if got := prSearches(cfg, now)[searchIssuesOpen].query; got != "is:issue is:open involves:@me label:mine repo:wiggin77/taskboard" {
		t.Errorf("open issue search with github.issue_query = %q", got)
	}
	query, _ := searchQuery(searches, []pageRequest{{search: searchIssuesOpen, first: 100}})
	if !strings.Contains(query, "fragment issue on Issue {") || strings.Contains(query, "on PullRequest") {
		t.Errorf("query should carry only the issue fragment:\n%s", query)
	}
}

func TestGitHubResultIssues(t *testing.T) {
	cfg := issueConfig(t)
	node := func(repo string, number int, state, reason string, updated int64) ghPRNode {
		var n ghPRNode
		n.Number, n.Title, n.State, n.StateReason, n.UpdatedAt = number, fmt.Sprintf("Issue %d", number), state, reason, time.Unix(updated, 0)
		n.Repository.NameWithOwner = repo
		return n
	}
	found := make([][]ghPRNode, searchIssuesClosed+1)
	found[searchIssuesOpen] = []ghPRNode{
		node("wiggin77/taskboard", 1, "OPEN", "", 100),
		node("wiggin77/taskboard", 2, "OPEN", "", 100),
		node("other/repo", 3, "OPEN", "", 100),
	}
	found[searchIssuesClosed] = []ghPRNode{
		node("wiggin77/taskboard", 2, "CLOSED", "COMPLETED", 200),
		node("wiggin77/taskboard", 4, "CLOSED", "NOT_PLANNED", 100),
	}
	res := githubResult(cfg, "me", found)
	if got := slices.Sorted(maps.Keys(res.tickets)); !slices.Equal(got, []string{"TB-1", "TB-2", "TB-4"}) {
		t.Errorf("tickets %v, want only issues in repos with issue_key", got)
	}
	if is := res.tickets["TB-1"]; is.Done || is.Status != "Open" || is.Summary != "Issue 1" {
		t.Errorf("TB-1 = %+v", is)
	}
	if is := res.tickets["TB-2"]; !is.Done || is.Status != "Closed" {
		t.Errorf("TB-2 = %+v, want the newer closed copy", is)
	}
	if is := res.tickets["TB-4"]; is.Status != "Closed, not planned" {
		t.Errorf("TB-4 status %q", is.Status)
	}
	if got := slices.Sorted(maps.Keys(res.resolved)); !slices.Equal(got, []string{"TB-2", "TB-4"}) {
		t.Errorf("resolved %v, want the closed issues", got)
	}
	if res := githubResult(cfg, "me", found[:searchReviewed+1]); len(res.tickets) != 0 {
		t.Errorf("tickets %v without issue searches", res.tickets)
	}
}

func TestPRKeyFromClosingIssue(t *testing.T) {
	cfg := issueConfig(t)
	var n ghPRNode
	if err := json.Unmarshal([]byte(`{"headRefName": "fix-login", "title": "Fix login",
		"closingIssuesReferences": {"nodes": [{"number": 8, "repository": {"nameWithOwner": "other/repo"}}, {"number": 9, "repository": {"nameWithOwner": "wiggin77/taskboard"}}]}}`), &n); err != nil {
		t.Fatal(err)
	}
	if got := n.key(cfg); got != "TB-9" {
		t.Errorf("key = %q, want TB-9 from the first closed issue in a repo with issue_key", got)
	}
	n.Title = "MM-5 Fix login"
	if got := n.key(cfg); got != "MM-5" {
		t.Errorf("key = %q, want the title's key before a closed issue", got)
	}
	var l PRLink
	n.Title = "Fix login"
	l.setKey(cfg, n)
	if l.Key != "TB-9" || l.Tracker != trackerIssue || l.TicketURL != "https://github.com/wiggin77/taskboard/issues/9" {
		t.Errorf("link = %+v", l)
	}
}

func TestIssueTasks(t *testing.T) {
	cfg := issueConfig(t)
	now := time.Now()
	s := sources{
		issues:   map[string]Ticket{"MM-1": {Key: "MM-1", Summary: "Jira", Status: "Open"}},
		resolved: map[string]bool{},
		prs: []PR{
			{Key: "TB-1", Number: 10, State: "MERGED", UpdatedAt: now, MergedAt: now},
			{Key: "TB-2", Number: 11, State: "OPEN", UpdatedAt: now},
		},
		worktrees: []Worktree{{Key: "TB-2", Repo: "wiggin77/taskboard", Path: "/w/taskboard-TB-2"}},
		plans:     []Plan{{Key: "TB-2", ModTime: now}, {Key: "TB-3", ModTime: now}},
		sessions:  []Session{{Key: "TB-3", Target: "taskboard:1"}},
	}
	listed := map[string]Ticket{
		"TB-1": {Key: "TB-1", Summary: "Open issue", Status: "Open", Updated: now},
		"TB-2": {Key: "TB-2", Summary: "Issue in review", Status: "Open", Updated: now},
	}
	viewed := map[string]Ticket{"TB-3": {Key: "TB-3", Summary: "Closed issue", Status: "Closed", Done: true, Updated: now}}
	s.issues = union(s.issues, viewed, listed)
	tasks := buildTasks(cfg, s, now)
	byKey := map[string]Task{}
	for _, task := range tasks {
		byKey[task.Key] = task
	}
	if task := byKey["TB-1"]; task.Stage != StageMergedTicketOpen || task.StageLabel() != "Merged, close issue" || task.Tracker != trackerIssue {
		t.Errorf("TB-1 = %s (%s), want merged with the issue still open", task.StageLabel(), task.Tracker)
	}
	if task := byKey["TB-2"]; task.Stage != StageInReview || task.Worktree == nil || task.Plan == nil || task.TicketURL != "https://github.com/wiggin77/taskboard/issues/2" {
		t.Errorf("TB-2 = %+v, want its PR, worktree and plan joined", task)
	}
	if task := byKey["TB-3"]; task.Stage != StageCleanup || task.Plan == nil {
		t.Errorf("TB-3 = %s, want a closed issue with a window to clean up", task.StageLabel())
	}
	if task := byKey["MM-1"]; task.Tracker != trackerJira || task.StageLabel() != "Not started" {
		t.Errorf("MM-1 = %+v", task)
	}
	jira := Task{Tracker: trackerJira, Stage: StageMergedTicketOpen}
	if got := jira.StageLabel(); got != "Merged, update Jira" {
		t.Errorf("Jira label %q", got)
	}
}

func TestViewGitHubIssues(t *testing.T) {
	cfg := issueConfig(t)
	var gotQuery string
	post := func(_ context.Context, query string, vars map[string]string) ([]byte, error) {
		gotQuery = query
		return []byte(`{"data": {"i0": {"issue": {"number": 5, "title": "Old work", "state": "CLOSED", "stateReason": "COMPLETED",
			"repository": {"nameWithOwner": "wiggin77/taskboard"}}}, "i1": {"issue": null}}, "errors": [{"type": "NOT_FOUND", "message": "Could not resolve to an Issue"}]}`), fmt.Errorf("gh: exit status 1")
	}
	v, err := viewGitHub(context.Background(), post, cfg, nil, []string{"TB-5", "TB-6", "TB-7"})
	if err != nil {
		t.Errorf("err = %v, want none for an issue GitHub can't find, since it shows as not found", err)
	}
	if !strings.Contains(gotQuery, "issue(number: 6) { ...issue }") || !strings.Contains(gotQuery, "fragment issue on Issue") || strings.Contains(gotQuery, "linkPR") {
		t.Errorf("query:\n%s", gotQuery)
	}
	if is := v.tickets["TB-5"]; len(v.tickets) != 1 || !is.Done || is.Key != "TB-5" || is.Summary != "Old work" {
		t.Errorf("tickets = %+v", v.tickets)
	}
	if len(v.missing) != 1 || !v.missing["TB-6"] {
		t.Errorf("missing = %v, want the issue GitHub couldn't resolve, not the unanswered TB-7", v.missing)
	}
}

func TestIsNotFound(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{errors.New("acli: exit status 1: Issue does not exist or you do not have permission to see it."), true},
		{errors.New("acli: exit status 1: 404 Not Found"), true},
		{errors.New("acli: exit status 1: request failed with status 404"), true},
		{errors.New("acli: exit status 1: work item not found"), true},
		{errors.New("acli: exit status 1: timed out fetching MM-4040"), false},
		{errors.New("acli: exit status 1: permission denied for MM-404"), false},
		{errors.New("acli: exit status 1: X404-1 is locked"), false},
		{errors.New("acli: exit status 1: 500 Internal Server Error"), false},
		{fmt.Errorf("acli: %w", &exec.Error{Name: "acli", Err: exec.ErrNotFound}), false},
	} {
		if got := isNotFound(c.err); got != c.want {
			t.Errorf("isNotFound(%q) = %v, want %v", c.err, got, c.want)
		}
	}

	fakeCommands(t, func(c cmdCall) ([]byte, error) {
		switch c.Args[3] {
		case "MM-1":
			return nil, errors.New("acli: exit status 1: Issue does not exist or you do not have permission to see it.")
		case "MM-4040":
			return nil, errors.New("acli: exit status 1: timed out fetching MM-4040")
		}
		return []byte(`{"key":"MM-2","fields":{"summary":"Two","status":{"name":"Open"}}}`), nil
	})
	if _, ok, err := jiraGet(t.Context(), "MM-1"); ok || err != nil {
		t.Errorf("missing issue: ok %v, err %v; want not found and no error", ok, err)
	}
	if _, ok, err := jiraGet(t.Context(), "MM-4040"); ok || err == nil {
		t.Errorf("timeout quoting a key with 404 in it: ok %v, err %v; want an error, not a missing issue", ok, err)
	}
	if is, ok, err := jiraGet(t.Context(), "MM-2"); !ok || err != nil || is.Summary != "Two" {
		t.Errorf("found issue: %+v, %v, %v", is, ok, err)
	}
}

type fakeIssue struct {
	Key, Summary, Parent, Assignee string
	Done, Epic                     bool
	Updated                        time.Time
}

// fakeJira answers acli like Jira would, gh with empty searches and tmux with windows named in windows.
// fail names a search ("listed", "resolved", "changes", "children", "keys") or an issue key whose view fails.
type fakeJira struct {
	cfg      *Config
	issues   map[string]fakeIssue
	listed   []string
	resolved []string
	changed  []string
	fail     map[string]bool
	windows  []string
}

func (j *fakeJira) issueJSON(is fakeIssue, view bool) map[string]any {
	status := map[string]any{"name": "Open", "statusCategory": map[string]any{"key": "new"}}
	if is.Done {
		status = map[string]any{"name": "Done", "statusCategory": map[string]any{"key": "done"}}
	}
	level := 0
	if is.Epic {
		level = jiraEpicLevel
	}
	f := map[string]any{"summary": is.Summary, "status": status, "issuetype": map[string]any{"name": "Story", "hierarchyLevel": level}}
	if is.Assignee != "" {
		f["assignee"] = map[string]any{"displayName": is.Assignee}
	}
	// acli search can't return updated or parent, so only a view has them.
	if view {
		f["updated"] = is.Updated.Format(jiraTimeLayout)
		if is.Parent != "" {
			f["parent"] = map[string]any{"key": is.Parent, "fields": map[string]any{
				"summary": j.issues[is.Parent].Summary, "issuetype": map[string]any{"name": "Epic", "hierarchyLevel": jiraEpicLevel}}}
		}
	}
	return map[string]any{"key": is.Key, "fields": f}
}

func (j *fakeJira) handle(c cmdCall) ([]byte, error) {
	switch {
	case c.Name == "gh":
		var b strings.Builder
		b.WriteString(`{"data": {"viewer": {"login": "me"}, "rateLimit": {"limit": 5000, "remaining": 5000, "resetAt": "2030-01-01T00:00:00Z"}`)
		for i := range 30 {
			fmt.Fprintf(&b, `, "s%d": {"pageInfo": {"hasNextPage": false}, "nodes": []}`, i)
		}
		b.WriteString("}}")
		return []byte(b.String()), nil
	case c.Name == "tmux" && c.Args[0] == "list-windows":
		var b strings.Builder
		for i, w := range j.windows {
			fmt.Fprintf(&b, "work:%d\t%s\t@%d\t\t\n", i, w, i)
		}
		return []byte(b.String()), nil
	case c.Name == "tmux":
		return nil, errors.New("tmux: exit status 1: no server running")
	case c.Name == "acli" && c.Args[2] == "view":
		key := c.Args[3]
		if j.fail[key] {
			return nil, fmt.Errorf("acli: exit status 1: timed out fetching %s", key)
		}
		is, ok := j.issues[key]
		if !ok {
			return nil, errors.New("acli: exit status 1: Issue does not exist or you do not have permission to see it.")
		}
		return json.Marshal(j.issueJSON(is, true))
	case c.Name == "acli" && c.Args[2] == "search":
		jql := c.Args[slices.Index(c.Args, "--jql")+1]
		var kind string
		var keys []string
		switch {
		case jql == j.cfg.jql():
			kind, keys = "listed", j.listed
		case jql == j.cfg.doneJQL():
			kind, keys = "resolved", j.resolved
		case strings.HasPrefix(jql, "parent = "):
			kind = "children"
			epic := strings.Fields(jql)[2]
			for _, k := range slices.Sorted(maps.Keys(j.issues)) {
				if j.issues[k].Parent == epic {
					keys = append(keys, k)
				}
			}
		case strings.Contains(jql, "updated >= -"):
			kind, keys = "changes", j.changed
		case strings.HasPrefix(jql, "key in ("):
			kind = "keys"
			keys = strings.Split(strings.TrimSuffix(strings.TrimPrefix(jql, "key in ("), ")"), ",")
		default:
			return nil, fmt.Errorf("unexpected JQL %q", jql)
		}
		if j.fail[kind] {
			return nil, fmt.Errorf("acli: exit status 1: %s search failed", kind)
		}
		out := []map[string]any{}
		for _, k := range keys {
			if is, ok := j.issues[k]; ok {
				out = append(out, j.issueJSON(is, false))
			}
		}
		return json.Marshal(out)
	}
	return nil, fmt.Errorf("unexpected command %s", c)
}

func snapTask(t *testing.T, b *Board, key string) Task {
	t.Helper()
	for _, task := range b.Snapshot().Tasks {
		if task.Key == key {
			return task
		}
	}
	t.Fatalf("%s is not on the board", key)
	return Task{}
}

func epicKeys(b *Board, epic string) []string {
	var keys []string
	for _, g := range b.Snapshot().Epics {
		if g.Task.Key == epic {
			for _, c := range g.Children {
				keys = append(keys, c.Key)
			}
		}
	}
	return keys
}

func hasErrorPrefix(errs []string, prefix string) bool {
	return slices.ContainsFunc(errs, func(e string) bool { return strings.HasPrefix(e, prefix) })
}

func TestRefreshJira(t *testing.T) {
	cfg := testConfig(t)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	j := &fakeJira{cfg: cfg, fail: map[string]bool{}, issues: map[string]fakeIssue{
		"MM-1":  {Key: "MM-1", Summary: "Story one", Parent: "MM-10", Updated: t0},
		"MM-10": {Key: "MM-10", Summary: "Big epic", Epic: true, Updated: t0},
		"MM-11": {Key: "MM-11", Summary: "Their story", Parent: "MM-10", Assignee: "Jack", Updated: t0},
		"MM-2":  {Key: "MM-2", Summary: "Shipped", Done: true, Updated: t0},
	}, listed: []string{"MM-1", "MM-10"}, resolved: []string{"MM-2"}}
	f := fakeCommands(t, j.handle)
	b := NewBoard(cfg)
	refresh := func() Snapshot {
		t.Helper()
		f.reset()
		b.refresh(t.Context())
		return b.Snapshot()
	}
	views := func() []string { return f.ranMatching("acli jira workitem view") }
	searched := func(jqlPrefix string) int {
		return len(f.ranMatching("acli jira workitem search --jql " + jqlPrefix))
	}

	snap := refresh()
	if len(snap.Errors) > 0 {
		t.Fatalf("first refresh errors: %q", snap.Errors)
	}
	if got := views(); len(got) != 3 {
		t.Errorf("first refresh viewed %q, want each listed issue once for its updated date and parent", got)
	}
	if task := snapTask(t, b, "MM-1"); !task.Updated.Equal(t0) || task.Parent != "MM-10" {
		t.Errorf("MM-1 updated %v, parent %q; want both from its view", task.Updated, task.Parent)
	}
	if task := snapTask(t, b, "MM-2"); !task.TicketDone {
		t.Errorf("resolved MM-2 = %+v, want done", task)
	}
	if got := epicKeys(b, "MM-10"); !slices.Equal(got, []string{"MM-1", "MM-11"}) {
		t.Errorf("MM-10 children %q, want MM-1 and MM-11", got)
	}

	snap = refresh()
	if got := views(); len(got) != 0 || len(snap.Errors) > 0 {
		t.Errorf("unchanged refresh viewed %q, errors %q; want no views", got, snap.Errors)
	}
	if searched("(key in (") != 1 || searched("parent = ") != 0 {
		t.Errorf("unchanged refresh ran %q; want one search for changes and no epic search", f.ranMatching("acli"))
	}
	if task := snapTask(t, b, "MM-1"); !task.Updated.Equal(t0) || task.Parent != "MM-10" {
		t.Errorf("MM-1 updated %v, parent %q; want the cached details", task.Updated, task.Parent)
	}

	moved := j.issues["MM-11"]
	moved.Parent, moved.Updated = "", t0.Add(time.Hour)
	j.issues["MM-11"], j.changed = moved, []string{"MM-11"}
	refresh()
	if got := views(); !slices.Equal(got, []string{"acli jira workitem view MM-11 --fields summary,status,updated,issuetype,parent,assignee,priority --json"}) {
		t.Errorf("after MM-11 changed, viewed %q", got)
	}
	if got := epicKeys(b, "MM-10"); !slices.Equal(got, []string{"MM-1"}) {
		t.Errorf("MM-10 children %q after MM-11 left the epic, want only MM-1", got)
	}

	j.changed, j.fail["listed"] = nil, true
	snap = refresh()
	if !hasErrorPrefix(snap.Errors, "Jira search: ") || !slices.ContainsFunc(snap.AsOf, func(s string) bool { return strings.HasPrefix(s, "Jira as of ") }) {
		t.Errorf("failed search: errors %q, as of %q", snap.Errors, snap.AsOf)
	}
	if task := snapTask(t, b, "MM-1"); task.Summary != "Story one" || task.Parent != "MM-10" {
		t.Errorf("failed search: MM-1 = %+v, want the last issues kept", task)
	}
	if got := epicKeys(b, "MM-10"); !slices.Equal(got, []string{"MM-1"}) || len(views()) != 0 {
		t.Errorf("failed search: MM-10 children %q, views %q; want the last children and no views", got, views())
	}

	j.fail["listed"], j.fail["MM-1"], j.changed = false, true, []string{"MM-1"}
	before := b.updatedCheck
	snap = refresh()
	if !hasErrorPrefix(snap.Errors, "Jira MM-1: ") || !b.retryViews["MM-1"] {
		t.Errorf("failed view: errors %q, retry %v", snap.Errors, b.retryViews)
	}
	if !b.updatedCheck.After(before) {
		t.Error("a failed view held back the time of the last check")
	}
	if task := snapTask(t, b, "MM-1"); task.Parent != "MM-10" {
		t.Errorf("failed view: MM-1 = %+v, want its cached details", task)
	}

	j.fail["MM-1"], j.changed = false, nil
	refresh()
	if got := views(); len(got) != 1 || !strings.HasPrefix(got[0], "acli jira workitem view MM-1 ") || len(b.retryViews) != 0 {
		t.Errorf("retry: viewed %q, retry %v; want MM-1 viewed again and nothing left to retry", got, b.retryViews)
	}

	j.fail["changes"] = true
	before = b.updatedCheck
	snap = refresh()
	if !hasErrorPrefix(snap.Errors, "Jira changes: ") || !b.updatedCheck.Equal(before) {
		t.Errorf("failed change search: errors %q, last check moved %v", snap.Errors, !b.updatedCheck.Equal(before))
	}
	j.fail["changes"] = false

	j.issues["MM-20"] = fakeIssue{Key: "MM-20", Summary: "Second epic", Epic: true, Updated: t0}
	j.issues["MM-21"] = fakeIssue{Key: "MM-21", Summary: "Child", Parent: "MM-20", Updated: t0}
	j.listed = append(j.listed, "MM-20")
	j.fail["children"] = true
	snap = refresh()
	if !hasErrorPrefix(snap.Errors, "Jira children of MM-20: ") || !b.retryEpics["MM-20"] {
		t.Errorf("failed epic search: errors %q, retry %v", snap.Errors, b.retryEpics)
	}
	j.fail["children"] = false
	refresh()
	if searched("parent = MM-20 ") != 1 || len(b.retryEpics) != 0 || !slices.Equal(epicKeys(b, "MM-20"), []string{"MM-21"}) {
		t.Errorf("epic retry: ran %q, retry %v, children %q", f.ranMatching("acli jira workitem search"), b.retryEpics, epicKeys(b, "MM-20"))
	}

	epic := j.issues["MM-10"]
	epic.Done = true
	j.issues["MM-10"] = epic
	j.listed, j.resolved = []string{"MM-1", "MM-20"}, []string{"MM-2", "MM-10"}
	refresh()
	if _, cached := b.children["MM-10"]; cached || epicKeys(b, "MM-10") != nil {
		t.Errorf("closed epic MM-10 still has children: cache %v, board %q", b.children["MM-10"], epicKeys(b, "MM-10"))
	}

	b.fullCheck = time.Now().Add(-2 * fullCheckEvery)
	refresh()
	if searched("parent = MM-20 ") != 1 || time.Since(b.fullCheck) > time.Minute {
		t.Errorf("full check ran %q; want the open epic's children searched again", f.ranMatching("acli jira workitem search"))
	}
}

func TestRefreshUnknownKeys(t *testing.T) {
	cfg := testConfig(t)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	j := &fakeJira{cfg: cfg, fail: map[string]bool{"MM-4040": true}, issues: map[string]fakeIssue{
		"MM-50":   {Key: "MM-50", Summary: "Someone else's", Updated: t0},
		"MM-51":   {Key: "MM-51", Summary: "Finished", Done: true, Updated: t0},
		"MM-4040": {Key: "MM-4040", Summary: "Flaky", Updated: t0},
	}, windows: []string{"MM-50", "MM-51", "MM-52", "MM-4040"}}
	f := fakeCommands(t, j.handle)
	b := NewBoard(cfg)
	refresh := func() Snapshot {
		t.Helper()
		f.reset()
		b.refresh(t.Context())
		return b.Snapshot()
	}
	viewed := func() []string {
		var keys []string
		for _, c := range f.ranMatching("acli jira workitem view") {
			keys = append(keys, strings.Fields(c)[4])
		}
		slices.Sort(keys)
		return keys
	}

	snap := refresh()
	if got := viewed(); !slices.Equal(got, []string{"MM-4040", "MM-50", "MM-51", "MM-52"}) {
		t.Errorf("viewed %q, want every key the JQL didn't return", got)
	}
	if task := snapTask(t, b, "MM-52"); !task.TicketMissing || !b.missingIssues["MM-52"] {
		t.Errorf("deleted MM-52 = %+v, want missing and cached", task)
	}
	if task := snapTask(t, b, "MM-51"); !task.TicketDone || b.doneIssues["MM-51"].Key == "" {
		t.Errorf("done MM-51 = %+v, want done and cached", task)
	}
	if task := snapTask(t, b, "MM-50"); task.Summary != "Someone else's" || b.unlistedOpen["MM-50"].Key == "" {
		t.Errorf("open MM-50 = %+v, want its summary and kept as unlisted", task)
	}
	if task := snapTask(t, b, "MM-4040"); task.TicketMissing || b.missingIssues["MM-4040"] || !hasErrorPrefix(snap.Errors, "Jira MM-4040: ") {
		t.Errorf("MM-4040 timed out: %+v, cached missing %v, errors %q; want an error, not a missing ticket", task, b.missingIssues["MM-4040"], snap.Errors)
	}

	j.fail["MM-4040"] = false
	refresh()
	if got := viewed(); !slices.Equal(got, []string{"MM-4040"}) {
		t.Errorf("second refresh viewed %q, want only the key whose view failed", got)
	}
	if changes := f.ranMatching("acli jira workitem search --jql (key in (MM-50)"); len(changes) != 1 {
		t.Errorf("searches %q, want MM-50 watched for changes", f.ranMatching("acli jira workitem search"))
	}

	delete(j.issues, "MM-50")
	b.fullCheck = time.Now().Add(-2 * fullCheckEvery)
	refresh()
	if got := f.ranMatching("acli jira workitem search --jql key in ("); len(got) != 1 || !strings.Contains(got[0], "MM-50") || !strings.Contains(got[0], "MM-4040") {
		t.Errorf("full check searches %q, want the unlisted open keys searched", f.ranMatching("acli jira workitem search"))
	}
	if task := snapTask(t, b, "MM-50"); !task.TicketMissing || !b.missingIssues["MM-50"] {
		t.Errorf("MM-50 deleted since: %+v, want missing", task)
	}
}

func TestComposeRescansAfterAction(t *testing.T) {
	cfg := testConfig(t)
	fakeCommands(t, (&fakeJira{cfg: cfg, windows: []string{"MM-1"}}).handle)
	b := NewBoard(cfg)
	r := &fetched{cfg: cfg, issues: map[string]Ticket{"MM-1": {Key: "MM-1", Summary: "One"}}}
	gen := b.localGen.Load()
	b.compose(t.Context(), r, &localState{}, gen)
	if task := snapTask(t, b, "MM-1"); task.Session != nil {
		t.Fatalf("compose with fresh local state: %+v, want the state it was given", task)
	}
	b.localGen.Add(1)
	b.compose(t.Context(), r, &localState{}, gen)
	if task := snapTask(t, b, "MM-1"); task.Session == nil || task.Session.Target != "work:0" {
		t.Errorf("compose after an action: %+v, want local state read again", task)
	}

	b.snap = Snapshot{}
	b.LocalChanged(t.Context())
	if task := snapTask(t, b, "MM-1"); task.Session == nil || len(b.wake) != 1 {
		t.Errorf("LocalChanged: %+v, wake %d; want the stored data republished and a refresh requested", task, len(b.wake))
	}
}

func TestActionRoutesNeedHeaderAndAccess(t *testing.T) {
	routes := map[string]struct {
		path   string
		native bool
	}{
		"/approve/{key}":         {"/approve/MM-1", false},
		"/backlog/{key}":         {"/backlog/MM-1", false},
		"/attach/{key}":          {"/attach/MM-1", true},
		"/start/{key}":           {"/start/MM-1", false},
		"/stop/{key}":            {"/stop/MM-1", false},
		"/cleanup/{key}":         {"/cleanup/MM-1", false},
		"/review/attach/{name}":  {"/review/attach/mattermost-pr1", true},
		"/review/start/{name}":   {"/review/start/mattermost-pr1", false},
		"/review/stop/{name}":    {"/review/stop/mattermost-pr1", false},
		"/review/cleanup/{name}": {"/review/cleanup/mattermost-pr1", false},
		"/repo/attach/{name}":    {"/repo/attach/local-x", true},
		"/repo/start/{repo...}":  {"/repo/start/o/local", false},
		"/repo/stop/{name}":      {"/repo/stop/local-x", false},
		"/refresh":               {"/refresh", false},
		"/highlight":             {"/highlight", false},
		"/settings":              {"/settings", false},
		"/repos/add":             {"/repos/add", false},
		"/repos/clone":           {"/repos/clone", false},
		"/certs":                 {"/certs", false},
		"/certs/revoke":          {"/certs/revoke", false},
		"/devices":               {"/devices", false},
		"/devices/{code}/cancel": {"/devices/ABCD1234/cancel", false},
		"/jira/create":           {"/jira/create", false},
	}
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	var registered []string
	for _, m := range regexp.MustCompile(`HandleFunc\("POST (/[^"]*)"`).FindAllSubmatch(src, -1) {
		registered = append(registered, string(m[1]))
	}
	if want := slices.Sorted(maps.Keys(routes)); !slices.Equal(slices.Sorted(slices.Values(registered)), want) {
		t.Fatalf("POST routes in server.go %q, want %q; add new routes to this test", slices.Sorted(slices.Values(registered)), want)
	}

	cfg := testConfig(t)
	cfg.Repos = []RepoConfig{{Name: "o/local", Path: t.TempDir()}}
	cfg.AttachCommand = []string{"term"}
	board := NewBoard(cfg)
	board.snap = Snapshot{
		Tasks:   []Task{{Key: "MM-1", Stage: StageCleanup, Session: &Session{Key: "MM-1", Name: "MM-1", Target: "work:1"}, Plan: &Plan{Key: "MM-1"}}},
		Reviews: []PRLink{{Repo: "o/local", Number: 1, ReviewName: "mattermost-pr1", Review: &Review{Session: &Session{Target: "work:2"}}}},
		Repos:   []RepoRow{{Name: "o/local", Windows: []Session{{Name: "local-x", Repo: "o/local", Target: "work:3"}}}},
	}
	h := newServer(board, filepath.Join(t.TempDir(), "taskboard.json"))
	cert := &x509.Certificate{SerialNumber: big.NewInt(7)}
	post := func(path string, who access, header bool) int {
		req := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		req.Host = "localhost"
		req.RemoteAddr = "192.0.2.1:1234"
		switch who {
		case local:
			req.RemoteAddr = "127.0.0.1:1234"
		case remote:
			req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}, PeerCertificates: []*x509.Certificate{cert}}
		}
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for pattern, r := range routes {
		if code := post(r.path, local, false); code != http.StatusForbidden {
			t.Errorf("POST %s without X-Taskboard: %d, want 403", pattern, code)
		}
		if pattern == "/refresh" {
			continue
		}
		if code := post(r.path, viewer, true); code != http.StatusForbidden {
			t.Errorf("POST %s from a viewer: %d, want 403", pattern, code)
		}
		if code := post(r.path, remote, true); r.native && code != http.StatusForbidden {
			t.Errorf("POST %s from a remote device: %d, want 403 since it runs a command on this machine", pattern, code)
		}
	}
	if code := post("/highlight", remote, true); code == http.StatusForbidden {
		t.Error("a remote device was refused an action it may take")
	}
}

func TestNativeAttach(t *testing.T) {
	cfg := testConfig(t)
	cfg.AttachCommand = []string{"kitty", "tmux", "attach", "-t", "{target}"}
	board := NewBoard(cfg)
	board.snap.Tasks = []Task{{Key: "MM-1", Session: &Session{Key: "MM-1", Name: "MM-1", Target: "work:3"}}, {Key: "MM-2"}}
	h := newServer(board, "")
	failHook := false
	f := fakeCommands(t, func(c cmdCall) ([]byte, error) {
		if failHook && c.Args[0] == "set-hook" {
			return nil, errors.New("tmux: exit status 1")
		}
		return nil, nil
	})
	var started *exec.Cmd
	startErr := error(nil)
	prev := startCommand
	startCommand = func(cmd *exec.Cmd) error {
		started = cmd
		return startErr
	}
	t.Cleanup(func() { startCommand = prev })
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	post := func(path string) int {
		req := httptest.NewRequest("POST", path, nil)
		req.Host = "localhost"
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Taskboard", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := post("/attach/MM-2"); code != http.StatusNotFound || started != nil {
		t.Errorf("attach without a session: %d, want 404 and nothing started", code)
	}
	if code := post("/attach/MM-1"); code != http.StatusNoContent || started == nil {
		t.Fatalf("attach: %d, started %v", code, started)
	}
	ran := f.ran()
	linked := strings.Fields(ran[0])[6]
	if !strings.HasPrefix(ran[0], "tmux new-session -d -t =work -s tb-") || ran[len(ran)-1] != "tmux select-window -t "+linked+":3" {
		t.Errorf("tmux calls %q, want a linked session on work showing window 3", ran)
	}
	if !slices.Equal(started.Args, []string{"kitty", "tmux", "attach", "-t", linked}) {
		t.Errorf("attach command %q, want {target} replaced by the linked session %s", started.Args, linked)
	}
	if slices.ContainsFunc(started.Env, func(kv string) bool { return strings.HasPrefix(kv, "TMUX=") }) {
		t.Error("the attach command inherited TMUX, so tmux would refuse to nest")
	}

	f.reset()
	startErr = errors.New("kitty: not found")
	if code := post("/attach/MM-1"); code != http.StatusInternalServerError || len(f.ranMatching("tmux kill-session -t =tb-")) != 1 {
		t.Errorf("failed attach command: %d, ran %q; want 500 and the linked session closed", code, f.ran())
	}
	f.reset()
	startErr, failHook = nil, true
	if code := post("/attach/MM-1"); code != http.StatusInternalServerError || len(f.ranMatching("tmux kill-session -t =tb-")) != 1 {
		t.Errorf("failed tmux setup: %d, ran %q; want 500 and the linked session closed", code, f.ran())
	}
}

func TestCancelDevice(t *testing.T) {
	s := &server{board: NewBoard(testConfig(t))}
	now := time.Now()
	code := normalizePairCode("ABCD1234")
	s.pairings.add(&pairing{code: code, expires: now.Add(time.Hour)}, now)
	cancel := func(header bool) int {
		req := httptest.NewRequest("POST", "/devices/"+code+"/cancel", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.SetPathValue("code", code)
		if header {
			req.Header.Set("X-Taskboard", "1")
		}
		rec := httptest.NewRecorder()
		s.cancelDevice(rec, req)
		return rec.Code
	}
	if got := cancel(false); got != http.StatusForbidden {
		t.Errorf("cancel without X-Taskboard: %d, want 403", got)
	}
	if _, ok := s.pairings.status(code, now); !ok {
		t.Fatal("a refused cancel dropped the pairing code")
	}
	if got := cancel(true); got != http.StatusNoContent {
		t.Errorf("cancel: %d, want 204", got)
	}
	if _, ok := s.pairings.status(code, now); ok {
		t.Error("the pairing code still works after cancelling it")
	}
}

type fakeWorktree struct {
	path, branch string
	prunable     bool
}

// fakeLocal answers git, gh and tmux for one repo. New windows open as taskboard:4, and fail makes any
// command starting with one of its prefixes exit non-zero.
type fakeLocal struct {
	mu        sync.Mutex
	worktrees []fakeWorktree
	branches  []string
	windows   []string
	status    map[string]string
	unpushed  map[string]string
	head      map[string]string
	noTmux    bool
	fail      []string
}

// update changes the fake while a server goroutine may be running commands.
func (l *fakeLocal) update(change func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	change()
}

func (l *fakeLocal) handle(c cmdCall) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := c.String()
	for _, p := range l.fail {
		if strings.HasPrefix(s, p) {
			return nil, fmt.Errorf("%s: exit status 1: %s failed", c.Name, p)
		}
	}
	switch {
	case strings.HasPrefix(s, "git worktree list"):
		var b strings.Builder
		for _, wt := range l.worktrees {
			fmt.Fprintf(&b, "worktree %s\nHEAD abc\n", wt.path)
			if wt.branch != "" {
				fmt.Fprintf(&b, "branch refs/heads/%s\n", wt.branch)
			} else {
				b.WriteString("detached\n")
			}
			if wt.prunable {
				b.WriteString("prunable gitdir file points to non-existent location\n")
			}
			b.WriteString("\n")
		}
		return []byte(b.String()), nil
	case strings.HasPrefix(s, "git for-each-ref"):
		return []byte(strings.Join(l.branches, "\n")), nil
	case strings.HasPrefix(s, "git symbolic-ref"):
		return []byte("origin/main\n"), nil
	case strings.HasPrefix(s, "git status"):
		return []byte(l.status[c.Dir]), nil
	case strings.HasPrefix(s, "git rev-parse"):
		if h, ok := l.head[c.Dir]; ok {
			return []byte(h + "\n"), nil
		}
		return []byte("0000000\n"), nil
	case strings.HasPrefix(s, "git log"):
		return []byte(l.unpushed[c.Dir]), nil
	case strings.HasPrefix(s, "tmux has-session"):
		if l.noTmux {
			return nil, errors.New("tmux: exit status 1: no server running")
		}
	case strings.HasPrefix(s, "tmux new-window"), strings.HasPrefix(s, "tmux new-session -d -s"):
		return []byte("taskboard:4\n"), nil
	case strings.HasPrefix(s, "tmux list-windows"):
		var b strings.Builder
		for i, w := range l.windows {
			name, repo, _ := strings.Cut(w, "/")
			fmt.Fprintf(&b, "taskboard:%d\t%s\t@%d\t\t%s\n", i+1, name, i+1, repo)
		}
		return []byte(b.String()), nil
	case strings.HasPrefix(s, "tmux list-sessions"):
		return nil, errors.New("tmux: exit status 1: no server running")
	}
	return nil, nil
}

func localConfig(t *testing.T) (*Config, RepoConfig) {
	t.Helper()
	cfg := testConfig(t)
	dir := filepath.Join(t.TempDir(), "mattermost")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Repos = []RepoConfig{{Name: "mattermost/mattermost", Path: dir}}
	cfg.AgentCommand, cfg.AgentResume = "agent {key}", "agent --resume"
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	return cfg, cfg.Repos[0]
}

func expand(cmds []string, vars map[string]string) []string {
	out := make([]string, len(cmds))
	for i, c := range cmds {
		for k, v := range vars {
			c = strings.ReplaceAll(c, "{"+k+"}", v)
		}
		out[i] = c
	}
	return out
}

const newWindowFormat = " -P -F #{session_name}:#{window_index}"

func TestStartSessionCommands(t *testing.T) {
	window := func(name, cmd string) []string {
		return []string{
			"tmux has-session -t =taskboard",
			"tmux new-window -d -t =taskboard: -n " + name + " -c {path}" + newWindowFormat,
			"tmux send-keys -t taskboard:4 -l " + cmd,
			"tmux send-keys -t taskboard:4 Enter",
		}
	}
	for _, c := range []struct {
		name    string
		task    Task
		plan    StartPlan
		setup   func(*Config, *fakeLocal, string)
		want    []string
		wantErr string
	}{
		{name: "new branch", plan: StartPlan{Mode: StartNew, Branch: "MM-1-fix"}, want: append([]string{
			"git check-ref-format --branch MM-1-fix",
			"git symbolic-ref --short refs/remotes/origin/HEAD",
			"git fetch origin main",
			"git worktree add --no-track -b MM-1-fix {path} origin/main",
		}, window("MM-1", "agent MM-1")...)},
		{name: "new branch from a configured base", plan: StartPlan{Mode: StartNew, Branch: "MM-1-fix"},
			setup: func(cfg *Config, _ *fakeLocal, _ string) { cfg.Repos[0].BaseBranch = "upstream/develop" },
			want: append([]string{
				"git check-ref-format --branch MM-1-fix",
				"git fetch upstream develop",
				"git worktree add --no-track -b MM-1-fix {path} upstream/develop",
			}, window("MM-1", "agent MM-1")...)},
		{name: "invalid branch", plan: StartPlan{Mode: StartNew, Branch: "MM-1..x"},
			setup:   func(_ *Config, l *fakeLocal, _ string) { l.fail = []string{"git check-ref-format"} },
			want:    []string{"git check-ref-format --branch MM-1..x"},
			wantErr: "invalid branch name"},
		{name: "existing branch", plan: StartPlan{Mode: StartBranch, Branch: "MM-1-old"},
			want: append([]string{"git worktree add {path} MM-1-old"}, window("MM-1", "agent MM-1")...)},
		{name: "open PR", plan: StartPlan{Mode: StartPR, PR: 5},
			want: append([]string{"git worktree add --detach {path}", "gh pr checkout 5 --repo mattermost/mattermost"}, window("MM-1", "agent MM-1")...)},
		{name: "ticketless PR", task: Task{Key: "mattermost/mattermost#5", NoTicket: true, PRSession: "mattermost-pr5"}, plan: StartPlan{Mode: StartPR, PR: 5},
			want: append([]string{"git worktree add --detach {path}", "gh pr checkout 5 --repo mattermost/mattermost"}, window("mattermost-pr5", "agent ")...)},
		{name: "PR checkout fails", plan: StartPlan{Mode: StartPR, PR: 5},
			setup:   func(_ *Config, l *fakeLocal, _ string) { l.fail = []string{"gh pr checkout"} },
			want:    []string{"git worktree add --detach {path}", "gh pr checkout 5 --repo mattermost/mattermost", "git worktree remove --force {path}"},
			wantErr: "gh pr checkout failed"},
		{name: "restore a deleted worktree", plan: StartPlan{Mode: StartRestore, Branch: "MM-1-fix"},
			want: append([]string{"git worktree remove {path}", "git worktree add {path} MM-1-fix"}, window("MM-1", "agent --resume")...)},
		{name: "restore without a branch", plan: StartPlan{Mode: StartRestore}, wantErr: "had no branch to restore"},
		{name: "resume", plan: StartPlan{Mode: StartResume}, want: window("MM-1", "agent --resume")},
		{name: "no tmux server", plan: StartPlan{Mode: StartResume},
			setup: func(_ *Config, l *fakeLocal, _ string) { l.noTmux = true },
			want: []string{
				"tmux has-session -t =taskboard",
				"tmux new-session -d -s taskboard -n MM-1 -c {path}" + newWindowFormat,
				"tmux send-keys -t taskboard:4 -l agent --resume",
				"tmux send-keys -t taskboard:4 Enter",
			}},
		{name: "folder already there", plan: StartPlan{Mode: StartNew, Branch: "MM-1-fix"},
			setup:   func(_ *Config, _ *fakeLocal, path string) { os.MkdirAll(path, 0o755) },
			wantErr: "already exists"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, r := localConfig(t)
			l := &fakeLocal{}
			p := c.plan
			p.Repo, p.Path = r.Name, worktreePath(cfg, r, "MM-1")
			if c.setup != nil {
				c.setup(cfg, l, p.Path)
			}
			f := fakeCommands(t, l.handle)
			task := c.task
			if task.Key == "" {
				task.Key = "MM-1"
			}
			target, err := startSession(t.Context(), cfg, task, p)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("err = %v, want one mentioning %q", err, c.wantErr)
				}
			} else if err != nil || target != "taskboard:4" {
				t.Errorf("target %q, err %v", target, err)
			}
			if got, want := f.ran(), expand(c.want, map[string]string{"path": p.Path}); !slices.Equal(got, want) {
				t.Errorf("ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			for _, call := range f.calls {
				if call.Name == "git" && strings.HasPrefix(call.Args[0], "worktree") && call.Dir != r.Dir() {
					t.Errorf("%s ran in %s, want the repo's checkout", call, call.Dir)
				}
			}
		})
	}
}

func TestCleanupCommands(t *testing.T) {
	checks := []string{"git status --porcelain", "git rev-parse HEAD", "git log --format=%h %s HEAD --not --remotes"}
	for _, c := range []struct {
		name     string
		wt       Worktree
		pr       *PR
		status   string
		unpushed string
		head     string
		force    bool
		want     []string
		wantErr  error
		kept     string
	}{
		{name: "clean", wt: Worktree{Branch: "MM-1-fix"},
			want: append(slices.Clone(checks), "tmux kill-window -t taskboard:4", "git worktree remove {path}", "git branch -D MM-1-fix")},
		{name: "uncommitted changes", wt: Worktree{Branch: "MM-1-fix"}, status: " M a.go\n",
			want: checks, wantErr: errUnsafe},
		{name: "unpushed commits", wt: Worktree{Branch: "MM-1-fix"}, unpushed: "abc123 wip\n",
			want: checks, wantErr: errUnsafe},
		{name: "forced keeps a branch with unpushed commits", wt: Worktree{Branch: "MM-1-fix"}, unpushed: "abc123 wip\n", force: true,
			want: append(slices.Clone(checks), "tmux kill-window -t taskboard:4", "git worktree remove --force {path}"), kept: "MM-1-fix"},
		{name: "forced gives detached commits a branch", wt: Worktree{}, unpushed: "abc123 wip\n", force: true,
			want: append(slices.Clone(checks), "git branch {base} HEAD", "tmux kill-window -t taskboard:4", "git worktree remove --force {path}"), kept: "{base}"},
		{name: "merged PR's head counts as pushed", wt: Worktree{Branch: "MM-1-fix"}, unpushed: "abc123 wip\n", head: "abc123",
			pr:   &PR{State: "MERGED", HeadSHA: "abc123"},
			want: append(slices.Clone(checks), "tmux kill-window -t taskboard:4", "git worktree remove {path}", "git branch -D MM-1-fix")},
		{name: "deleted folder", wt: Worktree{Branch: "MM-1-fix", Missing: true},
			want: []string{"git rev-parse refs/heads/MM-1-fix", "git log --format=%h %s refs/heads/MM-1-fix --not --remotes",
				"tmux kill-window -t taskboard:4", "git worktree remove {path}", "git branch -D MM-1-fix"}},
		{name: "main checkout only stops the session", wt: Worktree{Branch: "MM-1-fix", Main: true},
			want: []string{"tmux kill-window -t taskboard:4"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, r := localConfig(t)
			wt := c.wt
			wt.Repo, wt.Path = r.Name, worktreePath(cfg, r, "MM-1")
			l := &fakeLocal{status: map[string]string{wt.Path: c.status}, unpushed: map[string]string{wt.Path: c.unpushed, r.Dir(): c.unpushed},
				head: map[string]string{wt.Path: c.head}}
			f := fakeCommands(t, l.handle)
			task := Task{Key: "MM-1", Worktree: &wt, Session: &Session{Target: "taskboard:4"}, PR: c.pr}
			rm, err := cleanup(t.Context(), cfg, task, c.force)
			if !errors.Is(err, c.wantErr) {
				t.Errorf("err = %v, want %v", err, c.wantErr)
			}
			vars := map[string]string{"path": wt.Path, "base": filepath.Base(wt.Path)}
			if got, want := f.ran(), expand(c.want, vars); !slices.Equal(got, want) {
				t.Errorf("ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if want := expand([]string{c.kept}, vars)[0]; rm.Kept != want {
				t.Errorf("kept %q, want %q", rm.Kept, want)
			}
		})
	}

	cfg, r := localConfig(t)
	f := fakeCommands(t, (&fakeLocal{}).handle)
	if _, _, err := removeWorktree(t.Context(), cfg, &Worktree{Repo: r.Name, Path: r.Dir(), Main: true}, nil, nil, true); err == nil || len(f.ran()) != 0 {
		t.Errorf("removing a main checkout: err %v, ran %q; want refused before any command", err, f.ran())
	}
}

func TestReviewCommands(t *testing.T) {
	cfg, r := localConfig(t)
	dir := worktreePath(cfg, r, "pr7")
	l := &fakeLocal{}
	f := fakeCommands(t, l.handle)
	link := PRLink{Repo: r.Name, Number: 7}
	target, err := startReview(t.Context(), cfg, link)
	want := []string{
		"git fetch origin +refs/pull/7/head:refs/remotes/origin/pr/7",
		"git worktree add --detach " + dir + " refs/remotes/origin/pr/7",
		"gh pr checkout 7 --repo mattermost/mattermost --branch review/7",
		"tmux has-session -t =taskboard",
		"tmux new-window -d -t =taskboard: -n mattermost-pr7 -c " + dir + newWindowFormat,
		"tmux send-keys -t taskboard:4 -l agent ",
		"tmux send-keys -t taskboard:4 Enter",
	}
	if err != nil || target != "taskboard:4" || !slices.Equal(f.ran(), want) {
		t.Errorf("start review: %q, %v, ran\n%s", target, err, strings.Join(f.ran(), "\n"))
	}

	f.reset()
	l.fail = []string{"gh pr checkout"}
	os.RemoveAll(dir)
	if _, err := startReview(t.Context(), cfg, link); err == nil || len(f.ranMatching("git worktree remove --force "+dir)) != 1 || len(f.ranMatching("tmux")) != 0 {
		t.Errorf("failed checkout: err %v, ran %q; want the worktree removed and no window", err, f.ran())
	}

	f.reset()
	l.fail = nil
	running := PRLink{Repo: r.Name, Number: 7, Review: &Review{Session: &Session{Target: "taskboard:2"}}}
	if target, err := startReview(t.Context(), cfg, running); target != "taskboard:2" || err != nil || len(f.ran()) != 0 {
		t.Errorf("review already running: %q, %v, ran %q; want its window and no commands", target, err, f.ran())
	}

	for _, c := range []struct {
		branch string
		want   []string
		kept   string
	}{
		{"review/7", []string{"git branch -D review/7"}, ""},
		{"my-fix", nil, "my-fix"},
	} {
		f.reset()
		wt := &Worktree{Repo: r.Name, Path: dir, Branch: c.branch}
		rm, err := cleanupReview(t.Context(), cfg, PRLink{Repo: r.Name, Number: 7, Review: &Review{Worktree: wt}}, false)
		want := slices.Concat([]string{"git fetch origin +refs/pull/7/head:refs/remotes/origin/pr/7",
			"git status --porcelain", "git rev-parse HEAD", "git log --format=%h %s HEAD --not --remotes",
			"git worktree remove " + dir}, c.want, []string{"git update-ref -d refs/remotes/origin/pr/7"})
		if err != nil || rm.Kept != c.kept || !slices.Equal(f.ran(), want) {
			t.Errorf("clean up review on %s: kept %q, err %v, ran\n%s", c.branch, rm.Kept, err, strings.Join(f.ran(), "\n"))
		}
	}
}

func TestRepoSessionCommands(t *testing.T) {
	cfg, r := localConfig(t)
	f := fakeCommands(t, (&fakeLocal{}).handle)
	p, window, err := repoSession(cfg, r, "spike")
	if err != nil {
		t.Fatal(err)
	}
	target, err := startRepoSession(t.Context(), cfg, p, window)
	want := []string{
		"git check-ref-format --branch spike",
		"git symbolic-ref --short refs/remotes/origin/HEAD",
		"git fetch origin main",
		"git worktree add --no-track -b spike " + p.Path + " origin/main",
		"tmux has-session -t =taskboard",
		"tmux new-window -d -t =taskboard: -n mattermost-spike -c " + p.Path + newWindowFormat,
		"tmux send-keys -t taskboard:4 -l agent ",
		"tmux send-keys -t taskboard:4 Enter",
		"tmux set-option -w -t taskboard:4 @taskboard_repo mattermost/mattermost",
	}
	if err != nil || target != "taskboard:4" || !slices.Equal(f.ran(), want) {
		t.Errorf("repo session: %q, %v, ran\n%s", target, err, strings.Join(f.ran(), "\n"))
	}
}

func TestSessionEndpoints(t *testing.T) {
	cfg, r := localConfig(t)
	cfg.AttachCommand = []string{"term", "{target}"}
	wtPath := worktreePath(cfg, r, "MM-2")
	l := &fakeLocal{worktrees: []fakeWorktree{{path: r.Dir(), branch: "master"}, {path: wtPath, branch: "MM-2-done"}},
		status: map[string]string{}, unpushed: map[string]string{}}
	f := fakeCommands(t, l.handle)
	var started []string
	prev := startCommand
	startCommand = func(cmd *exec.Cmd) error {
		started = cmd.Args
		return nil
	}
	t.Cleanup(func() { startCommand = prev })
	board := NewBoard(cfg)
	board.snap = Snapshot{
		Tasks: []Task{
			{Key: "MM-1", Summary: "Fix it", Stage: StageTicket},
			{Key: "MM-2", Summary: "Done", Stage: StageCleanup, Session: &Session{Key: "MM-2", Target: "taskboard:2"}},
			{Key: r.Name + "#8", NoTicket: true, PRSession: "mattermost-pr8", Summary: "docs", Stage: StageInReview,
				PR: &PR{Repo: r.Name, Number: 8, State: "OPEN", Branch: "docs"}},
		},
		Reviews: []PRLink{{Repo: r.Name, Number: 7, ReviewName: "mattermost-pr7", Role: RoleRequested}},
		Repos:   []RepoRow{{Name: r.Name, Checkout: "mattermost", Windows: []Session{{Name: "mattermost-spike", Repo: r.Name, Target: "taskboard:5"}}}},
	}
	h := newServer(board, "")
	post := func(path, form string) (int, map[string]any) {
		t.Helper()
		f.reset()
		req := httptest.NewRequest("POST", path, strings.NewReader(form))
		req.Host = "localhost"
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Taskboard", "1")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var body map[string]any
		json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}

	if code, body := post("/start/MM-1", ""); code != http.StatusConflict || body["mode"] != "new" || body["branch"] != "MM-1-fix-it" {
		t.Errorf("start without a branch: %d %v, want the new-branch plan to confirm", code, body)
	}
	if code, body := post("/start/MM-1", "branch=MM-1-fix-it&open=terminal"); code != http.StatusOK || body["target"] != "taskboard:4" || body["opened"] != true {
		t.Errorf("start: %d %v", code, body)
	}
	if len(f.ranMatching("git worktree add --no-track -b MM-1-fix-it")) != 1 || !slices.Equal(started[:1], []string{"term"}) {
		t.Errorf("start ran %q, opened %q; want a new worktree and the terminal opened", f.ran(), started)
	}
	if code, _ := post("/start/MM-1", "branch=other"); code != http.StatusBadRequest {
		t.Errorf("start on a branch without the key: %d, want 400", code)
	}
	l.windows = []string{"MM-1"}
	if code, body := post("/start/MM-1", ""); code != http.StatusOK || body["target"] != "taskboard:1" || len(f.ranMatching("git worktree add")) != 0 {
		t.Errorf("start with a live window the snapshot missed: %d %v, ran %q; want that window", code, body, f.ran())
	}

	l.windows = []string{"MM-2"}
	if code, _ := post("/stop/MM-2", ""); code != http.StatusNoContent || !slices.Equal(f.ranMatching("tmux kill-window"), []string{"tmux kill-window -t taskboard:1"}) {
		t.Errorf("stop: %d, ran %q; want the live window killed", code, f.ran())
	}
	l.windows = nil
	if code, _ := post("/stop/MM-2", ""); code != http.StatusNoContent || len(f.ranMatching("tmux kill-window")) != 0 {
		t.Errorf("stop after the window closed: %d, ran %q", code, f.ran())
	}

	l.status[wtPath] = " M a.go\n"
	if code, body := post("/cleanup/MM-2", ""); code != http.StatusConflict || body["uncommitted"] == nil || len(f.ranMatching("git worktree remove")) != 0 {
		t.Errorf("clean up with changes: %d %v, ran %q; want 409 listing them and nothing removed", code, body, f.ran())
	}
	if code, _ := post("/cleanup/MM-2", "force=1"); code != http.StatusOK || len(f.ranMatching("git worktree remove --force "+wtPath)) != 1 {
		t.Errorf("forced clean-up: %d, ran %q", code, f.ran())
	}

	pr8 := worktreePath(cfg, r, "pr8")
	if code, body := post("/start/mattermost-pr8", ""); code != http.StatusOK || body["target"] != "taskboard:4" ||
		len(f.ranMatching("git worktree add --detach "+pr8)) != 1 || len(f.ranMatching("tmux new-window -d -t =taskboard: -n mattermost-pr8 -c "+pr8)) != 1 {
		t.Errorf("ticketless PR start: %d %v, ran %q", code, body, f.ran())
	}
	if code, _ := post("/start/"+url.PathEscape(r.Name+"#8"), ""); code != http.StatusNotFound {
		t.Errorf("ticketless PR start by key: %d, want 404 since its routes use the session name", code)
	}
	board.snap.Tasks[2].Session = &Session{Name: "mattermost-pr8", Target: "taskboard:3"}
	l.windows = []string{"mattermost-pr8"}
	if code, _ := post("/stop/mattermost-pr8", ""); code != http.StatusNoContent || len(f.ranMatching("tmux kill-window -t taskboard:1")) != 1 {
		t.Errorf("ticketless PR stop: %d, ran %q", code, f.ran())
	}
	l.windows = nil

	if code, body := post("/review/start/mattermost-pr7", ""); code != http.StatusOK || body["target"] != "taskboard:4" {
		t.Errorf("review start: %d %v, ran %q", code, body, f.ran())
	}
	board.snap.Reviews[0].Review = &Review{Session: &Session{Target: "taskboard:3"}}
	l.windows = []string{"mattermost-pr7"}
	if code, _ := post("/review/stop/mattermost-pr7", ""); code != http.StatusNoContent || len(f.ranMatching("tmux kill-window -t taskboard:1")) != 1 {
		t.Errorf("review stop: %d, ran %q", code, f.ran())
	}
	l.windows = nil
	l.worktrees = append(l.worktrees, fakeWorktree{path: worktreePath(cfg, r, "pr7"), branch: "review/7"})
	if code, _ := post("/review/cleanup/mattermost-pr7", ""); code != http.StatusOK || len(f.ranMatching("git branch -D review/7")) != 1 {
		t.Errorf("review clean-up: %d, ran %q", code, f.ran())
	}

	if code, body := post("/repo/start/mattermost/mattermost", "name=spike2"); code != http.StatusOK || body["id"] != "mattermost-spike2" || body["target"] != "taskboard:4" {
		t.Errorf("repo start: %d %v, ran %q", code, body, f.ran())
	}
	l.windows = []string{"mattermost-spike/mattermost/mattermost"}
	if code, _ := post("/repo/stop/mattermost-spike", ""); code != http.StatusNoContent || len(f.ranMatching("tmux kill-window -t taskboard:1")) != 1 {
		t.Errorf("repo stop: %d, ran %q", code, f.ran())
	}
}

func TestTicketlessPRWindow(t *testing.T) {
	cfg, r := localConfig(t)
	fakeCommands(t, (&fakeLocal{
		worktrees: []fakeWorktree{{path: r.Dir(), branch: "master"}, {path: worktreePath(cfg, r, "template"), branch: "chore/template"}},
		windows:   []string{"MM-1", "mattermost-template/" + r.Name},
	}).handle)
	board := NewBoard(cfg)
	board.snap.Tasks = []Task{{Key: r.Name + "#8", NoTicket: true, PRSession: "mattermost-pr8", PR: &PR{Repo: r.Name, Number: 8, State: "OPEN", Branch: "chore/template"}}}
	s := &server{board: board}
	if got, ok := s.window(t.Context(), cfg, "mattermost-pr8"); got != "taskboard:2" || !ok {
		t.Errorf("ticketless PR window = %q, %v; want the repo session in the worktree on its branch", got, ok)
	}
	if got, ok := s.window(t.Context(), cfg, "MM-1"); got != "taskboard:1" || !ok {
		t.Errorf("ticket window = %q, %v", got, ok)
	}
}

func TestFindWindow(t *testing.T) {
	cfg := testConfig(t)
	fakeCommands(t, (&fakeLocal{windows: []string{"MM-1-fix", "mattermost-pr7", "mattermost-spike/mattermost/mattermost"}}).handle)
	for id, want := range map[string]string{"MM-1": "taskboard:1", "mattermost-pr7": "taskboard:2", "mattermost-spike": "taskboard:3", "MM-2": ""} {
		if got, ok := findWindow(t.Context(), cfg, id); got != want || ok != (want != "") {
			t.Errorf("findWindow(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
}

// fakePTY stands in for tmux attach: the server gets one end of a socket pair and the test the other.
func fakePTY(t *testing.T) chan *os.File {
	t.Helper()
	peers := make(chan *os.File, 4)
	prev := attachPTY
	attachPTY = func(string) (*os.File, func(), error) {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			return nil, nil, err
		}
		for _, fd := range fds {
			syscall.SetNonblock(fd, true)
		}
		peer := os.NewFile(uintptr(fds[1]), "peer")
		t.Cleanup(func() { peer.Close() })
		peers <- peer
		return os.NewFile(uintptr(fds[0]), "pty"), func() {}, nil
	}
	t.Cleanup(func() { attachPTY = prev })
	return peers
}

func closeReason(t *testing.T, ctx context.Context, conn *websocket.Conn) (websocket.StatusCode, string) {
	t.Helper()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) {
				t.Fatalf("read: %v, want a close", err)
			}
			return ce.Code, ce.Reason
		}
	}
}

func TestTerminalSocket(t *testing.T) {
	cfg, r := localConfig(t)
	l := &fakeLocal{worktrees: []fakeWorktree{{path: r.Dir(), branch: "master"}}, windows: []string{"MM-1"}}
	f := fakeCommands(t, l.handle)
	peers := fakePTY(t)
	board := NewBoard(cfg)
	board.snap.Tasks = []Task{{Key: "MM-1", Summary: "Fix it", Session: &Session{Key: "MM-1", Target: "taskboard:1"}}}
	srv := httptest.NewServer(newServer(board, ""))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/term/MM-1/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}

	conn := dial()
	peer := <-peers
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := io.ReadAtLeast(peer, buf, 3); err != nil || string(buf[:n]) != "ls\n" {
		t.Errorf("keys reached the terminal as %q, %v", buf[:n], err)
	}
	for _, msg := range []string{`{"cols":120,"rows":40}`, "pause", "resume"} {
		if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	peer.Write([]byte("output"))
	if typ, data, err := conn.Read(ctx); err != nil || typ != websocket.MessageBinary || string(data) != "output" {
		t.Errorf("terminal output reached the page as %v %q, %v", typ, data, err)
	}
	peer.Close()
	if code, reason := closeReason(t, ctx, conn); code != websocket.StatusNormalClosure || reason != "detached" {
		t.Errorf("terminal closed with the window still open: %d %q, want normal and detached", code, reason)
	}
	// The handler closes the linked session after sending the close frame.
	for deadline := time.Now().Add(5 * time.Second); len(f.ranMatching("tmux kill-session -t =tb-")) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("ran %q, want the linked session closed", f.ran())
		}
	}

	conn = dial()
	peer = <-peers
	l.update(func() { l.windows = nil })
	peer.Close()
	if code, reason := closeReason(t, ctx, conn); code != websocket.StatusNormalClosure || reason != "ended" {
		t.Errorf("terminal closed with the window: %d %q, want normal and ended", code, reason)
	}

	conn = dial()
	if code, reason := closeReason(t, ctx, conn); code != closeNoSession || reason != "start" {
		t.Errorf("no window and no worktree: %d %q, want %d and start", code, reason, closeNoSession)
	}
	l.update(func() {
		l.worktrees = append(l.worktrees, fakeWorktree{path: worktreePath(cfg, r, "MM-1"), branch: "MM-1-fix"})
	})
	conn = dial()
	if code, reason := closeReason(t, ctx, conn); code != closeNoSession || reason != "resume" {
		t.Errorf("no window but a worktree: %d %q, want %d and resume", code, reason, closeNoSession)
	}
}

func TestScanLocal(t *testing.T) {
	cfg, r := localConfig(t)
	wt := worktreePath(cfg, r, "MM-1")
	plans := filepath.Join(wt, "plans")
	if err := os.MkdirAll(plans, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"MM-1-fix.md":   "---\nstatus: approved\n---\n# Plan\n",
		"MM-2-later.md": "---\nstatus: backlog\n---\n# Later\n",
		"notes.md":      "no key, so not a plan",
		"MM-3.txt":      "not Markdown",
	} {
		os.WriteFile(filepath.Join(plans, name), []byte(content), 0o644)
	}
	l := &fakeLocal{worktrees: []fakeWorktree{{path: r.Dir(), branch: "master"}, {path: wt, branch: "MM-1-fix"}}, windows: []string{"MM-1"}}
	fakeCommands(t, l.handle)
	loc := scanLocal(t.Context(), cfg)
	if len(loc.worktrees) != 2 || loc.worktrees[1].Key != "MM-1" || len(loc.windows) != 1 || len(loc.errs) != 0 {
		t.Errorf("scanLocal = %+v", loc)
	}
	slices.SortFunc(loc.plans, func(a, b Plan) int { return strings.Compare(a.Key, b.Key) })
	if len(loc.plans) != 2 || loc.plans[0].Key != "MM-1" || !loc.plans[0].Approved || loc.plans[0].Branch != "MM-1-fix" ||
		loc.plans[0].RelPath != "plans/MM-1-fix.md" || loc.plans[1].Key != "MM-2" || !loc.plans[1].Backlog {
		t.Errorf("plans = %+v, want MM-1 approved and MM-2 in the backlog", loc.plans)
	}

	l.update(func() { l.fail = []string{"git worktree list"} })
	if loc := scanLocal(t.Context(), cfg); len(loc.worktrees) != 0 || !hasErrorPrefix(loc.errs, "mattermost/mattermost worktrees: ") {
		t.Errorf("failed worktree list: %+v", loc)
	}
}

func TestResumeReview(t *testing.T) {
	cfg, r := localConfig(t)
	dir := worktreePath(cfg, r, "pr7")
	f := fakeCommands(t, (&fakeLocal{}).handle)
	window := []string{
		"tmux has-session -t =taskboard",
		"tmux new-window -d -t =taskboard: -n mattermost-pr7 -c " + dir + newWindowFormat,
		"tmux send-keys -t taskboard:4 -l agent --resume",
		"tmux send-keys -t taskboard:4 Enter",
	}
	l := PRLink{Repo: r.Name, Number: 7, Review: &Review{Worktree: &Worktree{Repo: r.Name, Path: dir, Branch: "review/7"}}}
	if _, err := startReview(t.Context(), cfg, l); err != nil || !slices.Equal(f.ran(), window) {
		t.Errorf("resume review: %v, ran\n%s", err, strings.Join(f.ran(), "\n"))
	}
	f.reset()
	l.Review.Worktree.Missing = true
	want := append([]string{"git worktree remove " + dir, "git worktree add " + dir + " review/7"}, window...)
	if _, err := startReview(t.Context(), cfg, l); err != nil || !slices.Equal(f.ran(), want) {
		t.Errorf("restore review: %v, ran\n%s", err, strings.Join(f.ran(), "\n"))
	}

	board := NewBoard(cfg)
	board.snap.Reviews = []PRLink{{Repo: r.Name, Number: 7, ReviewName: "mattermost-pr7"}}
	s := &server{board: board}
	if kind := s.restartKind(t.Context(), cfg, "mattermost-pr7"); kind != "start" {
		t.Errorf("review without a worktree restarts with %q, want start", kind)
	}
	fakeCommands(t, (&fakeLocal{worktrees: []fakeWorktree{{path: r.Dir(), branch: "master"}, {path: dir}}}).handle)
	if kind := s.restartKind(t.Context(), cfg, "mattermost-pr7"); kind != "resume" {
		t.Errorf("review with a worktree restarts with %q, want resume", kind)
	}
}

func TestGitHubRateResetFallback(t *testing.T) {
	reset := time.Now().Add(40 * time.Minute).Truncate(time.Second)
	f := fakeCommands(t, func(c cmdCall) ([]byte, error) {
		return []byte(strconv.FormatInt(reset.Unix(), 10) + "\n"), nil
	})
	b := NewBoard(testConfig(t))
	b.pauseAfter(t.Context(), errors.New("gh: API rate limit exceeded for user ID 1"), ghRate{}, time.Now())
	if !b.ghPause.until.Equal(reset) || !slices.Equal(f.ran(), []string{"gh api rate_limit --jq .resources.graphql.reset"}) {
		t.Errorf("paused until %v after running %q, want %v from gh api rate_limit", b.ghPause.until, f.ran(), reset)
	}
	fakeCommands(t, func(cmdCall) ([]byte, error) { return []byte("soon"), nil })
	if got := ghRateReset(t.Context()); !got.IsZero() {
		t.Errorf("unparseable reset = %v, want zero", got)
	}
}

func TestSweepLinked(t *testing.T) {
	old := time.Now().Add(-time.Hour).Unix()
	f := fakeCommands(t, func(c cmdCall) ([]byte, error) {
		if c.Args[0] == "list-sessions" {
			return fmt.Appendf(nil, "taskboard\t\t1\t%d\ntb-stale\t1\t0\t%d\ntb-live\t1\t1\t%d\n", old, old, old), nil
		}
		return nil, nil
	})
	sweepLinked(t.Context())
	if got := f.ranMatching("tmux kill-session"); !slices.Equal(got, []string{"tmux kill-session -t =tb-stale"}) {
		t.Errorf("killed %q, want only the never-attached linked session", got)
	}
}

func TestNativeAttachReviewAndRepo(t *testing.T) {
	cfg := testConfig(t)
	cfg.AttachCommand = []string{"term", "{target}"}
	board := NewBoard(cfg)
	board.snap.Reviews = []PRLink{
		{Repo: "mattermost/mattermost", Number: 7, ReviewName: "mattermost-pr7", Review: &Review{Session: &Session{Target: "work:7"}}},
		{Repo: "mattermost/mattermost", Number: 8, ReviewName: "mattermost-pr8"},
	}
	board.snap.Repos = []RepoRow{{Name: "mattermost/mattermost", Windows: []Session{{Name: "mattermost-spike", Repo: "mattermost/mattermost", Target: "work:9"}}}}
	h := newServer(board, "")
	f := fakeCommands(t, func(cmdCall) ([]byte, error) { return nil, nil })
	var started int
	prev := startCommand
	startCommand = func(*exec.Cmd) error {
		started++
		return nil
	}
	t.Cleanup(func() { startCommand = prev })
	for path, want := range map[string]string{
		"/review/attach/mattermost-pr7": "tmux select-window -t {linked}:7",
		"/repo/attach/mattermost-spike": "tmux select-window -t {linked}:9",
		"/review/attach/mattermost-pr8": "",
	} {
		f.reset()
		req := httptest.NewRequest("POST", path, nil)
		req.Host = "localhost"
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Taskboard", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if want == "" {
			if rec.Code != http.StatusNotFound || len(f.ran()) != 0 {
				t.Errorf("POST %s: %d, ran %q; want 404 for a review without a session", path, rec.Code, f.ran())
			}
			continue
		}
		ran := f.ran()
		if rec.Code != http.StatusNoContent || len(ran) == 0 || ran[len(ran)-1] != strings.ReplaceAll(want, "{linked}", strings.Fields(ran[0])[6]) {
			t.Errorf("POST %s: %d, ran %q", path, rec.Code, ran)
		}
	}
	if started != 2 {
		t.Errorf("started %d attach commands, want 2", started)
	}
}
