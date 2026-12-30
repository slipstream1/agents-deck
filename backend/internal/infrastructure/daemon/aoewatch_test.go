package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brushknight/agents-deck/backend/internal/application/apperrors"
	"github.com/brushknight/agents-deck/backend/internal/application/bus"
	"github.com/brushknight/agents-deck/backend/internal/application/ports/in/commands/agentanswer"
	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/sessions"
	"github.com/brushknight/agents-deck/backend/internal/application/ports/out/terminal"
	agentsvc "github.com/brushknight/agents-deck/backend/internal/application/services/agent"
	"github.com/brushknight/agents-deck/backend/internal/application/store"
	"github.com/brushknight/agents-deck/backend/internal/domain/access"
	"github.com/brushknight/agents-deck/backend/internal/domain/agent"
	"github.com/brushknight/agents-deck/backend/internal/domain/model"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/aoe"
	"github.com/brushknight/agents-deck/backend/internal/infrastructure/tmux"
)

// fakeAoe is aoe's API and the terminal of its sessions.
type fakeAoe struct {
	list    aoe.List
	listErr error

	mu         sync.Mutex
	screen     string
	captureErr error
	sendErr    error
	onSend     func() // runs while the keys are on their way
	onCapture  func()
	captured   []string
	backs      []int
	sent       []string // "<tmux session> <text> <keys>"
}

func (f *fakeAoe) Live(ctx context.Context) (aoe.List, error) {
	if ctx.Err() != nil {
		return aoe.List{}, ctx.Err()
	}
	return f.list, f.listErr
}

func (f *fakeAoe) Capture(h terminal.Handle, back int) (string, error) {
	s, err := f.Read(h, back)
	return s.Visible, err
}

func (f *fakeAoe) Read(h terminal.Handle, back int) (aoe.Screen, error) {
	if f.onCapture != nil {
		f.onCapture()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captured, f.backs = append(f.captured, h.ID), append(f.backs, back)
	if f.captureErr != nil {
		return aoe.Screen{}, f.captureErr
	}
	return aoe.Screen{Visible: f.screen}, nil
}

func (f *fakeAoe) Send(h terminal.Handle, text string, keys ...terminal.Key) error {
	f.mu.Lock()
	line := h.ID + " " + text
	for _, k := range keys {
		line += " " + string(k)
	}
	f.sent = append(f.sent, line)
	f.mu.Unlock()
	if f.onSend != nil {
		f.onSend()
	}
	return f.sendErr
}

func (f *fakeAoe) Paste(h terminal.Handle, text string) error { return f.Send(h, "paste "+text) }
func (f *fakeAoe) Kill(terminal.Handle) error                 { return terminal.ErrAppRuns }
func (f *fakeAoe) List() ([]terminal.Handle, error)           { return nil, nil }
func (f *fakeAoe) Focus(terminal.Handle) error                { return aoe.ErrNoWindow }

const (
	aoeClaude = "22222222-2222-4222-8222-222222222222"
	aoeTmux   = "aoe_Fix_login_0a1b2c3d"
)

func aoeSession(status string) aoe.Session {
	return aoe.Session{ID: "0a1b2c3d", Profile: "main", Title: "Fix login", Tool: "claude", Path: "/work/api",
		Status: status, ClaudeID: aoeClaude, Tmux: aoeTmux}
}

func aoeList(list ...aoe.Session) aoe.List { return aoe.List{Sessions: list} }

var aoeID = aoeAgentID("main/0a1b2c3d")

func aoeDeck(t *testing.T) (*Daemon, *fakeAoe) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root) // no transcript or setting of the person's own
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("AGENTSTERM_HOME", filepath.Join(root, "deck"))
	if err := os.MkdirAll(filepath.Join(root, "deck"), 0o700); err != nil {
		t.Fatal(err)
	}
	d, f := &Daemon{Store: store.New(nil, "test", "0")}, &fakeAoe{screen: questionScreen}
	d.aoe.client, d.aoe.term = f, f
	return d, f
}

func onDeck(d *Daemon) []string {
	var ids []string
	for _, e := range d.Store.Entries() {
		ids = append(ids, e.A.ID)
	}
	return ids
}

func aoeAgent(t *testing.T, d *Daemon) sessions.Entry {
	t.Helper()
	e, ok := d.Store.Get(aoeID)
	if !ok {
		t.Fatal("the session has no tile")
	}
	return e
}

// asked puts the session on the deck with its question open.
func asked(t *testing.T, d *Daemon) *model.Prompt {
	t.Helper()
	d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	p := aoeAgent(t, d).A.Waiting
	if p == nil || len(p.Options) != 4 {
		t.Fatalf("no question to answer: %+v", p)
	}
	return p
}

func TestAoeAgentID(t *testing.T) {
	// printf 'aoe:main/0a1b2c3d' | sha256sum
	if aoeID != "ecf4e1" {
		t.Errorf("id %s", aoeID)
	}
}

func TestAoeAgentsOnTheDeck(t *testing.T) {
	d, f := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	e := aoeAgent(t, d)
	if e.A.Status != model.Running || e.A.App != "aoe" || e.A.Tool != "claude" || e.A.Title != "Fix login" || e.A.Folder != "api" ||
		!e.External || !e.A.External || e.AoeTmux != aoeTmux || e.SessionID != aoeClaude {
		t.Fatalf("running: %+v", e)
	}
	if len(f.captured) != 0 {
		t.Errorf("read the screen of a session that isn't waiting: %q", f.captured)
	}

	p := asked(t, d)
	if p.Title != "do you prefer red or blue?" || p.Options[1].Label != "blue Choose blue" {
		t.Errorf("question: %+v", p)
	}
	if !reflect.DeepEqual(f.captured, []string{aoeTmux}) || f.backs[0] != 200 {
		t.Errorf("captured %q, back %v", f.captured, f.backs)
	}
	if again := asked(t, d); again.ID != p.ID {
		t.Error("prompt rebuilt for the same question")
	}

	d.syncAoe(time.Now(), aoeList(aoeSession("Stopped")))
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("a stopped session has a tile: %q", ids)
	}
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	d.syncAoe(time.Now(), aoeList())
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("tile stayed after its session: %q", ids)
	}
}

func TestAoeIncompleteListRemovesNothing(t *testing.T) {
	d, _ := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	d.syncAoe(time.Now(), aoe.List{Incomplete: true})
	aoeAgent(t, d)
	d.syncAoe(time.Now(), aoeList())
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("tile stayed: %q", ids)
	}
}

func TestAoeFailedReads(t *testing.T) {
	d, f := aoeDeck(t)
	ctx := context.Background()
	f.list = aoeList(aoeSession("Idle"))
	fail := func(n int) {
		f.listErr = aoe.ErrNotRunning
		for range n {
			_ = d.pollAoe(ctx)
		}
		f.listErr = nil
	}
	_ = d.pollAoe(ctx)
	fail(2)
	aoeAgent(t, d)
	_ = d.pollAoe(ctx) // a good read starts the count over
	fail(2)
	aoeAgent(t, d)

	ended, cancel := context.WithCancel(ctx)
	cancel()
	_ = d.pollAoe(ended) // the deck stops: says nothing of aoe
	aoeAgent(t, d)

	fail(1)
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("tile stayed after three failed reads: %q", ids)
	}
	_ = d.pollAoe(ctx)
	aoeAgent(t, d)
}

func TestAoeSwitchedOffOrIsolated(t *testing.T) {
	off := false
	for name, set := range map[string]func(*Daemon){
		"aoe false":   func(d *Daemon) { d.Cfg.Aoe = &off },
		"a test deck": func(d *Daemon) { d.Isolated = true },
	} {
		d, f := aoeDeck(t)
		f.list = aoeList(aoeSession("Idle"))
		set(d)
		done := make(chan struct{})
		go func() { d.WatchAoe(context.Background()); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: still watching", name)
		}
		if ids := onDeck(d); len(ids) != 0 {
			t.Errorf("%s: %q", name, ids)
		}
	}
}

func TestWatchAoe(t *testing.T) {
	d, f := aoeDeck(t)
	f.list = aoeList(aoeSession("Idle"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.WatchAoe(ctx); close(done) }()
	for deadline := time.Now().Add(2 * time.Second); len(onDeck(d)) == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	aoeAgent(t, d)
}

func TestAoeHiddenUntilItsStatusChanges(t *testing.T) {
	d, _ := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	if err := d.Dismiss(aoeID); err != nil {
		t.Fatal(err)
	}
	d.syncAoe(time.Now(), aoe.List{Incomplete: true})
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	if ids := onDeck(d); len(ids) != 0 {
		t.Fatalf("hidden agent back: %q", ids)
	}
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	aoeAgent(t, d)
}

func TestAoeHiddenWhileAoeRestarts(t *testing.T) {
	other := aoeSession("Idle")
	other.ID, other.ClaudeID = "other", ""
	for name, c := range map[string]struct {
		reads []aoe.List // after three failed ones
		back  bool
	}{
		"same status":                 {nil, false},
		"empty at first":              {[]aoe.List{{}}, false},
		"incomplete at first":         {[]aoe.List{{Incomplete: true}, aoeList(aoeSession("Idle"))}, false},
		"another status":              {[]aoe.List{aoeList(aoeSession("Running"))}, true},
		"stopped meanwhile":           {[]aoe.List{aoeList(aoeSession("Stopped"))}, true},
		"stopped, list incomplete":    {[]aoe.List{{Sessions: []aoe.Session{aoeSession("Stopped")}, Incomplete: true}}, true},
		"gone from a complete list":   {[]aoe.List{aoeList(other)}, true},
		"gone from an incomplete one": {[]aoe.List{{Sessions: []aoe.Session{other}, Incomplete: true}}, false},
	} {
		d, f := aoeDeck(t)
		d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
		if err := d.Dismiss(aoeID); err != nil {
			t.Fatal(err)
		}
		f.listErr = aoe.ErrNotRunning
		for range aoeMisses + 1 {
			_ = d.pollAoe(context.Background())
		}
		f.listErr = nil
		for _, l := range append(c.reads, aoeList(aoeSession("Idle"))) {
			f.list = l
			_ = d.pollAoe(context.Background())
		}
		if _, back := d.Store.Get(aoeID); back != c.back {
			t.Errorf("%s: on the deck %v", name, back)
		}
		if n := len(d.aoe.hidden); (n == 0) != c.back {
			t.Errorf("%s: %d kept as hidden", name, n)
		}
	}
}

// One of several hidden sessions ends while the others stay hidden.
func TestAoeHiddenSessionEnds(t *testing.T) {
	d, _ := aoeDeck(t)
	var list aoe.List
	for i := range 8 {
		s := aoeSession("Idle")
		s.ID, s.ClaudeID = fmt.Sprint(i), ""
		list.Sessions = append(list.Sessions, s)
	}
	d.syncAoe(time.Now(), list)
	for _, id := range onDeck(d) {
		if err := d.Dismiss(id); err != nil {
			t.Fatal(err)
		}
	}
	d.syncAoe(time.Now(), aoeList(list.Sessions[0]))
	if len(d.aoe.hidden) != 1 || len(onDeck(d)) != 0 {
		t.Errorf("%d kept as hidden, on the deck: %q", len(d.aoe.hidden), onDeck(d))
	}
}

// Agents hidden while a pass runs don't come back with it.
func TestAoeHiddenDuringAPass(t *testing.T) {
	d, f := aoeDeck(t)
	var list aoe.List
	for _, id := range []string{"a", "b", "c", "d"} {
		s := aoeSession("Waiting")
		s.ID, s.ClaudeID = id, ""
		list.Sessions = append(list.Sessions, s)
	}
	d.syncAoe(time.Now(), list)
	var once sync.Once
	f.onCapture = func() {
		once.Do(func() { // the first of the pass: the others are still to come
			for _, id := range onDeck(d) {
				if err := d.Dismiss(id); err != nil {
					t.Error(err)
				}
			}
		})
	}
	d.syncAoe(time.Now(), list)
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("back on the deck: %q", ids)
	}
}

// liveClaude makes Claude Code's own list name the session, with
// `sessions auto`, so the deck shows it unless aoe does.
func liveClaude(t *testing.T, d *Daemon) {
	t.Helper()
	old := tmux.Socket
	tmux.Socket = "agentsdeck-test-aoe"
	t.Cleanup(func() { tmux.Socket = old })
	if err := os.WriteFile(filepath.Join(os.Getenv("AGENTSTERM_HOME"), "config.json"), []byte(`{"sessions":"auto"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(t.TempDir(), "claude")
	list := `[{"cwd":"/work/api","kind":"interactive","startedAt":1791446002609,"sessionId":"` + aoeClaude + `","name":"x","pid":4242,"status":"idle"}]`
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho '"+list+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d.live.claudeBin = fake
}

func TestAoeSessionIsShownOnce(t *testing.T) {
	d, f := aoeDeck(t)
	liveClaude(t, d)
	s := aoeSession("Idle")
	s.ClaudeID = ""
	d.syncLive()
	d.syncAoe(time.Now(), aoeList(s)) // aoe doesn't know the Claude session yet
	if ids := onDeck(d); len(ids) != 2 {
		t.Fatalf("on the deck: %q", ids)
	}
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	d.syncLive()
	if ids := onDeck(d); !reflect.DeepEqual(ids, []string{aoeID}) {
		t.Errorf("on the deck: %q", ids)
	}

	// Hidden, it doesn't come back as a session started by hand.
	if err := d.Dismiss(aoeID); err != nil {
		t.Fatal(err)
	}
	d.syncLive()
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("hidden, but on the deck: %q", ids)
	}

	// aoe gone: the deck's own list shows it.
	f.listErr = aoe.ErrNotRunning
	for range 3 {
		_ = d.pollAoe(context.Background())
	}
	d.syncLive()
	if ids := onDeck(d); !reflect.DeepEqual(ids, []string{liveAgentID(aoeClaude)}) {
		t.Errorf("without aoe, on the deck: %q", ids)
	}

	// aoe back: it is still hidden.
	f.listErr, f.list = nil, aoeList(aoeSession("Idle"))
	_ = d.pollAoe(context.Background())
	d.syncLive()
	if ids := onDeck(d); len(ids) != 0 {
		t.Errorf("aoe back, on the deck: %q", ids)
	}
}

// aoeTranscript writes the session's transcript and returns its path.
func aoeTranscript(t *testing.T, lines string) string {
	t.Helper()
	path := filepath.Join(os.Getenv("HOME"), ".claude", "projects", "-work-api", aoeClaude+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const (
	aoeTurn = `{"type":"user","message":{"content":"next"}}
{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","content":[{"type":"tool_use","name":"Grep"}],"usage":{"input_tokens":20,"output_tokens":5}}}
`
	aoeTurnOver = `{"type":"assistant","message":{"id":"m1","model":"claude-opus-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":20,"output_tokens":5}}}
`
)

func TestAoeReadsTheTranscript(t *testing.T) {
	d, _ := aoeDeck(t)
	list := aoeList(aoeSession("Idle"))
	d.syncAoe(time.Now(), list) // nothing written yet
	path := aoeTranscript(t, aoeTurn)
	d.syncAoe(time.Now(), list)
	d.syncAoe(time.Now(), list)
	e := aoeAgent(t, d)
	if e.Transcript != path || e.A.Tokens.Input != 20 || e.A.Status != model.Running || e.A.Activity == nil || e.A.Activity.Tool != "Grep" ||
		e.A.Title != "Fix login" {
		t.Errorf("%q %+v", e.Transcript, e.A)
	}
}

func TestAoeIdleSinceItsTranscriptWasWritten(t *testing.T) {
	d, _ := aoeDeck(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(aoeTranscript(t, aoeTurnOver), at, at); err != nil {
		t.Fatal(err)
	}
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	if e := aoeAgent(t, d); !e.A.StatusSince.Equal(at) {
		t.Errorf("idle since %v, not %v", e.A.StatusSince, at)
	}
}

// A sandboxed session's transcript isn't on this computer, and another
// tool's isn't Claude's: they show what aoe says of them.
func TestAoeStatusOnly(t *testing.T) {
	for name, change := range map[string]func(*aoe.Session){
		"sandboxed":    func(s *aoe.Session) { s.Sandboxed = true },
		"another tool": func(s *aoe.Session) { s.Tool = "codex" },
	} {
		d, _ := aoeDeck(t)
		aoeTranscript(t, aoeTurn)
		s := aoeSession("Idle")
		change(&s)
		d.syncAoe(time.Now(), aoeList(s))
		if e := aoeAgent(t, d); e.Transcript != "" || e.A.Status != model.Idle || e.A.Tool != s.Tool {
			t.Errorf("%s: %q %s %s", name, e.Transcript, e.A.Status, e.A.Tool)
		}
	}
}

func TestAoeAnswer(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	if err := d.Answer(aoeID, "old", "1"); !errors.Is(err, apperrors.ErrStalePrompt) {
		t.Errorf("another prompt: %v", err)
	}
	if err := d.Answer(aoeID, p.ID, "9"); !errors.Is(err, apperrors.ErrBadKey) {
		t.Errorf("no such option: %v", err)
	}
	if len(f.sent) != 0 {
		t.Fatalf("typed %q", f.sent)
	}
	f.backs = nil
	// The highlight moved: still the same question.
	f.screen = strings.NewReplacer("❯ 1.", "  1.", "  2.", "❯ 2.").Replace(questionScreen)
	if err := d.Answer(aoeID, p.ID, "2"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.sent, []string{aoeTmux + " 2"}) || !reflect.DeepEqual(f.backs, []int{200}) {
		t.Errorf("sent %q, back %v", f.sent, f.backs)
	}
	// aoe and the screen are a moment behind: it isn't asked again.
	d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	if e := aoeAgent(t, d); e.A.Status != model.Running || e.A.Waiting != nil || e.AoeHeld.IsZero() {
		t.Errorf("answered: %+v, held %v", e.A, e.AoeHeld)
	}
}

func TestAoeAnswerToAChangedScreen(t *testing.T) {
	down := errors.New("tmux didn't answer")
	for name, c := range map[string]struct {
		screen string
		err    error
		want   error
	}{
		"another question":   {strings.Replace(questionScreen, "red or blue", "tea or coffee", 1), nil, apperrors.ErrStalePrompt},
		"another option":     {strings.Replace(questionScreen, "2. Blue", "2. Green", 1), nil, apperrors.ErrStalePrompt},
		"no question":        {"⏺ Done.\n", nil, apperrors.ErrStalePrompt},
		"nothing":            {"", nil, apperrors.ErrStalePrompt},
		"it can't be read":   {questionScreen, down, down},
		"its pane has gone":  {questionScreen, aoe.ErrNoPane, aoe.ErrNoPane},
		"its top is cut off": {questionScreen[strings.Index(questionScreen, " ☐ Colour"):], nil, apperrors.ErrStalePrompt},
	} {
		d, f := aoeDeck(t)
		p := asked(t, d)
		f.screen, f.captureErr = c.screen, c.err
		if err := d.Answer(aoeID, p.ID, "1"); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if len(f.sent) != 0 {
			t.Errorf("%s: typed %q", name, f.sent)
		}
		if e := aoeAgent(t, d); e.A.Waiting == nil || e.A.Waiting.ID != p.ID || !e.AoeHeld.IsZero() {
			t.Errorf("%s: counts as answered: %+v", name, e.A)
		}
	}
}

// otherQuestion is another question, open where questionScreen was.
var otherQuestion = strings.Replace(questionScreen, "red or blue", "tea or coffee", 1)

// lateAnswer gives the answer to a prompt of a tile that left the deck, now
// that its session is back with another question.
func lateAnswer(t *testing.T, d *Daemon, f *fakeAoe, old string) {
	t.Helper()
	p := aoeAgent(t, d).A.Waiting
	if p == nil || p.Title != "do you prefer tea or coffee?" {
		t.Fatalf("the other question isn't open: %+v", p)
	}
	if err := d.Answer(aoeID, old, "1"); !errors.Is(err, agent.ErrStalePrompt) || len(f.sent) != 0 {
		t.Errorf("late answer to %s, with %s open: %v, typed %q", old, p.ID, err, f.sent)
	}
	if err := d.Answer(aoeID, p.ID, "1"); err != nil || len(f.sent) != 1 {
		t.Errorf("answer to %s: %v, typed %q", p.ID, err, f.sent)
	}
}

func TestAoeLateAnswerAfterFailedReads(t *testing.T) {
	d, f := aoeDeck(t)
	old := asked(t, d).ID
	f.listErr = aoe.ErrNotRunning
	for range aoeMisses {
		_ = d.pollAoe(context.Background())
	}
	if ids := onDeck(d); len(ids) != 0 {
		t.Fatalf("on the deck: %q", ids)
	}
	time.Sleep(5 * time.Millisecond) // reads are 2 s apart
	f.listErr, f.list, f.screen = nil, aoeList(aoeSession("Waiting")), otherQuestion
	_ = d.pollAoe(context.Background())
	lateAnswer(t, d, f, old)
}

func TestAoeLateAnswerAfterHiding(t *testing.T) {
	d, f := aoeDeck(t)
	old := asked(t, d).ID
	if err := d.Dismiss(aoeID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	f.screen = otherQuestion
	d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	lateAnswer(t, d, f, old)
}

// A prompt's id counts up from the time its tile was made, and fits a board's
// buffers, which hold a NUL too.
func TestAoePromptIDFitsTheLink(t *testing.T) {
	d, _ := aoeDeck(t)
	before := time.Now().UnixMilli()
	id := asked(t, d).ID
	n, err := strconv.ParseInt(strings.TrimPrefix(id, "p"), 10, 64)
	if err != nil || n <= before || n > time.Now().UnixMilli()+1 {
		t.Errorf("id %s, made at %d: %v", id, before, err)
	}
	options, err := os.ReadFile("../../../../proto/agentsdeck/link/v1/link.options")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Prompt.id", "Answer.prompt_id"} {
		m := regexp.MustCompile(regexp.QuoteMeta(field) + `\s+max_size:(\d+)`).FindSubmatch(options)
		if m == nil {
			t.Fatalf("no limit for %s", field)
		}
		if size, _ := strconv.Atoi(string(m[1])); len(id) >= size {
			t.Errorf("%s: %s is %d characters, for a buffer of %d", field, id, len(id), size)
		}
	}
}

// Without a fingerprint of what was shown there is nothing to compare with,
// even when the screen has none either.
func TestAoeAnswerWithoutAFingerprint(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	d.Store.Update(aoeID, func(e *sessions.Entry) bool { e.AoeAsked = ""; return true })
	for _, screen := range []string{questionScreen, "⏺ Done.\n"} {
		f.screen = screen
		if err := d.Answer(aoeID, p.ID, "1"); !errors.Is(err, apperrors.ErrStalePrompt) || len(f.sent) != 0 {
			t.Errorf("%v, typed %q", err, f.sent)
		}
	}
}

// Two answers to one prompt that arrive together type once: the bus lets one
// at a time reach the agent. Run it with -race.
func TestAoeTwoAnswersTypeOnce(t *testing.T) {
	d, f := aoeDeck(t)
	f.onSend = func() { time.Sleep(50 * time.Millisecond) }
	p := asked(t, d)
	b := bus.New(d.Locks(), nil, nil)
	agentsvc.Register(b, agentsvc.NewService(d))
	by := access.Caller{Kind: access.KindLocal}.Holding(access.Admin, access.Local)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := bus.Send[agentanswer.AgentAnswerCommand, agentsvc.Done](context.Background(), b,
				agentanswer.AgentAnswerCommand{AgentID: aoeID, PromptID: p.ID, Key: "1", Caller: by})
			errs <- err
		}()
	}
	first, second := <-errs, <-errs
	if first != nil { // the one that typed may report last
		first, second = second, first
	}
	if first != nil || !errors.Is(second, apperrors.ErrStalePrompt) {
		t.Errorf("%v, %v", first, second)
	}
	if !reflect.DeepEqual(f.sent, []string{aoeTmux + " 1"}) {
		t.Errorf("sent %q", f.sent)
	}
}

func TestAoeAnswerTimesOut(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	f.sendErr = context.DeadlineExceeded
	if err := d.Answer(aoeID, p.ID, "1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	if e := aoeAgent(t, d); len(f.sent) != 1 || e.A.Waiting == nil || e.A.Waiting.ID != p.ID || !e.AoeHeld.IsZero() {
		t.Fatalf("sent %q; %+v", f.sent, e.A)
	}
	// The key did arrive: a second tap finds the question gone.
	f.sendErr, f.screen = nil, "⏺ Red it is.\n"
	if err := d.Answer(aoeID, p.ID, "1"); !errors.Is(err, apperrors.ErrStalePrompt) || len(f.sent) != 1 {
		t.Errorf("%v, sent %q", err, f.sent)
	}
}

// The next question reaches the deck before the answer to the last one is
// noted: it stays open.
func TestAoeNextQuestionWhileAnswering(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	f.onSend = func() {
		f.screen = strings.Replace(questionScreen, "red or blue", "tea or coffee", 1)
		d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	}
	if err := d.Answer(aoeID, p.ID, "1"); err != nil {
		t.Fatal(err)
	}
	if e := aoeAgent(t, d); e.A.Status != model.Waiting || e.A.Waiting == nil || e.A.Waiting.Title != "do you prefer tea or coffee?" {
		t.Errorf("%+v", e.A)
	}
}

// The watcher reads the screen after the key landed and before the answer is
// noted, while aoe still says waiting: that is no new question.
func TestAoeAnsweredScreenReadWhileAnswering(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	f.onSend = func() {
		f.screen = "⏺ Red it is.\n"
		d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	}
	if err := d.Answer(aoeID, p.ID, "1"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if e := aoeAgent(t, d); e.A.Status != model.Running || e.A.Waiting != nil || e.AoeHeld.IsZero() {
			t.Errorf("%+v", e.A)
		}
		d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	}
}

// A next question too long to show has no options either, and stays.
func TestAoeNextQuestionTooLongWhileAnswering(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	f.onSend = func() {
		f.screen = strings.Replace(questionScreen, "red or blue", strings.Repeat("x\n", 1500), 1)
		d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	}
	if err := d.Answer(aoeID, p.ID, "1"); err != nil {
		t.Fatal(err)
	}
	if e := aoeAgent(t, d); e.A.Waiting == nil || !strings.Contains(e.A.Waiting.Title, "too long") {
		t.Errorf("%+v", e.A)
	}
}

func TestAoeRenamedWithAQuestionOpen(t *testing.T) {
	d, f := aoeDeck(t)
	p := asked(t, d)
	s := aoeSession("Waiting")
	s.Title, s.Tmux = "Fix logout", "aoe_Fix_logout_0a1b2c3d"
	d.syncAoe(time.Now(), aoeList(s))
	e := aoeAgent(t, d)
	if len(onDeck(d)) != 1 || e.A.Title != "Fix logout" || e.A.Waiting == nil || e.A.Waiting.ID != p.ID {
		t.Fatalf("renamed: %+v", e.A)
	}
	if err := d.Answer(aoeID, p.ID, "1"); err != nil || !reflect.DeepEqual(f.sent, []string{s.Tmux + " 1"}) {
		t.Errorf("%v, sent %q", err, f.sent)
	}
}

func TestAoeQuestionForm(t *testing.T) {
	const form = "────────────────────\n←  ☒ Color  ☐ Toppings  ✔ Submit  →\n\nWhich toppings?\n\n❯ 1. [ ] Cheese\n  2. [✔] Ham\n  3. [ ] Type something\n     Submit\n  4. Chat about this\n"
	d, f := aoeDeck(t)
	f.screen = form
	d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
	p := aoeAgent(t, d).A.Waiting
	if p == nil || len(p.Options) != 3 {
		t.Fatalf("form: %+v", p)
	}
	next := p.Options[2].Key
	f.screen = strings.Replace(form, "[ ] Cheese", "[✔] Cheese", 1)
	if err := d.Answer(aoeID, p.ID, next); !errors.Is(err, apperrors.ErrStalePrompt) || len(f.sent) != 0 {
		t.Errorf("next on a changed tab: %v, sent %q", err, f.sent)
	}
	f.screen = form
	if err := d.Answer(aoeID, p.ID, next); err != nil || !reflect.DeepEqual(f.sent, []string{aoeTmux + " \t"}) {
		t.Errorf("next: %v, sent %q", err, f.sent)
	}
}

func TestAoeInterrupt(t *testing.T) {
	d, f := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	for _, status := range []model.Status{model.Running, model.Waiting, model.Idle, model.Error, model.Starting, model.Exited} {
		f.sent = nil
		d.Store.Update(aoeID, func(e *sessions.Entry) bool {
			e.SetStatus(status)
			e.AoeStopped = time.Time{}
			return true
		})
		err := d.Interrupt(aoeID)
		if status == model.Running || status == model.Waiting {
			if err != nil || !reflect.DeepEqual(f.sent, []string{aoeTmux + "  Escape"}) {
				t.Errorf("%s: %v, sent %q", status, err, f.sent)
			}
		} else if !errors.Is(err, apperrors.ErrConflict) || len(f.sent) != 0 {
			t.Errorf("%s: %v, sent %q", status, err, f.sent)
		}
	}
}

// justInterrupted taps interrupt once more, which must be refused.
func justInterrupted(t *testing.T, d *Daemon, when string) {
	t.Helper()
	if err := d.Interrupt(aoeID); !errors.Is(err, apperrors.ErrConflict) ||
		err.Error() != "Esc was already sent and may have stopped the agent: to send another now, use aoe" {
		t.Errorf("%s: %v", when, err)
	}
}

func TestAoeTwoInterruptsSendOneEscape(t *testing.T) {
	d, f := aoeDeck(t)
	working := aoeList(aoeSession("Running"))
	d.syncAoe(time.Now(), working)
	if err := d.Interrupt(aoeID); err != nil {
		t.Fatal(err)
	}
	if e := aoeAgent(t, d); e.A.Status != model.Idle || e.A.Unseen {
		t.Errorf("interrupted: %+v", e.A)
	}
	justInterrupted(t, d, "a double tap")
	d.syncAoe(time.Now(), working) // aoe is behind
	justInterrupted(t, d, "aoe still says working")
	d.syncAoe(time.Now().Add(3*time.Second), working)
	justInterrupted(t, d, "a read 3 s later")
	if len(f.sent) != 1 {
		t.Fatalf("sent %q", f.sent)
	}
	d.syncAoe(time.Now().Add(5*time.Second), working) // it works on: this one is meant
	if err := d.Interrupt(aoeID); err != nil || !reflect.DeepEqual(f.sent, []string{aoeTmux + "  Escape", aoeTmux + "  Escape"}) {
		t.Errorf("%v, sent %q", err, f.sent)
	}
}

// A turn you stopped isn't unseen when aoe is slow to say it ended. One that
// finished later is.
func TestAoeInterruptedTurnIsntUnseen(t *testing.T) {
	const s = time.Second
	type read struct {
		status string
		after  time.Duration // it began this long after Escape
	}
	for name, c := range map[string]struct {
		reads  []read
		unseen bool
	}{
		"aoe is behind":           {[]read{{"Running", s}, {"Running", 3 * s}, {"Idle", 5 * s}}, false},
		"a new turn":              {[]read{{"Running", s}, {"Idle", 3 * s}, {"Running", 60 * s}, {"Idle", 62 * s}}, true},
		"a new turn soon after":   {[]read{{"Idle", s}, {"Running", 2 * s}, {"Idle", 3 * s}}, true},
		"Escape didn't stop it":   {[]read{{"Running", s}, {"Running", 5 * s}, {"Idle", 7 * s}}, true},
		"behind, then a new turn": {[]read{{"Running", s}, {"Idle", 3 * s}, {"Running", 4 * s}, {"Idle", 5 * s}}, true},
	} {
		d, _ := aoeDeck(t)
		d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
		if err := d.Interrupt(aoeID); err != nil {
			t.Fatal(err)
		}
		sent := time.Now()
		for _, r := range c.reads {
			d.syncAoe(sent.Add(r.after), aoeList(aoeSession(r.status)))
		}
		if e := aoeAgent(t, d); e.A.Status != model.Idle || e.A.Unseen != c.unseen {
			t.Errorf("%s: %s, unseen %v", name, e.A.Status, e.A.Unseen)
		}
	}
}

// With a transcript, its turn says what goes on while aoe is wrong.
func TestAoeInterruptedTurnWithATranscript(t *testing.T) {
	d, _ := aoeDeck(t)
	aoeTranscript(t, aoeTurn)
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	if err := d.Interrupt(aoeID); err != nil {
		t.Fatal(err)
	}
	sent := time.Now()
	stopped := aoeTurn + `{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}` + "\n"
	aoeTranscript(t, stopped)
	for i, status := range []string{"Running", "Running", "Running", "Idle"} { // aoe is 8 s behind
		d.syncAoe(sent.Add(time.Duration(i+1)*2*time.Second), aoeList(aoeSession(status)))
	}
	if e := aoeAgent(t, d); e.A.Status != model.Idle || e.A.Unseen {
		t.Errorf("stopped: %s, unseen %v", e.A.Status, e.A.Unseen)
	}
	for i, lines := range []string{stopped + aoeTurn, stopped + aoeTurn + aoeTurnOver} { // aoe says Idle all along
		aoeTranscript(t, lines)
		d.syncAoe(sent.Add(time.Duration(i+10)*2*time.Second), aoeList(aoeSession("Idle")))
	}
	if e := aoeAgent(t, d); e.A.Status != model.Idle || !e.A.Unseen {
		t.Errorf("a later turn: %s, unseen %v", e.A.Status, e.A.Unseen)
	}
}

// Whether an Escape that timed out stopped the turn isn't known: its end counts.
func TestAoeTurnEndsAfterAnInterruptThatTimedOut(t *testing.T) {
	d, f := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	f.sendErr = context.DeadlineExceeded
	_ = d.Interrupt(aoeID)
	d.syncAoe(time.Now().Add(time.Second), aoeList(aoeSession("Idle")))
	if e := aoeAgent(t, d); e.A.Status != model.Idle || !e.A.Unseen {
		t.Errorf("%s, unseen %v", e.A.Status, e.A.Unseen)
	}
}

// Subagents keep the tile working after Escape stopped the main thread, so
// another Escape would go into a stopped session, whatever aoe says.
func TestAoeInterruptWhileSubagentsWork(t *testing.T) {
	d, f := aoeDeck(t)
	aoeTranscript(t, aoeTurn)
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	if err := d.Interrupt(aoeID); err != nil {
		t.Fatal(err)
	}
	stopped := aoeTurn + `{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}` + "\n" +
		fmt.Sprintf(`{"type":"user","isMeta":true,"timestamp":%q,"toolUseResult":{"isAsync":true,"status":"async_launched","agentId":"a1111111111111111","description":"look"}}`+"\n",
			time.Now().UTC().Format(time.RFC3339Nano))
	aoeTranscript(t, stopped)
	for i, status := range []string{"Idle", "Running", "Idle", "Running"} {
		d.syncAoe(time.Now().Add(time.Duration(i+1)*5*time.Second), aoeList(aoeSession(status)))
		if e := aoeAgent(t, d); e.A.Status != model.Running || !e.Background {
			t.Fatalf("aoe says %s, subagents at work: %s, background %v", status, e.A.Status, e.Background)
		}
		justInterrupted(t, d, "subagents at work, aoe says "+status)
	}
	if len(f.sent) != 1 {
		t.Fatalf("sent %q", f.sent)
	}
	aoeTranscript(t, stopped+aoeTurn) // a new turn
	d.syncAoe(time.Now().Add(time.Minute), aoeList(aoeSession("Running")))
	if err := d.Interrupt(aoeID); err != nil || len(f.sent) != 2 {
		t.Errorf("a new turn: %v, sent %q", err, f.sent)
	}
}

// The same for a tool whose screen and transcript aren't read.
func TestAoeInterruptAnotherTool(t *testing.T) {
	d, f := aoeDeck(t)
	list := func(status string) aoe.List {
		s := aoeSession(status)
		s.Tool = "codex"
		return aoeList(s)
	}
	d.syncAoe(time.Now(), list("Waiting"))
	if err := d.Interrupt(aoeID); err != nil {
		t.Fatal(err)
	}
	d.syncAoe(time.Now(), list("Waiting"))
	if e := aoeAgent(t, d); e.A.Status != model.Idle {
		t.Errorf("late: %s", e.A.Status)
	}
	justInterrupted(t, d, "a double tap")
	d.syncAoe(time.Now().Add(5*time.Second), list("Running"))
	d.syncAoe(time.Now().Add(7*time.Second), list("Waiting"))
	if e := aoeAgent(t, d); e.A.Status != model.Waiting {
		t.Errorf("asks again: %s", e.A.Status)
	}
	if err := d.Interrupt(aoeID); err != nil || len(f.sent) != 2 {
		t.Errorf("%v, sent %q", err, f.sent)
	}
}

func TestAoeInterruptTimesOut(t *testing.T) {
	d, f := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Running")))
	f.sendErr = context.DeadlineExceeded
	if err := d.Interrupt(aoeID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if e := aoeAgent(t, d); e.A.Status != model.Running {
		t.Errorf("counts as stopped: %s", e.A.Status)
	}
	f.sendErr = nil
	justInterrupted(t, d, "after a timeout")
	f.listErr = aoe.ErrNotRunning
	_ = d.pollAoe(context.Background())
	justInterrupted(t, d, "after a failed read")
	if len(f.sent) != 1 {
		t.Errorf("sent %q", f.sent)
	}
}

func TestAoeInterruptRefusedCanBeTriedAgain(t *testing.T) {
	for _, refusal := range []error{aoe.ErrNoPane, aoe.ErrCopyMode, aoe.ErrSynchronized, aoe.ErrInputOff} {
		d, f := aoeDeck(t)
		p := asked(t, d)
		f.sendErr = refusal
		if err := d.Interrupt(aoeID); !errors.Is(err, refusal) {
			t.Errorf("%v: %v", refusal, err)
		}
		if e := aoeAgent(t, d); e.A.Waiting == nil || e.A.Waiting.ID != p.ID || !e.AoeHeld.IsZero() {
			t.Errorf("%v: counts as interrupted: %+v", refusal, e.A)
		}
		f.sendErr = nil
		if err := d.Interrupt(aoeID); err != nil {
			t.Errorf("%v, again: %v", refusal, err)
		}
	}
}

func TestAoeInterruptedQuestionStaysAway(t *testing.T) {
	for name, screen := range map[string]string{"the question": questionScreen, "no question": "⏺ Interrupted\n"} {
		d, f := aoeDeck(t)
		asked(t, d)
		if err := d.Interrupt(aoeID); err != nil {
			t.Fatal(err)
		}
		f.screen = screen
		d.syncAoe(time.Now(), aoeList(aoeSession("Waiting")))
		if e := aoeAgent(t, d); e.A.Status != model.Idle || e.A.Waiting != nil {
			t.Errorf("late, with %s on screen: %+v", name, e.A)
		}
	}
}

// Only aoe's agents are left alone while idle.
func TestInterruptOfAnIdleAgentInAnotherApp(t *testing.T) {
	d := &Daemon{Store: store.New(nil, "test", "0")}
	f := &fakeCmux{}
	d.cmux.dial = func() cmuxAPI { return f }
	d.Store.Add(&sessions.Entry{External: true, Session: sessions.Cmux("S1"),
		A: model.Agent{ID: "m1", Tool: "claude", External: true, App: "cmux", Status: model.Idle}})
	if err := d.Interrupt("m1"); err != nil || !reflect.DeepEqual(f.keys, []string{"escape"}) {
		t.Errorf("%v, keys %q", err, f.keys)
	}
}

func TestAoeTakesNoPrompt(t *testing.T) {
	fastPrompts(t)
	d, f := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	for _, status := range []model.Status{model.Idle, model.Running, model.Waiting, model.Exited} {
		d.Store.Update(aoeID, func(e *sessions.Entry) bool { e.SetStatus(status); return true })
		for how, send := range map[string]func() error{
			"now":            func() error { return d.Prompt(aoeID, "hi", false) },
			"interrupt":      func() error { return d.Prompt(aoeID, "hi", true) },
			"type":           func() error { return d.Type(aoeID, "hi") },
			"clean":          func() error { return d.PromptClean(aoeID, "hi", 1) },
			"held":           func() error { return d.PromptHeld(aoeID, "hi", false) },
			"held interrupt": func() error { return d.PromptHeld(aoeID, "hi", true) },
			"held type":      func() error { return d.TypeHeld(aoeID, "hi") },
			"held clean":     func() error { return d.PromptCleanHeld(aoeID, "hi", 1) },
		} {
			if err := send(); !errors.Is(err, apperrors.ErrReadOnly) || !strings.Contains(err.Error(), "type it in aoe") {
				t.Errorf("%s, %s: %v", status, how, err)
			}
		}
	}
	if len(f.sent) != 0 {
		t.Errorf("typed %q", f.sent)
	}
}

func TestAoeHasNoWindowToOpen(t *testing.T) {
	d, _ := aoeDeck(t)
	d.syncAoe(time.Now(), aoeList(aoeSession("Idle")))
	if err := d.Focus(aoeID); !errors.Is(err, aoe.ErrNoWindow) {
		t.Errorf("focus: %v", err)
	}
}

// aoeGated answers as aoe does, which refuses a Host it doesn't know.
func aoeGated(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		if host != "localhost" && host != "127.0.0.1" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("forbidden: host or origin not allowed"))
			return
		}
		h(w, r)
	}
}

// aoeServer answers on a socket as aoe does, with one idle session.
func aoeServer(t *testing.T, title, claudeID *string) aoe.Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "aoe") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: aoeGated(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []any{map[string]any{
			"id": "0a1b2c3d", "profile": "main", "title": *title, "tool": "claude", "project_path": "/work/api", "status": "Idle",
			"agent_session_id": *claudeID, "agent_pane": map[string]any{"tmux_session": aoeTmux}}}})
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close(); os.Remove(dir) })
	return aoe.Client{Socket: filepath.Join(dir, "s")}
}

func TestAoeSessionIDThatIsNone(t *testing.T) {
	d, _ := aoeDeck(t)
	aoeTranscript(t, aoeTurn) // "*" would find it
	title, id := "Fix login", "*"
	d.aoe.client = aoeServer(t, &title, &id)
	if err := d.pollAoe(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := aoeAgent(t, d); e.Transcript != "" || e.SessionID != "" || e.A.Status != model.Idle {
		t.Errorf("session %q, transcript %q, %s", e.SessionID, e.Transcript, e.A.Status)
	}
	if err := d.Dismiss(aoeID); err != nil || len(d.aoeHidden()) != 0 {
		t.Errorf("%v, hidden sessions %q", err, d.aoeHidden())
	}
}

func TestAoeLongTitle(t *testing.T) {
	d, _ := aoeDeck(t)
	key := "gh" + "p_" + strings.Repeat("a1B2", 9)
	title, id := "Deploy with "+key+strings.Repeat(" and more", 20), aoeClaude
	client := aoeServer(t, &title, &id)
	d.aoe.client = client
	read := func() (string, bool) {
		t.Helper()
		if err := d.pollAoe(context.Background()); err != nil {
			t.Fatal(err)
		}
		list, err := client.Live(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		e := aoeAgent(t, d)
		return e.A.Title, aoe.Report{Session: list.Sessions[0], Now: time.Now()}.Apply(&e)
	}
	got, changed := read()
	if strings.Contains(got, key[:8]) || len([]rune(got)) != 80 || changed {
		t.Errorf("%q, a second read changes it: %v", got, changed)
	}
	title = "Fix logout"
	if got, _ := read(); got != title {
		t.Errorf("renamed: %q", got)
	}
}
