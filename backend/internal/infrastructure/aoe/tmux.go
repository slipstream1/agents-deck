package aoe

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/infrastructure/proc"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/testguard"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/tmux"
)

var timeout = 5 * time.Second

// run runs tmux on the server its flags name; none: the user's default one.
func run(server []string, args ...string) (string, error) {
	if len(server) == 0 {
		testguard.Refuse("the user's default tmux server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tmux.Bin, append(append([]string{}, server...), args...)...)
	// A $TMUX the deck was started with would stand in for the default server.
	cmd.Env = append(os.Environ(), "TMUX=")
	proc.Tidy(cmd)
	out, err := proc.Timed(cmd, (*exec.Cmd).Output)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return strings.TrimRight(string(out), "\n"), err
}

func describe(err error) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return errors.New(strings.TrimSpace(string(ee.Stderr)))
	}
	return err
}

// window index, pane index, pane id, pane_in_mode, pane_dead
var paneLine = regexp.MustCompile(`^(\d+) (\d+) (%\d+) (\d+) ([01])$`)

// firstPane is the first pane of the first window of the session called name:
// its id, and whether it is in a mode (copy mode and the like).
func firstPane(server []string, name string) (id string, inMode bool, err error) {
	if !tmuxName.MatchString(name) {
		return "", false, ErrNoPane
	}
	// The colon matters: without it tmux matches the name by prefix.
	out, err := run(server, "list-panes", "-s", "-t", "="+name+":",
		"-F", "#{window_index} #{pane_index} #{pane_id} #{pane_in_mode} #{pane_dead}")
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		return "", false, ErrNoPane // tmux answered: no such session, or no server
	}
	if err != nil {
		return "", false, err
	}
	var first []string
	var window, index int
	for _, l := range strings.Split(out, "\n") {
		m := paneLine.FindStringSubmatch(l)
		if m == nil {
			return "", false, ErrNoPane
		}
		w, _ := strconv.Atoi(m[1])
		p, _ := strconv.Atoi(m[2])
		if first == nil || w < window || w == window && p < index {
			first, window, index = m, w, p
		}
	}
	if first[5] != "0" {
		return "", false, ErrNoPane
	}
	return first[3], first[4] != "0", nil
}
