package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type Worktree struct {
	Repo   string
	Path   string
	Branch string
	Key    string
	Main   bool
	// Missing is a worktree git still lists whose folder was deleted.
	Missing bool
}

type Plan struct {
	Key      string
	Repo     string
	Path     string
	RelPath  string
	Branch   string
	Approved bool
	Backlog  bool
	ModTime  time.Time
}

func (w *Worktree) Dir() string { return filepath.Base(w.Path) }

func (p *Plan) GitHubURL() string {
	if p.Branch == "" {
		return ""
	}
	return "https://github.com/" + p.Repo + "/blob/" + p.Branch + "/" + p.RelPath
}

type Session struct {
	Key    string
	Target string
	Name   string
	// Repo is set on windows taskboard opened as repo sessions.
	Repo string
}

// commandWaitDelay bounds how long Output waits for a command's pipes once it exits or its context ends, so a child that
// keeps them open (such as a backgrounded ssh ControlPersist master) cannot hang a refresh or session action.
const commandWaitDelay = 5 * time.Second

func runCmd(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	out, err := runCmdOutput(ctx, dir, name, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// runCmdOutput also returns what a failing command printed, for commands such as gh api graphql that
// print partial results and still exit non-zero.
func runCmdOutput(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return runCommand(ctx, dir, name, args...)
}

// runCommand is replaced in tests, which never run real commands.
var runCommand = execCommand

func execCommand(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.WaitDelay = commandWaitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command itself succeeded; only a leftover child kept its pipes open.
		log.Printf("%s %s: closed pipes held open by a leftover child after %s", name, strings.Join(args, " "), commandWaitDelay)
		err = nil
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return out, fmt.Errorf("%s: %w: %s", name, err, msg)
		}
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

func listWorktrees(ctx context.Context, cfg *Config, repo RepoConfig) ([]Worktree, error) {
	out, err := runCmd(ctx, repo.Dir(), "git", "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	wts := parseWorktrees(out)
	for i := range wts {
		wts[i].Repo = repo.Name
		wts[i].Key = worktreeKey(cfg, repo, wts[i])
	}
	return wts, nil
}

// worktreeKey falls back to the folder name startPlan gives a ticket's worktree, since gh pr checkout
// leaves it on the PR's branch, which need not name the ticket.
func worktreeKey(cfg *Config, repo RepoConfig, wt Worktree) string {
	if key := cfg.findKey(wt.Branch); key != "" || wt.Main {
		return key
	}
	suffix, ok := strings.CutPrefix(filepath.Base(wt.Path), checkoutName(repo)+"-")
	if key := cfg.findKey(suffix); ok && strings.EqualFold(key, suffix) {
		return key
	}
	return ""
}

func parseWorktrees(out []byte) []Worktree {
	var wts []Worktree
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if dir, ok := strings.CutPrefix(line, "worktree "); ok {
			wts = append(wts, Worktree{Path: dir, Main: len(wts) == 0})
		} else if ref, ok := strings.CutPrefix(line, "branch "); ok && len(wts) > 0 {
			wts[len(wts)-1].Branch = strings.TrimPrefix(ref, "refs/heads/")
		} else if strings.HasPrefix(line, "prunable") && len(wts) > 0 {
			wts[len(wts)-1].Missing = true
		}
	}
	return wts
}

func findPlans(cfg *Config, repo RepoConfig, wts []Worktree) ([]Plan, error) {
	var plans []Plan
	for _, wt := range wts {
		dir := filepath.Join(wt.Path, repo.plansDir())
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			key := cfg.findKey(e.Name())
			if key == "" {
				continue
			}
			p := filepath.Join(dir, e.Name())
			info, err := e.Info()
			if err != nil {
				return nil, err
			}
			content, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			status := planStatus(content)
			plans = append(plans, Plan{
				Key:      key,
				Repo:     repo.Name,
				Path:     p,
				RelPath:  path.Join(filepath.ToSlash(repo.plansDir()), e.Name()),
				Branch:   wt.Branch,
				Approved: status == planApproved,
				Backlog:  status == planBacklog,
				ModTime:  info.ModTime(),
			})
		}
	}
	return plans, nil
}

const (
	planApproved = "approved"
	planBacklog  = "backlog"
)

// planStatus returns the lowercased status field of the plan's front matter, or "" when there is none.
func planStatus(content []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(content))
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "---" {
		return ""
	}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "---" {
			return ""
		}
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "status" {
			return strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
	return ""
}

// setPlanStatus sets status in the plan's front matter, adding the field or the whole block when missing.
func setPlanStatus(content []byte, status string) []byte {
	lines := strings.SplitAfter(string(content), "\n")
	nl := "\n"
	if strings.HasSuffix(lines[0], "\r\n") {
		nl = "\r\n"
	}
	end := 0
	if strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines) && end == 0; i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				end = i
			}
		}
	}
	if end == 0 {
		return []byte("---" + nl + "status: " + status + nl + "---" + nl + string(content))
	}
	for i := 1; i < end; i++ {
		if k, _, ok := strings.Cut(lines[i], ":"); ok && strings.TrimSpace(k) == "status" {
			lines[i] = k + ": " + status + nl
			return []byte(strings.Join(lines, ""))
		}
	}
	return []byte(lines[0] + "status: " + status + nl + strings.Join(lines[1:], ""))
}

// listWindows returns every tmux window once, skipping the linked sessions taskboard attaches through;
// Key is set only for windows named after a ticket.
func listWindows(ctx context.Context, cfg *Config) []Session {
	out, err := runCmd(ctx, "", "tmux", "list-windows", "-a", "-F", "#{session_name}:#{window_index}\t#{window_name}\t#{window_id}\t#{"+linkedMark+"}\t#{"+repoMark+"}")
	if err != nil {
		// tmux exits non-zero when no server is running, which just means no sessions.
		return nil
	}
	return parseWindows(cfg, out)
}

func parseWindows(cfg *Config, out []byte) []Session {
	var windows []Session
	seen := map[string]bool{}
	// Only newlines are trimmed: the last field is empty for unmarked windows, and TrimSpace would eat its tab.
	for line := range strings.SplitSeq(strings.TrimRight(string(out), "\r\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 || f[3] != "" || seen[f[2]] {
			continue
		}
		seen[f[2]] = true
		windows = append(windows, Session{
			Key:    cfg.findKey(f[1]),
			Target: f[0],
			Name:   f[1],
			Repo:   f[4],
		})
	}
	return windows
}

func ticketSessions(windows []Session) []Session {
	var sessions []Session
	for _, w := range windows {
		if w.Key != "" {
			sessions = append(sessions, w)
		}
	}
	return sessions
}

func splitTarget(target string) (session, index string) {
	i := strings.LastIndexByte(target, ':')
	if i < 0 {
		return target, ""
	}
	return target[:i], target[i+1:]
}
