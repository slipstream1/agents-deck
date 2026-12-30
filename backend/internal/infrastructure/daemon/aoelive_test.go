package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/application/apperrors"
	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/aoe"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/tmux"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/tmuxtest"
)

const paneHeight = 50 // as tmux.NewSession makes it

// aoePane is a session on a tmux server of the test's own.
type aoePane struct {
	t      *testing.T
	server []string
	dir    string
}

// newAoePane starts a pane that shows first, then the text of show, and
// keeps the keys it gets. It ends itself after two minutes, so a test killed
// before its cleanup leaves no server running.
func newAoePane(t *testing.T, first string) aoePane {
	t.Helper()
	if _, err := exec.LookPath(tmux.Bin); err != nil {
		t.Skip("no tmux")
	}
	// /tmp, not $TMPDIR: on macOS that is too long for a socket path.
	tmp, err := os.MkdirTemp("/tmp", "live")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	t.Setenv("TMUX_TMPDIR", tmp)
	name := tmuxtest.Own(t, "aoelive")
	dir := filepath.Join(tmp, fmt.Sprintf("tmux-%d", os.Getuid())) // where -L puts its socket
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := aoePane{t, []string{"-S", filepath.Join(dir, name)}, tmp}
	p.write("first", first)
	if err := tmux.NewSession(aoeTmux, tmp, nil, []string{"/bin/sh", "-c",
		`(sleep 120; kill $$) & stty -icanon -echo; cat first; : >up; while [ ! -e next ]; do sleep 0.02; done; cat next; : >shown; exec dd bs=1 of=keys 2>/dev/null`}); err != nil {
		t.Fatal(err)
	}
	p.wait("up")
	return p
}

func (p aoePane) write(name, text string) {
	p.t.Helper()
	at := filepath.Join(p.dir, name)
	if err := os.WriteFile(at+".new", []byte(text), 0o600); err != nil {
		p.t.Fatal(err)
	}
	if err := os.Rename(at+".new", at); err != nil {
		p.t.Fatal(err)
	}
}

func (p aoePane) wait(name string) {
	p.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(p.dir, name)); err == nil {
			time.Sleep(50 * time.Millisecond) // for tmux to draw it
			return
		} else if time.Now().After(deadline) {
			p.t.Fatalf("no %s in 5 s", name)
		}
	}
}

// show adds text to the pane.
func (p aoePane) show(text string) {
	p.t.Helper()
	p.write("next", text)
	p.wait("shown")
}

func (p aoePane) keys() string {
	time.Sleep(100 * time.Millisecond)
	b, _ := os.ReadFile(filepath.Join(p.dir, "keys"))
	return string(b)
}

const (
	liveCommand = " Bash command\n\n   make build\n   Build the project\n\n"
	liveDialog  = "⏺ I'll build it.\n\n────────────────────────────────────────\n" + liveCommand +
		" Do you want to proceed?\n ❯ 1. Yes\n   2. Yes, and don't ask again for make commands in this project\n   3. No\n\n Esc to cancel · Tab to amend\n"
	shellPrompt = "user@host:~/work$ "
)

// scrolledOff moves what is on screen into the history and leaves it empty.
var scrolledOff = strings.Repeat("\n", paneHeight) + "\x1b[H"

// The agent ended and aoe still says it waits. Its dialog is no question any
// more, wherever it still stands.
func TestAoeDialogOfAnAgentThatEnded(t *testing.T) {
	var output strings.Builder
	for i := range 60 {
		fmt.Fprintf(&output, "output line %d\n", i)
	}
	for name, after := range map[string]string{
		"a shell prompt under it":           "\n" + shellPrompt,
		"only in the history":               "\n" + output.String() + shellPrompt,
		"screen cleared":                    "\x1b[H\x1b[2J",
		"screen cleared, a prompt":          "\x1b[H\x1b[2J" + shellPrompt,
		"scrolled off, nothing on screen":   scrolledOff,
		"scrolled off, a prompt":            scrolledOff + shellPrompt,
		"scrolled off, except the last row": strings.Repeat("\n", paneHeight-3) + "\x1b[H",
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := aoeDeck(t)
			p := newAoePane(t, liveDialog)
			d.aoe.term = aoe.Adapter{Server: p.server}
			waiting := aoeList(aoeSession("Waiting"))
			d.syncAoe(time.Now(), waiting)
			q := aoeAgent(t, d).A.Waiting
			if q == nil || len(q.Options) != 3 {
				t.Fatalf("live: %+v", q)
			}
			p.show(after)
			if !strings.Contains(tmux.Capture(aoeTmux, 200), "3. No") {
				t.Fatal("the dialog isn't in the pane's text")
			}
			if err := d.Answer(aoeID, q.ID, "1"); !errors.Is(err, apperrors.ErrStalePrompt) {
				t.Errorf("answer: %v", err)
			}
			d.syncAoe(time.Now(), waiting)
			if now := aoeAgent(t, d); now.A.Status != model.Waiting || now.A.Waiting == nil || len(now.A.Waiting.Options) != 0 || now.AoeAsked != "" {
				t.Errorf("shown: %+v", now.A.Waiting)
			}
			if k := p.keys(); k != "" {
				t.Errorf("typed %q", k)
			}
		})
	}
}

func TestAoeLiveDialogOnARealScreen(t *testing.T) {
	var steps strings.Builder
	for i := range 60 {
		fmt.Fprintf(&steps, "   echo step %d\n", i)
	}
	for name, first := range map[string]string{
		"on a new screen, blank below":   liveDialog,
		"at the bottom of a full screen": strings.Repeat("earlier output\n", 60) + strings.TrimSuffix(liveDialog, "\n"),
		"its top in the history":         strings.Replace(liveDialog, "   Build the project\n", steps.String(), 1),
		"after a cleared screen":         strings.Repeat("earlier output\n", 60) + "\x1b[H\x1b[2J" + liveDialog,
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := aoeDeck(t)
			p := newAoePane(t, first)
			d.aoe.term = aoe.Adapter{Server: p.server}
			for range 2 {
				d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
			}
			q := aoeAgent(t, d).A.Waiting
			if q == nil || len(q.Options) != 3 || !strings.Contains(q.Detail, "make build") {
				t.Fatalf("%+v", q)
			}
			if err := d.Answer(aoeID, q.ID, "2"); err != nil {
				t.Fatal(err)
			}
			p.show("")
			if k := p.keys(); k != "2" {
				t.Errorf("typed %q", k)
			}
		})
	}
}

// A form as Claude Code 2.1.358 draws it, answered page by page with one key
// each.
func TestAoeAnswersADrawnForm(t *testing.T) {
	d, f := aoeDeck(t)
	page := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "aoe", "testdata", name+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	pages := []string{"form", "form2", "form3"}
	for i, name := range pages {
		f.screen = page(name)
		d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
		q := aoeAgent(t, d).A.Waiting
		if q == nil || len(q.Options) != 2 {
			t.Fatalf("%s: %+v", name, q)
		}
		if i == 0 {
			if err := d.Answer(aoeID, q.ID, "3"); !errors.Is(err, apperrors.ErrBadKey) { // "Type something else"
				t.Errorf("key 3: %v", err)
			}
		}
		if err := d.Answer(aoeID, q.ID, "1"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(f.sent) != i+1 || f.sent[i] != aoeTmux+" 1" {
			t.Fatalf("%s: sent %q", name, f.sent)
		}
	}
}
