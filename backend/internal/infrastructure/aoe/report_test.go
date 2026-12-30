package aoe

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/sessions"
	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/domain/redact"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/claude"
)

const rule = "────────────────────────────────────────────────────────────"

const permission = `✻ Cooking… (12s · ↓ 1.2k tokens)
⏺ Bash(date > now.txt)
  ⎿  Waiting…
` + rule + `
 Bash command
   date > now.txt
   Write current date to now.txt
 Do you want to proceed?
 ❯ 1. Yes
   2. Yes, and always allow access to /work/api from this project
   3. No
 Esc to cancel · Tab to amend · 10:41:07`

const question = rule + `
 ☐ Color
Which color do you prefer?
❯ 1. Red
     A warm, vibrant color
  2. Green
     A natural, calming color
  3. Type something.
` + rule + `
  4. Chat about this
Enter to select · ↑/↓ to navigate · Esc to cancel`

const toppings = `❯ make me a pizza
` + rule + `
←  ☒ Color  ☐ Size  ☐ Toppings  ✔ Submit  →

Which toppings?

❯ 1. [✔] Cheese
         Cheese
  2. [ ] Ham
         Ham
  3. [ ] Type something
     Submit
` + rule + `
  4. Chat about this

Enter to select · Tab/Arrow keys to navigate · Esc to cancel`

const size = `❯ make me a pizza
` + rule + `
←  ☒ Color  ☐ Size  ☐ Toppings  ✔ Submit  →

Which size?

❯ 1. Small
  2. Large
  3. Type something.
` + rule + `
  4. Chat about this`

const review = rule + `
←  ☒ Color  ☒ Size  ☒ Toppings  ✔ Submit  →

Review your answers

 ● Which color?
   → Green
Ready to submit your answers?

❯ 1. Submit answers
  2. Cancel`

// A reply with a list above the box you type in, and above a dialog without
// numbers.
const (
	listInReply = "⏺ Next steps:\n  1. Build\n  2. Test\n" + rule + "\n❯ \n" + rule
	listAbove   = "⏺ Next steps:\n  1. Build\n  2. Test\n" + rule + "\n Trust this folder?\n ❯ No, exit\n   Yes"
)

// The end of a dialog whose top is above the captured text.
var topless = strings.TrimPrefix(approve("make build", "echo done"), "⏺ Bash\n"+rule+"\n Bash command\n   make build\n")

const noDialog = "⏺ Done.\n" + rule + "\n❯ \n" + rule

var t0 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

func after(d time.Duration) time.Time { return t0.Add(d) }

// approve is the dialog for a command.
func approve(command ...string) string {
	return "⏺ Bash\n" + rule + "\n Bash command\n   " + strings.Join(command, "\n   ") +
		"\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n Esc to cancel"
}

// tail is a transcript read: the title Claude gave the session, for an agent
// whose transcript is at path and not read yet.
type tail struct{ path, title string }

func (r tail) Apply(e *sessions.Entry) bool {
	if e.Transcript != r.path || e.Offset != 0 {
		return false
	}
	e.A.AITitle, e.Offset = r.title, 1
	e.A.Title = e.DisplayTitle()
	return true
}

func session(status string) Session {
	return Session{ID: "1", Profile: "main", Title: "fix the login", Tool: "claude", Path: "/work/api",
		Status: status, ClaudeID: "s1", Tmux: "aoe_fix_1"}
}

func entry(status model.Status) *sessions.Entry {
	e := &sessions.Entry{External: true, SessionID: "s1", Transcript: "/work/s1.jsonl", Session: sessions.Aoe("aoe_fix_1")}
	e.TitleSet = true
	e.A = model.Agent{ID: "a12345", Tool: "claude", App: "aoe", Status: status, Title: "fix the login", Cwd: "/work/api", Folder: "api"}
	return e
}

// seen is a screen with this text, all of it visible ("": it wasn't read).
func seen(text string) *Screen {
	if text == "" {
		return nil
	}
	return &Screen{Visible: text}
}

func fingerprint(text string) string { return Fingerprint(Screen{Visible: text}) }

// poll applies what one read of the session gave, as the store does.
func poll(e *sessions.Entry, status, screen string, at time.Time) bool {
	changed := Report{Session: session(status), Transcript: "/work/s1.jsonl", Screen: seen(screen), Now: at}.Apply(e)
	redact.Prompt(e.A.Waiting)
	return changed
}

// answered is what the deck does to the agent once it has typed an answer.
func answered(e *sessions.Entry, at time.Time) {
	e.SetStatus(model.Running)
	e.AoeHeld = at
}

func labels(p *model.Prompt) string {
	if p == nil {
		return "no prompt"
	}
	var out []string
	for _, o := range p.Options {
		out = append(out, o.Key+"="+o.Label)
	}
	return strings.Join(out, " | ")
}

func TestFingerprintIgnoresWhatMoves(t *testing.T) {
	for name, c := range map[string][2]string{
		"highlight": {permission, strings.NewReplacer(" ❯ 1.", "   1.", "   3.", " ❯ 3.").Replace(permission)},
		"highlight on a row without a number": {toppings,
			strings.NewReplacer("❯ 1.", "  1.", "     Submit", "   ❯ Submit").Replace(toppings)},
		"spinner":         {permission, strings.Replace(permission, "✻ Cooking… (12s · ↓ 1.2k tokens)", "✶ Cooking… (14s · ↓ 1.3k tokens)", 1)},
		"clock":           {permission, strings.Replace(permission, "10:41:07", "10:41:09", 1)},
		"trailing spaces": {permission, strings.ReplaceAll(permission, "\n", "   \n") + "  \n\n"},
		"older output":    {permission, "one more line\n" + permission},
	} {
		if a, b := fingerprint(c[0]), fingerprint(c[1]); a == "" || a != b {
			t.Errorf("%s: %q, then %q", name, a, b)
		}
	}
}

func TestFingerprintTellsDialogsApart(t *testing.T) {
	var last8 []string
	for i := range 8 {
		last8 = append(last8, fmt.Sprintf("step %d", i))
	}
	long := func(first string) string {
		return approve(append([]string{first, "a", "b", "c", "d", "e"}, last8...)...)
	}
	wrapped := func(end string) string {
		return strings.Replace(approve("make"), "   2. No\n", "   2. No, and don't ask again for commands like\n      "+end+"\n", 1)
	}
	for name, c := range map[string][2]string{
		"question":                        {question, strings.Replace(question, "do you prefer", "do you hate", 1)},
		"command":                         {approve("make build"), approve("make clean")},
		"command, same last 8 lines":      {long("make build"), long("make clean")},
		"command, above a line of dashes": {approve("make build", "----------", "done"), approve("make clean", "----------", "done")},
		"command, above a drawn line":     {approve("make build", rule, "done"), approve("make clean", rule, "done")},
		"command, a redirection":          {approve("echo a", "> b"), approve("echo a", "  b")},
		"first option":                    {question, strings.Replace(question, "1. Red", "1. Pink", 1)},
		"an option's description":         {question, strings.Replace(question, "natural", "bright", 1)},
		"last option":                     {permission, strings.Replace(permission, "3. No", "3. Never", 1)},
		"last option, second line":        {wrapped("make"), wrapped("rm")},
		"one option more":                 {approve("make"), strings.Replace(approve("make"), "   2. No\n", "   2. No\n   3. Later\n", 1)},
		"a tick":                          {toppings, strings.Replace(toppings, "[ ] Ham", "[✔] Ham", 1)},
		"the form's tab":                  {toppings, size},
	} {
		if a, b := fingerprint(c[0]), fingerprint(c[1]); a == "" || b == "" || a == b {
			t.Errorf("%s: %q and %q", name, a, b)
		}
	}
}

func TestFingerprintWithoutAQuestion(t *testing.T) {
	for _, s := range []string{"", noDialog, rule + "\n Trust this folder?\n ❯ No, exit\n   Yes", "1. only one", listInReply, listAbove, topless} {
		if f := fingerprint(s); f != "" {
			t.Errorf("%q: %q", s, f)
		}
	}
}

func TestStatus(t *testing.T) {
	for _, c := range []struct {
		aoe  string
		turn bool
		from model.Status
		want model.Status
	}{
		{"Running", true, model.Idle, model.Running},
		{"Running", false, model.Idle, model.Running},
		{"Starting", false, model.Idle, model.Running},
		{"Running", false, model.Error, model.Running},
		{"Waiting", true, model.Running, model.Waiting},
		{"Idle", false, model.Running, model.Idle},
		{"Idle", false, model.Waiting, model.Idle},
		{"Idle", false, model.Error, model.Idle},
		{"Idle", true, model.Idle, model.Running},
		{"Error", false, model.Running, model.Error},
		{"Hibernating", false, model.Running, model.Running},
		{"Hibernating", true, model.Idle, model.Idle},
		{"Hibernating", false, model.Error, model.Error},
	} {
		e := entry(c.from)
		r := Report{Session: session(c.aoe), Transcript: e.Transcript, Turn: c.turn, Screen: seen(permission), Now: t0}
		changed := r.Apply(e)
		if e.A.Status != c.want || changed != (c.from != c.want) {
			t.Errorf("%s (turn %v) on %s: %s, changed %v; want %s", c.aoe, c.turn, c.from, e.A.Status, changed, c.want)
		}
		if r.Apply(e) {
			t.Errorf("%s (turn %v) on %s: a second read changed it", c.aoe, c.turn, c.from)
		}
	}
}

func TestUnknownStatusKeepsTheQuestion(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", permission, t0)
	id := e.A.Waiting.ID
	if poll(e, "Hibernating", "", t0) || e.A.Status != model.Waiting || e.A.Waiting.ID != id {
		t.Fatalf("%s, %+v", e.A.Status, e.A.Waiting)
	}
}

// An API error read from the transcript stands while aoe calls the session idle.
func TestIdleKeepsTheTranscriptsError(t *testing.T) {
	e := entry(model.Error)
	e.A.Error = &model.ErrInfo{Message: "overloaded"}
	if poll(e, "Idle", "", t0) || e.A.Status != model.Error || e.A.Error == nil {
		t.Fatalf("%s, %+v", e.A.Status, e.A.Error)
	}
}

func TestActivityAndLastActive(t *testing.T) {
	e := entry(model.Idle)
	r := Report{Session: session("Running"), Transcript: e.Transcript, Turn: true, Tool: "Read", Now: t0}
	if !r.Apply(e) || e.A.Activity == nil || e.A.Activity.Tool != "Read" || !e.A.LastActive.Equal(t0) {
		t.Fatalf("%+v at %v", e.A.Activity, e.A.LastActive)
	}
	r.Tool = ""
	if !r.Apply(e) || e.A.Activity != nil {
		t.Fatalf("the tool is over: %+v", e.A.Activity)
	}
}

func TestUnseenWhenATurnFinishes(t *testing.T) {
	e := entry(model.Idle)
	poll(e, "Idle", "", t0)
	if e.A.Unseen {
		t.Fatal("no turn finished yet")
	}
	poll(e, "Running", "", t0)
	poll(e, "Idle", "", t0)
	if !e.A.Unseen {
		t.Fatal("the turn finished")
	}
	poll(e, "Running", "", t0)
	if e.A.Unseen {
		t.Fatal("a new turn")
	}
}

// aoe says Running while only subagents work: the turn is over, and the
// agent goes idle when they are done.
func TestSubagentsAtWorkBetweenTurns(t *testing.T) {
	for _, from := range []model.Status{model.Running, model.Waiting, model.Idle} {
		e := entry(from)
		r := Report{Session: session("Running"), Transcript: e.Transcript, Subagents: []model.Subagent{{ID: "x1", Title: "look"}}, Now: t0}
		if !r.Apply(e) || e.A.Status != model.Running || !e.Background || len(e.A.Subagents) != 1 {
			t.Fatalf("from %s: %s, background %v, %+v", from, e.A.Status, e.Background, e.A.Subagents)
		}
		if r.Apply(e) {
			t.Fatalf("from %s: a second read changed it", from)
		}
		r.Session.Status, r.Subagents = "Idle", nil
		if !r.Apply(e) || e.A.Status != model.Idle || !e.A.Unseen {
			t.Fatalf("from %s, subagents done: %s", from, e.A.Status)
		}
	}
}

func TestTitleIsAoes(t *testing.T) {
	e := entry(model.Idle)
	e.TitleSet, e.A.Title = false, "api"
	r := Report{Session: session("Idle"), Transcript: e.Transcript, Tail: tail{e.Transcript, "Repair sign-in"}, Now: t0}
	if !r.Apply(e) || e.A.Title != "fix the login" || !e.TitleSet || e.A.AITitle != "Repair sign-in" {
		t.Fatalf("title %q (Claude's %q)", e.A.Title, e.A.AITitle)
	}
	r.Session.Title = "fix the logout"
	if !r.Apply(e) || e.A.Title != "fix the logout" {
		t.Fatalf("renamed: %q", e.A.Title)
	}
}

func TestNewClaudeSessionStartsTheTranscriptOver(t *testing.T) {
	e := entry(model.Idle)
	e.Offset, e.Pending = 900, `{"type":"assi`
	r := Report{Session: session("Idle"), Transcript: "/work/s2.jsonl", Tail: tail{"/work/s2.jsonl", "New"}, Now: t0}
	r.Session.ClaudeID, r.Session.Tmux, r.Session.Path = "s2", "aoe_fix_2", "/work/web"
	if !r.Apply(e) || e.SessionID != "s2" || e.Transcript != "/work/s2.jsonl" || e.Pending != "" || e.A.AITitle != "New" {
		t.Fatalf("%s %s %+v", e.SessionID, e.Transcript, e.TranscriptTail)
	}
	if e.AoeTmux != "aoe_fix_2" || e.A.Cwd != "/work/web" || e.A.Folder != "web" {
		t.Fatalf("tmux %s, folder %s", e.AoeTmux, e.A.Cwd)
	}
}

func TestClaudeSessionLearnedInSteps(t *testing.T) {
	e := entry(model.Idle)
	r := Report{Session: session("Idle"), Now: t0}
	r.Session.ClaudeID = ""
	if r.Apply(e) || e.SessionID != "s1" || e.Transcript == "" {
		t.Fatalf("aoe doesn't say which session: %q %q", e.SessionID, e.Transcript)
	}
	r.Session.ClaudeID = "s2"
	if !r.Apply(e) || e.SessionID != "s2" || e.Transcript != "" {
		t.Fatalf("no transcript yet: %q %q", e.SessionID, e.Transcript)
	}
	r.Transcript, r.Tail = "/work/s2.jsonl", tail{"/work/s2.jsonl", "New"}
	if !r.Apply(e) || e.Transcript != "/work/s2.jsonl" || e.A.AITitle != "New" {
		t.Fatalf("its transcript appeared: %q", e.Transcript)
	}
}

func TestQuestionKeepsItsIDWhileOnScreen(t *testing.T) {
	for name, c := range map[string]struct{ screen, title, options string }{
		"permission":    {permission, "do you want to proceed?", "1=yes | 2=yes, and always allow access to /work/api from this project | 3=no"},
		"question":      {question, "which color do you prefer?", "1=red A warm, vibrant color | 2=green A natural, calming color | 3=type something. | 4=chat about this"},
		"form":          {toppings, "which toppings?", "1=Cheese Cheese | 2=Ham Ham | 3=next — on to the next tab"},
		"form's review": {review, "submit these answers?", "1=submit answers | 2=cancel"},
		"a secret":      {approve("deploy --token=" + "abcdef0123456789"), "do you want to proceed?", "1=yes | 2=no"},
	} {
		e := entry(model.Running)
		if !poll(e, "Waiting", c.screen, t0) || e.A.Status != model.Waiting || e.A.Waiting == nil {
			t.Fatalf("%s: %s", name, e.A.Status)
		}
		p := e.A.Waiting
		if p.Title != c.title || labels(p) != c.options || !strings.HasSuffix(p.Context, "in aoe") || e.AoeAsked != fingerprint(c.screen) {
			t.Fatalf("%s: %q, %s, %q", name, p.Title, labels(p), p.Context)
		}
		for i := range 4 {
			if poll(e, "Waiting", c.screen, after(time.Duration(i+1)*2*time.Second)) || e.A.Waiting.ID != p.ID {
				t.Fatalf("%s, poll %d: %s, was %s", name, i+2, e.A.Waiting.ID, p.ID)
			}
		}
	}
}

func TestTheWholeQuestionIsShown(t *testing.T) {
	var steps []string
	for i := range 12 {
		steps = append(steps, fmt.Sprintf("echo %d", i))
	}
	for name, c := range map[string]struct{ screen, detail, options string }{
		"a 13-line command": {approve(append([]string{"make first"}, steps...)...),
			"Bash command\nmake first\n" + strings.Join(steps, "\n"), "1=yes | 2=no"},
		"a line of dashes in it": {approve("make first", "----------", "ls |", "cat"),
			"Bash command\nmake first\n----------\nls |\ncat", "1=yes | 2=no"},
		"a form's tab row in it": {approve("make first", "echo ☐ Color ✔ Submit", "ls"),
			"Bash command\nmake first\necho ☐ Color ✔ Submit\nls", "1=yes | 2=no"},
		"an option on two lines": {strings.Replace(approve("make"), "   2. No\n", "   2. Yes, and don't ask again for\n      make first\n   3. No,\n      stop\n", 1),
			"Bash command\nmake", "1=yes | 2=yes, and don't ask again for make first | 3=no, stop"},
		"descriptions": {question, "☐ Color",
			"1=red A warm, vibrant color | 2=green A natural, calming color | 3=type something. | 4=chat about this"},
		"a form's question on two lines": {strings.Replace(size, "Which size?\n", "Which size\nfor the pizza?\n", 1),
			"Which size\nfor the pizza?", "1=Small | 2=Large"},
		"a list in a form's question": {strings.Replace(size, "Which size?\n", "Which size?\n  1. ten inches\n  2. twelve inches\n", 1),
			"Which size?\n1. ten inches\n2. twelve inches", "1=Small | 2=Large"},
		"a form's option on two lines": {strings.Replace(toppings, "         Ham\n", "         and pineapple\n", 1),
			"", "1=Cheese Cheese | 2=Ham and pineapple | 3=next — on to the next tab"},
		"a form's review": {strings.Replace(review, "   → Green\n", "   → Green,\n     or blue\n", 1),
			"Review your answers\n● Which color?\n→ Green,\nor blue\nReady to submit your answers?", "1=submit answers | 2=cancel"},
	} {
		e := entry(model.Running)
		poll(e, "Waiting", c.screen, t0)
		if p := e.A.Waiting; p.Detail != c.detail || labels(p) != c.options {
			t.Errorf("%s:\n%q\n%s", name, p.Detail, labels(p))
		}
	}
}

// A title is cut at 200 characters: the question is then in the detail too.
func TestLongQuestionLineIsShownWhole(t *testing.T) {
	line := "Go on with " + strings.Repeat("make and ", 25) + "ls?"
	e := entry(model.Running)
	poll(e, "Waiting", strings.Replace(approve("make"), "Do you want to proceed?", line, 1), t0)
	if d := e.A.Waiting.Detail; !strings.HasSuffix(d, line) {
		t.Fatalf("detail %q", d)
	}
}

func TestTooLongToShow(t *testing.T) {
	long := strings.Repeat("echo one more line\n   ", 120)
	for name, screen := range map[string]string{
		"command": approve(long),
		"option":  strings.Replace(approve("make"), "2. No\n", "2. No\n      "+strings.ReplaceAll(long, "   ", "      ")+"\n", 1),
		"form":    strings.Replace(size, "Which size?\n", "Which size?\n"+long+"\n", 1),
	} {
		e := entry(model.Running)
		r := Report{Session: session("Waiting"), Transcript: e.Transcript, Turn: true, Tool: "Bash", Screen: seen(screen), Now: t0}
		r.Apply(e)
		p := e.A.Waiting
		if p.Kind != "input" || len(p.Options) != 0 || !strings.Contains(p.Title, "too long to show") || p.Context != "answer it in aoe" || claude.ActiveForm(e) != nil {
			t.Fatalf("%s: %+v", name, p)
		}
		if r.Apply(e) || e.A.Waiting.ID != p.ID {
			t.Fatalf("%s: a second read made a new one", name)
		}
	}
}

func TestFailedReadKeepsTheQuestion(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", permission, t0)
	id := e.A.Waiting.ID
	if poll(e, "Waiting", "", t0) || e.A.Waiting.ID != id || len(e.A.Waiting.Options) != 3 || e.AoeAsked != fingerprint(permission) {
		t.Fatalf("%+v", e.A.Waiting)
	}
	if poll(e, "Waiting", permission, t0) || e.A.Waiting.ID != id {
		t.Fatalf("read again: %+v", e.A.Waiting)
	}
}

func TestNextOnAPickAnyTabStaysTab(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", toppings, t0)
	poll(e, "Waiting", toppings, t0)
	if k := claude.ScreenFormKey(e, "3"); k != "\t" {
		t.Fatalf("next types %q", k)
	}
}

func TestChangedQuestionIsNew(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", approve("make build"), t0)
	first := e.A.Waiting.ID
	if !poll(e, "Waiting", approve("make clean"), t0) || e.A.Waiting.ID == first || !strings.Contains(e.A.Waiting.Detail, "make clean") {
		t.Fatalf("was %s: %+v", first, e.A.Waiting)
	}
}

// What is shown is read from the dialog alone, not from a form further up.
func TestQuestionIsReadFromTheDialog(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", toppings+"\n"+permission, t0)
	if e.A.Waiting.Title != "do you want to proceed?" || len(e.A.Waiting.Options) != 3 {
		t.Fatalf("%q, %s", e.A.Waiting.Title, labels(e.A.Waiting))
	}
}

func TestAnsweredQuestionIsHeldSixSeconds(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", permission, t0)
	first := e.A.Waiting.ID
	answered(e, t0)
	for _, d := range []time.Duration{time.Second, 4 * time.Second, 6 * time.Second} {
		if poll(e, "Waiting", permission, after(d)) || e.A.Status != model.Running || e.A.Waiting != nil {
			t.Fatalf("after %s: %s %+v", d, e.A.Status, e.A.Waiting)
		}
	}
	if !poll(e, "Waiting", permission, after(6*time.Second+time.Millisecond)) || e.A.Waiting == nil || e.A.Waiting.ID == first || !e.AoeHeld.IsZero() {
		t.Fatalf("still there: %s %+v, held %v", e.A.Status, e.A.Waiting, e.AoeHeld)
	}
}

func TestAnsweredThenAnotherQuestion(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", permission, t0)
	answered(e, t0)
	if !poll(e, "Waiting", question, after(time.Second)) || e.A.Waiting == nil || !e.AoeHeld.IsZero() {
		t.Fatalf("%s %+v, held %v", e.A.Status, e.A.Waiting, e.AoeHeld)
	}
}

func TestAnsweredQuestionGoneAndBack(t *testing.T) {
	for name, gone := range map[string]struct{ status, screen string }{
		"working":        {"Running", ""},
		"idle":           {"Idle", ""},
		"error":          {"Error", ""},
		"off the screen": {"Waiting", noDialog},
	} {
		e := entry(model.Running)
		poll(e, "Waiting", permission, t0)
		answered(e, t0)
		poll(e, gone.status, gone.screen, after(time.Second))
		if e.A.Waiting != nil {
			t.Fatalf("%s: %+v", name, e.A.Waiting)
		}
		if !poll(e, "Waiting", permission, after(2*time.Second)) || e.A.Waiting == nil || !e.AoeHeld.IsZero() {
			t.Fatalf("%s, then back: %s, held %v", name, e.A.Status, e.AoeHeld)
		}
	}
}

// After an answer aoe can say Waiting a little longer than the dialog is on
// screen, and a failed read doesn't show the question has gone.
func TestAnsweredThenNothingToRead(t *testing.T) {
	for name, screen := range map[string]string{"no dialog": noDialog, "a list in the reply": listInReply, "a failed read": ""} {
		e := entry(model.Running)
		poll(e, "Waiting", permission, t0)
		answered(e, t0)
		if poll(e, "Waiting", screen, after(time.Second)) || e.A.Waiting != nil {
			t.Fatalf("%s: %+v", name, e.A.Waiting)
		}
		if !poll(e, "Waiting", screen, after(7*time.Second)) || e.A.Waiting == nil || e.A.Waiting.Kind != "input" {
			t.Fatalf("%s, 7 s later: %+v", name, e.A.Waiting)
		}
	}
	e := entry(model.Running)
	poll(e, "Waiting", permission, t0)
	answered(e, t0)
	poll(e, "Waiting", "", after(time.Second))
	if poll(e, "Waiting", permission, after(2*time.Second)) || e.A.Waiting != nil {
		t.Fatalf("the same question after a failed read: %+v", e.A.Waiting)
	}
}

func TestUnreadableScreen(t *testing.T) {
	for _, screen := range []string{"", noDialog, topless} {
		e := entry(model.Running)
		r := Report{Session: session("Waiting"), Transcript: e.Transcript, Turn: true, Tool: "Bash", Screen: seen(screen), Now: t0}
		if !r.Apply(e) || e.A.Waiting == nil || e.A.Waiting.Kind != "input" || len(e.A.Waiting.Options) != 0 || e.AoeAsked != "" {
			t.Fatalf("%q: %+v", screen, e.A.Waiting)
		}
		id := e.A.Waiting.ID
		if r.Apply(e) || e.A.Waiting.ID != id {
			t.Fatalf("%q: a second read made a new one", screen)
		}
		r.Screen = seen(permission)
		if !r.Apply(e) || len(e.A.Waiting.Options) != 3 {
			t.Fatalf("readable now: %+v", e.A.Waiting)
		}
	}
}

func TestOtherToolsGetStatusOnly(t *testing.T) {
	e := entry(model.Idle)
	e.A.Tool, e.SessionID, e.Transcript = "codex", "", ""
	r := Report{Session: session("Waiting"), Transcript: "/work/s1.jsonl", Tail: tail{"/work/s1.jsonl", "New"},
		Subagents: []model.Subagent{{ID: "x1"}}, Turn: true, Tool: "Bash", Screen: seen(permission), Now: t0}
	r.Session.Tool = "codex"
	if !r.Apply(e) || e.A.Status != model.Waiting || e.A.Waiting.Kind != "input" || len(e.A.Waiting.Options) != 0 {
		t.Fatalf("%s %+v", e.A.Status, e.A.Waiting)
	}
	r.Session.Status = "Idle"
	r.Apply(e)
	if e.A.Status != model.Idle || e.A.Tool != "codex" || e.SessionID != "" || e.Transcript != "" || e.A.AITitle != "" || len(e.A.Subagents) != 0 {
		t.Fatalf("%+v", e)
	}
}

// Escape may be sent again after a read that began 4 s after the last one in
// which aoe itself says the agent is at work or asking.
func TestStoppedUntilALaterRead(t *testing.T) {
	for _, tool := range []string{"claude", "codex"} {
		for _, c := range []struct {
			status string
			began  time.Duration
			still  bool
		}{
			{"Running", -time.Second, true}, {"Running", 3999 * time.Millisecond, true}, {"Running", 4 * time.Second, false},
			{"Waiting", 3 * time.Second, true}, {"Waiting", 5 * time.Second, false},
			{"Starting", 3 * time.Second, true}, {"Starting", 5 * time.Second, false},
			{"Idle", 5 * time.Second, true}, {"Error", 5 * time.Second, true}, {"Unknown", 5 * time.Second, true},
		} {
			e := entry(model.Running)
			e.AoeStopped = t0
			s := session(c.status)
			s.Tool = tool
			Report{Session: s, Screen: seen(question), Began: after(c.began), Now: after(10 * time.Second)}.Apply(e)
			if still := !e.AoeStopped.IsZero(); still != c.still {
				t.Errorf("%s, %s, begun %s after: still stopped %v", tool, c.status, c.began, still)
			}
		}
	}
}

// Subagents can keep aoe on Running after Escape stopped the main thread, so
// with a transcript the turn in it has to be going too.
func TestStoppedWithATranscript(t *testing.T) {
	for _, c := range []struct {
		tool, status string
		turn, still  bool
	}{
		{"claude", "Running", false, true}, {"claude", "Running", true, false},
		{"claude", "Starting", false, true}, {"claude", "Starting", true, false},
		{"claude", "Waiting", false, false}, {"codex", "Running", false, false},
	} {
		e := entry(model.Running)
		e.AoeStopped = t0
		s := session(c.status)
		s.Tool = c.tool
		Report{Session: s, Transcript: e.Transcript, Turn: c.turn, Subagents: []model.Subagent{{ID: "x1", Title: "look"}},
			Screen: seen(question), Began: after(5 * time.Second), Now: after(10 * time.Second)}.Apply(e)
		if still := !e.AoeStopped.IsZero(); still != c.still {
			t.Errorf("%s, %s, turn %v: still stopped %v", c.tool, c.status, c.turn, still)
		}
	}
}

// A read under way when Escape was sent shows a question that is gone. One
// begun later counts, for another tool once the hold is over: its screen
// isn't read, so nothing tells its questions apart.
func TestQuestionReadBeforeEscape(t *testing.T) {
	for tool, asksAgain := range map[string]time.Duration{"claude": time.Second, "codex": 7 * time.Second} {
		e := entry(model.Idle)
		e.AoeStopped, e.AoeHeld = t0, t0
		s := session("Waiting")
		s.Tool = tool
		r := Report{Session: s, Screen: seen(question), Began: after(-time.Second), Now: after(7 * time.Second)}
		if r.Apply(e); e.A.Status != model.Idle || e.A.Waiting != nil {
			t.Errorf("%s: %s %+v", tool, e.A.Status, e.A.Waiting)
		}
		r.Began, r.Now = after(asksAgain), after(asksAgain)
		if !r.Apply(e) || e.A.Status != model.Waiting {
			t.Errorf("%s, a question asked after it: %s", tool, e.A.Status)
		}
	}
}

// permit is a permission dialog with these lines as its options.
func permit(options ...string) string {
	return rule + "\n Bash command\n   make\n Do you want to proceed?\n" + strings.Join(options, "\n") + "\n Esc to cancel"
}

// An option's own text can hold what looks like options. A key must never
// show another row's text, so such a dialog is answered in aoe.
func TestNumbersInsideAnOption(t *testing.T) {
	const yes, no = " ❯ 1. Yes", "   3. No"
	allow := "   2. Yes, allow reading from aaaa"
	for name, options := range map[string][]string{
		"a list":                          {yes, allow, "      1. No, stop", "      2. No, tell Claude what to do", "      aaa/ during this session", no},
		"a list, option 2 selected":       {"   1. Yes", " ❯ 2. Yes, allow reading from aaaa", "      1. No, stop", "      2. No, wait", "      aaa/", no},
		"a list, option 3 selected":       {"   1. Yes", allow, "      1. No, stop", "      2. No, wait", "      aaa/", " ❯ 3. No"},
		"a list in the last option":       {yes, "   2. Yes, allow", "      1. No, stop", "      2. No, wait"},
		"a list in the first option":      {yes, "      1. No, stop", "      2. No, wait", "   2. No"},
		"a list of three":                 {yes, allow, "      1. No, stop", "      2. No, wait", "      3. Never", no},
		"a list with a selected row":      {"   1. Yes", " ❯ 2. Yes, allow", "      ❯ 1. No, stop", "      2. No, wait", no},
		"a cursor of its own":             {"   1. Yes", "   2. Yes, allow a", " ❯ 1. No, stop", "   2. No, tell", " ❯ 3. No"},
		"two cursors":                     {yes, " ❯ 2. No"},
		"one row":                         {yes, allow, "      3. No, stop", no},
		"one row in the last option":      {yes, "   2. Yes, allow", "      3. No, stop"},
		"one first row":                   {yes, "   2. Yes, allow", "      1. No, stop"},
		"the numbers go on":               {yes, allow, "      3. No, stop", "      4. No, wait"},
		"a number far off":                {yes, allow, "      7. No, stop", no},
		"further left":                    {yes, allow, " 1. No, stop", " 2. No, wait", no},
		"further left, last option":       {yes, "   2. Yes, allow", " 1. No, stop", " 2. No, wait"},
		"further left, the numbers go on": {yes, "   2. Yes, allow", " 3. No, stop"},
		"same column, repeated":           {yes, allow, "   2. No, stop", no},
		"same column, a list":             {yes, allow, "   1. No, stop", "   2. No, wait", no},
		"same column, a list, 3 selected": {"   1. Yes", allow, "   1. No, stop", "   2. No, wait", " ❯ 3. No"},
		"same column, out of order":       {yes, no, "   2. Yes, allow"},
		"same column, one left out":       {yes, allow, "   4. No"},
		"another kind of bracket":         {yes, allow, "      1) No, stop", "      2) No, wait", no},
		"a list below the options":        {yes, "   2. No", "", "      1. No, stop", "      2. No, wait"},
	} {
		screen := permit(options...)
		if f := fingerprint(screen); f != "" {
			t.Errorf("%s: a fingerprint", name)
		}
		e := entry(model.Running)
		poll(e, "Waiting", screen, t0)
		if p := e.A.Waiting; p == nil || p.Kind != "input" || p.Title != "needs you" || len(p.Options) != 0 {
			t.Errorf("%s: %+v", name, p)
		}
	}
}

func TestNumbersInsideAFormsOption(t *testing.T) {
	for name, screen := range map[string]string{
		"a list":     strings.Replace(toppings, "         Ham\n", "         1. Olives\n         2. Nuts\n", 1),
		"one row":    strings.Replace(toppings, "         Ham\n", "         3. Olives\n", 1),
		"on Submit":  strings.NewReplacer("❯ 1.", "  1.", "     Submit", "   ❯ Submit", "         Ham\n", "         1. Olives\n         2. Nuts\n").Replace(toppings),
		"a question": strings.Replace(question, "     A natural, calming color\n", "     1. Red\n     2. Blue\n", 1),
	} {
		if fingerprint(screen) != "" {
			t.Errorf("%s: a fingerprint", name)
		}
	}
}

// An option named as the row to type in is left out of a form, and "next"
// would then have the key of another option.
func TestNextWithTheKeyOfAnOption(t *testing.T) {
	e := entry(model.Running)
	poll(e, "Waiting", strings.Replace(toppings, "[✔] Cheese", "[✔] Type something nice", 1), t0)
	if p := e.A.Waiting; p.Kind != "input" || len(p.Options) != 0 || claude.ActiveForm(e) != nil {
		t.Errorf("%+v", p)
	}
}

// Which key a row past the ninth takes isn't known: "10" may press 1.
func TestMoreThanNineOptions(t *testing.T) {
	list := func(n int, format string) string {
		options := []string{" ❯ " + fmt.Sprintf(format, "1.") + " Item"}
		for i := 2; i <= n; i++ {
			options = append(options, "   "+fmt.Sprintf(format, fmt.Sprint(i, "."))+" Item")
		}
		return permit(options...)
	}
	for _, format := range []string{"%s", "%-3s", "%3s"} {
		if fingerprint(list(9, format)) == "" {
			t.Errorf("%q: nine options have no fingerprint", format)
		}
		for _, n := range []int{10, 12} {
			if fingerprint(list(n, format)) != "" {
				t.Errorf("%q: %d options have a fingerprint", format, n)
			}
		}
	}
}

// A list in the command or the question, above the options, is only told from
// them while the first option is the selected row.
func TestListAboveTheOptions(t *testing.T) {
	listed := strings.Replace(size, "Which size?\n", "Which size?\n  1. ten inches\n  2. twelve inches\n", 1)
	for name, c := range map[string]struct {
		screen string
		found  bool
	}{
		"in a question":                  {listed, true},
		"in a command":                   {approve("cat <<E", "1. No", "2. Yes", "E"), true},
		"in a command, deeper":           {approve("cat <<E", "  1. No", "  2. Yes", "E"), false},
		"in a command, further left":     {strings.Replace(approve("x"), "   x\n", " 1. No\n 2. Yes\n", 1), false},
		"another option selected":        {strings.NewReplacer("❯ 1.", "  1.", "  2. Large", "❯ 2. Large").Replace(listed), false},
		"with a selected row of its own": {approve("❯ 1. No", "2. Yes"), false},
	} {
		if found := fingerprint(c.screen) != ""; found != c.found {
			t.Errorf("%s: a dialog %v", name, found)
		}
	}
}

// What can't be seen, or turns the text around, is shown by its number.
func TestHiddenCharactersAreMarked(t *testing.T) {
	for name, c := range map[string]struct{ screen, title, detail, options string }{
		"in a command": {approve("rm \u202efdp.exe\u200b"), "do you want to proceed?",
			"Bash command\nrm <U+202E>fdp.exe<U+200B>", "1=yes | 2=no"},
		"in the question": {strings.Replace(approve("make"), "to proceed", "to\u2066 proceed", 1), "do you want to<u+2066> proceed?",
			"Bash command\nmake", "1=yes | 2=no"},
		"in the options": {strings.Replace(approve("make"), "1. Yes\n   2. No", "1. Y\u200des\n   2. No\n      or\u202e not", 1), "do you want to proceed?",
			"Bash command\nmake", "1=Y<U+200D>es | 2=no or<U+202E> not"},
		"in a form": {strings.Replace(size, "Which size?", "Which\u200b size?", 1), "which<U+200B> size?",
			"", "1=Small | 2=Large"},
	} {
		e := entry(model.Running)
		poll(e, "Waiting", c.screen, t0)
		if p := e.A.Waiting; p.Title != c.title || p.Detail != c.detail || labels(p) != c.options {
			t.Errorf("%s: %q\n%q\n%s", name, p.Title, p.Detail, labels(p))
		}
		if poll(e, "Waiting", c.screen, t0) {
			t.Errorf("%s: a second read changed it", name)
		}
	}
}

func TestFingerprintTellsHiddenCharactersApart(t *testing.T) {
	seen := map[string]string{}
	for _, command := range []string{"make", "ma\u200bke", "ma\u202eke", "mak\u200be", "ma<U+200B>ke"} {
		f := fingerprint(approve(command))
		if other, ok := seen[f]; ok || f == "" {
			t.Errorf("%q is %q", command, other)
		}
		seen[f] = command
	}
}

func TestVisible(t *testing.T) {
	for in, want := range map[string]string{
		"make build": "make build",
		"Café naïve 日本語 हिन्दी":                         "Café naïve 日本語 हिन्दी",
		"👩\u200d💻 ⚠\ufe0f 🏳\ufe0f\u200d🌈 1\ufe0f\u20e3": "👩\u200d💻 ⚠\ufe0f 🏳\ufe0f\u200d🌈 1\ufe0f\u20e3",
		"👩🏽\u200d💻":          "👩🏽\u200d💻",
		"می\u200cخواهم":      "می\u200cخواهم",
		"क्\u200dष":          "क्\u200dष",
		"a\u200db\u200cc":    "a<U+200D>b<U+200C>c",
		"\u200d💻":            "<U+200D>💻",
		"rm\ufe0f":           "rm<U+FE0F>",
		"a\u00adb\ufeff":     "a<U+00AD>b<U+FEFF>",
		"a\u3164b\U000e0041": "a<U+3164>b<U+E0041>",
		"a\u2028b\x1b[31m":   "a<U+2028>b<U+001B>[31m",
		"a\tb\nc":            "a\tb\nc",
	} {
		if got := visible(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The options have to be on the visible screen, the text above them not.
func TestOnlyAVisibleDialogCounts(t *testing.T) {
	lines := strings.Split(permission, "\n")
	first := 0
	for i, l := range lines {
		if strings.Contains(l, "1. Yes") {
			first = i
		}
	}
	whole := fingerprint(permission)
	for at := range len(lines) + 1 {
		s := Screen{History: strings.Join(lines[:at], "\n"), Visible: strings.Join(lines[at:], "\n")}
		want := ""
		if at <= first {
			want = whole
		}
		if f := Fingerprint(s); f != want {
			t.Errorf("%d lines in the history: %q, want %q", at, f, want)
		}
	}
}

func TestBelowADialog(t *testing.T) {
	bare, _, _ := strings.Cut(permission, " Esc to cancel")
	for below, live := range map[string]bool{
		"":                                    true,
		"\n\n\n":                              true,
		" Esc to cancel":                      true,
		"\n Esc to cancel · Tab to amend\n\n": true,
		" Esc to cancel · Tab to amend · ctrl+e to explain":                                            true,
		" Esc to cancel · Tab to amend · 10:41:07":                                                     true,
		"Enter to select · ↑/↓ to navigate · Esc to cancel":                                            true,
		"Enter to select · Tab/Arrow keys to navigate · Esc to cancel":                                 true,
		"Enter to select · ↑/↓ to navigate · n to add notes · Tab to switch questions · Esc to cancel": true,
		" Enter to confirm · Esc to cancel":                                                            true,
		"$ ":                                                                                           false,
		" Esc to cancel\n$ ":                                                                           false,
		" Esc to cancel\n\n\nuser@host:~$":                                                             false,
		" Esc to cancel\n10:41:07":                                                                     false,
		" Esc to cancel · Tab to amend\nwork":                                                          false,
		"10:41:07":                                                                                     false,
		" Tab to amend":                                                                                false,
		" Esc to cancel\n Esc to interrupt":                                                            false,
		" Esc to cancel\n" + rule + "\n❯ \n":                                                           false,
		" Esc to cancel\n✶ Herding… (53s)":                                                             false,
		"The hint reads: Esc to cancel":                                                                false,
	} {
		if got := fingerprint(bare+below) != ""; got != live {
			t.Errorf("%q: live %v", below, got)
		}
	}
}

// A narrow screen breaks the hints over lines; the dialog's rule is as wide
// as the screen.
func TestHintsOverLines(t *testing.T) {
	bare, _, _ := strings.Cut(permission, " Esc to cancel")
	narrow := strings.Replace(bare, rule, strings.Repeat("─", 30), 1)
	const hints = "Enter to select · ↑/↓ to\nnavigate · Esc to cancel"
	if fingerprint(narrow+hints) == "" {
		t.Error("not live on a narrow screen")
	}
	if fingerprint(bare+hints) != "" {
		t.Error("live, with a break the screen didn't need")
	}
}
