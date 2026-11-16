package main

import (
	"slices"
	"strings"
	"time"
)

// The view model is what the page reads. It is built from a Snapshot on each request, because what a
// request may do (CanAct, Native) depends on who asks, and holds no data the sources did not give.

type railGroup struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Tone  string `json:"tone,omitempty"`
	Count int    `json:"count"`
}

type viewGroup struct {
	railGroup
	IDs    []string `json:"ids"`
	CanAdd bool     `json:"canAdd,omitempty"`
}

type viewJira struct {
	Key     string `json:"key"`
	URL     string `json:"url"`
	Status  string `json:"status,omitempty"`
	Missing bool   `json:"missing,omitempty"`
}

type viewParent struct {
	Key     string `json:"key"`
	Summary string `json:"summary,omitempty"`
	URL     string `json:"url"`
	OnBoard bool   `json:"onBoard,omitempty"`
}

// viewPRInfo.State is open, merged or closed; Review is approved, changes or empty; CI is passing, failing, pending or empty.
type viewPRInfo struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
	State  string `json:"state"`
	Draft  bool   `json:"draft,omitempty"`
	Review string `json:"review,omitempty"`
	CI     string `json:"ci,omitempty"`
}

type viewPlan struct {
	Approved bool   `json:"approved"`
	URL      string `json:"url"`
	GitHub   string `json:"github,omitempty"`
}

type viewWorktree struct {
	Dir  string `json:"dir"`
	Path string `json:"path"`
}

type viewEpic struct {
	Open     int         `json:"open"`
	Done     int         `json:"done"`
	Children []EpicChild `json:"children,omitempty"`
}

// viewItem is one task or one PR row. ID is the task key or PRLink.ID(), and both are unique on a board.
type viewItem struct {
	ID       string        `json:"id"`
	Kind     string        `json:"kind"`
	Key      string        `json:"key,omitempty"`
	Title    string        `json:"title"`
	Stage    string        `json:"stage"`
	Tone     string        `json:"tone"`
	Updated  string        `json:"updated,omitempty"`
	Repo     string        `json:"repo,omitempty"`
	Jira     *viewJira     `json:"jira,omitempty"`
	Parent   *viewParent   `json:"parent,omitempty"`
	PR       *viewPRInfo   `json:"pr,omitempty"`
	Plan     *viewPlan     `json:"plan,omitempty"`
	Worktree *viewWorktree `json:"worktree,omitempty"`
	Session  bool          `json:"session,omitempty"`
	Track    []Stop        `json:"track,omitempty"`
	Epic     *viewEpic     `json:"epic,omitempty"`
	Author   string        `json:"author,omitempty"`
	Meta     string        `json:"meta,omitempty"`
	NoTicket bool          `json:"noTicket,omitempty"`
	Controls controls      `json:"controls"`
}

type viewState struct {
	Version    string      `json:"version"`
	Updated    string      `json:"updated"`
	Refreshing bool        `json:"refreshing"`
	Errors     []string    `json:"errors,omitempty"`
	Notices    []string    `json:"notices,omitempty"`
	AsOf       []string    `json:"asOf,omitempty"`
	CanAct     bool        `json:"canAct"`
	Native     bool        `json:"native"`
	Embed      bool        `json:"embed"`
	Stations   []string    `json:"stations"`
	Highlights []string    `json:"highlights"`
	Groups     []viewGroup `json:"groups"`
	Items      []viewItem  `json:"items"`
}

// railState is all the pages without the board need to draw the left menu.
type railState struct {
	Groups      []railGroup `json:"groups"`
	Highlighted int         `json:"highlighted"`
}

func ciKey(s CIState) string {
	switch s {
	case CIPassing:
		return "passing"
	case CIFailing:
		return "failing"
	case CIPending:
		return "pending"
	}
	return ""
}

func reviewKey(decision string) string {
	switch decision {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes"
	}
	return ""
}

func timeKey(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func taskItem(t Task, epics map[string]EpicGroup, ab abilities) viewItem {
	it := viewItem{
		ID: t.Key, Kind: "task", Key: t.DisplayKey(), Title: t.Summary, Stage: t.StageLabel(), Tone: t.Tone(),
		Updated: timeKey(t.Updated), NoTicket: t.NoTicket, Session: t.Session != nil, Track: t.Track(),
		Controls: taskControls(t, ab),
	}
	if it.Title == "" {
		it.Title = t.Key
	}
	switch {
	case t.PR != nil:
		it.Repo = t.PR.Repo
	case t.Worktree != nil:
		it.Repo = t.Worktree.Repo
	case t.Plan != nil:
		it.Repo = t.Plan.Repo
	}
	if !t.NoTicket {
		it.Jira = &viewJira{Key: t.Key, URL: t.JiraURL, Status: t.JiraStatus, Missing: t.JiraMissing}
	}
	if t.Parent != "" {
		_, onBoard := epics[t.Parent]
		it.Parent = &viewParent{Key: t.Parent, Summary: t.ParentSummary, URL: t.ParentURL, OnBoard: onBoard}
	}
	if pr := t.PR; pr != nil {
		it.PR = &viewPRInfo{Number: pr.Number, URL: pr.URL, Repo: pr.Repo, Branch: pr.Branch, State: strings.ToLower(pr.State),
			Draft: pr.Draft, Review: reviewKey(pr.Review), CI: ciKey(pr.CI)}
	}
	if p := t.Plan; p != nil {
		it.Plan = &viewPlan{Approved: p.Approved, URL: "/plan/" + t.Key, GitHub: p.GitHubURL()}
	}
	if w := t.Worktree; w != nil {
		it.Worktree = &viewWorktree{Dir: w.Dir(), Path: shortenHome(w.Path)}
	}
	if g, ok := epics[t.Key]; ok {
		it.Epic = &viewEpic{Open: g.Open, Done: g.Done, Children: g.Children}
	} else if t.Epic {
		it.Epic = &viewEpic{}
	}
	return it
}

func prItem(l PRLink, ab abilities) viewItem {
	state := strings.ToLower(l.State)
	if state == "" {
		state = "open"
	}
	it := viewItem{
		ID: l.ID(), Kind: "pr", Title: l.Title, Stage: l.StageLabel(), Tone: l.Tone(), Updated: timeKey(l.UpdatedAt),
		Repo: l.Repo, Author: l.Author, Meta: l.Meta(), Controls: prControls(l, ab),
		PR: &viewPRInfo{Number: l.Number, URL: l.URL, Repo: l.Repo, State: state, Draft: l.Draft},
	}
	if l.Key != "" {
		it.Jira = &viewJira{Key: l.Key, URL: l.JiraURL}
	}
	if l.Review != nil {
		it.Session = l.Review.Session != nil
		if w := l.Review.Worktree; w != nil {
			it.Worktree = &viewWorktree{Dir: w.Dir(), Path: shortenHome(w.Path)}
		}
	}
	return it
}

// buildState lists groups in sectionOrder and leaves out empty ones. An epic with work of its own is in
// its stage group and in Epics, as one item.
func buildState(snap Snapshot, cfg *Config, ab abilities, highlights []string, refreshing bool) viewState {
	epics := map[string]EpicGroup{}
	for _, g := range snap.Epics {
		epics[g.Task.Key] = g
	}
	st := viewState{
		Version: snap.Version, Updated: timeKey(snap.Updated), Refreshing: refreshing, Errors: snap.Errors, Notices: snap.Notices, AsOf: snap.AsOf,
		CanAct: ab.CanAct, Native: ab.Native, Embed: cfg.EmbedSourcePages, Stations: stations,
		Highlights: highlights, Groups: []viewGroup{}, Items: []viewItem{},
	}
	if st.Highlights == nil {
		st.Highlights = []string{}
	}
	seen := map[string]bool{}
	add := func(it viewItem) string {
		if !seen[it.ID] {
			seen[it.ID] = true
			st.Items = append(st.Items, it)
		}
		return it.ID
	}
	byGroup := map[string][]string{}
	for _, t := range snap.Tasks {
		g := taskGroup(t)
		byGroup[g] = append(byGroup[g], add(taskItem(t, epics, ab)))
	}
	for _, name := range sectionOrder {
		ids := byGroup[name]
		switch name {
		case groupEpics:
			ids = nil
			for _, g := range snap.Epics {
				ids = append(ids, add(taskItem(g.Task, epics, ab)))
			}
		case sectionReviews:
			for _, l := range snap.Reviews {
				ids = append(ids, add(prItem(l, ab)))
			}
		case sectionOtherRepos:
			for _, l := range snap.OtherPRs {
				ids = append(ids, add(prItem(l, ab)))
			}
		}
		if len(ids) == 0 {
			continue
		}
		g := viewGroup{railGroup: railGroup{ID: slug(name), Name: name, Count: len(ids)}, IDs: ids, CanAdd: name == sectionOtherRepos && ab.CanAct}
		if name == groupNeedsYou {
			g.Tone = "needs"
		}
		st.Groups = append(st.Groups, g)
	}
	return st
}

func buildRail(st viewState) railState {
	r := railState{Groups: make([]railGroup, len(st.Groups)), Highlighted: 0}
	for i, g := range st.Groups {
		r.Groups[i] = g.railGroup
	}
	for _, it := range st.Items {
		if slices.Contains(st.Highlights, it.ID) {
			r.Highlighted++
		}
	}
	return r
}
