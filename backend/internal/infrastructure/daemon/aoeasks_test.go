package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/application/apperrors"
	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/aoe"
)

// call is the transcript's line for a tool call made at at, with the lines
// Claude Code writes after it that hold no message.
func call(tool string, at time.Time) string {
	stamp := at.UTC().Format(time.RFC3339Nano)
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"content":"plan the garden"}}
{"type":"assistant","timestamp":%q,"message":{"id":"m1","model":"claude-opus-5-5","stop_reason":"tool_use","content":[{"type":"tool_use","id":"t1","name":%q,"input":{}}],"usage":{"input_tokens":20,"output_tokens":5}}}
{"type":"attachment","timestamp":%q,"attachment":{"type":"note"}}
{"type":"api-request","timestamp":%q}
{"type":"bridge-session","sessionId":"x"}
`, stamp, stamp, tool, stamp, stamp)
}

// callResult is the answer to that call.
func callResult() string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"Red"}]}}`+"\n",
		time.Now().UTC().Format(time.RFC3339Nano))
}

const callDismissed = `{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}` + "\n"

const boxRule = "────────────────────────────────────────────────────────────"

// Screens without a question: Claude at work, Claude with nothing to do, and
// a shell.
const (
	workScreen  = "● Red it is.\n\n✶ Herding… (3s · esc to interrupt)\n\n" + boxRule + "\n❯ \n" + boxRule + "\n  ? for shortcuts\n"
	idleScreen  = "● Earlier text\n\n" + boxRule + " some-name ─\n❯ Try \"plan the beds\"\n" + boxRule + "\n  ? for shortcuts\n"
	shellScreen = "● Earlier text\nuser@host:~/work$ "
)

func drawnScreen(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "aoe", "testdata", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// open puts a session on the deck whose question aoe calls Idle.
func open(t *testing.T, screen string) (*Daemon, *fakeAoe, *model.Prompt) {
	t.Helper()
	d, f := aoeDeck(t)
	f.screen = drawnScreen(t, screen)
	aoeTranscript(t, call("AskUserQuestion", time.Now()))
	says(d, "Idle")
	e := aoeAgent(t, d)
	if e.A.Status != model.Waiting || e.A.Waiting == nil {
		t.Fatalf("%s: %s %+v", screen, e.A.Status, e.A.Waiting)
	}
	return d, f, e.A.Waiting
}

func says(d *Daemon, status string) { d.syncAoe(time.Now(), aoeList(aoeSession(status))) }

// aoe 1.31.0 says Idle, at first Running, while Claude asks a question of its
// own. The first read of it is also what a deck that restarts sees.
func TestAoeQuestionAoeDoesntReport(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		status, tool, screen string
		at                   time.Time
		want                 model.Status
		options              int
	}{
		"a question":                {"Idle", "AskUserQuestion", drawnScreen(t, "question"), now, model.Waiting, 3},
		"a question, at first":      {"Running", "AskUserQuestion", drawnScreen(t, "question"), now, model.Waiting, 3},
		"a question, starting":      {"Starting", "AskUserQuestion", drawnScreen(t, "question"), now, model.Waiting, 3},
		"a form":                    {"Idle", "AskUserQuestion", drawnScreen(t, "form"), now, model.Waiting, 2},
		"asked yesterday":           {"Idle", "AskUserQuestion", drawnScreen(t, "question"), now.Add(-30 * time.Hour), model.Waiting, 3},
		"tick boxes":                {"Idle", "AskUserQuestion", drawnScreen(t, "multi"), now, model.Waiting, 0},
		"a plan":                    {"Idle", "ExitPlanMode", drawnScreen(t, "plan"), now, model.Waiting, 0},
		"a drawing not known":       {"Idle", "AskUserQuestion", "╔════╗\n║ Which fence? ║\n║ [red] [green] ║\n╚════╝\n", now, model.Waiting, 0},
		"an error":                  {"Error", "AskUserQuestion", drawnScreen(t, "question"), now, model.Error, 0},
		"a status not known":        {"Unknown", "AskUserQuestion", drawnScreen(t, "question"), now, model.Idle, 0},
		"another tool":              {"Idle", "Bash", drawnScreen(t, "question"), now, model.Running, 0},
		"old, Claude resumed":       {"Idle", "AskUserQuestion", idleScreen, now.Add(-time.Hour), model.Idle, 0},
		"old, Claude resumed, plan": {"Idle", "ExitPlanMode", idleScreen, now.Add(-time.Hour), model.Idle, 0},
		"old, a shell":              {"Idle", "AskUserQuestion", shellScreen, now.Add(-time.Hour), model.Idle, 0},
		"old, a shell under it":     {"Idle", "AskUserQuestion", drawnScreen(t, "question") + "\n" + shellScreen, now, model.Idle, 0},
		"old, nothing on screen":    {"Idle", "AskUserQuestion", "", now, model.Idle, 0},
		"just answered":             {"Running", "AskUserQuestion", workScreen, now, model.Running, 0},
	} {
		d, f := aoeDeck(t)
		f.screen = c.screen
		path := aoeTranscript(t, call(c.tool, c.at))
		if err := os.Chtimes(path, c.at, c.at); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			says(d, c.status)
			e := aoeAgent(t, d)
			n := 0
			if e.A.Waiting != nil {
				n = len(e.A.Waiting.Options)
			}
			if e.A.Status != c.want || n != c.options || e.A.Unseen {
				t.Errorf("%s: %s, %d options, unseen %v", name, e.A.Status, n, e.A.Unseen)
			}
		}
	}
}

func TestAoeQuestionScreenThatCantBeRead(t *testing.T) {
	d, f := aoeDeck(t)
	f.captureErr = errors.New("tmux didn't answer")
	aoeTranscript(t, call("AskUserQuestion", time.Now()))
	says(d, "Idle")
	if e := aoeAgent(t, d); e.A.Status != model.Waiting || len(e.A.Waiting.Options) != 0 {
		t.Errorf("%s %+v", e.A.Status, e.A.Waiting)
	}
}

// A question that isn't this session's own: no reason to wait, or to read
// the screen.
func TestAoeQuestionOfAnother(t *testing.T) {
	subagent := strings.Replace(call("AskUserQuestion", time.Now()), `{"type":"assistant",`, `{"type":"assistant","isSidechain":true,`, 1)
	for name, c := range map[string]struct {
		lines string
		s     func(*aoe.Session)
	}{
		"a subagent's":         {aoeTurn + aoeTurnOver + strings.SplitAfterN(subagent, "\n", 2)[1], func(*aoe.Session) {}},
		"answered":             {call("AskUserQuestion", time.Now()) + callResult() + aoeTurnOver, func(*aoe.Session) {}},
		"dismissed":            {call("AskUserQuestion", time.Now()) + callDismissed, func(*aoe.Session) {}},
		"a session before it":  {call("AskUserQuestion", time.Now()), func(s *aoe.Session) { s.ClaudeID = "33333333-3333-4333-8333-333333333333" }},
		"no session known":     {call("AskUserQuestion", time.Now()), func(s *aoe.Session) { s.ClaudeID = "" }},
		"in a sandbox":         {call("AskUserQuestion", time.Now()), func(s *aoe.Session) { s.Sandboxed = true }},
		"another tool's agent": {call("AskUserQuestion", time.Now()), func(s *aoe.Session) { s.Tool = "codex" }},
	} {
		d, f := aoeDeck(t)
		f.screen = drawnScreen(t, "question")
		aoeTranscript(t, c.lines)
		s := aoeSession("Idle")
		c.s(&s)
		d.syncAoe(time.Now(), aoeList(s))
		if e := aoeAgent(t, d); e.A.Status != model.Idle || len(f.captured) != 0 {
			t.Errorf("%s: %s, screens read %d", name, e.A.Status, len(f.captured))
		}
	}
}

// Claude ended with a question out and started again with another id, which
// aoe doesn't know at first.
func TestAoeRestartedAfterAQuestion(t *testing.T) {
	d, f, _ := open(t, "question")
	f.screen = idleScreen
	for _, id := range []string{"", "33333333-3333-4333-8333-333333333333"} {
		s := aoeSession("Idle")
		s.ClaudeID = id
		d.syncAoe(time.Now(), aoeList(s))
		if e := aoeAgent(t, d); e.A.Status == model.Waiting {
			t.Errorf("id %q: still waits", id)
		}
	}
	if e := aoeAgent(t, d); e.A.Status != model.Idle {
		t.Errorf("%s", e.A.Status)
	}
}

// The question leaves the screen before the transcript says so.
func TestAoeQuestionAnsweredInAoe(t *testing.T) {
	for name, c := range map[string]struct {
		screen, status, then string
		end                  model.Status
	}{
		"answered":          {workScreen, "Idle", callResult(), model.Running},
		"answered, running": {workScreen, "Running", callResult(), model.Running},
		"a bare screen":     {"● Red it is.\n", "Idle", callResult(), model.Running},
		"dismissed":         {idleScreen, "Idle", callDismissed, model.Idle},
	} {
		d, f, _ := open(t, "question")
		f.screen = c.screen
		for range 2 { // the transcript is behind
			says(d, c.status)
			if e := aoeAgent(t, d); e.A.Status != model.Running || e.A.Waiting != nil || e.A.Unseen {
				t.Errorf("%s: %s, unseen %v", name, e.A.Status, e.A.Unseen)
			}
		}
		aoeTranscript(t, call("AskUserQuestion", time.Now())+c.then)
		says(d, c.status)
		if e := aoeAgent(t, d); e.A.Status != c.end {
			t.Errorf("%s, at the end: %s", name, e.A.Status)
		}
	}
}

func TestAoeQuestionAnsweredFromTheDeck(t *testing.T) {
	d, f, q := open(t, "form")
	if err := d.Answer(aoeID, q.ID, "1"); err != nil || len(f.sent) != 1 {
		t.Fatalf("%v, sent %q", err, f.sent)
	}
	for _, status := range []string{"Idle", "Running", "Idle"} { // the screen is behind
		says(d, status)
		if e := aoeAgent(t, d); e.A.Status != model.Running || e.A.Waiting != nil {
			t.Fatalf("aoe says %s: asked again: %s %+v", status, e.A.Status, e.A.Waiting)
		}
	}
	f.screen = drawnScreen(t, "form2")
	says(d, "Idle")
	next := aoeAgent(t, d).A.Waiting
	if next == nil || next.ID == q.ID || next.Title != "which size?" {
		t.Fatalf("next page: %+v", next)
	}
	if err := d.Answer(aoeID, next.ID, "2"); err != nil {
		t.Fatal(err)
	}
	f.screen = workScreen
	for _, status := range []string{"Idle", "Running", "Idle"} { // the transcript is behind
		says(d, status)
		if e := aoeAgent(t, d); e.A.Status != model.Running || e.A.Unseen {
			t.Errorf("answered, aoe says %s: %s", status, e.A.Status)
		}
	}
}

func TestAoeInterruptOfAQuestion(t *testing.T) {
	for _, screen := range []string{"question", "multi"} {
		d, f, _ := open(t, screen)
		if err := d.Interrupt(aoeID); err != nil || len(f.sent) != 1 {
			t.Fatalf("%v, sent %q", err, f.sent)
		}
		for _, now := range []string{f.screen, idleScreen} { // screen and transcript are behind, then the transcript
			f.screen = now
			says(d, "Idle")
			if e := aoeAgent(t, d); e.A.Status != model.Idle || e.A.Unseen {
				t.Errorf("%s: interrupted: %s, unseen %v", screen, e.A.Status, e.A.Unseen)
			}
		}
		// Another question: only aoe's own word allows a second Escape.
		f.screen = drawnScreen(t, "form")
		d.syncAoe(time.Now().Add(time.Minute), aoeList(aoeSession("Idle")))
		if e := aoeAgent(t, d); e.A.Status != model.Waiting {
			t.Fatalf("%s: the next question: %s", screen, e.A.Status)
		}
		justInterrupted(t, d, "aoe says Idle")
		d.syncAoe(time.Now().Add(time.Minute), aoeList(aoeSession("Running")))
		if err := d.Interrupt(aoeID); err != nil || len(f.sent) != 2 {
			t.Errorf("%s: aoe says Running: %v, sent %q", screen, err, f.sent)
		}
	}
}

// A question brings a hidden agent back, and so does its end.
func TestAoeHiddenAgentAsks(t *testing.T) {
	d, f := aoeDeck(t)
	f.screen = drawnScreen(t, "question")
	aoeTranscript(t, aoeTurn+aoeTurnOver)
	hide := func() {
		t.Helper()
		if err := d.Dismiss(aoeID); err != nil {
			t.Fatal(err)
		}
	}
	shown := func(status string) bool {
		says(d, status)
		_, ok := d.Store.Get(aoeID)
		return ok
	}
	says(d, "Idle")
	hide()
	if shown("Idle") {
		t.Fatal("back, with nothing new")
	}
	aoeTranscript(t, call("AskUserQuestion", time.Now()))
	if !shown("Idle") || aoeAgent(t, d).A.Status != model.Waiting {
		t.Fatal("the question stays hidden")
	}
	hide()
	if shown("Running") || shown("Idle") {
		t.Error("back, with the same question")
	}
	aoeTranscript(t, call("AskUserQuestion", time.Now())+callResult()+aoeTurnOver)
	if !shown("Idle") {
		t.Error("still hidden after the question")
	}
}

// Options that were shown can't be answered once the question left.
func TestAoeAnswerAfterTheQuestionLeft(t *testing.T) {
	d, f, q := open(t, "question")
	f.screen = workScreen
	if err := d.Answer(aoeID, q.ID, "1"); !errors.Is(err, apperrors.ErrStalePrompt) || len(f.sent) != 0 {
		t.Errorf("%v, typed %q", err, f.sent)
	}
}
