package aoe

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/sessions"
	"github.com/brushknight/agents-deck/backend/internal/domain/agent"
	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/claude"
)

// answerSettles is how long an answered question may stay on screen before
// it counts as asked again.
const answerSettles = 6 * time.Second

// escapeSettles is how long after Escape a read must begin to say whether
// the agent works or asks.
const escapeSettles = 4 * time.Second

const (
	maxShown = 2000 // characters of a question shown with options to answer it
	maxTitle = 200  // …and of the line that is its title, as claude cuts it
)

var (
	// Claude Code draws its rules from the first column and indents what it
	// quotes, so a line inside a command is never one.
	topRule   = regexp.MustCompile(`^╭?[─━]{8,}╮?\s*$`)
	optionRow = regexp.MustCompile(`^([\s│|]*(?:[❯›>]\s*)?)(\d{1,2})[.)]\s+\S`)
	highlight = regexp.MustCompile(`^([\s│|]*)[❯›]`)
	tabRow    = regexp.MustCompile(`^\s*←?\s*[☐☒].*✔\s*Submit`)
	indent    = regexp.MustCompile(`^[\s│|❯›]*`)
	clock     = regexp.MustCompile(`^\d{1,2}:\d\d(:\d\d)?$`)
	// The rule under a dialog can hold the session's name.
	closeRule = regexp.MustCompile(`^[─━]{8,}( \S(.*\S)? [─━]+)?\s*$`)
	dashRule  = regexp.MustCompile(`^╌{8,}\s*$`) // round a command, a file or a plan
	tickRow   = regexp.MustCompile(`^[\s│|]*(?:[❯›>]\s*)?\d[.)]\s+\[[^\]]?\](\s|$)`)
	shellRow  = regexp.MustCompile(`[$%#❯➜>]\s*$`) // a shell's prompt
	boxRow    = regexp.MustCompile(`^[❯>](\s|\x{A0}|$)`)
	askTabs   = regexp.MustCompile(`^Ask\s.*\sSubmit$`)
	// hint is "<key> to <words>": the key may be a chord ("ctrl+x r") or two ("↑/↓").
	hint = regexp.MustCompile(`^((` + key + `)(/(` + key + `))*|(tab/)?arrow keys) to( [a-z][a-z-]*){1,7}$`)
)

// Screen is a pane's text as one read found it: what scrolled off, and what
// is on the visible screen.
type Screen struct{ History, Visible string }

const key = `((ctrl|shift|alt|option|cmd)\+)*(esc|enter|tab|space|backspace|[↑↓←→]|[a-z])|((ctrl|shift|alt|option|cmd)\+)+[a-z] [a-z]`

// Fingerprint identifies the question on screen with its options, "" when
// there is none. It is the same wherever the highlight is.
func Fingerprint(s Screen) string { return readDialog(s).fingerprint() }

// dialog is the question on screen: its lines from below its top rule to the
// end of its last option, and which of them its options start on (none: no
// question).
type dialog struct {
	lines []string
	rows  []int
}

// row is a line that starts with a number, as an option does.
type row struct {
	line, number, column int
	selected             bool // it has the highlight, or looks so
}

// footer: lines are the hints Claude Code draws under a dialog, and nothing
// else. A screen as narrow as width breaks them over lines.
func footer(lines []string, width int) bool {
	for i, l := range lines[1:] {
		word, _, _ := strings.Cut(strings.TrimSpace(l), " ")
		if utf8.RuneCountInString(lines[i]+" "+word) < width-4 {
			return false // it had room on the line above
		}
	}
	text := strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
	parts := strings.Split(strings.ToLower(text), " · ")
	for _, p := range parts {
		// A key only ticks a row of a list to toggle.
		if !clock.MatchString(p) && !hint.MatchString(p) || strings.HasSuffix(p, " to toggle") {
			return false
		}
	}
	return slices.Contains(parts, "esc to cancel")
}

// ends: lines, all there is below a dialog's options, hold at most its
// footer and the rule that closes it.
func ends(lines []string, width int) bool {
	var text []string
	at := -1 // of the first line of text
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if len(text) > 0 && closeRule.MatchString(l) {
			return strings.TrimSpace(strings.Join(lines[i+1:], "")) == "" && footer(text, width)
		}
		if at < 0 {
			at = i
		}
		if i != at+len(text) {
			return false // a blank line inside
		}
		text = append(text, l)
	}
	return len(text) == 0 || footer(text, width)
}

// opens: the rule at line i starts a dialog. Under a plan there is one more,
// between it and the question; from there on nobody would see the plan. The
// conversation above a dialog has text in the first column, and a dialog has
// none.
func opens(all []string, i int) bool {
	inside := false
	for i--; i >= 0; i-- {
		l := all[i]
		if strings.TrimSpace(l) == "" {
			continue
		}
		if dashRule.MatchString(l) || closeRule.MatchString(l) {
			return false
		}
		if strings.TrimLeft(l, " \t\u00a0") == l {
			return true
		}
		inside = true
	}
	return !inside
}

// readDialog finds the dialog with the options claude.ParseOptions finds, if
// they can't be anything else: text inside an option or a command can look
// like options too, and a key must never show another row's text. The dialog
// has to be live: its options on the visible screen, and only its footer
// below them.
func readDialog(s Screen) dialog {
	var all []string
	if s.History != "" {
		all = strings.Split(s.History, "\n")
	}
	visible := len(all)
	all = append(all, strings.Split(s.Visible, "\n")...)
	var rows []row
	first := -1
	for i, l := range all {
		m := optionRow.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		if n == 1 {
			first = len(rows)
		}
		rows = append(rows, row{i, n, utf8.RuneCountInString(m[1]), strings.ContainsAny(m[1], "❯›>")})
	}
	if first < 0 {
		return dialog{}
	}
	above, options := rows[:first], rows[first:]
	// "10" could press 1.
	if len(options) < 2 || len(options) > 9 {
		return dialog{}
	}
	if options[0].line < visible {
		return dialog{}
	}
	column := options[0].column
	for i, o := range options {
		if o.number != i+1 || o.column != column {
			return dialog{}
		}
	}
	// A long last option goes on, indented under its label.
	end := options[len(options)-1].line + 1
	for ; end < len(all); end++ {
		in := indent.FindString(all[end])
		if in == all[end] || utf8.RuneCountInString(in) <= column {
			break
		}
	}
	top := options[0].line
	for top > 0 && !topRule.MatchString(all[top-1]) {
		top--
	}
	if top == 0 {
		return dialog{} // its start is above the text: nobody can see what they'd approve
	}
	if !opens(all, top-1) || !ends(all[end:], utf8.RuneCountInString(strings.TrimSpace(all[top-1]))) {
		return dialog{}
	}
	tabs := slices.ContainsFunc(all[top:options[0].line], tabRow.MatchString)
	for _, o := range options {
		if tickRow.MatchString(all[o.line]) && !tabs {
			return dialog{} // a key ticks it and answers nothing
		}
	}
	selected := 0
	for _, o := range rows {
		if o.line >= top && o.selected {
			selected++
		}
	}
	if selected > 1 {
		return dialog{} // one of them is text
	}
	for _, o := range above {
		// These could be the options and the others the text of one, unless
		// the highlight is on the others' first.
		if o.line >= top && (o.column != column || o.selected || !options[0].selected) {
			return dialog{}
		}
	}
	d := dialog{lines: all[top:end]}
	for _, o := range options {
		d.rows = append(d.rows, o.line-top)
	}
	return d
}

func (d dialog) fingerprint() string {
	if len(d.rows) == 0 {
		return ""
	}
	h := sha256.New()
	for i, l := range d.lines {
		if i >= d.rows[0] {
			l = highlight.ReplaceAllString(l, "$1 ")
		}
		h.Write([]byte(strings.TrimRight(l, " \t\r") + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// prompt is the dialog with all its text, which claude.ScreenPrompt leaves
// parts of out without a sign. One too long to show gets no options.
func (d dialog) prompt(e *sessions.Entry, tool string) *model.Prompt {
	if len(d.rows) == 0 {
		return claude.ScreenPrompt(e, "", "", "aoe") // a tool would bring options nobody saw on screen
	}
	marked := dialog{rows: d.rows}
	for _, l := range d.lines {
		marked.lines = append(marked.lines, visible(l))
	}
	d = marked
	text := shown(d.lines[:d.rows[0]])
	// claude reads the title off head alone, so nothing in a command or a
	// question is taken for a rule, a form or an option.
	head := []string{"────────"}
	detail := ""
	if len(text) > 1 && tabRow.MatchString(text[0]) {
		head = append(head, text[:2]...)
		if text = text[1:]; len(text) > 1 { // else the title is all of it
			detail = strings.Join(text, "\n")
		}
	} else if len(text) > 1 && askTabs.MatchString(text[0]) && submits(d.lines[d.rows[0]]) {
		head = append(head, "Submit these answers?")
		detail = strings.Join(text[1:], "\n")
	} else if n := len(text) - 1; n >= 0 {
		head = append(head, text[n])
		if utf8.RuneCountInString(text[n]) <= maxTitle {
			text = text[:n]
		}
		detail = strings.Join(text, "\n")
	}
	screen := append(head, d.lines[d.rows[0]:]...)
	p := claude.ScreenPrompt(e, tool, strings.Join(screen, "\n"), "aoe")
	p.Detail = detail
	if n := len(p.Options) - 1; n > 0 && strings.EqualFold(p.Options[n].Label, "type something else") {
		p.Options = p.Options[:n] // it opens a box to type in
	}
	keys := map[string]bool{}
	size := utf8.RuneCountInString(p.Title) + utf8.RuneCountInString(detail)
	for i := range p.Options {
		o := &p.Options[i]
		k, _ := strconv.Atoi(o.Key)
		next := e.Form != nil && e.Form.PromptID == p.ID && e.Form.Next == o.Key // the deck's own option
		if !next && k >= 1 && k <= len(d.rows) {
			o.Label = strings.Join(append([]string{o.Label}, d.under(k-1)...), " ")
		}
		size += utf8.RuneCountInString(o.Label)
		keys[o.Key] = true
	}
	if len(keys) < len(p.Options) { // "next" has the key of an option
		e.Form = nil
		return &model.Prompt{ID: p.ID, Kind: "input", Title: "needs you", Context: "answer it in aoe"}
	}
	if size > maxShown {
		e.Form = nil
		return &model.Prompt{ID: p.ID, Kind: "input", Title: "needs you: too long to show here", Context: "answer it in aoe"}
	}
	return p
}

// submits: the option on line l sends a form's answers.
func submits(l string) bool { return strings.HasSuffix(strings.TrimSpace(l), "1. Submit answers") }

// under is the text below the first line of option i.
func (d dialog) under(i int) []string {
	end := len(d.lines)
	if i+1 < len(d.rows) {
		end = d.rows[i+1]
	}
	return shown(d.lines[d.rows[i]+1 : end])
}

// shown is the lines that hold text, without what is drawn around it.
func shown(lines []string) []string {
	var out []string
	for _, l := range lines {
		if topRule.MatchString(l) || dashRule.MatchString(l) {
			continue
		}
		if t := strings.Trim(l, " \t\r│"); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Report is what the deck read of one aoe session, for the agent it shows:
// what aoe says of it, what its transcript gained, and the screen when aoe
// says it waits. It is read without the store's lock and applied under it.
type Report struct {
	Session    Session
	Transcript string           // the Claude session's transcript ("" if there is none yet)
	Tail       sessions.Report  // …and what it gained (nil: nothing read)
	Subagents  []model.Subagent // its subagents at work, from the transcript
	Turn       bool             // the main thread is in a turn (from the transcript)
	Tool       string           // the tool call it is in (from the transcript)
	Screen     *Screen          // the pane's text (nil: not read)
	Began      time.Time        // when the deck started to read all this
	Now        time.Time
}

var _ sessions.Report = Report{}

// Apply folds the report into the session's agent. Of a tool other than
// claude only aoe's own words count.
func (r Report) Apply(e *sessions.Entry) bool {
	if r.Session.Tool != "claude" {
		r.Session.ClaudeID, r.Session.Asks = "", false
		r.Transcript, r.Tail, r.Subagents, r.Turn, r.Tool, r.Screen = "", nil, nil, false, "", nil
	}
	s := r.Session
	changed := false
	e.AoeTmux = s.Tmux
	if s.ClaudeID != "" && (e.SessionID != s.ClaudeID || r.Transcript != "" && e.Transcript != r.Transcript) {
		e.SessionID, e.Transcript = s.ClaudeID, r.Transcript
		e.TranscriptTail.Reset()
		changed = true
	}
	// Before the transcript is applied, which would name the agent itself.
	if s.Title != "" && (!e.TitleSet || e.A.Title != s.Title) {
		e.A.Title, e.TitleSet, changed = s.Title, true, true
	}
	if r.Tail != nil && r.Tail.Apply(e) { // model, context, tokens, cost
		changed = true
	}
	changed = claude.PutSubagents(e, r.Subagents) || changed
	if s.Path != "" && s.Path != e.A.Cwd {
		e.A.Cwd, e.A.Folder, changed = s.Path, filepath.Base(s.Path), true
	}
	switch s.State() {
	case "Running", "Starting":
		// With the main thread between turns, that is its subagents at work.
		if r.Turn || len(e.A.Subagents) == 0 {
			changed = r.working(e) || changed
		} else {
			changed = idle(e) || changed
		}
	case "Idle":
		// aoe can say so while Claude is busy.
		if r.Turn {
			changed = r.working(e) || changed
		} else {
			changed = idle(e) || changed
		}
	case "Waiting":
		if s.Status != "Waiting" && r.Screen != nil && noQuestion(*r.Screen, e.AoeAsked != "") {
			changed = r.askedBefore(e) || changed
		} else {
			changed = r.waiting(e) || changed
		}
	case "Error":
		questionGone(e)
		if e.A.Status != model.Error {
			e.Apply(agent.Failed)
			changed = true
		}
	default:
		return changed
	}
	// Subagents keep a stopped session's tile working, and aoe can say Running for
	// them: with a transcript, its turn has to be going too.
	// What only the transcript says of a question doesn't count here.
	running := s.Status == "Running" || s.Status == "Starting"
	atWork := s.Status == "Waiting" || running && (r.Transcript == "" || r.Turn)
	if !e.AoeStopped.IsZero() && r.Began.Sub(e.AoeStopped) >= escapeSettles {
		if atWork {
			e.AoeStopped = time.Time{}
		}
		if atWork || r.Turn { // aoe can say Idle in a turn
			e.AoeEscaped = false
		}
	}
	return claude.FollowSubagents(e) || changed
}

func (r Report) working(e *sessions.Entry) bool {
	questionGone(e)
	changed := e.MarkActiveStep(r.Now) // aoe gives no times
	if e.A.Status != model.Running || e.Background {
		e.Background = false
		e.Apply(agent.Working)
		e.A.Unseen = false
		changed = true
	}
	var act *model.Activity
	if r.Tool != "" {
		act = &model.Activity{Tool: r.Tool}
	}
	if !claude.SameActivity(act, e.A.Activity) {
		e.A.Activity, changed = act, true
	}
	return changed
}

func idle(e *sessions.Entry) bool {
	questionGone(e)
	escaped := e.AoeEscaped
	e.AoeEscaped = false
	switch {
	case e.A.Status == model.Idle:
		return false
	case e.Background:
		return false // its subagents work on (FollowSubagents ends it)
	case e.A.Status == model.Error && e.A.Error != nil:
		return false // the transcript's error, which the transcript ends
	}
	finished := e.A.Status == model.Running || e.A.Status == model.Waiting
	e.Apply(agent.Done)
	if finished {
		e.A.Unseen = !escaped // you stopped it yourself
	}
	return true
}

// noQuestion: the screen shows that nothing is asked, whatever the
// transcript says. A drawing the deck doesn't know may still be a question,
// unless the deck knew the one before it (known).
func noQuestion(s Screen, known bool) bool {
	if readDialog(s).fingerprint() != "" {
		return false
	}
	lines := slices.DeleteFunc(strings.Split(s.Visible, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	if len(lines) == 0 {
		return true
	}
	end := lines
	if closeRule.MatchString(end[len(end)-1]) {
		end = end[:len(end)-1]
	}
	if hints := strings.Join(end[max(len(end)-2, 0):], " "); strings.HasSuffix(strings.Join(strings.Fields(strings.ToLower(hints)), " "), "esc to cancel") {
		return false // tick boxes, a plan
	}
	return known || shellRow.MatchString(lines[len(lines)-1]) || typing(lines)
}

// typing: the last two rules on screen hold the box you type a prompt in,
// which Claude Code takes away while it asks.
func typing(lines []string) bool {
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if !closeRule.MatchString(lines[i]) {
			continue
		}
		if last >= 0 {
			return i+1 < last && boxRow.MatchString(lines[i+1])
		}
		last = i
	}
	return false
}

// askedBefore: the question the transcript shows has left the screen. It was
// just answered or dismissed and the transcript is behind, or it is an old
// one that Claude ended with.
func (r Report) askedBefore(e *sessions.Entry) bool {
	r.Tool = ""
	held := e.AoeHeld
	if e.A.Status == model.Waiting {
		held = r.Now
	}
	settles := !held.IsZero() && r.Now.Sub(held) <= answerSettles
	switch {
	case r.Session.Status != "Idle" || e.A.Status == model.Waiting:
		changed := r.working(e)
		e.AoeHeld = held
		return changed
	case settles:
		e.AoeAsked = ""
		return false
	}
	return idle(e)
}

// waiting shows the question on screen, once: it keeps its prompt while it
// is the same, and isn't shown again while an answer or Escape settles.
func (r Report) waiting(e *sessions.Entry) bool {
	if r.Began.Before(e.AoeStopped) {
		return false // Escape may have closed the question since
	}
	var d dialog
	if r.Screen != nil {
		d = readDialog(*r.Screen)
	}
	asked := d.fingerprint()
	if !e.AoeHeld.IsZero() && r.Now.Sub(e.AoeHeld) <= answerSettles {
		switch {
		case asked == "":
			if r.Screen != nil {
				e.AoeAsked = "" // off the screen: if it comes back, it is asked again
			}
			return false // aoe's status is behind the screen
		case asked == e.AoeAsked:
			return false
		}
	}
	e.AoeHeld = time.Time{}
	if e.A.Status == model.Waiting && e.A.Waiting != nil && (r.Screen == nil || asked == e.AoeAsked) {
		return false // the same question, or a failed read, which says nothing of it
	}
	p := d.prompt(e, r.Tool)
	e.Apply(agent.Asked)
	e.A.Waiting, e.AoeAsked = p, asked
	return true
}

func questionGone(e *sessions.Entry) { e.AoeAsked, e.AoeHeld = "", time.Time{} }
