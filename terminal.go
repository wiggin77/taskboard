package main

import (
	"context"
	"embed"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"
)

//go:embed static
var staticFS embed.FS

const closeNoSession websocket.StatusCode = 4404

type termData struct {
	ID       string
	Title    string
	StartURL string
	Start    bool
}

func (s *server) termTarget(id string) (termData, bool) {
	if t, ok := s.board.SessionTask(id); ok {
		return termData{ID: id, Title: t.Summary, StartURL: "/start/" + id}, true
	}
	if l, ok := s.board.Review(id); ok {
		return termData{ID: id, Title: l.Title, StartURL: "/review/start/" + id}, true
	}
	if w, ok := s.board.RepoWindow(id); ok {
		return termData{ID: id, Title: w.Repo}, true
	}
	return termData{}, false
}

// repoTermPage starts a new repo session from the browser terminal, which asks for its name.
func (s *server) repoTermPage(w http.ResponseWriter, r *http.Request) {
	if s.accessOf(r) < remote {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	repo, ok := s.board.Config().repo(r.PathValue("repo"))
	if !ok || repo.Path == "" {
		http.NotFound(w, r)
		return
	}
	render(w, r, "term.html", termData{Title: repo.Name, StartURL: "/repo/start/" + repo.Name, Start: true})
}

func (s *server) termPage(w http.ResponseWriter, r *http.Request) {
	if s.accessOf(r) < remote {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	d, ok := s.termTarget(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	d.Start = r.URL.Query().Get("start") == "1"
	render(w, r, "term.html", d)
}

func findWindow(ctx context.Context, cfg *Config, id string) (string, bool) {
	byKey := cfg.findKey(id) == id
	for _, w := range listWindows(ctx, cfg) {
		if byKey && w.Key == id || !byKey && w.Name == id {
			return w.Target, true
		}
	}
	return "", false
}

// window finds id's window now. A ticketless PR's can be a repo session named after its worktree instead.
func (s *server) window(ctx context.Context, cfg *Config, id string) (string, bool) {
	if t, ok := s.board.SessionTask(id); ok && t.NoTicket {
		if t, err := liveTask(ctx, cfg, t); err == nil && t.Session != nil {
			return t.Session.Target, true
		}
		return "", false
	}
	return findWindow(ctx, cfg, id)
}

type resize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// termSocket bridges a WebSocket to tmux attached through a new linked session. websocket.Accept refuses
// cross-origin upgrades, which matters because neither CORS nor the X-Taskboard header protect WebSockets.
func (s *server) termSocket(w http.ResponseWriter, r *http.Request) {
	if s.accessOf(r) < remote {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id := r.PathValue("id")
	if _, ok := s.termTarget(id); !ok {
		http.NotFound(w, r)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	cfg := s.board.Config()
	target, ok := s.window(ctx, cfg, id)
	if !ok {
		// The board offered Open because its snapshot still showed a session, so it is stale too.
		s.board.LocalChanged(ctx)
		conn.Close(closeNoSession, s.restartKind(ctx, cfg, id))
		return
	}
	linked, err := openLinked(ctx, target)
	if err != nil {
		conn.Close(websocket.StatusInternalError, truncate(err.Error(), 120))
		return
	}
	defer closeLinked(linked)

	f, stop, err := attachPTY(linked)
	if err != nil {
		conn.Close(websocket.StatusInternalError, truncate(err.Error(), 120))
		return
	}
	defer func() {
		f.Close()
		stop()
	}()

	// Hidden tabs run xterm.js's parser about once a minute, so output piles up for minutes of catch-up.
	// The page pauses while hidden; tmux, finding its terminal blocked, discards and redraws on resume.
	var paused atomic.Bool
	resumed := make(chan struct{}, 1)
	go func() {
		defer cancel()
		buf := make([]byte, 32<<10)
		for {
			for paused.Load() {
				select {
				case <-resumed:
				case <-ctx.Done():
					return
				}
			}
			n, err := f.Read(buf)
			if n > 0 && conn.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
				return
			}
			if err != nil {
				conn.Close(websocket.StatusNormalClosure, s.attachEnded(cfg, id))
				return
			}
		}
	}()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageText {
			switch string(data) {
			case "pause":
				paused.Store(true)
				continue
			case "resume":
				paused.Store(false)
				select {
				case resumed <- struct{}{}:
				default:
				}
				continue
			}
			var sz resize
			if json.Unmarshal(data, &sz) == nil && sz.Cols > 0 && sz.Rows > 0 {
				pty.Setsize(f, &pty.Winsize{Cols: sz.Cols, Rows: sz.Rows})
			}
			continue
		}
		if _, err := f.Write(data); err != nil {
			return
		}
	}
}

// attachPTY is replaced in tests, which never run real commands.
var attachPTY = func(linked string) (*os.File, func(), error) {
	cmd := exec.Command("tmux", "attach-session", "-t", "="+linked)
	cmd.Env = append(withoutEnv(os.Environ(), "TMUX"), "TERM=xterm-256color")
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		return nil, nil, err
	}
	return f, func() {
		cmd.Process.Kill()
		cmd.Wait()
	}, nil
}

// attachEnded tells a detach, where the window keeps running, from the window itself closing, which the
// board should show at once rather than at its next poll.
func (s *server) attachEnded(cfg *Config, id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, ok := s.window(ctx, cfg, id); ok {
		return "detached"
	}
	s.board.LocalChanged(ctx)
	return "ended"
}

// restartKind says whether starting again would resume an existing worktree or create one.
func (s *server) restartKind(ctx context.Context, cfg *Config, id string) string {
	if t, ok := s.board.SessionTask(id); ok {
		if t, err := liveTask(ctx, cfg, t); err == nil && t.Worktree != nil {
			return "resume"
		}
		return "start"
	}
	if l, ok := s.board.Review(id); ok {
		if l, err := liveReview(ctx, cfg, l); err == nil && l.Review != nil && l.Review.Worktree != nil {
			return "resume"
		}
	}
	return "start"
}

func withoutEnv(env []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
}

// WebSocket close reasons are limited to 123 bytes.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (s *server) static(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFileFS(w, r, staticFS, "static/"+r.PathValue("file"))
}
