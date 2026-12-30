package aoe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// tempDir is short, since socket paths have a length limit.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "aoe")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func listen(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// gated answers as aoe does, which refuses a Host it doesn't know.
func gated(h http.HandlerFunc) http.HandlerFunc {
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

func serveAt(t *testing.T, path string, h http.HandlerFunc) {
	t.Helper()
	srv := &http.Server{Handler: gated(h)}
	go srv.Serve(listen(t, path))
	t.Cleanup(func() { srv.Close() })
}

func serve(t *testing.T, h http.HandlerFunc) Client {
	t.Helper()
	path := filepath.Join(tempDir(t), "api.sock")
	serveAt(t, path, h)
	return Client{Socket: path}
}

func answer(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }
}

func TestLive(t *testing.T) {
	var asked string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.RequestURI()
		w.Write([]byte(`{"sessions":[
			{"id":"a1","profile":"default","title":"api","tool":"claude","project_path":"/work/api","status":"Idle",
			 "agent_session_id":"0b6c4f7e-0000-4000-8000-000000000001","is_sandboxed":true,"later":{"field":1},
			 "agent_pane":{"state":"alive","tmux_session":"aoe_api_0a1b2c3d"}},
			{"id":"a1","profile":"other","status":"Running","agent_session_id":null,"agent_pane":{"tmux_session":"aoe_Café_0a1b2c3d"}},
			{"id":"s1","profile":"default","status":"Idle"},
			{"id":"s2","profile":"default","status":"Idle","agent_pane":null},
			{"id":"s3","profile":"default","status":"Idle","agent_pane":{"state":"dead"}}
		],"incomplete":false,"later":true}`))
	})
	got, err := c.Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := "GET /api/sessions?state=live"; asked != want {
		t.Errorf("asked %q, want %q", asked, want)
	}
	want := List{Sessions: []Session{
		{ID: "a1", Profile: "default", Title: "api", Tool: "claude", Path: "/work/api", Status: "Idle",
			ClaudeID: "0b6c4f7e-0000-4000-8000-000000000001", Tmux: "aoe_api_0a1b2c3d", Sandboxed: true},
		{ID: "a1", Profile: "other", Status: "Running", Tmux: "aoe_Café_0a1b2c3d"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if a, b := got.Sessions[0].Key(), got.Sessions[1].Key(); a != "default/a1" || b != "other/a1" {
		t.Errorf("keys %q and %q", a, b)
	}
}

func TestLiveIncomplete(t *testing.T) {
	got, err := serve(t, answer(`{"sessions":[],"incomplete":true}`)).Live(context.Background())
	if err != nil || !got.Incomplete {
		t.Fatalf("got %+v, %v; want incomplete", got, err)
	}
}

func TestLiveTmuxNames(t *testing.T) {
	for name, safe := range map[string]bool{
		"aoe_api_0a1b2c3d":    true,
		"aoe_Café_0a1b2c3d":   true,
		"aoe_हिन्दी_0a1b2c3d": true,
		"aoe_ไม้_0a1b2c3d":    true,
		"aoe_my-api_0a1b2c3d": true,
		"aoe_a:0":             false,
		"aoe_=a":              false,
		"aoe_a.1":             false,
		"aoe_a b":             false,
		"aoe_":                false,
		"other_api":           false,
		`aoe_a\n`:             false,
	} {
		got, err := serve(t, answer(`{"sessions":[{"id":"a1","agent_pane":{"tmux_session":"`+name+`"}}]}`)).Live(context.Background())
		if err != nil || len(got.Sessions) != 1 {
			t.Fatalf("%q: got %+v, %v; want one session", name, got, err)
		}
		want := ""
		if safe {
			want = name
		}
		if got.Sessions[0].Tmux != want {
			t.Errorf("%q: Tmux %q, want %q", name, got.Sessions[0].Tmux, want)
		}
	}
}

func TestLiveNotRunning(t *testing.T) {
	refused := filepath.Join(tempDir(t), "api.sock")
	l := listen(t, refused)
	l.SetUnlinkOnClose(false)
	l.Close()
	release := make(chan struct{})
	silent := serve(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)

	t.Setenv("HOME", tempDir(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	for name, c := range map[string]Client{
		"no socket anywhere": {},
		"missing socket":     {Socket: filepath.Join(tempDir(t), "api.sock")},
		"refused":            {Socket: refused},
		"no answer":          silent,
	} {
		if _, err := c.Live(context.Background()); !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s: %v, want ErrNotRunning", name, err)
		}
	}
}

func TestLiveCallerDone(t *testing.T) {
	release := make(chan struct{})
	silent := serve(t, func(http.ResponseWriter, *http.Request) { <-release })
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	midBody, cancelMidBody := context.WithCancel(context.Background())
	defer cancelMidBody()
	cut := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"sessions":[`))
		w.(http.Flusher).Flush()
		time.AfterFunc(100*time.Millisecond, cancelMidBody)
		<-release
	})
	defer close(release)

	for name, tc := range map[string]struct {
		c    Client
		ctx  context.Context
		want error
	}{
		"cancelled before":     {silent, cancelled, context.Canceled},
		"deadline, no answer":  {silent, deadline, context.DeadlineExceeded},
		"cancelled, half read": {cut, midBody, context.Canceled},
	} {
		if _, err := tc.c.Live(tc.ctx); err != tc.want {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

func TestRealSocketRefused(t *testing.T) {
	home := tempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if got := realHome(); got == home {
		t.Fatalf("the real home follows HOME: %q", got)
	}
	// A temp folder stands in for the real home, so nothing here can reach the user's aoe.
	was := realHome
	realHome = func() string { return home }
	t.Cleanup(func() { realHome = was })
	serveAt(t, filepath.Join(home, ".agent-of-empires", "daemon", "api.sock"), answer(`{"sessions":[]}`))
	defer func() {
		if recover() == nil {
			t.Error("a client with no socket named reached the one under the home folder")
		}
	}()
	Client{}.Live(context.Background())
}

func TestLiveBadAnswer(t *testing.T) {
	const private = `"title":"secret plan","project_path":"/work/hidden"`
	for name, h := range map[string]http.HandlerFunc{
		"status": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{`+private+`}`, http.StatusInternalServerError)
		},
		"bad json":   answer(`{"sessions":[{` + private),
		"wrong type": answer(`{"sessions":[{` + private + `,"id":7}]}`),
		"over 8 MiB": answer(`{"sessions":[]}` + strings.Repeat(" ", 8<<20)),
		"cut short": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.Write([]byte(`{"sessions":[]}`))
		},
	} {
		got, err := serve(t, h).Live(context.Background())
		if err == nil || errors.Is(err, ErrNotRunning) {
			t.Errorf("%s: %v, want an error other than ErrNotRunning", name, err)
			continue
		}
		if msg := err.Error(); strings.Contains(msg, "secret") || strings.Contains(msg, "/work") {
			t.Errorf("%s: the error gives away the answer: %s", name, msg)
		}
		if len(got.Sessions) != 0 {
			t.Errorf("%s: got sessions %+v", name, got.Sessions)
		}
	}
}

func TestSocketPath(t *testing.T) {
	home, xdg := tempDir(t), tempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if got := SocketPath(); got != "" {
		t.Fatalf("with no socket: %q", got)
	}
	// From the last looked at to the first: each one added wins.
	for _, p := range []string{
		filepath.Join(home, ".agent-of-empires", "daemon", "api.sock"),
		filepath.Join(home, ".config", "agent-of-empires", "daemon", "api.sock"),
		filepath.Join(xdg, "agent-of-empires", "daemon", "api.sock"),
	} {
		serveAt(t, p, answer(`{"sessions":[]}`))
		if got := SocketPath(); got != p {
			t.Errorf("got %q, want %q", got, p)
		}
		if _, err := (Client{}).Live(context.Background()); err != nil {
			t.Errorf("a client with no socket named: %v", err)
		}
	}
}

// A session id becomes part of a file's path.
func TestLiveClaudeIDs(t *testing.T) {
	const id = "0b6c4f7e-0000-4000-8000-000000000001"
	for in, want := range map[string]string{
		id: id, "": "", "*": "", "../../secret": "", id + "/../x": "", id + `\n`: "", "0b6c4f7e": "",
	} {
		got, err := serve(t, answer(`{"sessions":[{"id":"a1","agent_session_id":"`+in+`","agent_pane":{"tmux_session":"aoe_a"}}]}`)).Live(context.Background())
		if err != nil || len(got.Sessions) != 1 || got.Sessions[0].ClaudeID != want {
			t.Errorf("%q: %+v, %v", in, got, err)
		}
	}
}

func TestLiveTitles(t *testing.T) {
	key := "gh" + "p_" + strings.Repeat("a1B2", 9)
	for in, want := range map[string]string{
		"fix the login":          "fix the login",
		strings.Repeat("é", 80):  strings.Repeat("é", 80),
		strings.Repeat("é", 100): strings.Repeat("é", 79) + "…",
		"a\u202eb":               "a<U+202E>b",
	} {
		if got := title(t, in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"use " + key, strings.Repeat("x", 60) + " " + key} { // whole, and across the cut
		if got := title(t, in); strings.Contains(got, key[:8]) {
			t.Errorf("a key shows: %q", got)
		}
	}
}

// title is the title of a session aoe calls name.
func title(t *testing.T, name string) string {
	t.Helper()
	got, err := serve(t, answer(`{"sessions":[{"id":"a1","title":"`+name+`","agent_pane":{"tmux_session":"aoe_a"}}]}`)).Live(context.Background())
	if err != nil || len(got.Sessions) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	return got.Sessions[0].Title
}
