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

// timeout is how long a tmux command may take; a test shortens it for one that hangs.
var timeout = func(command string) time.Duration { return 5 * time.Second }

// run runs tmux on the server its flags name; none: the user's default one.
func run(server []string, args ...string) (string, error) {
	if len(server) == 0 {
		testguard.Refuse("the user's default tmux server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout(args[0]))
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

// window index, pane index, pane id, pane_in_mode, pane_dead, pane_synchronized, pane_input_off
var paneLine = regexp.MustCompile(`^(\d+) (\d+) (%\d+) (\d+) ([01]) ([01]) ([01])$`)

// firstPane is the first pane of the first window of the session called name:
// its id, and why nothing may be typed into it (nil: it may).
func firstPane(server []string, name string) (id string, refusal, err error) {
	if !tmuxName.MatchString(name) {
		return "", nil, ErrNoPane
	}
	// The colon matters: without it tmux matches the name by prefix.
	out, err := run(server, "list-panes", "-s", "-t", "="+name+":",
		"-F", "#{window_index} #{pane_index} #{pane_id} #{pane_in_mode} #{pane_dead} #{pane_synchronized} #{pane_input_off}")
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		return "", nil, ErrNoPane // tmux answered: no such session, or no server
	}
	if err != nil {
		return "", nil, err
	}
	var first []string
	var window, index int
	for _, l := range strings.Split(out, "\n") {
		m := paneLine.FindStringSubmatch(l)
		if m == nil {
			return "", nil, ErrNoPane
		}
		w, _ := strconv.Atoi(m[1])
		p, _ := strconv.Atoi(m[2])
		if first == nil || w < window || w == window && p < index {
			first, window, index = m, w, p
		}
	}
	if first[5] != "0" {
		return "", nil, ErrNoPane
	}
	switch {
	case first[4] != "0":
		refusal = ErrCopyMode
	case first[6] != "0":
		refusal = ErrSynchronized
	case first[7] != "0":
		refusal = ErrInputOff
	}
	return first[3], refusal, nil
}
