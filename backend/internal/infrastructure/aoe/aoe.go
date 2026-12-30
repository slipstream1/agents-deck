// Package aoe reads aoe (Agent of Empires) through its daemon's API on a Unix
// socket: the live sessions, each in a tmux session of its own.
package aoe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/domain/redact"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/claude"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/testguard"
)

const (
	maxAnswer = 8 << 20
	maxName   = 80 // characters of a session's title, as Orca's are cut
)

// ErrNotRunning: aoe has no socket, or nothing answers on it.
var ErrNotRunning = errors.New("aoe isn't running")

// The deck types into the session with this name, so it may hold nothing tmux reads as part of a target.
var tmuxName = regexp.MustCompile(`^aoe_[\p{L}\p{M}\p{N}_-]+$`)

// Session is a live aoe session that has a terminal. Its title is fit to show,
// and ClaudeID, which becomes part of a path, is a session id or "".
type Session struct {
	ID, Profile, Title, Tool, Path, Status, ClaudeID, Tmux string
	Sandboxed                                              bool
	// Asks: Claude's transcript shows a question or a plan nobody has answered
	// yet. The deck sets it: aoe 1.31.0 calls such a session Idle.
	Asks bool
}

// State is what the session does: aoe's status, but Waiting while it asks.
func (s Session) State() string {
	if s.Asks && (s.Status == "Idle" || s.Status == "Running" || s.Status == "Starting") {
		return "Waiting"
	}
	return s.Status
}

// Key names the session across profiles, which can repeat an id.
func (s Session) Key() string { return s.Profile + "/" + s.ID }

// List is aoe's live sessions. Incomplete: aoe may have left some out.
type List struct {
	Sessions   []Session
	Incomplete bool
}

// SocketPath is the socket in the first of aoe's folders that has one, "" if none does.
func SocketPath() string {
	home, _ := os.UserHomeDir()
	var paths []string
	// aoe ignores a relative XDG_CONFIG_HOME.
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		paths = append(paths, filepath.Join(xdg, "agent-of-empires", "daemon", "api.sock"))
	}
	paths = append(paths,
		filepath.Join(home, ".config", "agent-of-empires", "daemon", "api.sock"),
		filepath.Join(home, ".agent-of-empires", "daemon", "api.sock"))
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// realHome is the user's home folder as the system has it, whatever HOME says.
var realHome = func() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.HomeDir
}

// Client talks to aoe over its socket.
type Client struct {
	Socket string // "" = SocketPath()
}

// Live lists the sessions aoe has running. Structured ones, which have no terminal, are left out.
func (c Client) Live(ctx context.Context) (List, error) {
	socket := c.Socket
	if socket == "" {
		socket = SocketPath()
		// Under a test, a client must be given a socket of the test's own.
		if strings.HasPrefix(socket, realHome()+string(filepath.Separator)) {
			testguard.Refuse("the user's own aoe")
		}
	}
	client := http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}
	// aoe refuses a Host it doesn't know, on its socket too.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/api/sessions?state=live", nil)
	if err != nil {
		return List{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return List{}, ctx.Err()
		}
		return List{}, ErrNotRunning
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return List{}, fmt.Errorf("aoe sessions: HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if ctx.Err() != nil {
		return List{}, ctx.Err()
	}
	if err != nil {
		return List{}, fmt.Errorf("aoe sessions: %w", err)
	}
	if len(body) > maxAnswer {
		return List{}, errors.New("aoe sessions: the answer is too large")
	}
	return decode(body)
}

func decode(body []byte) (List, error) {
	var r struct {
		Sessions []struct {
			ID        string `json:"id"`
			Profile   string `json:"profile"`
			Title     string `json:"title"`
			Tool      string `json:"tool"`
			Path      string `json:"project_path"`
			Status    string `json:"status"`
			ClaudeID  string `json:"agent_session_id"`
			Sandboxed bool   `json:"is_sandboxed"`
			Pane      struct {
				Tmux string `json:"tmux_session"`
			} `json:"agent_pane"`
		} `json:"sessions"`
		Incomplete bool `json:"incomplete"`
	}
	// The decoder's error is dropped: it can quote the answer.
	if json.Unmarshal(body, &r) != nil {
		return List{}, errors.New("aoe sessions: unreadable answer")
	}
	out := List{Incomplete: r.Incomplete}
	for _, s := range r.Sessions {
		if s.Pane.Tmux == "" {
			continue
		}
		if !tmuxName.MatchString(s.Pane.Tmux) {
			s.Pane.Tmux = ""
		}
		if !claude.IsSessionID(s.ClaudeID) {
			s.ClaudeID = ""
		}
		out.Sessions = append(out.Sessions, Session{ID: s.ID, Profile: s.Profile, Title: redact.Clip(visible(s.Title), maxName), Tool: s.Tool,
			Path: s.Path, Status: s.Status, ClaudeID: s.ClaudeID, Tmux: s.Pane.Tmux, Sandboxed: s.Sandboxed})
	}
	return out, nil
}
