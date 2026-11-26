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
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"software.sslmate.com/src/go-pkcs12"
)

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
		{"merged, jira open", Task{PR: &PR{State: "MERGED"}}, StageMergedJiraPending},
		{"merged, jira done", Task{PR: &PR{State: "MERGED"}, JiraDone: true}, StageDone},
		{"merged, jira not found", Task{PR: &PR{State: "MERGED"}, JiraMissing: true}, StageDone},
		{"merged, no ticket", Task{PR: &PR{State: "MERGED"}, NoTicket: true}, StageDone},
		{"merged, leftover worktree", Task{PR: &PR{State: "MERGED"}, JiraDone: true, Worktree: &Worktree{}}, StageCleanup},
		{"done ticket, open session", Task{JiraDone: true, Session: &Session{}}, StageCleanup},
		{"done ticket, main checkout on its branch", Task{JiraDone: true, Worktree: &Worktree{Main: true}}, StageDone},
		{"done ticket, main checkout and open session", Task{JiraDone: true, Worktree: &Worktree{Main: true}, Session: &Session{}}, StageCleanup},
		{"merged, jira open, leftover worktree", Task{PR: &PR{State: "MERGED"}, Worktree: &Worktree{}}, StageMergedJiraPending},
		{"open PR, jira not found", Task{PR: &PR{State: "OPEN"}, JiraMissing: true}, StageInReview},
		{"open PR beats done ticket", Task{PR: &PR{State: "OPEN"}, JiraDone: true}, StageInReview},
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
		issues: map[string]JiraIssue{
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
		issues: map[string]JiraIssue{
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
			{"number": 4, "state": "OPEN", "headRefName": "MM-4-x", "repository": {"nameWithOwner": "mattermost/mattermost"},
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

func noRetryDelay(t *testing.T) {
	delay := graphQLRetryDelay
	graphQLRetryDelay = 0
	t.Cleanup(func() { graphQLRetryDelay = delay })
}

func searchPage(hasNext bool, cursor string, numbers ...int) string {
	var nodes []string
	for _, n := range numbers {
		nodes = append(nodes, fmt.Sprintf(`{"number": %d}`, n))
	}
	return fmt.Sprintf(`{"pageInfo": {"hasNextPage": %v, "endCursor": %q}, "nodes": [%s]}`, hasNext, cursor, strings.Join(nodes, ","))
}

func TestRunSearches(t *testing.T) {
	noRetryDelay(t)
	searches := []prSearch{
		{"is:pr is:open author:@me", 3, prOpen},
		{"is:pr is:open review-requested:@me", 100, prLink},
	}
	var mu sync.Mutex
	var queries []string
	var varSets []map[string]string
	failed := false
	post := func(_ context.Context, query string, vars map[string]string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		queries, varSets = append(queries, query), append(varSets, vars)
		switch {
		case strings.Contains(query, "s1:"):
			return []byte(`{"data": {"viewer": {"login": "wiggin77"}, "s1": ` + searchPage(false, "", 3) + `}}`), nil
		case !failed:
			failed = true
			return []byte("<html>502 Bad Gateway</html>"), fmt.Errorf("gh: HTTP 502")
		case vars["a0"] == "":
			return []byte(`{"data": {"viewer": {"login": "wiggin77"}, "s0": ` + searchPage(true, "c1", 1, 2) + `}}`), nil
		}
		return []byte(`{"data": {"viewer": {"login": "wiggin77"}, "s0": ` + searchPage(true, "c2", 4) + `}}`), nil
	}
	res, err := runSearches(context.Background(), post, searches, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.login != "wiggin77" || len(res.found[0]) != 3 || len(res.found[1]) != 1 || slices.Contains(res.failed, true) {
		t.Fatalf("login %q, found %d and %d PRs, failed %v, want wiggin77, 3 and 1, none failed", res.login, len(res.found[0]), len(res.found[1]), res.failed)
	}
	if len(queries) != 4 {
		t.Fatalf("%d requests, want 4: search 1, search 0 with a retry, then search 0's second page, then stop at the limit", len(queries))
	}
	for _, q := range queries {
		if strings.Contains(q, "s0:") && strings.Contains(q, "s1:") {
			t.Errorf("a request asks for two searches, so one slow search can time out the other:\n%s", q)
		}
	}
	var second map[string]string
	for _, v := range varSets {
		if v["a0"] != "" {
			second = v
		}
	}
	if second["a0"] != "c1" || second["q0"] != searches[0].query {
		t.Errorf("second page vars = %v, want search 0 after cursor c1", second)
	}
	if last := queries[len(queries)-1]; !strings.Contains(last, "first: 1, after: $a0") || strings.Contains(last, "fragment linkPR") {
		t.Errorf("second page should ask only for the remaining 1, after its cursor, without unused fragments:\n%s", last)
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
		if _, err := runSearches(context.Background(), post, []prSearch{{"q", searchMax, prOpen}}, nil); err != nil {
			t.Fatal(err)
		}
		if requests != c.want {
			t.Errorf("%s: %d requests, want %d", c.name, requests, c.want)
		}
	}
}

func TestRunSearchesShrinksTimedOutPages(t *testing.T) {
	noRetryDelay(t)
	sizes := &pageSizer{}
	var firsts []string
	post := func(_ context.Context, query string, _ map[string]string) ([]byte, error) {
		first := query[strings.Index(query, "first: ")+len("first: "):]
		first = first[:strings.IndexAny(first, ",)")]
		firsts = append(firsts, first)
		if first != "7" {
			return []byte("<html>502 Bad Gateway</html>"), fmt.Errorf("gh: HTTP 502")
		}
		return []byte(`{"data": {"s0": ` + searchPage(false, "", 1) + `}}`), nil
	}
	res, err := runSearches(context.Background(), post, []prSearch{{"q", searchMax, prOpen}}, sizes)
	if err != nil || res.failed[0] || len(res.found[0]) != 1 {
		t.Fatalf("err %v, failed %v, found %d: want the search to succeed at a smaller page", err, res.failed, len(res.found[0]))
	}
	if !slices.Equal(firsts, []string{"15", "7"}) {
		t.Errorf("page sizes asked %v, want 15, then half of it", firsts)
	}
	if got := sizes.get(prOpen); got != 7 {
		t.Errorf("remembered size %d, want 7, so the next refresh doesn't time out again", got)
	}
	if got := sizes.get(prMerged); got != defaultPageSize[prMerged] {
		t.Errorf("merged size %d, want the default: another kind of search is unaffected", got)
	}

	clean := func(context.Context, string, map[string]string) ([]byte, error) {
		return []byte(`{"data": {"s0": ` + searchPage(false, "", 1) + `}}`), nil
	}
	for range 20 {
		if _, err := runSearches(context.Background(), clean, []prSearch{{"q", searchMax, prOpen}}, sizes); err != nil {
			t.Fatal(err)
		}
	}
	if got := sizes.get(prOpen); got != defaultPageSize[prOpen] {
		t.Errorf("size %d after clean refreshes, want it back at %d", got, defaultPageSize[prOpen])
	}

	always := func(context.Context, string, map[string]string) ([]byte, error) {
		return nil, fmt.Errorf("gh: HTTP 504")
	}
	sizes = &pageSizer{}
	res, err = runSearches(context.Background(), always, []prSearch{{"q", searchMax, prOpen}}, sizes)
	if err == nil || !res.failed[0] || sizes.get(prOpen) != minPageSize {
		t.Errorf("err %v, failed %v, size %d: want a failed search once pages reach %d", err, res.failed, sizes.get(prOpen), minPageSize)
	}
}

func TestRunSearchesPartialFailure(t *testing.T) {
	noRetryDelay(t)
	searches := []prSearch{{"a", searchMax, prOpen}, {"b", searchMax, prLink}}
	var requests atomic.Int32
	post := func(context.Context, string, map[string]string) ([]byte, error) {
		requests.Add(1)
		return []byte(`{"data": {"viewer": {"login": "me"}, "rateLimit": {"limit": 5000, "remaining": 4000, "resetAt": "2026-11-10T01:00:00Z"},
			"s0": {"pageInfo": {"hasNextPage": false}, "nodes": [{"number": 1}, null]}, "s1": null},
			"errors": [{"message": "SAML enforcement blocks this"}]}`), fmt.Errorf("gh: exit status 1")
	}
	res, err := runSearches(context.Background(), post, searches, nil)
	if err == nil || !strings.Contains(err.Error(), "SAML") {
		t.Errorf("err = %v, want the GraphQL error", err)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("%d requests, want 2: one per search, and partial data isn't retried", got)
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

	requests.Store(0)
	post = func(context.Context, string, map[string]string) ([]byte, error) {
		requests.Add(1)
		return nil, fmt.Errorf("gh: API rate limit exceeded for user ID 1")
	}
	res, err = runSearches(context.Background(), post, searches[:1], nil)
	if !isRateLimited(err) || requests.Load() != 1 || !slices.Equal(res.failed, []bool{true}) {
		t.Errorf("rate limited: err %v, %d requests, failed %v; want no retry and the search failed", err, requests.Load(), res.failed)
	}
}

func TestRunSearchesStopsAtRateLimit(t *testing.T) {
	var requests atomic.Int32
	post := func(context.Context, string, map[string]string) ([]byte, error) {
		requests.Add(1)
		return nil, fmt.Errorf("gh: API rate limit exceeded for user ID 1")
	}
	searches := make([]prSearch, 12)
	for i := range searches {
		searches[i] = prSearch{"q", 100, prLink}
	}
	res, err := runSearches(context.Background(), post, searches, nil)
	if !isRateLimited(err) || !slices.Equal(res.failed, slices.Repeat([]bool{true}, len(searches))) {
		t.Fatalf("err %v, failed %v: want every search failed", err, res.failed)
	}
	if got := requests.Load(); got > searchConcurrency {
		t.Errorf("%d requests after a rate limit, want at most the %d already in flight", got, searchConcurrency)
	}
}

func TestSearchScope(t *testing.T) {
	cfg := testConfig(t)
	cfg.GitHub.Organizations = nil
	if got := cfg.searchScope(); got != "" {
		t.Errorf("scope %q with no organizations, want none", got)
	}
	cfg.GitHub.Organizations = []string{"acme", "other"}
	cfg.Repos = []RepoConfig{{Name: "acme/app", Path: "app"}, {Name: "me/tool", Path: "tool"}}
	if got, want := cfg.searchScope(), "org:acme org:other repo:me/tool"; got != want {
		t.Errorf("scope %q, want %q", got, want)
	}
	for i, s := range prSearches(cfg, time.Now()) {
		if !strings.HasSuffix(s.query, " org:acme org:other repo:me/tool") {
			t.Errorf("search %d query %q lacks the scope", i, s.query)
		}
	}
	cfg.GitHub.Organizations = []string{strings.Repeat("a", 250)}
	for i, s := range prSearches(cfg, time.Now()) {
		if len(s.query) > searchQueryMax || strings.Contains(s.query, "org:") {
			t.Errorf("search %d query is %d long with a scope that cannot fit, want it unscoped", i, len(s.query))
		}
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
	views, gone, err := viewPRs(context.Background(), post, testConfig(t), links)
	if err == nil {
		t.Error("want the failed lookup reported")
	}
	if len(gone) != 1 || !gone["u6"] {
		t.Errorf("gone = %v, want the PR GitHub couldn't resolve", gone)
	}
	if !strings.Contains(gotQuery, "pullRequest(number: 5)") || !strings.Contains(gotQuery, "headRefName") || gotVars["o1"] != "mattermost" || gotVars["n1"] != "gone" {
		t.Errorf("query %s vars %v", gotQuery, gotVars)
	}
	v, ok := views["u5"]
	if len(views) != 1 || !ok || v.State != "MERGED" || v.Author != "someone" || v.Key != "MM-8" || v.JiraURL != "https://example.atlassian.net/browse/MM-8" || v.URL != "https://github.com/mattermost/mattermost/pull/5" {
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
	}
	prs := []PR{
		{Repo: "mattermost/mattermost", Number: 12},
		{Repo: "mattermost/mattermost", Number: 13},
		{Repo: "mattermost/mattermost", Number: 14},
		{Repo: "mattermost/mattermost", Number: 15},
		{Repo: "mattermost/mattermost", Number: 16, Draft: true, ReviewRequested: true},
		{Repo: "mattermost/mattermost", Number: 17, Draft: true},
	}

	tasks := []Task{{PR: &prs[0]}, {PR: &prs[2]}, {PR: &prs[3]}, {PR: &prs[4]}, {PR: &prs[5]}}
	numbers := func(links []PRLink) []int {
		var got []int
		for _, l := range links {
			got = append(got, l.Number)
		}
		return got
	}
	if got, want := numbers(withoutTaskPRs(slices.Clone(links), tasks, "wiggin77")), []int{13, 12, 15, 16}; !slices.Equal(got, want) {
		t.Errorf("rows kept %v, want %v: drop rows for PRs a task shows, keep other PRs' rows, rows with a review session and drafts requesting you", got, want)
	}
	if got, want := numbers(withoutTaskPRs(slices.Clone(links), tasks, "")), numbers(links); !slices.Equal(got, want) {
		t.Errorf("rows kept %v, want all %v while the GitHub login is unknown", got, want)
	}
}

func TestParseWorktrees(t *testing.T) {
	out := []byte("worktree /src/mm\nHEAD abc\nbranch refs/heads/master\n\nworktree /src/mm-wt/MM-5\nHEAD def\nbranch refs/heads/MM-5-fix\n\nworktree /src/detached\nHEAD 123\ndetached\n")
	wts := parseWorktrees(out)
	if len(wts) != 3 {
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
}

func TestPlanApproved(t *testing.T) {
	cases := map[string]bool{
		"---\nstatus: approved\n---\n# Plan":       true,
		"---\ntitle: x\nstatus: \"Approved\"\n---": true,
		"---\nstatus: draft\n---\n":                false,
		"# Plan\nstatus: approved\n":               false,
		"---\ntitle: x\n---\nstatus: approved\n":   false,
		"":                                         false,
	}
	for in, want := range cases {
		if got := planApproved([]byte(in)); got != want {
			t.Errorf("planApproved(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestApprovePlan(t *testing.T) {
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
		got := approvePlan([]byte(in))
		if string(got) != want {
			t.Errorf("approvePlan(%q) = %q, want %q", in, got, want)
		}
		if !planApproved(got) {
			t.Errorf("approvePlan(%q) is not approved", in)
		}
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
	if got, _ := os.ReadFile(plan); !planApproved(got) {
		t.Errorf("plan not approved: %q", got)
	}
}

func TestParseWindows(t *testing.T) {
	cfg := testConfig(t)
	out := []byte("tb-1a2b:0\tMM-1\t@0\t1\nwork:0\tMM-1\t@0\t\nwork:1\tnotes\t@1\t\nmine:1\tnotes\t@1\t\n")
	got := parseWindows(cfg, out)
	if len(got) != 2 || got[0].Target != "work:0" || got[0].Key != "MM-1" || got[1].Target != "work:1" || got[1].Key != "" {
		t.Errorf("windows = %+v; want each window once, from unmarked sessions", got)
	}
	if got := parseWindows(cfg, []byte("work:0\tnotes\t@0\t\nwork:1\tMM-2\t@1\t\n")); len(got) != 2 || got[1].Key != "MM-2" {
		t.Errorf("the last window must not be dropped: %+v", got)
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
	want := []JiraIssue{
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
	if want := cfg.issueURL("MM-10"); reviews[0].JiraURL != want {
		t.Errorf("reviews[0].JiraURL = %q, want %q", reviews[0].JiraURL, want)
	}
	if reviews[2].JiraURL != "" {
		t.Errorf("reviews[2].JiraURL = %q, want none", reviews[2].JiraURL)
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
		if l.JiraURL != wantURL {
			t.Errorf("%s: link JiraURL %q, want %q", c.name, l.JiraURL, wantURL)
		}
		if got := n.pr(cfg, "a/b").Key; got != c.task {
			t.Errorf("%s: task PR key %q, want %q", c.name, got, c.task)
		}
	}
}

func TestPRFragmentsFetchKeyFields(t *testing.T) {
	for kind, f := range prFragments {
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
		issues: map[string]JiraIssue{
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
		issues: map[string]JiraIssue{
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
}

func TestStateShowsStaleSources(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Updated: time.Now(),
		Notices: []string{"GitHub paused until 15:04 (412 of 5,000 points left this hour); PRs as of 14:05"},
		AsOf:    []string{"GitHub as of 14:05", "Jira as of 13:50"},
		Errors:  []string{"Jira search: acli: exit status 1"},
	}
	st := getState(t, newServer(board, ""), "127.0.0.1:1234")
	if !slices.Equal(st.Notices, board.snap.Notices) || !slices.Equal(st.AsOf, board.snap.AsOf) || !slices.Equal(st.Errors, board.snap.Errors) {
		t.Errorf("notices %q, as of %q, errors %q", st.Notices, st.AsOf, st.Errors)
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
	for _, want := range []string{`name="repos_dir" placeholder="~/src"`, `value="1m"`, ">tmux\nattach\n-t\n{target}</textarea>", `value="mattermost/mattermost"`, `value="MM"`, `id="orgs"`, `id="add-org"`, `data-field="name" placeholder="e.g. mattermost" value="acme"`, `<input type="checkbox" id="auto_refresh" checked>`} {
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

	cfg.WorktreeDir = "/wt"
	if got, _ := startPlan(cfg, Task{Key: "MM-2"}, nil); got.Path != "/wt/mattermost-MM-2" {
		t.Errorf("with worktree_dir: path = %s", got.Path)
	}
	cfg.Repos = []RepoConfig{{Name: "mattermost/logr"}}
	if _, err := startPlan(cfg, Task{Key: "MM-2"}, nil); err == nil {
		t.Error("no local checkout should be an error")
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
	if got := reviewCommand(cfg, false); got != "claude " {
		t.Errorf("start: %q", got)
	}
	if got := reviewCommand(cfg, true); got != "claude " {
		t.Errorf("resume falls back to the agent command: %q", got)
	}
	cfg.AgentResume = "claude --continue"
	if got := reviewCommand(cfg, true); got != "claude --continue" {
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
	local := abilities{Native: true, CanAct: true}
	remote := abilities{CanAct: true}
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
	if c := taskControls(Task{Key: "MM-1", Stage: StageCoding, Session: sess}, abilities{}); c.Native || c.Web || c.Stop || c.Start != "" {
		t.Errorf("viewer gets no actions: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket, PR: &PR{Repo: "o/mm"}, NoCheckout: true}, local); c.Clone != "Clone repo" || c.Repo != "o/mm" || c.Start != "" || c.Native || c.Web {
		t.Errorf("task with a missing checkout: %+v", c)
	}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageChangesRequested, PR: &PR{Repo: "o/mm"}, NoCheckout: true}, remote); c.Clone != "Clone repo" || c.Web {
		t.Errorf("PR without a ticket and a missing checkout: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket, PR: &PR{Repo: "o/mm"}, NoCheckout: true}, abilities{}); c.Clone != "" {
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
	if c := prControls(PRLink{ReviewName: "mm-pr1", NoCheckout: true}, abilities{}); c.Clone != "" {
		t.Errorf("viewer gets no clone button: %+v", c)
	}
	if c := prControls(PRLink{ReviewName: "mm-pr1", Role: RoleReviewed, Review: &Review{Worktree: &Worktree{}}}, local); c.Start != "Resume review" || c.Clean == "" {
		t.Errorf("review with a worktree: %+v", c)
	}
	if c := prControls(PRLink{ReviewName: "mm-pr1", Role: RoleLeftover, Review: &Review{Worktree: &Worktree{}}}, local); c.Start != "" || c.Clean == "" {
		t.Errorf("leftover review: %+v", c)
	}
	if c := taskControls(Task{Key: "MM-1", Stage: StageTicket}, abilities{}); c.Group != "MM-1" {
		t.Errorf("task tab group: %+v", c)
	}
	if c := prControls(PRLink{Repo: "o/r", Number: 1, Key: "MM-2", ReviewName: "r-pr1", Role: RoleRequested}, remote); c.Group != "MM-2" {
		t.Errorf("review of a PR with a ticket joins the ticket's tab group: %+v", c)
	}
	if c := prControls(PRLink{Repo: "o/r", Number: 1, ReviewName: "r-pr1", Role: RoleRequested}, remote); c.Group != "o/r#1" {
		t.Errorf("review of a PR without a ticket: %+v", c)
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
	if cfg.jql() != defaultJQL || cfg.tmuxSession() != "taskboard" || cfg.agent(false) != "claude" || cfg.Repos[0].plansDir() != "plans" {
		t.Errorf("defaults not applied: jql %q, session %q, agent %q, plans %q", cfg.jql(), cfg.tmuxSession(), cfg.agent(false), cfg.Repos[0].plansDir())
	}
	path := filepath.Join(t.TempDir(), "taskboard.json")
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	for _, def := range []string{"claude", `"taskboard"`, `"plans"`, "statusCategory", "done_jql", "repos_dir", "~/src"} {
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

	rec = do("GET", "/version", local, false, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || len(res.Highlights) != 2 {
		t.Errorf("version highlights: %s", rec.Body.String())
	}
	st := getState(t, h, local)
	if !slices.Equal(st.Highlights, []string{"MM-2", "mattermost/logr#5"}) {
		t.Errorf("state highlights = %v, want the task and the review", st.Highlights)
	}
	if !st.CanAct {
		t.Error("a local browser should get highlight toggles")
	}
	if getState(t, h, "192.0.2.1:1234").CanAct {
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

func getState(t *testing.T, h http.Handler, remote string) viewState {
	t.Helper()
	req := httptest.NewRequest("GET", "/state", nil)
	req.Host = "localhost"
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/state: %d %s", rec.Code, rec.Body)
	}
	var st viewState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("/state body %q: %v", rec.Body.String(), err)
	}
	return st
}

func (st viewState) item(id string) (viewItem, bool) {
	for _, it := range st.Items {
		if it.ID == id {
			return it, true
		}
	}
	return viewItem{}, false
}

func (st viewState) group(id string) (viewGroup, bool) {
	for _, g := range st.Groups {
		if g.ID == id {
			return g, true
		}
	}
	return viewGroup{}, false
}

func TestStateAddRepo(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Reviews:  []PRLink{{Repo: "acme/widget", Number: 1, Role: RoleRequested}},
		OtherPRs: []PRLink{{Repo: "acme/widget", Number: 2, Role: RoleAuthor}},
		Updated:  time.Now(),
	}
	h := newServer(board, "")
	local := getState(t, h, "127.0.0.1:1234")
	if g, ok := local.group("other-repos"); !ok || !g.CanAdd {
		t.Errorf("a local browser should be able to add repos from Other repos: %+v", g)
	}
	if g, ok := local.group("reviews"); !ok || g.CanAdd {
		t.Errorf("Reviews should not offer adding repos: %+v", g)
	}
	if g, _ := getState(t, h, "192.0.2.1:1234").group("other-repos"); g.CanAdd {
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
	local := abilities{CanAct: true}
	pr := &PR{Repo: "o/mm", Number: 5}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageChangesRequested, PR: pr}, local); c.Jira == "" {
		t.Error("a ticketless PR should offer Create Jira")
	}
	if c := taskControls(Task{Key: "o/mm#5", NoTicket: true, Stage: StageChangesRequested, PR: pr}, abilities{}); c.Jira != "" {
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
 "parent":{"key":"MM-10","fields":{"summary":"Epic","issuetype":{"name":"Epic","hierarchyLevel":1}}},"assignee":{"displayName":"Jack"}}},
{"key":"MM-12","fields":{"summary":"Subtask","status":{"name":"Open"},"issuetype":{"name":"Sub-task","hierarchyLevel":-1},
 "parent":{"key":"MM-11","fields":{"summary":"Story","issuetype":{"name":"Story","hierarchyLevel":0}}},"assignee":null}}]`)
	issues, err := decodeIssues(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []JiraIssue{
		{Key: "MM-10", Summary: "Epic", Status: "Open", Epic: true},
		{Key: "MM-11", Summary: "Story", Status: "Open", Parent: "MM-10", ParentSummary: "Epic", Assignee: "Jack"},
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
	a := []JiraIssue{{Key: "MM-1"}, {Key: "MM-2"}}
	children := map[string][]JiraIssue{"MM-10": a, "MM-20": {{Key: "MM-3"}}}
	keys := func(epic string) []string {
		var ks []string
		for _, c := range children[epic] {
			ks = append(ks, c.Key)
		}
		return ks
	}

	moveChild(children, "MM-2", JiraIssue{Key: "MM-2", Summary: "Renamed", Parent: "MM-10"}, true)
	if got := keys("MM-10"); !slices.Equal(got, []string{"MM-2", "MM-1"}) || children["MM-10"][0].Summary != "Renamed" {
		t.Errorf("changed in place: MM-10 = %v, want MM-2 first with its new summary", children["MM-10"])
	}
	if a[0].Key != "MM-1" || a[1].Key != "MM-2" {
		t.Errorf("the old list was changed in place: %v", a)
	}

	moveChild(children, "MM-1", JiraIssue{Key: "MM-1", Parent: "MM-20"}, true)
	if !slices.Equal(keys("MM-10"), []string{"MM-2"}) || !slices.Equal(keys("MM-20"), []string{"MM-1", "MM-3"}) {
		t.Errorf("moved: %v", children)
	}

	moveChild(children, "MM-4", JiraIssue{Key: "MM-4", Parent: "MM-10"}, true)
	moveChild(children, "MM-5", JiraIssue{Key: "MM-5", Parent: "MM-99"}, true)
	if !slices.Equal(keys("MM-10"), []string{"MM-4", "MM-2"}) || len(children) != 2 {
		t.Errorf("new child of a cached epic, then of an epic not cached: %v", children)
	}

	moveChild(children, "MM-3", JiraIssue{}, false)
	moveChild(children, "MM-2", JiraIssue{Key: "MM-2"}, true)
	if !slices.Equal(keys("MM-20"), []string{"MM-1"}) || !slices.Equal(keys("MM-10"), []string{"MM-4"}) {
		t.Errorf("deleted, then moved out of every epic: %v", children)
	}
}

func TestBuildTasksEpicFields(t *testing.T) {
	cfg := testConfig(t)
	tasks := buildTasks(cfg, sources{issues: map[string]JiraIssue{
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
		issues: map[string]JiraIssue{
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
	children := map[string][]JiraIssue{
		"MM-10": {
			{Key: "MM-12", Summary: "Failing"},
			{Key: "MM-30", Summary: "Done theirs", Status: "Closed", Done: true, Assignee: "Jack"},
			{Key: "MM-31", Summary: "Open theirs", Status: "Open", Assignee: "Jack"},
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
	if c := g.Children[0]; !c.OnBoard || c.StageLabel != "CI failing" || c.Tone != "fail" {
		t.Errorf("on-board child = %+v", c)
	}
	if c := g.Children[2]; c.OnBoard || c.Assignee != "Jack" || c.JiraURL != cfg.issueURL("MM-31") {
		t.Errorf("off-board child = %+v", c)
	}
}

func TestTaskGroup(t *testing.T) {
	cases := []struct {
		task Task
		want string
	}{
		{Task{Key: "MM-1", Epic: true, Stage: StageTicket}, groupEpics},
		{Task{Key: "MM-2", Epic: true, Stage: StageInReview, PR: &PR{}}, groupWaiting},
		{Task{Key: "MM-3", Epic: true, Stage: StageDone, JiraDone: true}, groupDone},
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
	st := getState(t, newServer(board, ""), "127.0.0.1:1234")
	order := []string{"Needs you", "Reviews", "Waiting on others", "In progress", "Needs clean-up", "Epics", "Not started", "Other repos", "Done"}
	var got []string
	for _, g := range st.Groups {
		got = append(got, g.Name)
		if g.ID != slug(g.Name) || g.Count != len(g.IDs) {
			t.Errorf("group %+v should have the slug of its name and a count of its items", g)
		}
	}
	if !slices.Equal(got, order) {
		t.Errorf("groups = %v, want %v", got, order)
	}
	if g, _ := st.group("needs-you"); g.Tone != "needs" {
		t.Errorf("Needs you should have the needs tone, got %q", g.Tone)
	}
}

func TestStateEpics(t *testing.T) {
	cfg := testConfig(t)
	board := NewBoard(cfg)
	tasks := buildTasks(cfg, sources{
		issues: map[string]JiraIssue{
			"MM-10": {Key: "MM-10", Summary: "Big epic", Epic: true},
			"MM-11": {Key: "MM-11", Summary: "My story", Parent: "MM-10", ParentSummary: "Big epic"},
			"MM-12": {Key: "MM-12", Summary: "Orphan story", Parent: "MM-99", ParentSummary: "Someone's epic"},
		},
	}, time.Now())
	board.snap = Snapshot{
		Tasks:   tasks,
		Epics:   buildEpics(cfg, tasks, map[string][]JiraIssue{"MM-10": {{Key: "MM-40", Summary: "Their story", Status: "Open", Assignee: "Jack"}}}),
		Updated: time.Now(),
	}
	h := newServer(board, "")
	st := getState(t, h, "127.0.0.1:1234")
	epic, ok := st.item("MM-10")
	if !ok || epic.Epic == nil || epic.Epic.Open != 2 || len(epic.Epic.Children) != 2 {
		t.Fatalf("epic item = %+v", epic)
	}
	if g, _ := st.group("epics"); !slices.Equal(g.IDs, []string{"MM-10"}) {
		t.Errorf("Epics should list the epic once: %v", g.IDs)
	}
	if g, _ := st.group("not-started"); slices.Contains(g.IDs, "MM-10") || !slices.Contains(g.IDs, "MM-11") {
		t.Errorf("an epic with no work of its own should not be in Not started: %v", g.IDs)
	}
	if child, _ := st.item("MM-11"); child.Parent == nil || child.Parent.Key != "MM-10" || !child.Parent.OnBoard {
		t.Errorf("child should link to its epic on the board: %+v", child.Parent)
	}
	if orphan, _ := st.item("MM-12"); orphan.Parent == nil || orphan.Parent.OnBoard || orphan.Parent.URL != cfg.issueURL("MM-99") {
		t.Errorf("a child of an epic that is not on the board should link to Jira: %+v", orphan.Parent)
	}
	var seen int
	for _, it := range st.Items {
		if it.ID == "MM-11" {
			seen++
		}
	}
	if seen != 1 {
		t.Errorf("MM-11 is in %d items, want 1", seen)
	}
	viewer := getState(t, h, "192.0.2.1:1234")
	if e, ok := viewer.item("MM-10"); !ok || e.Epic == nil || e.Controls.Start != "" {
		t.Error("a viewer should see the epics, read-only")
	}
}

func TestADFText(t *testing.T) {
	doc := `{"type":"doc","version":1,"content":[
		{"type":"paragraph","content":[{"type":"text","text":"Hello "},{"type":"mention","attrs":{"text":"@ana"}},{"type":"hardBreak"},{"type":"text","text":"again"}]},
		{"type":"bulletList","content":[
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"one"}]}]},
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"two"}]}]}]},
		{"type":"paragraph","content":[{"type":"inlineCard","attrs":{"url":"https://example.com/x"}}]}]}`
	want := "Hello @ana\nagain\n\n- one\n- two\n\nhttps://example.com/x"
	if got := adfText(json.RawMessage(doc)); got != want {
		t.Errorf("adfText = %q, want %q", got, want)
	}
	if got := adfText(json.RawMessage(`" plain text "`)); got != "plain text" {
		t.Errorf("plain string = %q", got)
	}
	for _, in := range []string{``, `null`, `{bad`} {
		if got := adfText(json.RawMessage(in)); got != "" {
			t.Errorf("adfText(%q) = %q, want empty", in, got)
		}
	}
	long := `"` + strings.Repeat("x", maxTextRunes+10) + `"`
	if got := []rune(adfText(json.RawMessage(long))); len(got) != maxTextRunes+1 {
		t.Errorf("long text has %d runes, want a cut at %d plus an ellipsis", len(got), maxTextRunes)
	}
}

func TestParseJiraDetail(t *testing.T) {
	var comments []string
	for i := range maxComments + 5 {
		comments = append(comments, fmt.Sprintf(`{"author":{"displayName":"Ana Ruiz"},"created":"2026-10-27T06:51:35.697-0700","body":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"c%d"}]}]}}`, i))
	}
	out := []byte(`{"key":"MM-1","fields":{"updated":"2026-10-27T06:51:35.697-0700",
		"status":{"name":"Closed","statusCategory":{"key":"done"}},
		"priority":{"name":"High"},"assignee":{"displayName":"Felipe M"},"reporter":null,"labels":["a","b"],
		"description":{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"Body"}]}]},
		"subtasks":[{"key":"MM-2","fields":{"summary":"Sub","status":{"name":"To Do","statusCategory":{"key":"new"}}}}],
		"comment":{"total":` + fmt.Sprint(maxComments+5) + `,"comments":[` + strings.Join(comments, ",") + `]}}}`)
	d, err := parseJiraDetail(out)
	if err != nil {
		t.Fatal(err)
	}
	if d.Key != "MM-1" || d.Status != "Closed" || !d.Done || d.Priority != "High" || d.Assignee != "Felipe M" || d.Reporter != "" ||
		d.Description != "Body" || !slices.Equal(d.Labels, []string{"a", "b"}) || d.Updated != "2026-10-27T13:51:35Z" {
		t.Errorf("detail = %+v", d)
	}
	if len(d.Subtasks) != 1 || d.Subtasks[0] != (JiraSubtask{Key: "MM-2", Summary: "Sub", Status: "To Do"}) {
		t.Errorf("subtasks = %+v", d.Subtasks)
	}
	if len(d.Comments) != maxComments || d.CommentsAll != maxComments+5 || d.Comments[0].Body != "c5" || d.Comments[maxComments-1].Body != fmt.Sprintf("c%d", maxComments+4) {
		t.Errorf("comments keep the latest %d of %d: first %q, got %d of %d", maxComments, maxComments+5, d.Comments[0].Body, len(d.Comments), d.CommentsAll)
	}
	if _, err := parseJiraDetail([]byte("nope")); err == nil {
		t.Error("bad JSON should fail")
	}
}

func TestParsePRDetail(t *testing.T) {
	out := []byte(`{"title":"T","state":"OPEN","isDraft":true,"headRefName":"feat","baseRefName":"main","changedFiles":3,"additions":10,"deletions":2,
		"reviewDecision":"CHANGES_REQUESTED","updatedAt":"2026-10-27T13:51:35Z",
		"latestReviews":[{"author":{"login":"tom"},"state":"CHANGES_REQUESTED"},{"author":{"login":"ana"},"state":"APPROVED"}],
		"reviewRequests":[{"__typename":"User","login":"tom"},{"__typename":"Team","name":"Core","slug":"core"}],
		"statusCheckRollup":[
			{"__typename":"CheckRun","name":"build","workflowName":"CI","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-10-27T10:00:00Z","completedAt":"2026-10-27T10:01:42Z","detailsUrl":"https://x/1"},
			{"__typename":"CheckRun","name":"lint","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-10-27T10:00:00Z","completedAt":"2026-10-27T10:00:31Z"},
			{"__typename":"CheckRun","name":"e2e","status":"IN_PROGRESS"},
			{"__typename":"CheckRun","name":"docs","status":"COMPLETED","conclusion":"SKIPPED"},
			{"__typename":"StatusContext","context":"ci/legacy","state":"PENDING","targetUrl":"https://x/2"}]}`)
	d, err := parsePRDetail(out)
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "T" || !d.Draft || d.Branch != "feat" || d.Base != "main" || d.Files != 3 || d.Additions != 10 || d.Deletions != 2 || d.Review != "CHANGES_REQUESTED" {
		t.Errorf("detail = %+v", d)
	}
	wantChecks := []PRCheck{
		{Name: "CI / build", State: "ok", Detail: "1m 42s", URL: "https://x/1"},
		{Name: "lint", State: "fail", Detail: "31s"},
		{Name: "e2e", State: "run", Detail: "in progress"},
		{Name: "docs", State: "skip", Detail: "skipped"},
		{Name: "ci/legacy", State: "run", Detail: "pending", URL: "https://x/2"},
	}
	if !slices.Equal(d.Checks, wantChecks) {
		t.Errorf("checks = %+v, want %+v", d.Checks, wantChecks)
	}
	wantReviewers := []PRReviewer{{"tom", "changes"}, {"ana", "approved"}, {"Core", "pending"}}
	if !slices.Equal(d.Reviewers, wantReviewers) {
		t.Errorf("reviewers = %+v, want %+v (a requested reviewer who already reviewed shows once)", d.Reviewers, wantReviewers)
	}
}

func TestParsePlanSteps(t *testing.T) {
	got := parsePlanSteps([]byte("---\nstatus: approved\n---\n# Plan\n- [ ] first\n  * [x] second  \n- plain bullet\n- [X] third\n"))
	want := []PlanStep{{"first", false}, {"second", true}, {"third", true}}
	if !slices.Equal(got, want) {
		t.Errorf("steps = %+v, want %+v", got, want)
	}
}

func TestTTLCache(t *testing.T) {
	now := time.Now()
	c := newTTLCache[int](time.Minute)
	c.now = func() time.Time { return now }
	calls := 0
	load := func() (int, error) { calls++; return calls, nil }
	get := func(stamp string) int {
		v, err := c.get("k", stamp, load)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if get("a") != 1 || get("a") != 1 || calls != 1 {
		t.Errorf("a second read inside the limit should use the cache, calls = %d", calls)
	}
	if get("b") != 2 {
		t.Error("a new stamp should load again")
	}
	now = now.Add(time.Minute + time.Second)
	if get("b") != 3 {
		t.Error("an entry older than the limit should load again")
	}
	boom := errors.New("boom")
	fail := true
	flaky := func() (int, error) {
		if fail {
			return 0, boom
		}
		return 9, nil
	}
	if _, err := c.get("e", "s", flaky); !errors.Is(err, boom) {
		t.Errorf("error = %v", err)
	}
	fail = false
	if v, err := c.get("e", "s", flaky); err != nil || v != 9 {
		t.Errorf("an error should not be kept: %d %v", v, err)
	}
}

func TestTTLCacheSharesLoads(t *testing.T) {
	c := newTTLCache[int](time.Minute)
	var calls atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			v, err := c.get("k", "s", func() (int, error) {
				calls.Add(1)
				<-release
				return 7, nil
			})
			if err != nil || v != 7 {
				t.Errorf("got %d %v", v, err)
			}
		})
	}
	for c.m["k"] == nil {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("%d loads, want the callers to share one", n)
	}
}

func detailBoard(t *testing.T) (*Board, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	board := NewBoard(testConfig(t))
	var jiraCalls, prCalls atomic.Int32
	board.loadJira = func(ctx context.Context, key string) (JiraDetail, error) {
		jiraCalls.Add(1)
		if key == "MM-2" {
			return JiraDetail{}, errors.New("acli is down")
		}
		return JiraDetail{Key: key, Status: "In Progress"}, nil
	}
	board.loadPR = func(ctx context.Context, repo string, n int) (PRDetail, error) {
		prCalls.Add(1)
		return PRDetail{Title: fmt.Sprintf("%s#%d", repo, n)}, nil
	}
	updated := time.Now()
	board.snap = Snapshot{
		Tasks: []Task{
			{Key: "MM-1", Updated: updated, PR: &PR{Repo: "o/mm", Number: 5, HeadSHA: "abc", UpdatedAt: updated}},
			{Key: "MM-2", Updated: updated, PR: &PR{Repo: "o/mm", Number: 6, UpdatedAt: updated}},
			{Key: "o/mm#7", NoTicket: true, PR: &PR{Repo: "o/mm", Number: 7}},
			{Key: "MM-3", JiraMissing: true},
		},
		Reviews:  []PRLink{{Repo: "o/other", Number: 9, Key: "MM-9", UpdatedAt: updated}},
		OtherPRs: []PRLink{{Repo: "o/else", Number: 10, UpdatedAt: updated}},
		Updated:  updated,
	}
	return board, &jiraCalls, &prCalls
}

func TestDetailRequest(t *testing.T) {
	board, _, _ := detailBoard(t)
	cases := []struct {
		id       string
		jira     string
		repo     string
		number   int
		wantable bool
	}{
		{"MM-1", "MM-1", "o/mm", 5, true},
		{"o/mm#7", "", "o/mm", 7, true},
		{"MM-3", "", "", 0, true},
		{"o/other#9", "MM-9", "o/other", 9, true},
		{"o/else#10", "", "o/else", 10, true},
		{"MM-404", "", "", 0, false},
	}
	for _, c := range cases {
		req, ok := board.detailFor(c.id)
		if ok != c.wantable || req.jiraKey != c.jira || req.repo != c.repo || req.number != c.number {
			t.Errorf("%s: %+v %v", c.id, req, ok)
		}
	}
}

func TestDetailEndpoint(t *testing.T) {
	board, jiraCalls, prCalls := detailBoard(t)
	h := newServer(board, "")
	get := func(remote, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/detail?id="+url.QueryEscape(id), nil)
		req.Host = "localhost"
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const local = "127.0.0.1:1234"
	if rec := get("192.0.2.1:1234", "MM-1"); rec.Code != http.StatusForbidden {
		t.Errorf("viewer: %d, want 403", rec.Code)
	}
	if rec := get(local, "MM-404"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id: %d, want 404", rec.Code)
	}
	if jiraCalls.Load()+prCalls.Load() != 0 {
		t.Error("a refused or unknown request must not call acli or gh")
	}

	var d TaskDetail
	for range 2 {
		rec := get(local, "MM-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("detail: %d %s", rec.Code, rec.Body)
		}
		d = TaskDetail{}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
	}
	if d.Jira == nil || d.Jira.Status != "In Progress" || d.PR == nil || d.PR.Title != "o/mm#5" {
		t.Errorf("detail = %+v", d)
	}
	if jiraCalls.Load() != 1 || prCalls.Load() != 1 {
		t.Errorf("two requests made %d Jira and %d GitHub calls, want 1 each", jiraCalls.Load(), prCalls.Load())
	}

	var partial TaskDetail
	json.Unmarshal(get(local, "MM-2").Body.Bytes(), &partial)
	if partial.Jira != nil || !strings.Contains(partial.JiraError, "acli is down") || partial.PR == nil {
		t.Errorf("a Jira failure should leave the PR half in place: %+v", partial)
	}
	var unknown TaskDetail
	json.Unmarshal(get(local, "MM-3").Body.Bytes(), &unknown)
	if unknown.Jira != nil || unknown.PR != nil || unknown.JiraError != "" {
		t.Errorf("a task Jira does not know needs no calls: %+v", unknown)
	}

	board.mu.Lock()
	board.snap.Tasks[0].Updated = board.snap.Tasks[0].Updated.Add(time.Minute)
	board.mu.Unlock()
	get(local, "MM-1")
	if jiraCalls.Load() != 3 || prCalls.Load() != 2 {
		t.Errorf("a newer Updated should reload Jira only: %d Jira, %d GitHub calls", jiraCalls.Load(), prCalls.Load())
	}
}

func TestIndexBootState(t *testing.T) {
	board := NewBoard(testConfig(t))
	board.snap = Snapshot{
		Tasks:   []Task{{Key: "MM-1", Summary: `</script><b>"x"`, Stage: StageCIFailing}},
		Updated: time.Now(),
	}
	h := newServer(board, "")
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "localhost"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	page := rec.Body.String()
	_, rest, ok := strings.Cut(page, `<script id="boot" type="application/json">`)
	if !ok {
		t.Fatalf("no boot data in the page:\n%s", page)
	}
	raw, _, _ := strings.Cut(rest, "</script>")
	var st viewState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatalf("boot data %q: %v", raw, err)
	}
	if it, ok := st.item("MM-1"); !ok || it.Title != `</script><b>"x"` || !st.CanAct {
		t.Errorf("boot state = %+v", st)
	}
	for _, f := range []string{"app.js", "app.css", "rail.js"} {
		if !regexp.MustCompile(`/static/` + regexp.QuoteMeta(f) + `\?v=[0-9a-f]{8}`).MatchString(page) {
			t.Errorf("page should link %s with a content version", f)
		}
	}
	for _, f := range []string{"app.js", "app.css", "rail.js", "settings.js"} {
		req := httptest.NewRequest("GET", "/static/"+f, nil)
		req.Host = "localhost"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("/static/%s: %d, %d bytes", f, rec.Code, rec.Body.Len())
		}
	}
}

func TestEmbedSetting(t *testing.T) {
	base := `{"project_keys":["MM"],"jira":{"base_url":"https://x.atlassian.net"},"repos":[{"name":"a/b"}]`
	cfg, err := parseConfig([]byte(base + `}`))
	if err != nil || cfg.EmbedSourcePages {
		t.Fatalf("default: %v %v", cfg.EmbedSourcePages, err)
	}
	if raw, _ := json.Marshal(cfg); strings.Contains(string(raw), "embed_source_pages") {
		t.Errorf("the default should not be written to the file: %s", raw)
	}
	cfg, err = parseConfig([]byte(base + `,"embed_source_pages":true}`))
	if err != nil || !cfg.EmbedSourcePages {
		t.Fatalf("on: %v %v", cfg.EmbedSourcePages, err)
	}
	board := NewBoard(cfg)
	if st := getState(t, newServer(board, ""), "127.0.0.1:1"); !st.Embed {
		t.Error("state should carry the embed setting")
	}
	req := httptest.NewRequest("GET", "/settings", nil)
	req.Host = "localhost"
	req.RemoteAddr = "127.0.0.1:1"
	rec := httptest.NewRecorder()
	newServer(board, "/tmp/taskboard.json").ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `<input type="checkbox" id="embed_source_pages" checked>`) {
		t.Error("settings page should show the checkbox as checked")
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
