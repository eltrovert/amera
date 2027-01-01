package client_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eltrovert/amera/internal/client"
)

// A program's prompt, a tool result, a subagent's prompt, a very short one and one that is too
// old are left out. A secret is removed from what a person typed, and nothing else is changed.
func TestPromptsAreScrubbedOnThisMachine(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "-Users-someone-Repositories-demo")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	day := func(n int) string { return time.Date(2026, 11, n, 3, 0, 0, 0, time.UTC).Format(time.RFC3339Nano) }
	rows := []map[string]any{
		{"type": "user", "uuid": "p1", "timestamp": day(2), "promptSource": "typed", "message": map[string]any{"content": "Always ask before you push to main"}},
		{"type": "user", "uuid": "p2", "timestamp": day(3), "promptSource": "typed", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "reset my readarr user pass to MediaPass1"}}}},
		{"type": "user", "uuid": "p3", "timestamp": day(3), "promptSource": "typed", "message": map[string]any{"content": "use this installer token a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0"}},
		{"type": "user", "uuid": "p4", "timestamp": day(1), "message": map[string]any{"content": "too old to be read with password hunter2secret"}},
		{"type": "user", "uuid": "p5", "timestamp": day(3), "entrypoint": "sdk-cli", "promptSource": "sdk", "turnOrigin": "sdk", "message": map[string]any{"content": "a program started this turn with password hunter2secret"}},
		{"type": "user", "uuid": "p6", "timestamp": day(3), "promptSource": "typed", "message": map[string]any{"content": "ok"}},
		{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "t", "content": "output with token abcd1234efgh"}}}},
		{"type": "user", "isSidechain": true, "uuid": "p7", "timestamp": day(3), "message": map[string]any{"content": "subagent prompt about the api key"}},
	}
	file := filepath.Join(folder, "s.jsonl")
	if err := os.WriteFile(file, []byte("{not json\n\nnull\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if err := json.NewEncoder(f).Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()

	var out bytes.Buffer
	if err := client.Prompts(root, "", "2026-11-02", false, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := []string{"Always ask before you push to main", "reset my readarr user pass to [redacted]", "use this installer token [redacted]"}
	var got []string
	for l := range strings.Lines(out.String()) {
		var p struct{ Project, Session, At, Text string }
		if err := json.Unmarshal([]byte(l), &p); err != nil {
			t.Fatal(err)
		}
		if p.Project != "-Users-someone-Repositories-demo" || p.Session != "s" || p.At != "2026-11-02T03:00Z" && p.At != "2026-11-03T03:00Z" {
			t.Errorf("wrong place: %+v", p)
		}
		got = append(got, p.Text)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, secret := range []string{"MediaPass1", "a1B2c3D4e5F6", "hunter2secret", "abcd1234efgh"} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("secret %q in the output", secret)
		}
	}
	out.Reset()
	if err := client.Prompts(root, "", "2026-11-02", true, &out, io.Discard); err != nil || strings.Count(out.String(), "\n") != 4 {
		t.Errorf("with --all: %v, %d prompts, want 4", err, strings.Count(out.String(), "\n"))
	}
}
