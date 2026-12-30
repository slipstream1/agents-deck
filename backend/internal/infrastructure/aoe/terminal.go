package aoe

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"

	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/terminal"
)

var (
	// ErrNoPane: there is no live pane the deck is sure is this session's.
	ErrNoPane = errors.New("this aoe session has no live pane")
	// ErrCopyMode: keys would go to tmux, not to the agent.
	ErrCopyMode = errors.New("the pane is in tmux copy mode: leave it, then try again")
	// ErrSynchronized: tmux would type into the window's other panes too.
	ErrSynchronized = errors.New("this window types into all its panes (synchronize-panes): turn that off, or answer it in aoe")
	// ErrInputOff: tmux would drop the keys and report success.
	ErrInputOff = errors.New("the pane's input is turned off: turn it on, then try again")
	// ErrNoWindow: aoe's sessions run detached.
	ErrNoWindow = errors.New("this session has no window to show: open it in aoe")
)

// Adapter is the terminal port's adapter for aoe. A handle's ID is the
// session's tmux name; every action looks its pane up again. aoe runs its
// agents: Kill refuses.
type Adapter struct {
	Server   []string // tmux flags naming the server; nil: the default one
	Sessions func() ([]Session, error)
}

var _ terminal.App = Adapter{}

// pressable are the keys tmux names as the port does.
var pressable = map[terminal.Key]bool{
	terminal.Enter: true, terminal.Escape: true, terminal.Tab: true,
	terminal.Up: true, terminal.Down: true,
}

func (t Adapter) pane(h terminal.Handle) (id string, refusal, err error) {
	if err := h.For("aoe"); err != nil {
		return "", nil, err
	}
	return firstPane(t.Server, h.ID)
}

// typeable is the pane to type into.
func (t Adapter) typeable(h terminal.Handle) (string, error) {
	id, refusal, err := t.pane(h)
	if err == nil {
		err = refusal
	}
	return id, err
}

// Paste types text as one paste, as tmux.Paste does.
func (t Adapter) Paste(h terminal.Handle, text string) error {
	id, err := t.typeable(h)
	if err != nil {
		return err
	}
	buf := "agentsdeck-" + h.ID
	if _, err := run(t.Server, "set-buffer", "-b", buf, "--", text); err != nil {
		return describe(err)
	}
	if _, err := run(t.Server, "paste-buffer", "-p", "-r", "-d", "-b", buf, "-t", id); err != nil {
		_, _ = run(t.Server, "delete-buffer", "-b", buf)
		return describe(err)
	}
	return nil
}

// Send types text, then presses keys. ClearLine and Backspace aren't pressed
// here: ErrNoKey, and nothing is sent.
func (t Adapter) Send(h terminal.Handle, text string, keys ...terminal.Key) error {
	if err := h.For("aoe"); err != nil {
		return err
	}
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		if !pressable[k] {
			return terminal.ErrNoKey
		}
		names = append(names, string(k))
	}
	id, err := t.typeable(h)
	if err != nil {
		return err
	}
	if text != "" {
		if _, err := run(t.Server, "send-keys", "-t", id, "-l", "--", text); err != nil {
			return describe(err)
		}
	}
	if len(names) > 0 {
		if _, err := run(t.Server, append([]string{"send-keys", "-t", id}, names...)...); err != nil {
			return describe(err)
		}
	}
	return nil
}

// Capture is the pane's text with back lines of history.
func (t Adapter) Capture(h terminal.Handle, back int) (string, error) {
	id, _, err := t.pane(h)
	if err != nil {
		return "", err
	}
	out, err := run(t.Server, "capture-pane", "-p", "-J", "-t", id, "-S", "-"+strconv.Itoa(max(back, 0)))
	if err != nil {
		return "", describe(err)
	}
	return out, nil
}

// Read is the pane's screen with back lines of history. One tmux command
// reads both parts, so nothing can scroll from one to the other between. A
// screen that starts inside a line tmux wrapped comes back empty: the rest of
// that line would look like one of its own.
func (t Adapter) Read(h terminal.Handle, back int) (Screen, error) {
	id, _, err := t.pane(h)
	if err != nil {
		return Screen{}, err
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	mark := hex.EncodeToString(nonce) // no text in the pane can be it
	capture := []string{";", "capture-pane", "-p", "-J", "-t", id}
	args := []string{"display-message", "-p", "-t", id, "#{history_size}"}
	args = append(append(args, capture...), "-S", "-"+strconv.Itoa(max(back, 1)), "-E", "-1")
	args = append(args, ";", "display-message", "-p", "-t", id, mark)
	args = append(append(args, capture...), "-S", "-1", "-E", "0") // the lines on both sides
	args = append(args, ";", "display-message", "-p", "-t", id, mark)
	out, err := run(t.Server, append(append(args, capture...), "-S", "0")...)
	if err != nil {
		return Screen{}, describe(err)
	}
	size, rest, _ := strings.Cut(out, "\n")
	parts := strings.Split(rest, mark)
	if _, err := strconv.Atoi(size); err != nil || len(parts) != 3 {
		return Screen{}, errors.New("tmux gave no screen")
	}
	s := Screen{History: strings.TrimSuffix(parts[0], "\n"), Visible: strings.TrimPrefix(parts[2], "\n")}
	if size == "0" {
		s.History = "" // tmux gave the first line of the screen
	} else if strings.Count(strings.TrimPrefix(parts[1], "\n"), "\n") < 2 {
		return Screen{}, nil
	}
	return s, nil
}

// Kill refuses: aoe runs the agent.
func (Adapter) Kill(h terminal.Handle) error {
	if err := h.For("aoe"); err != nil {
		return err
	}
	return terminal.ErrAppRuns
}

// List names the sessions aoe has a terminal for.
func (t Adapter) List() ([]terminal.Handle, error) {
	if t.Sessions == nil {
		return nil, errors.New("aoe: no list of sessions")
	}
	list, err := t.Sessions()
	var hs []terminal.Handle
	for _, s := range list {
		if s.Tmux != "" {
			hs = append(hs, terminal.Handle{App: "aoe", ID: s.Tmux})
		}
	}
	return hs, err
}

// Focus refuses: there is no window to bring forward.
func (Adapter) Focus(h terminal.Handle) error {
	if err := h.For("aoe"); err != nil {
		return err
	}
	return ErrNoWindow
}
