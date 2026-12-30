package aoe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/claude"
)

// drawn is a screen as Claude Code 2.1.358 draws it, 212 columns wide, with
// made-up text.
func drawn(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

var (
	wide    = strings.Repeat("─", 212)
	closing = strings.Repeat("─", 200) + " some-name ─"
	dashes  = strings.Repeat("╌", 212)
)

func TestDrawnDialogs(t *testing.T) {
	const command = `python3 -c "open('first.txt','w').write('one')"`
	for _, c := range []struct{ name, tool, title, detail, options string }{
		{"question", "AskUserQuestion", "which fence should the garden get?", "Ask · Fence",
			"1=red Paint the fence red | 2=green Paint the fence green | 3=blue Paint the fence blue"},
		{"permission", "Bash", "do you want to proceed?", "Bash command\nWrite \"one\" to first.txt in the garden folder\n" + command,
			"1=yes | 2=yes, and don’t ask again for: python3 * | 3=yes, and switch to auto mode · auto mode handles these prompts for you | 4=no"},
		{"write", "Write", "do you want to create plans.txt?", "Create file\nplans.txt\n1 dig",
			"1=yes | 2=yes, and switch to accept edits (auto-approve file edits and common file commands) for this session (shift+tab) | 3=no"},
		{"form", "AskUserQuestion", "which colour?", "Ask  Colour   Size   Submit", "1=red Use red | 2=green Use green"},
		{"form2", "AskUserQuestion", "which size?", "Ask  Colour ✔   Size   Submit", "1=small Use small | 2=large Use large"},
		{"form3", "AskUserQuestion", "submit these answers?", "Colour:  Red\nSize:    Small", "1=submit answers | 2=cancel"},
	} {
		for _, tool := range []string{"", c.tool} {
			e := entry(model.Running)
			r := Report{Session: session("Waiting"), Transcript: e.Transcript, Turn: true, Tool: tool, Screen: seen(drawn(t, c.name)), Now: t0}
			r.Apply(e)
			p := e.A.Waiting
			if p == nil || p.Title != c.title || p.Detail != c.detail || labels(p) != c.options || claude.ActiveForm(e) != nil {
				t.Errorf("%s, tool %q: %+v", c.name, tool, p)
				continue
			}
			if r.Apply(e) || e.A.Waiting.ID != p.ID {
				t.Errorf("%s: a second read made a new one", c.name)
			}
			if k := claude.ScreenFormKey(e, "1"); k != "1" {
				t.Errorf("%s: key 1 types %q", c.name, k)
			}
		}
	}
}

func TestDrawnDialogsAnsweredInAoe(t *testing.T) {
	plan := drawn(t, "plan")
	path := "ctrl+g to edit in VS Code · ~/.claude/plans/made-up-plan-name.md · "
	if !strings.Contains(plan, path) {
		t.Fatal("no path in the plan's footer")
	}
	short := strings.Replace(plan, path, "ctrl+g to edit in VS Code · ", 1)
	from := strings.Index(short, wide)
	long := short[from:]
	long = strings.Replace(long, " 1. Context", strings.Repeat(" Do a step of the plan\n", 300)+" 1. Context", 1)
	for name, screen := range map[string]string{
		"pick any":                    drawn(t, "multi"),
		"pick any, another footer":    strings.Replace(drawn(t, "multi"), "space to toggle", "enter to select", 1),
		"ticks of a kind not seen":    strings.ReplaceAll(drawn(t, "multi"), ". [ ] ", ". "),
		"plan":                        plan,
		"plan, no path":               short,
		"plan, no dashes":             strings.ReplaceAll(short, dashes+"\n", ""),
		"plan, longer than the text":  long[strings.Index(long, " Do a step"):],
		"plan at column 0":            strings.Replace(short, " 2. Verify", "Verify", 1),
		"plan under a rule with name": strings.Replace(short, wide, closing, 1),
	} {
		if fingerprint(screen) != "" {
			t.Errorf("%s: a fingerprint", name)
		}
		e := entry(model.Running)
		poll(e, "Waiting", screen, t0)
		if p := e.A.Waiting; p == nil || p.Kind != "input" || len(p.Options) != 0 {
			t.Errorf("%s: %+v", name, p)
		}
	}
}

// The next page of a form is a new question, whatever was just answered.
func TestDrawnFormGoesOnAtOnce(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", drawn(t, "form"), t0)
	for i, page := range []string{"form2", "form3"} {
		id, at := e.A.Waiting.ID, after(time.Duration(i+1)*time.Second)
		answered(e, at)
		if !poll(e, "Waiting", drawn(t, page), at.Add(time.Millisecond)) || e.A.Waiting == nil || e.A.Waiting.ID == id || len(e.A.Waiting.Options) != 2 {
			t.Fatalf("%s: %s %+v", page, e.A.Status, e.A.Waiting)
		}
	}
}

func TestBelowADrawnDialog(t *testing.T) {
	text := drawn(t, "permission")
	bare, _, _ := strings.Cut(text, " tab to amend")
	const hint = " tab to amend · esc to cancel\n"
	for below, live := range map[string]bool{
		hint + closing + "\n":            true,
		hint + "\n" + closing + "\n\n\n": true,
		hint + wide + "\n":               true,
		hint + strings.Repeat("─", 190) + " a name of three ─": true,
		hint:                                        true,
		hint + closing + "\n$ ":                     false,
		hint + closing + "\n\n\nuser@host:~$ ":      false,
		hint + closing + "\n" + wide + "\n":         false,
		hint + "$ \n" + closing + "\n":              false,
		hint + closing + "\n" + hint:                false,
		closing + "\n":                              false,
		hint + "\n" + hint + closing:                false,
		hint + "──── x":                             false,
		hint + wide + "\n❯ \n" + wide + "\n":        false,
		" tab to amend\nwork\n esc to cancel":       false,
		" I want to go · esc to cancel":             false,
		" tab to amend · ~/plan.md · esc to cancel": false,
		" tab to amend · esc to interrupt":          false,
		" Enter the room to see · esc to cancel":    false,
		" a table to buy · esc to cancel":           false,
		" ctrl+x r to report unwanted prompt · shift+tab to approve with this feedback · Esc to cancel": true,
		" ↑/↓ to navigate · ←/→ to switch · n to add notes · enter to select · esc to cancel":           true,
		" Tab/Arrow keys to navigate · 9:41 · ESC TO CANCEL":                                            true,
	} {
		if got := fingerprint(bare+below) != ""; got != live {
			t.Errorf("%q: live %v", strings.ReplaceAll(below, "─", "-"), got)
		}
	}
}

// Text between the dashed lines of a command is only text.
func TestInsideTheDashes(t *testing.T) {
	const command = ` python3 -c "open('first.txt','w').write('one')"`
	for name, c := range map[string]struct {
		with string
		live bool
	}{
		"a rule":             {" " + wide[:len(wide)-3], true},
		"dashes":             {" " + dashes[:len(dashes)-3], true},
		"a closing rule":     {" " + closing[:len(closing)-3], true},
		"a footer":           {" tab to amend · esc to cancel", true},
		"another list":       {" 1. No\n 2. Yes", false},
		"a list like theirs": {"   1. No\n   2. Yes", true},
		"…with a cursor":     {" ❯ 1. No\n   2. Yes", false},
	} {
		screen := strings.Replace(drawn(t, "permission"), command, " echo first\n"+c.with+"\n echo last", 1)
		e := entry(model.Running)
		poll(e, "Waiting", screen, t0)
		p := e.A.Waiting
		if live := len(p.Options) == 4 && p.Options[3].Label == "no"; live != c.live {
			t.Errorf("%s: %+v", name, p)
		}
		if c.live && (!strings.Contains(p.Detail, "echo first\n"+strings.TrimSpace(strings.Split(c.with, "\n")[0])) || !strings.HasSuffix(p.Detail, "echo last")) {
			t.Errorf("%s: detail %q", name, p.Detail)
		}
	}
}

// Only the last row, the one to type in, is left out.
func TestTypeSomethingElse(t *testing.T) {
	screen := strings.Replace(drawn(t, "question"), "2. Green", "2. Type something else", 1)
	e := entry(model.Running)
	poll(e, "Waiting", screen, t0)
	if got := labels(e.A.Waiting); got != "1=red Paint the fence red | 2=type something else Paint the fence green | 3=blue Paint the fence blue" {
		t.Error(got)
	}
}
