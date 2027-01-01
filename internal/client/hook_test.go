package client_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eltrovert/amera/internal/client"
)

// A synthetic transcript in the shape Claude Code writes.
const transcript = `{"type":"user","uuid":"p1","message":{"role":"user","content":"old question"}}
{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"t0","name":"Edit","input":{"file_path":"/work/demo/old.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t0","content":"ok"}]}}
{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"old answer"}]}}
{"type":"user","uuid":"p2","message":{"content":"add a retry cap"}}
{"type":"assistant","message":{"id":"m3","content":[{"type":"thinking","thinking":"hidden thought"}]}}
{"type":"assistant","message":{"id":"m3","content":[{"type":"text","text":"Reading first."}]}}
{"type":"assistant","message":{"id":"m3","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/work/demo/queue.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"package queue"}]}]}}
{"type":"assistant","message":{"id":"m4","content":[{"type":"tool_use","id":"t2","name":"Edit","input":{"file_path":"/work/demo/retry.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"no such file","is_error":true}]}}
{"type":"assistant","message":{"id":"m5","content":[{"type":"tool_use","id":"t3","name":"Write","input":{"file_path":"/work/demo/cap.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t3","content":"written"}]}}
{"type":"user","isMeta":true,"message":{"content":"meta note"}}
{"type":"user","isSidechain":true,"uuid":"s1","message":{"content":"subagent prompt"}}
{"type":"assistant","isSidechain":true,"message":{"id":"s2","content":[{"type":"text","text":"subagent answer"}]}}
{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user]"}]}}
{"type":"assistant","message":{"id":"m6","content":[{"type":"text","text":"Capped retries at five."}]}}
`

func TestClaudeCodeTakesOnlyTheLastTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	input := `{"session_id":"abc","transcript_path":"` + path + `","cwd":"/work/demo"}`
	turn, err := client.Turn("claude-code", nil, strings.NewReader(input))
	if err != nil || turn == nil {
		t.Fatal(turn, err)
	}
	if turn.Prompt != "add a retry cap" || turn.Reply != "Capped retries at five." || turn.SessionID != "abc" || turn.Project != "demo" {
		t.Errorf("%+v", turn)
	}
	var tools []string
	for _, c := range turn.ToolCalls {
		tools = append(tools, c.Tool+":"+c.Status)
	}
	if got := strings.Join(tools, " "); got != "Read:done Edit:error Write:done" {
		t.Error(got)
	}
	if !slices.Equal(turn.FilesRead, []string{"queue.go"}) || !slices.Equal(turn.FilesModified, []string{"cap.go"}) {
		t.Error(turn.FilesRead, turn.FilesModified)
	}
	again, _ := client.Turn("claude-code", nil, strings.NewReader(input))
	if again.UID != turn.UID || turn.UID == "" {
		t.Error("a hook fired twice must send the same uid")
	}
}

// A transcript row says where its prompt came from. All three markers mean a program started the
// turn, as `claude -p` does. The table changes the markers of the last prompt.
func TestClaudeCodeOneOffIsMarkedOnlyWhenAProgramAsked(t *testing.T) {
	const head = `{"type":"user","uuid":"p1","message":{"role":"user","content":"old question"}}
{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"old answer"}]}}
`
	for _, tc := range []struct {
		name, m string
		want    bool
		author  string
	}{
		{"typed by a person", `"entrypoint":"cli","promptSource":"typed"`, false, "person"},
		{"older transcript without the fields", ``, false, ""},
		{"two of three markers", `"entrypoint":"sdk-cli","promptSource":"sdk"`, false, ""},
		{"run by a program", `"entrypoint":"sdk-cli","promptSource":"sdk","turnOrigin":"sdk"`, true, ""},
	} {
		row := `{"type":"user","uuid":"p2"MARKERS,"message":{"content":"add a retry cap"}}`
		if tc.m != "" {
			row = strings.Replace(row, "MARKERS", ","+tc.m, 1)
		}
		body := strings.Replace(row, "MARKERS", "", 1) + `
{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/work/demo/retry.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"package demo"}]}}
{"type":"assistant","message":{"id":"m6","content":[{"type":"text","text":"Capped retries at five."}]}}
`
		path := filepath.Join(t.TempDir(), "s.jsonl")
		if err := os.WriteFile(path, []byte(head+body), 0o600); err != nil {
			t.Fatal(err)
		}
		turn, err := client.Turn("claude-code", nil, strings.NewReader(`{"session_id":"abc","transcript_path":"`+path+`","cwd":"/work/demo"}`))
		if err != nil || turn == nil {
			t.Fatalf("%s: %v %v", tc.name, turn, err)
		}
		if turn.Prompt != "add a retry cap" || turn.OneOff != tc.want || turn.Author != tc.author {
			t.Errorf("%s: prompt %q, OneOff %v, want %v, Author %q, want %q", tc.name, turn.Prompt, turn.OneOff, tc.want, turn.Author, tc.author)
		}
	}
}

func TestCodexAndTrivialTurns(t *testing.T) {
	note := func(reply string) string {
		data, _ := json.Marshal(map[string]any{
			"type": "agent-turn-complete", "thread-id": "th", "turn-id": "1", "cwd": "/work/demo",
			"input-messages": []string{"why"}, "last-assistant-message": reply,
		})
		return string(data)
	}
	long := strings.Repeat("because the queue was not locked. ", 3)
	turn, err := client.Turn("codex", []string{note(long)}, nil)
	if err != nil || turn == nil || turn.Prompt != "why" || turn.SessionID != "th" || turn.UID == "" {
		t.Fatal(turn, err)
	}
	if turn, err := client.Turn("codex", []string{note("ok")}, nil); turn != nil || err != nil {
		t.Error("a short reply without tools is not worth keeping", turn, err)
	}
}

func TestProjectFromOrigin(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:acme/shop-api.git":           "acme/shop-api",
		"https://user:pw@github.com/octo/thing":      "octo/thing",
		"ssh://git@host.example:22/group/sub/x.git/": "group/x",
		"/srv/git/local.git":                         "/local",
	} {
		dir := t.TempDir()
		for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", remote}} {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Skip(string(out), err)
			}
		}
		t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
		project, owner := client.Project(dir)
		if owner+"/"+project != want {
			t.Errorf("%s: %s/%s", remote, owner, project)
		}
	}
}
