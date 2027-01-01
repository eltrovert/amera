package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eltrovert/amera/internal/server"
	"github.com/eltrovert/amera/internal/store"
	"github.com/eltrovert/amera/internal/worker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type env struct {
	t          *testing.T
	st         *store.Store
	db         string
	url, token string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := filepath.Join(t.TempDir(), "amera.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	token, err := st.AddToken("laptop")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.New(st, nil, slog.New(slog.DiscardHandler)))
	t.Cleanup(srv.Close)
	return &env{t, st, db, srv.URL, token}
}

func (e *env) do(method, path, token, body string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func (e *env) ok(method, path, body string) string {
	e.t.Helper()
	status, out := e.do(method, path, e.token, body)
	if status >= 300 {
		e.t.Fatalf("%s %s: %d %s", method, path, status, out)
	}
	return out
}

func (e *env) found(query string) []store.Memory {
	e.t.Helper()
	var out struct{ Results []store.Memory }
	if err := json.Unmarshal([]byte(e.ok("GET", "/v1/memories?"+query, "")), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Results
}

type tailnet struct{ token string }

// The Host is what a Tailscale proxy would forward to the loopback listener.
func (tn tailnet) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = "box.tail1234.ts.net"
	r.Header.Set("Authorization", "Bearer "+tn.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) mcp(tool string, args map[string]any) (string, bool) {
	e.t.Helper()
	ctx := context.Background()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: e.url + "/mcp", HTTPClient: &http.Client{Transport: tailnet{e.token}}, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	data, _ := json.Marshal(res)
	return string(data), res.IsError
}

func TestAuth(t *testing.T) {
	e := newEnv(t)
	gone, _ := e.st.AddToken("old")
	if err := e.st.RevokeToken("old"); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, path := range []string{"/v1/memories?q=x", "/v1/context?project=p", "/v1/memories/1", "/mcp", "/nothing"} {
		for _, token := range []string{"", "wrong", gone} {
			status, body := e.do("GET", path, token, "")
			if status != http.StatusUnauthorized {
				t.Errorf("GET %s with %q: %d", path, token, status)
			}
			bodies = append(bodies, body)
		}
	}
	if status, _ := e.do("POST", "/v1/turns", gone, `{"uid":"a","harness":"amp"}`); status != 401 {
		t.Errorf("revoked token queued a turn: %d", status)
	}
	for _, b := range bodies {
		if b != bodies[0] {
			t.Errorf("unknown and revoked are told apart: %q != %q", b, bodies[0])
		}
	}
	if status, _ := e.do("GET", "/healthz", "", ""); status != 200 {
		t.Errorf("healthz: %d", status)
	}
}

func TestMachineComesFromToken(t *testing.T) {
	e := newEnv(t)
	e.ok("POST", "/v1/memories", `{"narrative":"over http","machine":"evil"}`)
	e.mcp("memory_store", map[string]any{"text": "over mcp", "machine": "evil"})
	if out, isError := e.mcp("memory_store", map[string]any{"text": "over mcp, honest"}); isError {
		t.Fatal(out)
	}
	for _, m := range e.found("") {
		if m.Machine != "laptop" {
			t.Errorf("%q written as %q", m.Narrative, m.Machine)
		}
	}
}

func TestSearch(t *testing.T) {
	e := newEnv(t)
	e.ok("POST", "/v1/memories", `{"project":"p","narrative":"The memory store keeps one SQLite file"}`)
	e.ok("POST", "/v1/memories", `{"project":"p","narrative":"Penyimpanan ingatan memakai berkas tunggal; 100% lokal"}`)
	for query, want := range map[string]int{
		"memoryStore":          1,
		"memory_store":         1,
		"src/memory/store.go":  1,
		"ingatan berkas":       1,
		`"`:                    0,
		`memory" OR title:*`:   1,
		`NEAR( AND NOT -store`: 1,
		"SQL":                  1, // only the substring fallback finds part of a word
		"100%":                 1,
		"%":                    1,
		"_":                    0,
		"zzz":                  0,
	} {
		if got := e.found("q=" + strings.NewReplacer("%", "%25", " ", "+", `"`, "%22", "&", "%26").Replace(query)); len(got) != want {
			t.Errorf("search %q: %d results, want %d", query, len(got), want)
		}
	}
}

func TestStoreTwiceIsOnce(t *testing.T) {
	e := newEnv(t)
	body := `{"uid":"u1","project":"p","narrative":"said twice"}`
	first, second := e.ok("POST", "/v1/memories", body), e.ok("POST", "/v1/memories", body)
	if !strings.Contains(first, `"created":true`) || !strings.Contains(second, `{"id":1,"created":false}`) {
		t.Errorf("%s / %s", first, second)
	}
}

func TestHiddenStaysHidden(t *testing.T) {
	e := newEnv(t)
	e.ok("POST", "/v1/memories", `{"project":"p","narrative":"visible neighbour"}`)
	e.ok("POST", "/v1/memories", `{"project":"p","narrative":"poisoned advice"}`)
	if err := e.st.Hide(2, false); err != nil {
		t.Fatal(err)
	}
	seen := []string{
		e.ok("GET", "/v1/memories?q=poisoned", ""),
		e.ok("GET", "/v1/memories?q=poison", ""),
		e.ok("GET", "/v1/memories", ""),
		e.ok("GET", "/v1/context?project=p", ""),
		e.ok("GET", "/v1/context?project=p&q=poisoned", ""),
	}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"memory_search", map[string]any{"query": "poisoned advice"}},
		{"memory_get", map[string]any{"ids": []int{1, 2}}},
		{"memory_timeline", map[string]any{"id": 1}},
		{"memory_timeline", map[string]any{"id": 2}},
	} {
		out, _ := e.mcp(call.tool, call.args)
		seen = append(seen, out)
	}
	_, byID := e.do("GET", "/v1/memories/2", e.token, "")
	for _, out := range append(seen, byID) {
		if strings.Contains(out, "poisoned advice") {
			t.Errorf("hidden memory shown: %s", out)
		}
	}
	if err := e.st.Hide(2, true); err != nil {
		t.Fatal(err)
	}
	if len(e.found("q=poisoned")) != 1 {
		t.Error("undo did not bring it back")
	}
}

func TestContextIsBounded(t *testing.T) {
	e := newEnv(t)
	for i := range 10 {
		e.ok("POST", "/v1/memories", fmt.Sprintf(`{"project":"p","narrative":"%d %s"}`, i, strings.Repeat("é…", 900)))
	}
	out := e.ok("GET", "/v1/context?project=p&limit=50", "")
	if n := len([]rune(out)); n != 2000 || !json.Valid([]byte(`"`+strings.ReplaceAll(out, "\n", " ")+`"`)) || strings.ContainsRune(out, '\ufffd') {
		t.Errorf("context is %d runes", n)
	}
	if out := e.ok("GET", "/v1/context?q=x", ""); out != "" {
		t.Errorf("no project must give nothing: %q", out)
	}
}

func TestContextIgnoresSmallTalk(t *testing.T) {
	e := newEnv(t)
	e.ok("POST", "/v1/memories", `{"project":"p","narrative":"yes, do that: the agent said to go ahead with retries"}`)
	for q, want := range map[string]bool{"yes+do+that": false, "ya+lanjut+aja+retries": true, "how+do+retries+work": true} {
		if got := e.ok("GET", "/v1/context?project=p&q="+q, "") != ""; got != want {
			t.Errorf("context for %q: %v, want %v", q, got, want)
		}
	}
	if len(e.found("q=yes")) != 1 {
		t.Error("an explicit search for a common word must still work")
	}
}

// model is a fake OpenAI-compatible server. reply returns a status and the message content.
type model struct {
	calls atomic.Int32
	url   string
}

func newModel(t *testing.T, reply func(n int) (int, string)) *model {
	m := &model{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, content := reply(int(m.calls.Add(1)))
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
			"usage":   map[string]int{"total_tokens": 7},
		})
	}))
	t.Cleanup(srv.Close)
	m.url = srv.URL
	return m
}

func (e *env) work(m *model, logs io.Writer) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := &worker.Worker{
		Store: e.st, URL: m.url, Model: "fake", Key: "k", Poll: time.Millisecond, Backoff: time.Nanosecond,
		Log: slog.New(slog.NewTextHandler(logs, nil)),
	}
	go func() { defer close(done); w.Run(ctx) }()
	e.t.Cleanup(func() { cancel(); <-done })
}

func (e *env) until(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			e.t.Fatal("timed out waiting for " + what)
		}
	}
}

func (e *env) health() (memories, queued, dead int) {
	e.t.Helper()
	memories, queued, dead, err := e.st.Counts()
	if err != nil {
		e.t.Fatal(err)
	}
	return
}

const turn = `{"uid":"turn-1","harness":"amp","session_id":"T-1","project":"p","prompt":"fix it","reply":"fixed"}`

const answer = "```json\n" + `{"observations":[
	{"type":"nonsense","title":"Retries need a cap","narrative":"The agent capped retries."},
	{"type":"bugfix","title":"","narrative":"no title, skipped"}],
	"summary":{"request":"fix retries","completed":"capped"}}` + "\n```"

func TestResentTurnIsStoredOnce(t *testing.T) {
	e := newEnv(t)
	m := newModel(t, func(int) (int, string) { return 200, answer })
	e.ok("POST", "/v1/turns", turn)
	e.ok("POST", "/v1/turns", turn)
	e.work(m, io.Discard)
	e.until("the memory", func() bool { memories, queued, _ := e.health(); return memories == 1 && queued == 0 })
	if out := e.ok("POST", "/v1/turns", turn); !strings.Contains(out, `"queued":true`) {
		t.Errorf("resend: %s", out)
	}
	if _, queued, _ := e.health(); queued != 0 || m.calls.Load() != 1 {
		t.Errorf("processed turn queued again: %d queued, %d calls", queued, m.calls.Load())
	}
	if got := e.found("q=retries"); len(got) != 1 || got[0].Type != "discovery" || got[0].Harness != "amp" {
		t.Errorf("%+v", got)
	}
	if out := e.ok("GET", "/v1/context?project=p", ""); !strings.Contains(out, "fix retries") {
		t.Errorf("no session summary in context: %q", out)
	}
}

func TestOutageKeepsTurnMalformedReplyKillsIt(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		content string
		dead    int
	}{
		"503":       {503, "", 0},
		"429":       {429, "", 0},
		"wrong key": {400, "API key not valid", 0},
		"malformed": {200, "I cannot do that", 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			var healed atomic.Bool
			m := newModel(t, func(int) (int, string) {
				if healed.Load() {
					return 200, answer
				}
				return tc.status, tc.content
			})
			e.ok("POST", "/v1/turns", turn)
			e.work(m, io.Discard)
			if tc.dead == 0 {
				e.until("8 calls", func() bool { return m.calls.Load() >= 8 })
				if _, queued, dead := e.health(); queued != 1 || dead != 0 {
					t.Fatalf("queued %d dead %d", queued, dead)
				}
				healed.Store(true)
				e.until("recovery", func() bool { memories, _, _ := e.health(); return memories == 1 })
				return
			}
			e.until("death", func() bool { _, _, dead := e.health(); return dead == 1 })
			if n := m.calls.Load(); n != 5 {
				t.Errorf("%d calls before death", n)
			}
			healed.Store(true)
			if n, err := e.st.RetryDead(); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			e.until("retry", func() bool { memories, _, _ := e.health(); return memories == 1 })
		})
	}
}

func TestOneOffSessionIsNotShownToANewOne(t *testing.T) {
	e := newEnv(t)
	// Each reply carries a different request, so each stored summary can be told from the others'.
	m := newModel(t, func(n int) (int, string) {
		ask := []string{"", "call the search tool", "nightly check", "cap the retries"}[n%4]
		return 200, `{"observations":[{"type":"discovery","title":"Retries need a cap","narrative":"The agent capped retries."}],` +
			`"summary":{"request":"` + ask + `","completed":"done"}}`
	})
	e.work(m, io.Discard)
	// Two one-off runs, then a real session: whichever order they are processed in, the newest
	// real one must be what a new session is shown, and never a test.
	for _, turn := range []string{
		`{"uid":"test","harness":"amp","session_id":"T-test","project":"p","prompt":"call the search tool","reply":"ok","oneoff":true}`,
		`{"uid":"cron","harness":"claude-code","session_id":"c-cron","project":"p","prompt":"nightly check","reply":"ok","oneoff":true}`,
		`{"uid":"real","harness":"amp","session_id":"T-real","project":"p","prompt":"cap the retries","reply":"done"}`,
	} {
		e.ok("POST", "/v1/turns", turn)
	}
	e.until("three turns are done", func() bool { _, queued, _ := e.health(); return queued == 0 })

	var n int
	e.st.DB.QueryRow(`select count(*) from sessions where project = 'p'`).Scan(&n)
	if n != 3 {
		t.Fatalf("sessions stored: %d, want 3", n)
	}
	out := e.ok("GET", "/v1/context?project=p", "")
	if !strings.Contains(out, "cap the retries") || strings.Contains(out, "search tool") || strings.Contains(out, "nightly check") {
		t.Errorf("a new session must be shown the real session only, got: %q", out)
	}
	// What a one-off run stored stays searchable.
	if len(e.found("retries")) == 0 {
		t.Error("memories of a one-off run stay searchable")
	}
}

func TestCompleteIsAtomic(t *testing.T) {
	e := newEnv(t)
	e.ok("POST", "/v1/turns", turn)
	job, err := e.st.Next(nil)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	good := store.Memory{Title: "a", Narrative: "a", Type: "bugfix"}
	bad := store.Memory{Title: "b", Narrative: "b", Type: "not-a-type"}
	if err := e.st.Complete(job, store.Summary{Request: "r"}, []store.Memory{good, bad}, nil, nil); err == nil {
		t.Fatal("the schema accepted a bad type")
	}
	memories, queued, _ := e.health()
	sum, _ := e.st.SessionSummary(job.Session())
	if memories != 0 || queued != 1 || sum.Request != "" {
		t.Errorf("half written: %d memories, %d queued, summary %q", memories, queued, sum.Request)
	}
	e.ok("POST", "/v1/turns", turn)
	if _, queued, _ := e.health(); queued != 1 {
		t.Error("turn marked done although nothing was written")
	}
}

func TestSecretsNeverReachDisk(t *testing.T) {
	e := newEnv(t)
	secret := "ghp_" + strings.Repeat("a1B2c3D4", 5)
	var logs bytes.Buffer
	reply, _ := json.Marshal(map[string]any{
		"observations": []any{map[string]any{"title": "t " + secret, "narrative": "n " + secret, "facts": []string{secret}}},
		"summary":      map[string]string{"request": secret},
	})
	m := newModel(t, func(int) (int, string) { return 200, string(reply) })
	e.ok("POST", "/v1/turns", fmt.Sprintf(`{"uid":%[1]q,"harness":"amp","session_id":"s","project":"p","prompt":%[1]q,"reply":%[1]q,
		"tool_calls":[{"tool":"Bash","input":%[1]q,"output":%[1]q}],"files_read":[%[1]q]}`, secret))
	e.ok("POST", "/v1/memories", fmt.Sprintf(`{"project":"p","narrative":"direct %[1]s","title":%[1]q,"facts":[%[1]q]}`, secret))
	e.mcp("memory_store", map[string]any{"text": "mcp " + secret})

	onDisk := func() {
		t.Helper()
		files, _ := filepath.Glob(e.db + "*")
		for _, f := range files {
			if data, _ := os.ReadFile(f); bytes.Contains(data, []byte(secret)) {
				t.Errorf("secret in %s", filepath.Base(f))
			}
		}
	}
	onDisk() // while the turn is still queued
	e.work(m, &logs)
	e.until("the turn", func() bool { memories, queued, _ := e.health(); return memories == 3 && queued == 0 })
	onDisk()
}

// say sends one turn that the model answers with one correction, and waits until it is stored.
func (e *env) say(uid, project, owner, extra string) {
	e.t.Helper()
	e.ok("POST", "/v1/turns", fmt.Sprintf(`{"uid":%q,"harness":"claude-code","session_id":%q,"project":%q,"owner":%q,
		"prompt":"Fix the tests.\nAlways ask me BEFORE every push, please.","reply":"ok"%s}`, uid, uid, project, owner, extra))
	e.until(uid, func() bool { _, queued, _ := e.health(); return queued == 0 })
}

func correction(quote, rule string, remember bool) func(int) (int, string) {
	return func(int) (int, string) {
		out, _ := json.Marshal(map[string]any{"observations": []any{}, "summary": map[string]string{"request": "r"},
			"corrections": []any{map[string]any{"quote": quote, "rule": rule, "lesson": 0, "remember": remember}}})
		return 200, string(out)
	}
}

const typed = `,"author":"person"`

func TestLessonStaysWhereItWasApproved(t *testing.T) {
	e := newEnv(t)
	e.work(newModel(t, correction("ask me before every push", "Ask before every push.", false)), io.Discard)
	shown := func() string {
		var in []string
		for _, at := range []string{"project=shop-api&owner=acme", "project=billing&owner=ACME", "project=globex-app&owner=globex", "project=notes&owner="} {
			if strings.Contains(e.ok("GET", "/v1/context?lessons=1&q=anything&"+at, ""), "Ask before every push.") {
				in = append(in, strings.TrimPrefix(strings.Split(at, "&")[0], "project="))
			}
		}
		return strings.Join(in, " ")
	}
	e.say("s1", "shop-api", "acme", typed)
	if got := shown(); got != "" {
		t.Errorf("shown after one session in: %s", got)
	}
	e.say("s2", "shop-api", "acme", typed)
	if got := shown(); got != "shop-api" {
		t.Errorf("active after two sessions, shown in: %q", got)
	}
	for _, step := range []struct{ scope, want string }{
		{"company", "shop-api billing"}, {"everywhere", "shop-api billing globex-app notes"}, {"project", "shop-api"},
	} {
		if err := e.st.ApproveLesson(1, step.scope); err != nil {
			t.Fatal(err)
		}
		if got := shown(); got != step.want {
			t.Errorf("approved for %s, shown in %q, want %q", step.scope, got, step.want)
		}
	}
	if out := e.ok("GET", "/v1/context?project=shop-api&owner=acme", ""); strings.Contains(out, "every push") {
		t.Errorf("lessons shown without being asked for: %s", out)
	}
	if err := e.st.EnforceLesson(1, "pre-push hook"); err != nil {
		t.Fatal(err)
	}
	if got := shown(); got != "" {
		t.Errorf("an enforced lesson is still shown in %s", got)
	}
}

func TestLessonNeedsProof(t *testing.T) {
	const quote = "ask me before every push"
	for _, tc := range []struct {
		name, quote, extra string
		remember           bool
		sessions           []string
		want               string
	}{
		{"invented quote", "never push to main", typed, true, []string{"s1", "s2"}, ""},
		{"too short to prove anything", "ask me", typed, true, []string{"s1"}, ""},
		{"scheduled run", quote, typed + `,"oneoff":true`, true, []string{"s1", "s2"}, ""},
		{"sent by another agent", quote, `,"author":"agent"`, true, []string{"s1", "s2"}, ""},
		{"asked to remember", quote, typed, true, []string{"s1"}, "active"},
		{"sender unknown", quote, "", true, []string{"s1", "s2", "s3"}, "proposed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.work(newModel(t, correction(tc.quote, "Ask before every push.", tc.remember)), io.Discard)
			for _, uid := range tc.sessions {
				e.say(uid, "shop-api", "acme", tc.extra)
			}
			found, err := e.st.Lessons("", "")
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if len(found) != 0 {
					t.Errorf("stored %+v", found)
				}
				return
			}
			if len(found) != 1 || found[0].Status != tc.want || found[0].Sessions != len(tc.sessions) {
				t.Errorf("want one %s lesson of %d sessions, got %+v", tc.want, len(tc.sessions), found)
			}
		})
	}
}

func TestOneSessionCountsOnce(t *testing.T) {
	e := newEnv(t)
	m := newModel(t, correction("ask me before every push", "Ask before every push.", false))
	e.work(m, io.Discard)
	for i := range 3 {
		e.say("s1", "shop-api", "acme", fmt.Sprintf(`,"author":"person","uid":"turn-%d"`, i))
	}
	found, err := e.st.Lessons("", "")
	if err != nil || len(found) != 1 || found[0].Status != "proposed" || found[0].Sessions != 1 || m.calls.Load() != 3 {
		t.Errorf("%+v %v after %d turns", found, err, m.calls.Load())
	}
}

func TestBadCorrectionsDoNotCostTheTurn(t *testing.T) {
	e := newEnv(t)
	e.work(newModel(t, func(int) (int, string) {
		return 200, `{"observations":[{"type":"bugfix","title":"a","narrative":"kept"}],"summary":{"request":"r"},"corrections":"none"}`
	}), io.Discard)
	e.say("s1", "p", "acme", typed)
	if memories, _, dead := e.health(); memories != 1 || dead != 0 {
		t.Errorf("%d memories, %d dead", memories, dead)
	}
}

func TestSearchStaysInTheCompany(t *testing.T) {
	e := newEnv(t)
	e.st.Personal = []string{"me"}
	for _, owner := range []string{"acme", "globex", "me", ""} {
		e.ok("POST", "/v1/memories", fmt.Sprintf(`{"project":"p-%[1]s","owner":%[1]q,"narrative":"retries of %[1]s"}`, owner))
	}
	for query, want := range map[string]int{"q=retries&owner=Acme": 3, "q=etrie&owner=acme": 3, "q=retries&owner=": 2, "q=retries": 4} {
		found := e.found(query)
		if len(found) != want {
			t.Errorf("%s: %d results, want %d", query, len(found), want)
		}
		for _, m := range found {
			if m.Owner == "globex" && query != "q=retries" {
				t.Errorf("%s found a memory of another company", query)
			}
		}
	}
	if out, _ := e.mcp("memory_search", map[string]any{"query": "retries", "owner": "acme"}); strings.Contains(out, "globex") || !strings.Contains(out, "p-acme") {
		t.Errorf("mcp: %s", out)
	}
	if out, _ := e.mcp("memory_search", map[string]any{"query": "retries", "all_companies": true}); !strings.Contains(out, "globex") {
		t.Errorf("mcp, all companies: %s", out)
	}
}

func TestReplace(t *testing.T) {
	e := newEnv(t)
	e.ok("POST", "/v1/memories", `{"project":"p","owner":"acme","narrative":"PRs target main"}`)
	e.ok("POST", "/v1/memories", `{"project":"other","owner":"acme","narrative":"unrelated"}`)
	newer := `{"project":"p","owner":"acme","narrative":"PRs target develop","replaces":1}`
	for _, body := range []string{
		`{"project":"other","owner":"acme","narrative":"x","replaces":1}`,
		`{"project":"p","owner":"globex","narrative":"x","replaces":1}`,
		`{"project":"p","owner":"acme","narrative":"PRs target main","replaces":1}`,
	} {
		if status, out := e.do("POST", "/v1/memories", e.token, body); status != 400 {
			t.Errorf("%s: %d %s", body, status, out)
		}
	}
	if memories, _, _ := e.health(); memories != 2 {
		t.Errorf("a refused write left %d memories", memories)
	}
	// Sent twice, as a client does that got no answer.
	first, second := e.ok("POST", "/v1/memories", newer), e.ok("POST", "/v1/memories", newer)
	if !strings.Contains(first, `"created":true`) || !strings.Contains(second, `"created":false`) {
		t.Errorf("%s / %s", first, second)
	}
	if got := e.found("q=target"); len(got) != 1 || got[0].Narrative != "PRs target develop" {
		t.Errorf("%+v", got)
	}
	if out := e.ok("GET", "/v1/memories/1", ""); !strings.Contains(out, "PRs target main") {
		t.Errorf("the old memory must stay readable: %s", out)
	}
	if err := e.st.Hide(1, true); err != nil {
		t.Fatal(err)
	}
	if got := e.found("q=target"); len(got) != 2 {
		t.Errorf("undo did not restore it: %+v", got)
	}
}
