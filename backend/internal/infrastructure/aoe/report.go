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

var (
	// Claude Code draws its rules from the first column and indents what it
	// quotes, so a line inside a command is never one.
	topRule   = regexp.MustCompile(`^╭?[─━]{8,}╮?\s*$`)
	optionRow = regexp.MustCompile(`^([\s│|]*(?:[❯›>]\s*)?)(\d{1,2})[.)]\s+\S`)
	highlight = regexp.MustCompile(`^([\s│|]*)[❯›]`)
	indent    = regexp.MustCompile(`^[\s│|❯›]*`)
)

// Fingerprint identifies the question on screen with its options, "" when
// there is none. It is the same wherever the highlight is.
func Fingerprint(screen string) string { return fingerprint(dialog(screen)) }

func fingerprint(lines []string, first int) string {
	if len(lines) == 0 {
		return ""
	}
	h := sha256.New()
	for i, l := range lines {
		if i >= first {
			l = highlight.ReplaceAllString(l, "$1 ")
		}
		h.Write([]byte(strings.TrimRight(l, " \t\r") + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// dialog is the question on screen, from below its top rule (or from the top
// of the text, when the rule isn't in it) to the end of its last option, and
// which of the lines is its first option. The options are the ones
// claude.ParseOptions finds.
func dialog(screen string) (lines []string, first int) {
	all := strings.Split(screen, "\n")
	first, last, column := -1, -1, 0
	run, n := -1, 0
	for i, l := range all {
		m := optionRow.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		switch k, _ := strconv.Atoi(m[2]); {
		case k == 1:
			run, n = i, 1
		case n > 0 && k == n+1:
			n++
			first, last, column = run, i, utf8.RuneCountInString(m[1])
		}
	}
	if first < 0 {
		return nil, 0
	}
	// A long last option goes on, indented under its label.
	for last+1 < len(all) {
		in := indent.FindString(all[last+1])
		if in == all[last+1] || utf8.RuneCountInString(in) <= column {
			break
		}
		last++
	}
	// Below a dialog's options there is no other rule: these are a list in
	// the output above the dialog, or above the box you type in.
	if slices.ContainsFunc(all[last+1:], topRule.MatchString) {
		return nil, 0
	}
	top := first
	for top > 0 && !topRule.MatchString(all[top-1]) {
		top--
	}
	return all[top : last+1], first - top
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
	Screen     string           // the pane's text ("" if not read)
	Now        time.Time
}

var _ sessions.Report = Report{}

// Apply folds the report into the session's agent. Of a tool other than
// claude only aoe's own words count.
func (r Report) Apply(e *sessions.Entry) bool {
	if r.Session.Tool != "claude" {
		r = Report{Session: r.Session, Now: r.Now}
		r.Session.ClaudeID = ""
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
	switch s.Status {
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
		changed = r.waiting(e) || changed
	case "Error":
		questionGone(e)
		if e.A.Status != model.Error {
			e.Apply(agent.Failed)
			changed = true
		}
	default:
		return changed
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
		e.A.Unseen = true
	}
	return true
}

// waiting shows the question on screen, once: it keeps its prompt while it
// is the same, and isn't shown again while an answer to it settles.
func (r Report) waiting(e *sessions.Entry) bool {
	lines, first := dialog(r.Screen)
	asked := fingerprint(lines, first)
	if !e.AoeHeld.IsZero() && r.Now.Sub(e.AoeHeld) <= answerSettles {
		switch {
		case asked == "":
			if r.Screen != "" {
				e.AoeAsked = "" // off the screen: if it comes back, it is asked again
			}
			return false // aoe's status is behind the screen
		case asked == e.AoeAsked:
			return false
		}
	}
	e.AoeHeld = time.Time{}
	if e.A.Status == model.Waiting && e.A.Waiting != nil && asked == e.AoeAsked {
		return false
	}
	tool := r.Tool
	if asked == "" {
		tool = "" // it would bring options nobody saw on screen
	}
	// With a rule on top, claude reads the detail up to it.
	p := claude.ScreenPrompt(e, tool, "────────\n"+strings.Join(lines, "\n"), "aoe")
	e.Apply(agent.Asked)
	e.A.Waiting, e.AoeAsked = p, asked
	return true
}

func questionGone(e *sessions.Entry) { e.AoeAsked, e.AoeHeld = "", time.Time{} }
