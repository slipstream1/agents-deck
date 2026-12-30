package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/application/apperrors"
	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/sessions"
	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/terminal"
	"github.com/brushknight/agents-deck/backend/internal/domain/agent"
	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/aoe"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/claude"
)

const (
	// aoeMisses: after this many failed reads in a row aoe's agents leave the deck.
	aoeMisses = 3
	// aoeBack: lines of history read with a screen, so a long dialog's top is in it.
	aoeBack = 200
)

// aoeWatch mirrors aoe's live sessions onto the board: their state from
// aoe's API, numbers from their transcripts, and answer / interrupt through
// tmux.
type aoeWatch struct {
	client aoeAPI      // nil: aoe.Client; a fake in tests
	term   aoeTerminal // nil: aoe.Adapter; a fake in tests
	misses int         // reads that failed in a row (WatchAoe's goroutine only)

	mu     sync.Mutex
	last   map[string]aoe.Session // agent id -> its session as aoe last listed it (nil: aoe is gone)
	hidden map[string]aoe.Session // agent id -> its session when you hid it
}

// aoeAPI is what the deck asks of aoe.
type aoeAPI interface {
	Live(ctx context.Context) (aoe.List, error)
}

// aoeTerminal is the terminal of aoe's sessions, which also says what of a
// pane's text is on the visible screen.
type aoeTerminal interface {
	terminal.App
	Read(h terminal.Handle, back int) (aoe.Screen, error)
}

func aoeAgentID(key string) string {
	sum := sha256.Sum256([]byte("aoe:" + key))
	return "e" + hex.EncodeToString(sum[:])[:5]
}

// WatchAoe reads aoe's sessions every 2 seconds (no-op with "aoe": false in
// config.json).
func (d *Daemon) WatchAoe(ctx context.Context) {
	if d.Isolated { // a test deck: never other apps' sessions
		return
	}
	if d.Cfg.Aoe != nil && !*d.Cfg.Aoe {
		return
	}
	logged := ""
	for {
		switch err := d.pollAoe(ctx); {
		case err == nil:
			logged = ""
		case !errors.Is(err, aoe.ErrNotRunning) && err.Error() != logged:
			log.Printf("aoe: %v", err)
			logged = err.Error()
		}
		if !wait(ctx, 2*time.Second) {
			return
		}
	}
}

// pollAoe is one read of aoe.
func (d *Daemon) pollAoe(ctx context.Context) error {
	began := time.Now()
	list, err := d.aoeClient().Live(ctx)
	if ctx.Err() != nil {
		return nil // the deck stops, which says nothing of aoe
	}
	if err != nil {
		if d.aoe.misses++; d.aoe.misses == aoeMisses {
			d.aoeGone()
		}
		return err
	}
	d.aoe.misses = 0
	d.syncAoe(began, list)
	return nil
}

// aoeGone takes aoe's agents off the board. What you hid stays hidden for
// when aoe is back.
func (d *Daemon) aoeGone() {
	for _, e := range d.Store.Entries() {
		if e.A.App == "aoe" {
			d.Store.Remove(e.A.ID)
		}
	}
	d.aoe.mu.Lock()
	d.aoe.last = nil
	d.aoe.mu.Unlock()
}

func (d *Daemon) aoeClient() aoeAPI {
	if d.aoe.client != nil {
		return d.aoe.client
	}
	return aoe.Client{}
}

func (d *Daemon) aoeTerm() aoeTerminal {
	if d.aoe.term != nil {
		return d.aoe.term
	}
	return aoe.Adapter{Sessions: d.aoeSessions}
}

func (d *Daemon) aoeSessions() ([]aoe.Session, error) {
	list, err := d.aoeClient().Live(context.Background())
	return list.Sessions, err
}

// syncAoe puts aoe's live sessions on the board, and takes off the ones that
// are gone. The read of list began at began.
func (d *Daemon) syncAoe(began time.Time, list aoe.List) {
	want := map[string]aoe.Session{}
	for _, s := range list.Sessions {
		id := aoeAgentID(s.Key())
		cur, _ := d.Store.Get(id)
		s.Asks = aoeAsks(s, cur)
		want[id] = s
	}
	d.aoeDropHidden(want, list.Incomplete)
	maps.DeleteFunc(want, func(_ string, s aoe.Session) bool { return s.Status == "Stopped" })
	if !list.Incomplete {
		for _, e := range d.Store.Entries() {
			if _, ok := want[e.A.ID]; !ok && e.A.App == "aoe" {
				d.Store.Remove(e.A.ID)
			}
		}
	}
	for id, s := range want {
		cur, ok := d.Store.Get(id)
		r := d.readAoe(s, cur)
		r.Began = began
		if !ok {
			// A tile that comes back must not give an id its last one gave: a late answer could name it.
			e := &sessions.Entry{External: true, Session: sessions.Aoe(s.Tmux), PromptN: int(time.Now().UnixMilli())}
			e.A = model.Agent{ID: id, Tool: s.Tool, External: true, App: "aoe", Status: model.Idle,
				Title: s.Title, Cwd: s.Path, Folder: filepath.Base(s.Path)}
			var since time.Time
			if st, err := os.Stat(r.Transcript); err == nil { // idle since its transcript was last written, not since the deck (re)started
				since = st.ModTime()
			}
			d.aoeAdd(e, since)
		}
		d.Store.Update(id, r.Apply)
	}
}

// aoeAdd puts an agent on the board, unless you hid it since the pass began.
func (d *Daemon) aoeAdd(e *sessions.Entry, since time.Time) {
	d.aoe.mu.Lock() // aoeHide waits, then takes the agent off again
	defer d.aoe.mu.Unlock()
	if _, ok := d.aoe.hidden[e.A.ID]; !ok {
		d.Store.AddSince(e, since)
	}
}

// aoeDropHidden notes what aoe listed (want), and takes the hidden agents
// out of it. One shows again once its status isn't what it was when you hid
// it, or it was gone from a complete list. An empty list says nothing: aoe
// may have just started.
func (d *Daemon) aoeDropHidden(want map[string]aoe.Session, incomplete bool) {
	d.aoe.mu.Lock()
	defer d.aoe.mu.Unlock()
	if !incomplete || d.aoe.last == nil {
		d.aoe.last = map[string]aoe.Session{}
	}
	maps.Copy(d.aoe.last, want)
	gone := !incomplete && len(want) > 0 // a session not listed has ended
	for id, h := range d.aoe.hidden {
		s, ok := want[id]
		switch {
		case ok && s.State() == h.State():
			d.aoe.hidden[id] = s
			delete(want, id)
		case ok || gone:
			delete(d.aoe.hidden, id)
		}
	}
}

// aoeTranscriptOf is the transcript of a Claude session, for its agent as it is
// now (cur), and whether it is the one cur was read from.
func aoeTranscriptOf(s aoe.Session, cur sessions.Entry) (path string, same bool) {
	if s.ClaudeID == "" || cur.SessionID == s.ClaudeID && cur.Transcript != "" {
		return cur.Transcript, true
	}
	if !s.Sandboxed { // its transcript is in the sandbox
		if path, ok := claude.FindTranscript(projectsDirs(homeAccount()), s.Path, s.ClaudeID); ok {
			return path, false
		}
	}
	return "", false
}

// aoeAsks: the session's transcript ends in a question or a plan that has no
// answer yet, however old.
func aoeAsks(s aoe.Session, cur sessions.Entry) bool {
	if s.Tool != "claude" || s.ClaudeID == "" {
		return false
	}
	path, _ := aoeTranscriptOf(s, cur)
	if path == "" {
		return false
	}
	t, ok := claude.ReadTurn(path)
	return ok && !t.Over && t.InTool && (t.Tool == "AskUserQuestion" || t.Tool == "ExitPlanMode")
}

// readAoe reads a session's transcript, and its screen when it waits, for
// its agent as it is now (cur). It holds no lock: a read can take seconds.
func (d *Daemon) readAoe(s aoe.Session, cur sessions.Entry) aoe.Report {
	r := aoe.Report{Session: s}
	if s.Tool == "claude" {
		tail := cur.TranscriptTail
		path, same := aoeTranscriptOf(s, cur)
		if r.Transcript = path; !same {
			tail = sessions.TranscriptTail{}
		}
		if r.Transcript != "" {
			r.Tail = d.source().Read(r.Transcript, tail)
			r.Turn, r.Tool = claude.TranscriptTurn(r.Transcript, 10*time.Minute)
			// When its process started is not known here.
			r.Subagents = claude.Subagents(r.Transcript, time.Time{}, time.Now())
		}
		if s.State() == "Waiting" {
			if screen, err := d.aoeTerm().Read(sessions.AoeSession{AoeTmux: s.Tmux}.Handle(), aoeBack); err == nil {
				r.Screen = &screen
			}
		}
	}
	r.Now = time.Now()
	return r
}

// ---- actions --------------------------------------------------------------

// aoeStillAsks is nil while the agent's screen shows the question with the
// fingerprint asked.
func (d *Daemon) aoeStillAsks(h terminal.Handle, asked string) error {
	screen, err := d.aoeTerm().Read(h, aoeBack)
	if err != nil {
		return err
	}
	if now := aoe.Fingerprint(screen); now == "" || now != asked {
		return apperrors.ErrStalePrompt
	}
	return nil
}

// aoeInterrupt sends Escape once: in a session that has stopped, another one
// does something else. The caller holds the agent's lock.
func (d *Daemon) aoeInterrupt(t terminal.Terminal, h terminal.Handle, e sessions.Entry) error {
	if !e.AoeStopped.IsZero() {
		return apperrors.With(apperrors.ErrConflict, "Esc was already sent and may have stopped the agent: to send another now, use aoe")
	}
	if !agent.EscapeStops(e.A.Status) {
		return apperrors.With(apperrors.ErrConflict, "the agent isn't working or asking: there is nothing to interrupt")
	}
	err := t.Send(h, "", terminal.Escape)
	for _, refusal := range []error{aoe.ErrNoPane, aoe.ErrCopyMode, aoe.ErrSynchronized, aoe.ErrInputOff} {
		if errors.Is(err, refusal) {
			return err // nothing was sent
		}
	}
	d.Store.Update(e.A.ID, func(x *sessions.Entry) bool {
		x.AoeStopped, x.AoeEscaped = time.Now(), err == nil
		if err != nil || !agent.EscapeStops(x.A.Status) {
			return false
		}
		x.AoeHeld = x.AoeStopped
		x.Apply(agent.Done)
		return true
	})
	return err
}

// aoeHide keeps an aoe agent off the board until its status changes.
func (d *Daemon) aoeHide(e sessions.Entry) {
	d.aoe.mu.Lock()
	if d.aoe.hidden == nil {
		d.aoe.hidden = map[string]aoe.Session{}
	}
	d.aoe.hidden[e.A.ID] = d.aoe.last[e.A.ID]
	d.aoe.mu.Unlock()
	d.Store.Remove(e.A.ID)
}

// aoeHidden is the Claude sessions of the hidden agents: syncLive leaves
// them off the deck too, while aoe is there.
func (d *Daemon) aoeHidden() []string {
	d.aoe.mu.Lock()
	defer d.aoe.mu.Unlock()
	if d.aoe.last == nil {
		return nil
	}
	var ids []string
	for _, s := range d.aoe.hidden {
		if s.ClaudeID != "" {
			ids = append(ids, s.ClaudeID)
		}
	}
	return ids
}
