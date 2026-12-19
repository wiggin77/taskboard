package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

type Ticket struct {
	Key           string
	Summary       string
	Status        string
	Done          bool
	Updated       time.Time
	Epic          bool
	Parent        string
	ParentSummary string
	Assignee      string
	Priority      string
}

const jiraEpicLevel = 1

type jiraIssueType struct {
	Name           string `json:"name"`
	HierarchyLevel int    `json:"hierarchyLevel"`
}

type jiraIssueJSON struct {
	Key    string `json:"key"`
	Fields struct {
		Summary string `json:"summary"`
		Updated string `json:"updated"`
		Status  struct {
			Name           string `json:"name"`
			StatusCategory struct {
				Key string `json:"key"`
			} `json:"statusCategory"`
		} `json:"status"`
		IssueType *jiraIssueType `json:"issuetype"`
		Parent    *struct {
			Key    string `json:"key"`
			Fields struct {
				Summary   string         `json:"summary"`
				IssueType *jiraIssueType `json:"issuetype"`
			} `json:"fields"`
		} `json:"parent"`
		Assignee *struct {
			DisplayName string `json:"displayName"`
		} `json:"assignee"`
		Priority *struct {
			Name string `json:"name"`
		} `json:"priority"`
	} `json:"fields"`
}

func (j jiraIssueJSON) issue() Ticket {
	updated, _ := time.Parse(jiraTimeLayout, j.Fields.Updated)
	is := Ticket{
		Key:     j.Key,
		Summary: j.Fields.Summary,
		Status:  j.Fields.Status.Name,
		Done:    j.Fields.Status.StatusCategory.Key == "done",
		Updated: updated,
		Epic:    j.Fields.IssueType != nil && j.Fields.IssueType.HierarchyLevel == jiraEpicLevel,
	}
	// A subtask's parent is a story, not an epic.
	if p := j.Fields.Parent; p != nil && p.Fields.IssueType != nil && p.Fields.IssueType.HierarchyLevel == jiraEpicLevel {
		is.Parent, is.ParentSummary = p.Key, p.Fields.Summary
	}
	if a := j.Fields.Assignee; a != nil {
		is.Assignee = a.DisplayName
	}
	if p := j.Fields.Priority; p != nil && p.Name != "Unset" {
		is.Priority = p.Name
	}
	return is
}

const jiraTimeLayout = "2006-01-02T15:04:05.000-0700"

// acli rejects parent as a search field, so parents come from jiraGet.
func jiraSearch(ctx context.Context, jql string) ([]Ticket, error) {
	out, err := runCmd(ctx, "", "acli", "jira", "workitem", "search",
		"--jql", jql, "--fields", "key,summary,status,issuetype,priority", "--paginate", "--json")
	if err != nil {
		return nil, err
	}
	return decodeIssues(out)
}

func jiraChildren(ctx context.Context, epic string) ([]Ticket, error) {
	out, err := runCmd(ctx, "", "acli", "jira", "workitem", "search",
		"--jql", "parent = "+epic+" ORDER BY updated DESC", "--fields", "key,summary,status,issuetype,assignee,priority", "--paginate", "--json")
	if err != nil {
		return nil, err
	}
	return decodeIssues(out)
}

func decodeIssues(out []byte) ([]Ticket, error) {
	var raw []jiraIssueJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	issues := make([]Ticket, len(raw))
	for i, r := range raw {
		issues[i] = r.issue()
	}
	return issues, nil
}

// jiraGet returns ok=false when the issue does not exist or is not visible to the user.
func jiraGet(ctx context.Context, key string) (Ticket, bool, error) {
	out, err := runCmd(ctx, "", "acli", "jira", "workitem", "view", key,
		"--fields", "summary,status,updated,issuetype,parent,assignee,priority", "--json")
	if err != nil {
		if isNotFound(err) {
			return Ticket{}, false, nil
		}
		return Ticket{}, false, err
	}
	var raw jiraIssueJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return Ticket{}, false, err
	}
	return raw.issue(), true, nil
}

// acli's errors can quote the key, so a 404 inside a key such as MM-4040 must not count as one.
var notFoundCode = regexp.MustCompile(`(^|[^\w-])404([^\w-]|$)`)

// isNotFound is false for a missing acli, whose "executable file not found" would otherwise mark every issue missing.
func isNotFound(err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "does not exist") || notFoundCode.MatchString(msg)
}
