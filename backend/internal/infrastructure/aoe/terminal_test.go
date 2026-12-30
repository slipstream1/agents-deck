package aoe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/terminal"
	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/terminal/terminaltest"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/tmux"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/tmuxtest"
)

const tmuxSession = "aoe_Fix_login_0a1b2c3d"

// The terminal contract on a real tmux server of the test's own, set up as
// the deck's own tmux contract is. A second session whose name starts with
// the agent's stands by: nothing meant for the agent may reach it.
func TestTerminalContract(t *testing.T) {
	server := ownServer(t)
	var history []string
	for i := 1; i <= 100; i++ {
		history = append(history, fmt.Sprintf("  history %d", i))
	}
	wide := strings.Repeat("wide-", 50) + "end"
	screen := append(append([]string{}, history...), "  deck contract ready", "    indented by four", wide)
	keys := startShell(t, server, tmuxSession, screen...)
	otherKeys := startShell(t, server, tmuxSession+"_1", "the other session")

	live := []Session{{Tmux: tmuxSession}, {ID: "unusable"}}
	a := Adapter{Server: server, Sessions: func() ([]Session, error) { return live, nil }}
	read := 0
	terminaltest.Run(t, terminaltest.Case{
		Term:   a,
		Handle: terminal.Handle{App: "aoe", ID: tmuxSession},
		Sent: func(t *testing.T, want string) string {
			var got []byte
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				got, _ = os.ReadFile(keys)
				if len(got)-read >= len(want) || time.Now().After(deadline) {
					break
				}
			}
			if want == "" {
				time.Sleep(100 * time.Millisecond) // nothing must come: give it a moment to show up
				got, _ = os.ReadFile(keys)
			}
			s := string(got[min(read, len(got)):])
			read = len(got)
			return s
		},
		Want: map[string]string{
			"type":       "\x1b[200~" + terminaltest.Prompt + "\x1b[201~\r",
			"type-line":  "\x1b[200~" + terminaltest.Line + "\x1b[201~\r",
			"keys":       terminaltest.Key,
			"keys-named": "\x1b[A\x1b[B\r",
			"interrupt":  "\x1b",
		},
		Screen:   strings.Join(screen[55:], "\n"),
		Back:     strings.Join(screen[15:], "\n"),
		FocusErr: func(err error) bool { return errors.Is(err, ErrNoWindow) },
		Gone: func(t *testing.T) {
			tm(t, server, "kill-session", "-t", "="+tmuxSession)
			live = nil
		},
		After: func(t *testing.T, ask string) {
			t.Helper()
			if b, _ := os.ReadFile(otherKeys); len(b) > 0 {
				t.Errorf("%s reached the other session: %q", ask, b)
			}
		},
	})
}

func TestTypesIntoTheFirstPaneOfTheFirstWindow(t *testing.T) {
	for _, base := range []string{"0", "1"} {
		t.Run("windows start at "+base, func(t *testing.T) {
			server := ownServer(t)
			startShell(t, server, "starter", "x")
			tm(t, server, "set-option", "-g", "base-index", base)
			tm(t, server, "set-option", "-g", "pane-base-index", base)
			first := startShell(t, server, tmuxSession, "first")
			split, splitKeys := shell(t, "split")
			tm(t, server, append([]string{"split-window", "-t", "=" + tmuxSession + ":"}, split...)...)
			window, windowKeys := shell(t, "window")
			tm(t, server, append([]string{"new-window", "-t", "=" + tmuxSession + ":"}, window...)...)
			waitFor(t, func() bool { return exists(splitKeys) && exists(windowKeys) })

			if err := (Adapter{Server: server}).Send(handle(tmuxSession), "2"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return read(first) == "2" })
			time.Sleep(100 * time.Millisecond)
			if s := read(splitKeys) + read(windowKeys); s != "" {
				t.Errorf("another pane got %q", s)
			}
		})
	}
}

// A name the deck can't be sure of reaches no pane, also when tmux itself
// would find one with it: by prefix, by pattern, or with a window in it.
func TestUnsureNameTypesNothing(t *testing.T) {
	server := ownServer(t)
	keys := startShell(t, server, "aoe_a_00000000", "the agent")
	own := startShell(t, server, "work", "someone else")
	a := Adapter{Server: server}
	for _, name := range []string{"", "aoe_a", "aoe_a_0000000", "aoe_nope_1", "aoe_*", "aoe_a_00000000:0.0", "work", "%0"} {
		h := handle(name)
		if err := a.Send(h, "x", terminal.Enter); !errors.Is(err, ErrNoPane) {
			t.Errorf("send to %q: %v", name, err)
		}
		if err := a.Paste(h, "x"); !errors.Is(err, ErrNoPane) {
			t.Errorf("paste to %q: %v", name, err)
		}
		if s, err := a.Capture(h, 0); !errors.Is(err, ErrNoPane) || s != "" {
			t.Errorf("capture of %q: %q, %v", name, s, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if s := read(keys) + read(own); s != "" {
		t.Errorf("typed %q", s)
	}
}

func TestCopyModeTypesNothing(t *testing.T) {
	server := ownServer(t)
	keys := startShell(t, server, tmuxSession, "the agent")
	tm(t, server, "copy-mode", "-t", "="+tmuxSession+":")
	a := Adapter{Server: server}
	if err := a.Send(handle(tmuxSession), "q", terminal.Escape); !errors.Is(err, ErrCopyMode) {
		t.Errorf("send: %v", err)
	}
	if err := a.Paste(handle(tmuxSession), "x"); !errors.Is(err, ErrCopyMode) {
		t.Errorf("paste: %v", err)
	}
	if s, err := a.Capture(handle(tmuxSession), 0); err != nil || s != "the agent" {
		t.Errorf("capture: %q, %v", s, err)
	}
	time.Sleep(100 * time.Millisecond)
	if s := read(keys); s != "" {
		t.Errorf("typed %q", s)
	}
	if mode := tm(t, server, "display-message", "-p", "-t", "="+tmuxSession+":", "#{pane_in_mode}"); mode != "1" {
		t.Errorf("the pane left copy mode (%s)", mode)
	}
}

// With synchronize-panes on, tmux would type into the other panes as well.
func TestSynchronizedPanesTypeNothing(t *testing.T) {
	server := ownServer(t)
	keys := startShell(t, server, tmuxSession, "the agent")
	other, otherKeys := shell(t, "split")
	tm(t, server, append([]string{"split-window", "-d", "-t", "=" + tmuxSession + ":"}, other...)...)
	waitFor(t, func() bool { return exists(otherKeys) })
	tm(t, server, "set-option", "-w", "-t", "="+tmuxSession+":", "synchronize-panes", "on")
	a := Adapter{Server: server}
	if err := a.Send(handle(tmuxSession), "x", terminal.Enter); !errors.Is(err, ErrSynchronized) {
		t.Errorf("send: %v", err)
	}
	if err := a.Paste(handle(tmuxSession), "x"); !errors.Is(err, ErrSynchronized) {
		t.Errorf("paste: %v", err)
	}
	if s, err := a.Capture(handle(tmuxSession), 0); err != nil || s != "the agent" {
		t.Errorf("capture: %q, %v", s, err)
	}
	time.Sleep(100 * time.Millisecond)
	if s := read(keys) + read(otherKeys); s != "" {
		t.Errorf("typed %q", s)
	}
}

// tmux drops keys for a pane with its input off, and says it sent them.
func TestInputOffTypesNothing(t *testing.T) {
	server := ownServer(t)
	keys := startShell(t, server, tmuxSession, "the agent")
	tm(t, server, "select-pane", "-d", "-t", "="+tmuxSession+":")
	a := Adapter{Server: server}
	if err := a.Send(handle(tmuxSession), "x", terminal.Enter); !errors.Is(err, ErrInputOff) {
		t.Errorf("send: %v", err)
	}
	if err := a.Paste(handle(tmuxSession), "x"); !errors.Is(err, ErrInputOff) {
		t.Errorf("paste: %v", err)
	}
	if s, err := a.Capture(handle(tmuxSession), 0); err != nil || s != "the agent" {
		t.Errorf("capture: %q, %v", s, err)
	}
	time.Sleep(100 * time.Millisecond)
	if s := read(keys); s != "" {
		t.Errorf("typed %q", s)
	}
}

func TestTextThatLooksLikeAFlag(t *testing.T) {
	server := ownServer(t)
	keys := startShell(t, server, tmuxSession, "the agent")
	if err := (Adapter{Server: server}).Send(handle(tmuxSession), "-x"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return read(keys) == "-x" })
}

// A dead pane is refused, also with a live one beside it.
func TestDeadPane(t *testing.T) {
	server := ownServer(t)
	startShell(t, server, tmuxSession, "the agent")
	other, otherKeys := shell(t, "split")
	tm(t, server, append([]string{"split-window", "-d", "-t", "=" + tmuxSession + ":"}, other...)...)
	waitFor(t, func() bool { return exists(otherKeys) })
	tm(t, server, "set-option", "-w", "-t", "="+tmuxSession+":", "remain-on-exit", "on")
	tm(t, server, "respawn-pane", "-k", "-t", "="+tmuxSession+":0.0", "true")
	waitFor(t, func() bool {
		return tm(t, server, "display-message", "-p", "-t", "="+tmuxSession+":0.0", "#{pane_dead}") == "1"
	})
	a := Adapter{Server: server}
	if err := a.Send(handle(tmuxSession), "x"); !errors.Is(err, ErrNoPane) {
		t.Errorf("send: %v", err)
	}
	if err := a.Paste(handle(tmuxSession), "x"); !errors.Is(err, ErrNoPane) {
		t.Errorf("paste: %v", err)
	}
	if _, err := a.Capture(handle(tmuxSession), 0); !errors.Is(err, ErrNoPane) {
		t.Errorf("capture: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if s := read(otherKeys); s != "" {
		t.Errorf("the other pane got %q", s)
	}
}

func TestKeysItCannotPress(t *testing.T) {
	server := ownServer(t)
	keys := startShell(t, server, tmuxSession, "the agent")
	a := Adapter{Server: server}
	for _, k := range []terminal.Key{terminal.ClearLine, terminal.Backspace, "C-c"} {
		if err := a.Send(handle(tmuxSession), "x", terminal.Enter, k); !errors.Is(err, terminal.ErrNoKey) {
			t.Errorf("%s: %v", k, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if s := read(keys); s != "" {
		t.Errorf("typed %q", s)
	}
}

// What a tmux that misbehaves gets: each command once, and an error.
func TestTmuxThatFails(t *testing.T) {
	const pane = "echo '0 0 %7 0 0 0 0'"
	for name, c := range map[string]struct {
		list, then string
		paste      bool
		hangs      string   // the command that never answers
		want       []string // the commands run
	}{
		"says nothing":        {list: ":", want: []string{"list-panes"}},
		"says something odd":  {list: pane + "; echo '0 1 7 0 0 0 0'", want: []string{"list-panes"}},
		"names no pane id":    {list: "echo '0 0 agent 0 0 0 0'", want: []string{"list-panes"}},
		"never lists":         {list: "exec sleep 5", hangs: "list-panes", want: []string{"list-panes"}},
		"never answers send":  {list: pane, then: "exec sleep 5", hangs: "send-keys", want: []string{"list-panes", "send-keys"}},
		"refuses the send":    {list: "sleep 1; " + pane, then: "exit 1", want: []string{"list-panes", "send-keys"}},
		"never answers paste": {list: pane, then: "if [ $3 = paste-buffer ]; then exec sleep 5; fi", paste: true, hangs: "paste-buffer", want: []string{"list-panes", "set-buffer", "paste-buffer", "delete-buffer"}},
		"refuses the set":     {list: pane, then: "exit 1", paste: true, want: []string{"list-panes", "set-buffer"}},
	} {
		t.Run(name, func(t *testing.T) {
			calls := fakeTmux(t, c.list, c.then, c.hangs)
			a := Adapter{Server: []string{"-S", "unused"}}
			var err error
			if c.paste {
				err = a.Paste(handle(tmuxSession), "x")
			} else {
				err = a.Send(handle(tmuxSession), "x", terminal.Enter)
			}
			if err == nil || errors.Is(err, context.DeadlineExceeded) != (c.hangs != "") {
				t.Errorf("error: %v", err)
			}
			got := strings.Fields(read(calls))
			if fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("ran %v, want %v", got, c.want)
			}
		})
	}
}

// A $TMUX the deck was started with must not stand in for the default server.
func TestTmuxEnvironmentIsNotPassedOn(t *testing.T) {
	t.Setenv("TMUX", "/elsewhere,1,0")
	fakeTmux(t, `echo "[$TMUX]" >&2; exit 2`, "", "")
	_, err := run([]string{"-S", "unused"}, "list-panes")
	if err == nil || describe(err).Error() != "[]" {
		t.Errorf("tmux saw TMUX: %v", err)
	}
}

func TestListNeedsSessions(t *testing.T) {
	if _, err := (Adapter{}).List(); err == nil {
		t.Error("no error")
	}
	failed := errors.New("aoe is away")
	if _, err := (Adapter{Sessions: func() ([]Session, error) { return nil, failed }}).List(); !errors.Is(err, failed) {
		t.Errorf("list: %v", err)
	}
}

func TestDefaultServerIsRefusedUnderTest(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("the default server was not refused")
		}
	}()
	_, _ = (Adapter{}).Capture(handle(tmuxSession), 0)
}

func handle(name string) terminal.Handle { return terminal.Handle{App: "aoe", ID: name} }

// ownServer gives the flags of a tmux server of the test's own, on a socket in
// a folder of the test's own; tmuxtest ends that server when the test ends.
func ownServer(t *testing.T) []string {
	t.Helper()
	if _, err := exec.LookPath(tmux.Bin); err != nil {
		t.Skip("no tmux")
	}
	// /tmp, not $TMPDIR: on macOS that is too long for a socket path.
	tmp, err := os.MkdirTemp("/tmp", "term")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	t.Setenv("TMUX_TMPDIR", tmp)
	name := tmuxtest.Own(t, "aoe")
	dir := filepath.Join(tmp, fmt.Sprintf("tmux-%d", os.Getuid())) // where -L puts its socket
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{"-S", filepath.Join(dir, name)}
}

func tm(t *testing.T, server []string, args ...string) string {
	t.Helper()
	// -f: the user's tmux.conf stays out of the test.
	out, err := run(append([]string{"-f", "/dev/null"}, server...), args...)
	if err != nil {
		t.Fatalf("tmux %v: %v", args, describe(err))
	}
	return out
}

// shell is the argv of a shell that prints lines, asks for bracketed paste and writes
// every byte it gets to the file it returns. It ends itself after two
// minutes, so a test killed before its cleanup leaves no server running.
func shell(t *testing.T, lines ...string) ([]string, string) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys")
	script := `(sleep 120; kill $$) & printf '%s\n'`
	for _, l := range lines {
		script += ` '` + l + `'`
	}
	script += `; printf '\033[?2004h'; stty raw -echo; exec dd bs=1 of='` + keys + `' 2>/dev/null`
	return []string{"/bin/sh", "-c", script}, keys
}

func startShell(t *testing.T, server []string, name string, lines ...string) string {
	t.Helper()
	script, keys := shell(t, lines...)
	tm(t, server, append([]string{"new-session", "-d", "-s", name, "-x", "200", "-y", "50"}, script...)...)
	last := strings.TrimSpace(lines[len(lines)-1])
	waitFor(t, func() bool {
		return exists(keys) && strings.Contains(tm(t, server, "capture-pane", "-p", "-J", "-t", "="+name+":"), last[:min(len(last), 20)])
	})
	return keys
}

// fakeTmux stands in for tmux: list runs for list-panes, then for any other
// command. Only the command hangs gets a short time limit, so a busy machine
// can't time out the others. It returns the file the commands' names are
// written to.
func fakeTmux(t *testing.T, list, then, hangs string) string {
	t.Helper()
	dir := t.TempDir()
	calls, bin := filepath.Join(dir, "calls"), filepath.Join(dir, "tmux")
	script := "#!/bin/sh\necho \"$3\" >>'" + calls + "'\nif [ \"$3\" = list-panes ]; then " + list + "\nelse :; " + then + "\nfi\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	oldBin, oldTimeout := tmux.Bin, timeout
	tmux.Bin, timeout = bin, func(command string) time.Duration {
		if command == hangs {
			return time.Second
		}
		return 30 * time.Second
	}
	t.Cleanup(func() { tmux.Bin, timeout = oldBin, oldTimeout })
	return calls
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("waited 5 s")
		}
	}
}

// aoe can't type into such a pane either.
func TestInputOffSaysWhatHelps(t *testing.T) {
	if got := ErrInputOff.Error(); got != "the pane's input is turned off: turn it on, then try again" {
		t.Error(got)
	}
}

func TestReadTellsTheHistoryFromTheScreen(t *testing.T) {
	server := ownServer(t)
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	startShell(t, server, tmuxSession, lines...)
	a := Adapter{Server: server}
	// The cursor stands on the last of the 50 rows.
	s, err := a.Read(handle(tmuxSession), 200)
	if err != nil || s.History != strings.Join(lines[:51], "\n") || s.Visible != strings.Join(lines[51:], "\n") {
		t.Errorf("%+v, %v", s, err)
	}
	if s, err = a.Read(handle(tmuxSession), 3); err != nil || s.History != strings.Join(lines[48:51], "\n") || s.Visible != strings.Join(lines[51:], "\n") {
		t.Errorf("3 back: %+v, %v", s, err)
	}

	startShell(t, server, "aoe_short_1", "one", "", "three")
	if s, err = a.Read(handle("aoe_short_1"), 200); err != nil || s != (Screen{Visible: "one\n\nthree"}) {
		t.Errorf("no history: %+v, %v", s, err)
	}
	if s, err = a.Read(handle("aoe_none_1"), 200); !errors.Is(err, ErrNoPane) || s != (Screen{}) {
		t.Errorf("no session: %+v, %v", s, err)
	}
}

// A tmux that doesn't say where the screen starts gives no screen.
func TestReadThatCantTellTheScreen(t *testing.T) {
	for name, then := range map[string]string{
		"no mark": "echo 0; echo text", "no size": `echo; echo "$*"`, "nothing": ":", "an error": "exit 1",
	} {
		fakeTmux(t, "echo '0 0 %7 0 0 0 0'", then, "")
		if s, err := (Adapter{Server: []string{"-S", "unused"}}).Read(handle(tmuxSession), 200); err == nil || s != (Screen{}) {
			t.Errorf("%s: %+v, %v", name, s, err)
		}
	}
}

// tmux wraps a long line, and the screen can start inside it. Its second half
// is no line of its own: made of "─" it would pass for a dialog's top.
func TestReadOfALineTheScreenCuts(t *testing.T) {
	const width, height = 80, 9
	cut := "   make first " + strings.Repeat("─", width-14+20)
	rest := []string{"   make last", " Do you want to proceed?", " ❯ 1. Yes", "   2. No", " Esc to cancel"}
	for name, c := range map[string]struct {
		before, after int // lines around these
		live          bool
	}{
		"inside the line": {3, 2, false},
		"above it":        {3, 1, true},
		"no history":      {0, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			server := ownServer(t)
			lines := append([]string{}, make([]string, c.before)...)
			lines = append(append(lines, rule, cut), rest...)
			// The cursor stands on the last row, so it shows height-1 lines.
			for range c.after {
				lines = append(lines, "")
			}
			script, keys := shell(t, lines...)
			tm(t, server, append([]string{"new-session", "-d", "-s", tmuxSession, "-x", fmt.Sprint(width), "-y", fmt.Sprint(height)}, script...)...)
			waitFor(t, func() bool { return exists(keys) })
			time.Sleep(50 * time.Millisecond) // for tmux to draw it
			first, _, _ := strings.Cut(tm(t, server, "capture-pane", "-p", "-t", "="+tmuxSession+":"), "\n")
			t.Logf("the screen starts with %q", first)
			if inside := strings.HasPrefix(first, "─") && len([]rune(first)) == 20; inside == c.live {
				t.Fatal("the screen starts elsewhere")
			}
			s, err := (Adapter{Server: server}).Read(handle(tmuxSession), 200)
			if live := err == nil && Fingerprint(s) != ""; live != c.live {
				t.Errorf("live %v, %v: %+v", live, err, s)
			}
		})
	}
}
