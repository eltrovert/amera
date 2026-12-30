package importer

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eltrovert/amera/internal/store"
)

const sourceSchema = `
create table sdk_sessions (content_session_id text, memory_session_id text, project text, platform_source text,
	user_prompt text, started_at text, started_at_epoch integer, completed_at text, completed_at_epoch integer);
create table observations (id integer primary key, memory_session_id text, project text, text text, type text,
	title text, subtitle text, facts text, narrative text, concepts text, files_read text, files_modified text,
	generated_by_model text, created_at text, created_at_epoch integer);
create table session_summaries (id integer primary key, memory_session_id text, project text, request text,
	investigated text, learned text, completed text, next_steps text, notes text, created_at text, created_at_epoch integer);
create table user_prompts (prompt_text text);`

const secretPrompt = "ZEBRAPROMPT please do the thing"

var fakeToken = "ghp_" + "a1B2c3D4e5F6g7H8i9J0k1L2"

func exec(t *testing.T, file, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

type obs struct {
	session, project, typ, title, narrative, facts, at string
}

func null(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func newSource(t *testing.T, observations ...obs) string {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "unused.db")) // registers the driver
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	file := filepath.Join(t.TempDir(), "claude-mem.db")
	exec(t, file, sourceSchema)
	exec(t, file, "insert into user_prompts values (?)", secretPrompt)
	exec(t, file, `insert into sdk_sessions values ('c1', 'm1', 'app', 'claude', ?, '2026-01-01T00:00:00.000Z', 0, null, null)`, secretPrompt)
	for _, o := range observations {
		exec(t, file, `insert into observations (memory_session_id, project, type, title, narrative, facts, created_at, created_at_epoch)
			values (?, ?, ?, ?, ?, ?, ?, unixepoch(?) * 1000)`,
			o.session, o.project, o.typ, null(o.title), null(o.narrative), null(o.facts), o.at, o.at)
	}
	return file
}

func summary(t *testing.T, file, request, at string) {
	t.Helper()
	exec(t, file, `insert into session_summaries (memory_session_id, project, request, created_at, created_at_epoch)
		values ('m1', 'app', ?, ?, unixepoch(?) * 1000)`, request, at, at)
}

func scalar(t *testing.T, file, query string, args ...any) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v sql.NullString
	if err := db.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v.String
}

func runImport(t *testing.T, args ...string) report {
	t.Helper()
	file := filepath.Join(t.TempDir(), "report.json")
	if err := Run(append([]string{"--report", file}, args...), io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var rep report
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	return rep
}

// dump is every value in every target table.
func dump(t *testing.T, file string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var b strings.Builder
	for _, table := range []string{"memories", "sessions", "memories_fts", "turns"} {
		rows, err := db.Query("select * from " + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		values := make([]any, len(cols))
		pointers := make([]any, len(cols))
		for i := range values {
			pointers[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, values...)
		}
		rows.Close()
	}
	return b.String()
}

func TestOverlapAndRerun(t *testing.T) {
	a := newSource(t,
		obs{"m1", "app", "feature", "Shared", "same story", `["a fact"]`, "2026-02-02T10:00:00.500+07:00"},
		obs{"m1", "app", "mystery", "", "First line\nrest", "", "2026-02-03T00:00:00.000Z"},
		obs{"m1", "app", "change", "", "", "", "2026-02-03T00:00:00.000Z"},
	)
	b := newSource(t,
		obs{"m1", "app", "feature", "Shared", "same story", `["a fact"]`, "2026-02-01T00:00:00.000Z"},
		obs{"m1", "app-review-pr-1", "review", "Reviewed", "looks fine", "", "2026-02-04T00:00:00.000Z"},
		obs{"m1", "app-issue-123-fix", "bugfix", "Fixed", "patched", "", "2026-02-04T00:00:00.000Z"},
		obs{"m1", "app-web", "bugfix", "Web", "patched", "", "2026-02-04T00:00:00.000Z"},
		obs{"m1", "gone-review-pr-2", "review", "Other", "no base", "", "2026-02-04T00:00:00.000Z"},
	)
	summary(t, a, "old summary", "2026-02-05T00:00:00.000Z")
	summary(t, b, "older summary", "2026-02-04T00:00:00.000Z")
	summary(t, b, "newer summary", "2026-02-06T00:00:00.000Z")
	t.Setenv("AMERA_WORK", "ap*")
	target := filepath.Join(t.TempDir(), "amera.db")

	rep := runImport(t, "--db", target, "laptop="+a, "desktop="+b)
	first, second := rep.Sources[0], rep.Sources[1]
	if first.Read != 3 || first.Imported != 2 || first.Skipped["no_text"] != 1 || second.Imported != 4 || second.Duplicates != 1 {
		t.Fatalf("%+v %+v", first, second)
	}
	for query, want := range map[string]string{
		"select count(*) from memories":                                        "6",
		"select created_at from memories where title = 'Shared'":               "2026-02-01T00:00:00Z",
		"select type || '/' || facts from memories where title = 'First line'": "discovery/[]",
		"select project || '/' || area from memories where title = 'Reviewed'": "app/work",
		"select project from memories where title = 'Fixed'":                   "app",
		"select project || '/' || area from memories where title = 'Other'":    "gone-review-pr-2/personal",
		"select count(*) || ' ' || max(key) from sessions":                     "1 claude-code:c1",
		"select request || ' ' || updated_at from sessions":                    "newer summary 2026-02-06T00:00:00Z",
		"select count(*) from memories where session_id is null":               "0",
		"select count(*) from memories_fts where memories_fts match 'story'":   "1",
	} {
		if got := scalar(t, target, query); got != want {
			t.Errorf("%s = %q, want %q", query, got, want)
		}
	}
	if got := strings.Join(rep.Unfolded, ","); got != "app-web,gone-review-pr-2" {
		t.Errorf("unfolded = %q", got)
	}
	want := store.ContentHash("app", "Shared", "same story")
	if got := scalar(t, target, "select content_hash from memories where title = 'Shared'"); got != want {
		t.Errorf("hash = %s", got)
	}

	before := dump(t, target)
	rep = runImport(t, "--db", target, "laptop="+a, "desktop="+b)
	if rep.Sources[0].Imported+rep.Sources[1].Imported != 0 || dump(t, target) != before {
		t.Error("second run changed the target")
	}
}

func TestBrokenJSON(t *testing.T) {
	a := newSource(t,
		obs{"m1", "app", "change", "broken", "x", `["unterminated`, "2026-01-01T00:00:00Z"},
		obs{"m1", "app", "change", "plain", "x", `just <text> & more`, "2026-01-01T00:00:00Z"},
		obs{"m1", "app", "change", "mixed", "x", `[1,null,{"a":"b"},"c"]`, "2026-01-01T00:00:00Z"},
		obs{"m1", "app", "change", "nullword", "x", `null`, "2026-01-01T00:00:00Z"},
	)
	target := filepath.Join(t.TempDir(), "amera.db")
	runImport(t, "--db", target, "m="+a)
	for title, want := range map[string]string{
		"broken":   `["[\"unterminated"]`,
		"plain":    `["just <text> & more"]`,
		"mixed":    `["1","{\"a\":\"b\"}","c"]`,
		"nullword": `[]`,
	} {
		if got := scalar(t, target, "select facts from memories where title = ?", title); got != want {
			t.Errorf("%s: %s, want %s", title, got, want)
		}
	}
	if got := scalar(t, target, "select count(*) from memories where not (json_valid(files_read) and json_valid(concepts))"); got != "0" {
		t.Error("invalid arrays")
	}
}

func TestRawPromptNeverImported(t *testing.T) {
	raw := "Prompt: " + secretPrompt + "\n\nOutcome:\n"
	a := newSource(t,
		obs{"m1", "app", "discovery", secretPrompt, raw + "Did the thing\nmore detail", "", "2026-01-01T00:00:00Z"},
		obs{"m1", "app", "discovery", secretPrompt, "Prompt: " + secretPrompt, "", "2026-01-01T00:00:00Z"},
		obs{"m1", "app", "discovery", secretPrompt, "Prompt: x\n\nOutcome:\n" + secretPrompt + "\n\nOutcome:\nlast", "", "2026-01-01T00:00:00Z"},
	)
	exec(t, a, "update observations set text = narrative")
	summary(t, a, raw+"summarised", "2026-01-02T00:00:00Z")
	target := filepath.Join(t.TempDir(), "amera.db")
	rep := runImport(t, "--db", target, "m="+a)
	if rep.Sources[0].Skipped["raw_prompt_without_outcome"] != 1 {
		t.Errorf("skipped = %v", rep.Sources[0].Skipped)
	}
	if strings.Contains(dump(t, target), "ZEBRAPROMPT") {
		t.Fatal("prompt reached the target")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	wal, _ := os.ReadFile(target + "-wal")
	if strings.Contains(string(data)+string(wal), "ZEBRAPROMPT") {
		t.Fatal("prompt is in the file")
	}
	if got := scalar(t, target, "select title || '|' || narrative from memories where title = 'Did the thing'"); got != "Did the thing|Did the thing\nmore detail" {
		t.Errorf("got %q", got)
	}
}

func TestDryRun(t *testing.T) {
	a := newSource(t, obs{"m1", "app", "change", "one", "x", "", "2026-01-01T00:00:00Z"})
	dir := t.TempDir()
	target := filepath.Join(dir, "amera.db")
	rep := runImport(t, "--db", target, "--dry-run", "m="+a)
	if rep.Sources[0].Imported != 1 || !rep.DryRun {
		t.Errorf("%+v", rep.Sources[0])
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("dry run created %v", entries)
	}

	runImport(t, "--db", target, "m="+a)
	b := newSource(t,
		obs{"m1", "app", "change", "one", "x", "", "2025-01-01T00:00:00Z"},
		obs{"m1", "app", "change", "two", "x", "", "2026-01-01T00:00:00Z"},
	)
	before := dump(t, target)
	rep = runImport(t, "--db", target, "--dry-run", "m="+b)
	if rep.Sources[0].Imported != 1 || rep.Sources[0].Duplicates != 1 || dump(t, target) != before {
		t.Errorf("dry run against a target: %+v", rep.Sources[0])
	}
}

func TestFailureRollsBack(t *testing.T) {
	good := newSource(t, obs{"m1", "app", "change", "one", "x", "", "2026-01-01T00:00:00Z"})
	bad := newSource(t,
		obs{"m1", "app", "change", "two", "x", "", "2026-01-01T00:00:00Z"},
		obs{"m1", "app", "change", "boom", "x", "", "2026-01-02T00:00:00Z"},
	)
	target := filepath.Join(t.TempDir(), "amera.db")
	runImport(t, "--db", target, "m="+good)
	exec(t, target, `create trigger boom before insert on memories when new.title = 'boom' begin select raise(abort, 'boom'); end`)
	before := dump(t, target)
	summary(t, bad, "a summary", "2026-01-03T00:00:00Z")
	if err := Run([]string{"--db", target, "m=" + bad}, io.Discard); err == nil {
		t.Fatal("no error")
	}
	if dump(t, target) != before {
		t.Fatal("failed source left changes")
	}

	missing := filepath.Join(t.TempDir(), "amera.db")
	if err := Run([]string{"--db", missing, "m=" + good, "n=/does/not/exist"}, io.Discard); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("target created despite a missing source")
	}
	if err := Run([]string{"--db", good, "m=" + good}, io.Discard); err == nil {
		t.Fatal("a source was accepted as the target")
	}
}

func TestSecretsScrubbedAndSearchable(t *testing.T) {
	a := newSource(t, obs{"m1", "app", "change", "Rotated " + fakeToken, "rotated the deploy key " + fakeToken,
		`["used ` + fakeToken + `"]`, "2026-01-01T00:00:00Z"})
	summary(t, a, "rotate "+fakeToken, "2026-01-02T00:00:00Z")
	source, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "amera.db")
	rep := runImport(t, "--db", target, "m="+a)
	if strings.Contains(dump(t, target), fakeToken) {
		t.Fatal("secret reached the target")
	}
	if rep.Sources[0].Redactions["github"] != 4 {
		t.Errorf("redactions = %v", rep.Sources[0].Redactions)
	}
	if got := scalar(t, target, "select count(*) from memories_fts where memories_fts match 'deploy'"); got != "1" {
		t.Errorf("fts matches = %s", got)
	}
	exec(t, target, "insert into memories_fts(memories_fts, rank) values ('integrity-check', 1)")
	if after, _ := os.ReadFile(a); string(after) != string(source) {
		t.Error("source changed")
	}
}

func TestHomePaths(t *testing.T) {
	homes := []string{"/home/eric", "/Users/ada"}
	for in, want := range map[string]string{
		"/home/eric":                                      "~",
		"cd /home/eric/x:/Users/ada/y.":                   "cd ~/x:~/y.",
		"file:///home/eric, \"/Users/ada\" /home/eric.":   "file://~, \"~\" ~.",
		"-/home/eric/a":                                   "-~/a",
		"/home/erica /Users/ada2 /home/eric-old":          "/home/erica /Users/ada2 /home/eric-old",
		"/home/eric.bak /mnt/home/eric ./home/eric /home": "/home/eric.bak /mnt/home/eric ./home/eric /home",
	} {
		if got := tilde(in, homes); got != want {
			t.Errorf("tilde(%q) = %q, want %q", in, got, want)
		}
	}

	a := newSource(t, obs{"m1", "app", "change", "Edit /home/eric/a", "see /home/eric/a", `["/home/eric/a"]`, "2026-01-01T00:00:00Z"})
	b := newSource(t, obs{"m1", "app", "change", "Edit /Users/ada/a", "see /Users/ada/a", `["/Users/ada/a"]`, "2026-02-01T00:00:00Z"})
	summary(t, b, "in /Users/ada/a", "2026-02-02T00:00:00Z")
	target := filepath.Join(t.TempDir(), "amera.db")
	rep := runImport(t, "--db", target, "--home", "/home/eric/", "--home", "/Users/ada", "a="+a, "b="+b)
	if rep.Sources[1].Duplicates != 1 || strings.Contains(dump(t, target), "/Users/") || strings.Contains(dump(t, target), "/home/") || strings.Contains(dump(t, target), "/home/") {
		t.Errorf("%+v", rep.Sources[1])
	}
	if err := Run([]string{"--db", target, "--home", "/", "a=" + a}, io.Discard); err == nil {
		t.Error("--home / accepted")
	}
}

func TestSessionKeys(t *testing.T) {
	a := newSource(t)
	for i, s := range [][2]string{{"claude", "uuid-1"}, {"", "uuid-2"}, {"amp", "amp-thread-T-3"}, {"amp", "amp-backfill-T-4"}, {"codex", "c5"}} {
		id := fmt.Sprint("s", i)
		exec(t, a, `insert into sdk_sessions (content_session_id, memory_session_id, project, platform_source) values (?, ?, 'app', ?)`, s[1], id, s[0])
		exec(t, a, `insert into observations (memory_session_id, project, type, title, created_at) values (?, 'app', 'change', ?, '2026-01-01T00:00:00Z')`, id, id)
	}
	target := filepath.Join(t.TempDir(), "amera.db")
	runImport(t, "--db", target, "m="+a)
	want := "amp:T-3 amp:T-4 claude-code:uuid-1 claude-code:uuid-2 codex:c5"
	if got := scalar(t, target, "select group_concat(key, ' ' order by key) from sessions"); got != want {
		t.Errorf("keys = %q, want %q", got, want)
	}
	if got := scalar(t, target, "select count(*) from memories m join sessions s on s.id = m.session_id where m.harness <> s.harness or s.key not like m.harness || ':%'"); got != "0" {
		t.Errorf("%s memories disagree with their session's harness", got)
	}
}

// writeNote writes one of Claude Code's own notes: a header with a name and a description, then
// the text.
func writeNote(t *testing.T, file, name, description, modified, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	head := "---\nname: " + name + "\ndescription: \"" + description + "\"\nmetadata: \n  node_type: memory\n"
	if modified != "" {
		head += "  modified: " + modified + "\n"
	}
	head += "---\n\n"
	if err := os.WriteFile(file, []byte(head+body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestNotesAreStoredOncePerTextUnderTheRightProject(t *testing.T) {
	mac := filepath.Join(t.TempDir(), "mac")
	ms := filepath.Join(t.TempDir(), "ms")
	// Claude Code's name for a working folder is its path with every separator turned into a dash.
	const cloud = "-Users-ada-Repositories-Acme-billing-api"
	const cloudOtherMachine = "-home-grace-Repositories-Acme-billing-api"
	const vendor = "-Users-ada-Repositories-Acme-vendor-service"
	const hidden = "-Users-ada--claude"
	// Longer than what amera keeps for a memory written by the model.
	long := strings.Repeat("The heartbeat touches the row every 30 minutes. ", 140)
	const secret = "The installer token is ghp_" + "a1B2c3D4e5F6g7H8i9J0k1L2 for the test."
	writeNote(t, filepath.Join(mac, "projects", cloud, "memory", "project_hub_swap.md"), "hub-swap", "old alias retired", "2026-09-30T06:01:42.570Z",
		"Hub swap acme-hub-dev-0. "+secret+"\n")
	writeNote(t, filepath.Join(mac, "projects", cloud, "memory", "MEMORY.md"), "", "", "", "# Memory Index\n")
	writeNote(t, filepath.Join(mac, "projects", vendor, "memory", "design.md"), "design", "a long design", "", long)
	// A folder whose own name has a dash, so its project cannot be read from the name.
	writeNote(t, filepath.Join(mac, "projects", hidden, "memory", "voice.md"), "voice", "how to write", "", "Short sentences.")
	// The same note in the other machine's copy of the billing-api folder.
	writeNote(t, filepath.Join(ms, "projects", cloudOtherMachine, "memory", "project_hub_swap.md"), "hub-swap", "old alias retired", "2026-09-30T06:01:42.570Z",
		"Hub swap acme-hub-dev-0. "+secret+"\n")
	// A file in the same tree that Claude Code did not write, and a folder no project is named after.
	if err := os.MkdirAll(filepath.Join(mac, "projects", "-Users-ada-vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mac, "projects", "-Users-ada-vault", "memory.md"), []byte("just a scratch file"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeNote(t, filepath.Join(mac, "projects", "-Users-ada-vault", "memory", "keys.md"), "keys", "where keys live", "", "In the password manager.")
	// The placement file says where a hidden folder's notes go.
	placement := filepath.Join(t.TempDir(), "placement.txt")
	if err := os.WriteFile(placement, []byte("# Claude Code's name for a folder, then its project\n"+hidden+" .claude\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AMERA_NOTE_PLACEMENT", placement)
	target := filepath.Join(t.TempDir(), "amera.db")
	// amera already knows billing-api and service. vendor-service is not known yet.
	known := runImport(t, "--db", target, "laptop="+newSource(t,
		obs{"m1", "billing-api", "discovery", "already here", "An older memory of billing-api.", "", "2026-01-01T00:00:00Z"},
		obs{"m2", "service", "discovery", "another project", "A memory of a project called service.", "", "2026-01-01T00:00:00Z"},
	))
	if known.Memories != 2 {
		t.Fatalf("setup: %d memories, want 2", known.Memories)
	}

	rep := runImport(t, "--db", target, "laptop=notes:"+mac, "desktop=notes:"+ms)
	first := rep.Sources[0]
	// vendor-service is not a known project, so "service" must not take its note.
	if first.Imported != 2 || first.Duplicates != 0 || first.Skipped["not_a_note"] != 1 || first.Skipped["folder_matches_no_project:"+vendor] != 1 || first.Skipped["folder_matches_no_project:-Users-ada-vault"] != 1 {
		t.Errorf("laptop: %+v", *first)
	}
	if second := rep.Sources[1]; second.Imported != 0 || second.Duplicates != 1 {
		t.Errorf("desktop: %+v", *second)
	}
	for project, want := range map[string]string{"billing-api": "2", "service": "1", ".claude": "1", "vendor-service": "0"} {
		if n := scalar(t, target, "select count(*) from memories where project = ?", project); n != want {
			t.Errorf("memories of %s: %s, want %s", project, n, want)
		}
	}
	if got := scalar(t, target, "select title || '|' || model || '|' || machine from memories where title = 'hub-swap'"); got != "hub-swap|claude-code-note|laptop" {
		t.Errorf("stored as: %q", got)
	}
	if body := scalar(t, target, "select narrative from memories where title = 'hub-swap'"); strings.Contains(body, "a1B2c3D4e5F6g7H8i9J0k1L2") || !strings.Contains(body, "Hub swap") {
		t.Errorf("a secret must be scrubbed and the text kept: %q", body)
	}
	if at := scalar(t, target, "select created_at from memories where title = 'hub-swap'"); at != "2026-09-30T06:01:42Z" {
		t.Errorf("a note keeps the date it was last changed: %q", at)
	}
	// Running it again adds nothing.
	again := runImport(t, "--db", target, "laptop=notes:"+mac, "desktop=notes:"+ms)
	if again.Sources[0].Imported != 0 || scalar(t, target, "select count(*) from memories") != "4" {
		t.Errorf("a second run must add nothing: %+v", *again.Sources[0])
	}
	runImport(t, "--db", target, "--dry-run", "laptop=notes:"+mac)
	if scalar(t, target, "select count(*) from memories") != "4" {
		t.Error("a dry run changed the target")
	}

	// Once amera knows vendor-service, its note is taken, and a long note is kept whole.
	runImport(t, "--db", target, "laptop="+newSource(t, obs{"m3", "vendor-service", "discovery", "here", "A memory of vendor-service.", "", "2026-01-01T00:00:00Z"}))
	last := runImport(t, "--db", target, "laptop=notes:"+mac)
	if last.Sources[0].Imported != 1 || scalar(t, target, "select count(*) from memories where project = 'vendor-service' and model = 'claude-code-note'") != "1" {
		t.Errorf("the note of vendor-service once it is known: %+v", *last.Sources[0])
	}
	// amera clips a memory written by the model at 4,000 characters. A note is kept whole, less
	// the space the importer trims from its end.
	want := len(strings.TrimSpace(long))
	if l := scalar(t, target, "select length(narrative) from memories where project = 'vendor-service'"); l != fmt.Sprint(want) {
		t.Errorf("a long note is kept whole: %s of %d characters", l, want)
	}
	// Without the placement file, a hidden folder's note has nowhere to go.
	other := filepath.Join(t.TempDir(), "amera.db")
	t.Setenv("AMERA_NOTE_PLACEMENT", "")
	runImport(t, "--db", other, "laptop="+newSource(t, obs{"m4", "billing-api", "discovery", "here", "A memory of billing-api.", "", "2026-01-01T00:00:00Z"}))
	none := runImport(t, "--db", other, "laptop=notes:"+mac)
	// This database knows only billing-api. So one note is taken, and three folders are left
	// out: the hidden one, vendor-service because its project is not known here, and the vault.
	if none.Sources[0].Imported != 1 || none.Sources[0].Skipped["folder_matches_no_project:"+hidden] != 1 ||
		none.Sources[0].Skipped["folder_matches_no_project:"+vendor] != 1 || none.Sources[0].Skipped["folder_matches_no_project:-Users-ada-vault"] != 1 {
		t.Errorf("only the note of a known project may be taken: %+v", *none.Sources[0])
	}
	// A bad placement line stops the run before anything is written.
	bad := filepath.Join(t.TempDir(), "bad.txt")
	t.Setenv("AMERA_NOTE_PLACEMENT", bad)
	if err := os.WriteFile(bad, []byte(hidden+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tryImport(t, "--db", other, "laptop=notes:"+mac); err == nil {
		t.Error("a line without a project must stop the run")
	}
}

// tryImport runs one import and returns its error, for the cases where the error is the point.
func tryImport(t *testing.T, args ...string) (report, error) {
	t.Helper()
	err := Run(args, io.Discard)
	return report{}, err
}
