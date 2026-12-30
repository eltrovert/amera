// Package importer merges claude-mem databases into amera's.
package importer

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/eltrovert/amera/internal/area"
	"github.com/eltrovert/amera/internal/scrub"
	"github.com/eltrovert/amera/internal/store"
)

type source struct {
	name, file string
	db         *sql.DB
	notes      bool
}

type sourceReport struct {
	Name       string         `json:"name"`
	Read       int            `json:"read"`
	Imported   int            `json:"imported"`
	Duplicates int            `json:"duplicates"`
	Summaries  int            `json:"summaries"`
	Skipped    map[string]int `json:"skipped"`
	Redactions map[string]int `json:"redactions"`
}

type projectReport struct {
	Project    string `json:"project"`
	Area       string `json:"area"`
	FoldedInto string `json:"folded_into,omitempty"`
	SourceRows int    `json:"source_rows"`
	Before     int    `json:"before"`
	After      int    `json:"after"`
}

type report struct {
	DryRun   bool             `json:"dry_run"`
	Sources  []*sourceReport  `json:"sources"`
	Projects []*projectReport `json:"projects"`
	Unfolded []string         `json:"unfolded_candidates"`
	Sessions int              `json:"sessions"`
	Memories int              `json:"memories"`
	Oldest   string           `json:"oldest"`
	Newest   string           `json:"newest"`
}

// Run is the `amera import` command.
func Run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("import", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("db", "", "amera database to import into")
	dryRun := flags.Bool("dry-run", false, "report what would happen and write nothing")
	reportFile := flags.String("report", "", "write the report as JSON to this file")
	var homes []string
	flags.Func("home", "home directory to store as ~, so copies from other machines match (repeatable)", func(v string) error {
		v = strings.TrimRight(v, "/")
		if !filepath.IsAbs(v) {
			return errors.New("want an absolute directory")
		}
		homes = append(homes, v)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *target == "" || flags.NArg() == 0 {
		return errors.New("usage: amera import --db amera.db [--dry-run] [--report report.json] [--home dir]... <name>=<claude-mem.db or notes:<folder>>...")
	}

	var sources []source
	defer func() {
		for _, s := range sources {
			if s.db != nil {
				s.db.Close()
			}
		}
	}()
	targetInfo, _ := os.Stat(*target)
	for _, arg := range flags.Args() {
		name, file, ok := strings.Cut(arg, "=")
		if !ok || name == "" || file == "" {
			return fmt.Errorf("source %q is not <name>=<file>", arg)
		}
		// A folder of notes is opened when it is read, so it is only checked for here.
		if strings.HasPrefix(file, notesPrefix) {
			folder := strings.TrimPrefix(file, notesPrefix)
			if info, err := os.Stat(folder); err != nil || !info.IsDir() {
				return fmt.Errorf("source %s: %s is not a folder", name, folder)
			}
			sources = append(sources, source{name: name, file: folder, notes: true})
			continue
		}
		info, err := os.Stat(file)
		if err != nil {
			return fmt.Errorf("source %s: %w", name, err)
		}
		if targetInfo != nil && os.SameFile(info, targetInfo) {
			return fmt.Errorf("source %s is the target database", name)
		}
		db, err := openReadOnly(file, "&_pragma=query_only(1)")
		if err != nil {
			return fmt.Errorf("source %s: %w", name, err)
		}
		sources = append(sources, source{name: name, file: file, db: db})
	}

	if *dryRun {
		dir, err := os.MkdirTemp("", "amera-dry-run")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		scratch := filepath.Join(dir, "amera.db")
		if targetInfo != nil {
			if err := snapshot(*target, scratch); err != nil {
				return fmt.Errorf("copy target: %w", err)
			}
		}
		*target = scratch
	}

	st, err := store.Open(*target)
	if err != nil {
		return err
	}
	defer st.Close()

	rep := &report{DryRun: *dryRun}
	if err := run(st.DB, sources, homes, rep); err != nil {
		return err
	}
	if *reportFile != "" {
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*reportFile, append(data, '\n'), 0o600); err != nil {
			return err
		}
	}
	return printReport(out, rep)
}

func openReadOnly(file, extra string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: file}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(5000)"+extra)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func snapshot(from, to string) error {
	db, err := openReadOnly(from, "")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec("vacuum into ?", to)
	return err
}

func run(db *sql.DB, sources []source, homes []string, rep *report) error {
	before, err := countBy(db, "select project, count(*) from memories group by project")
	if err != nil {
		return err
	}

	// Every project name anywhere, so that both sources fold the same way.
	known := map[string]bool{}
	sourceRows := map[string]int{}
	inTarget, err := countBy(db, "select project, 0 from memories union select project, 0 from sessions")
	if err != nil {
		return err
	}
	for p := range inTarget {
		known[p] = true
	}
	for _, s := range sources {
		if s.notes {
			continue
		}
		names, err := countBy(s.db, `select project, sum(n) from (
			select project, 1 n from observations
			union all select project, 0 from session_summaries
			union all select project, 0 from sdk_sessions) group by project`)
		if err != nil {
			return fmt.Errorf("source %s: %w", s.name, err)
		}
		for p, n := range names {
			known[p] = true
			sourceRows[p] += n
		}
	}

	// The same rules the server reads, split the same way, so a memory is labelled alike in both.
	if err := loadPlacedByHand(os.Getenv("AMERA_NOTE_PLACEMENT")); err != nil {
		return fmt.Errorf("note placement: %w", err)
	}
	var rules []string
	if v := os.Getenv("AMERA_WORK"); v != "" {
		rules = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
	}

	for _, s := range sources {
		sr := &sourceReport{Name: s.name, Skipped: map[string]int{}, Redactions: map[string]int{}}
		rep.Sources = append(rep.Sources, sr)
		if s.notes {
			if err := importNotes(db, s.name, s.file, known, rules, homes, sr); err != nil {
				return fmt.Errorf("source %s: %w", s.name, err)
			}
			continue
		}
		if err := importSource(db, s, known, rules, homes, sr); err != nil {
			return fmt.Errorf("source %s: %w", s.name, err)
		}
	}

	after, err := countBy(db, "select project, count(*) from memories group by project")
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, m := range []map[string]int{sourceRows, before, after} {
		for p := range m {
			names[p] = true
		}
	}
	for p := range names {
		pr := &projectReport{Project: p, SourceRows: sourceRows[p], Before: before[p], After: after[p]}
		into := fold(p, known)
		if into != p {
			pr.FoldedInto = into
		} else if looksLikeCheckout(p, known) {
			rep.Unfolded = append(rep.Unfolded, p)
		}
		pr.Area = area.Of("", into, rules)
		rep.Projects = append(rep.Projects, pr)
	}
	slices.SortFunc(rep.Projects, func(a, b *projectReport) int {
		if a.After != b.After {
			return b.After - a.After
		}
		return strings.Compare(a.Project, b.Project)
	})
	slices.Sort(rep.Unfolded)

	return db.QueryRow(`select (select count(*) from sessions), count(*), coalesce(min(created_at), ''), coalesce(max(created_at), '') from memories`).
		Scan(&rep.Sessions, &rep.Memories, &rep.Oldest, &rep.Newest)
}

func countBy(db *sql.DB, query string) (map[string]int, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		m[k] = n
	}
	return m, rows.Err()
}

var (
	checkoutSuffix = regexp.MustCompile(`(?i)^(?:review|[a-z]{2,6}-[0-9]{3,}[a-z]?)(?:-|$)`)
	checkoutName   = regexp.MustCompile(`(?i)-(?:review|[a-z]{2,6}-?[0-9]{3,}[a-z]?)(?:-|$)|^ralph-[0-9]+$`)
)

// fold returns the repository of a review or ticket checkout, only when that repository is
// itself a known project.
func fold(project string, known map[string]bool) string {
	for i := 1; i < len(project); i++ {
		if project[i] == '-' && known[project[:i]] && checkoutSuffix.MatchString(project[i+1:]) {
			return project[:i]
		}
	}
	return project
}

// looksLikeCheckout picks the names a person may want to fold by hand.
func looksLikeCheckout(project string, known map[string]bool) bool {
	for i := 1; i < len(project); i++ {
		if project[i] == '-' && known[project[:i]] {
			return true
		}
	}
	return checkoutName.MatchString(project)
}

type session struct {
	key, project, harness, started, last string
	id                                   int64
}

type importing struct {
	tx       *sql.Tx
	machine  string
	known    map[string]bool
	rules    []string
	homes    []string
	report   *sourceReport
	sessions map[string]*session // by memory_session_id
}

func importSource(db *sql.DB, s source, known map[string]bool, rules, homes []string, sr *sourceReport) error {
	// One read transaction, so a source that is still being written is seen at one moment.
	src, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer src.Rollback()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	im := &importing{tx: tx, machine: s.name, known: known, rules: rules, homes: homes, report: sr, sessions: map[string]*session{}}
	if err := im.loadSessions(src); err != nil {
		return fmt.Errorf("sdk_sessions: %w", err)
	}
	// Summaries go first: their merge compares against how far the session had got before this source.
	if err := im.summaries(src); err != nil {
		return fmt.Errorf("session_summaries: %w", err)
	}
	if err := im.observations(src); err != nil {
		return fmt.Errorf("observations: %w", err)
	}
	return tx.Commit()
}

// loadSessions keeps only identifiers and times. user_prompt is never selected.
func (im *importing) loadSessions(src *sql.Tx) error {
	rows, err := src.Query(`select s.memory_session_id, s.content_session_id, s.project, s.platform_source,
		s.started_at, s.started_at_epoch, s.completed_at, s.completed_at_epoch, o.last
		from sdk_sessions s
		left join (select memory_session_id, max(created_at_epoch) last from observations group by 1) o
			using (memory_session_id)
		where s.memory_session_id is not null`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var msid, content string
		var project, harness, started, completed sql.NullString
		var startedMS, completedMS, lastMS sql.NullInt64
		if err := rows.Scan(&msid, &content, &project, &harness, &started, &startedMS, &completed, &completedMS, &lastMS); err != nil {
			return err
		}
		h, content := liveKey(harness.String, content)
		from, _ := timestamp(started.String, startedMS.Int64)
		done, _ := timestamp(completed.String, completedMS.Int64)
		last, _ := timestamp("", lastMS.Int64)
		im.sessions[msid] = &session{
			key: h + ":" + content, project: fold(project.String, im.known), harness: h,
			started: from, last: max(from, done, last),
		}
	}
	return rows.Err()
}

// liveKey gives the harness name and session id the live clients send, so that a resumed
// session continues the imported one.
func liveKey(platform, content string) (harness, id string) {
	switch platform {
	case "", "claude":
		return "claude-code", content
	case "amp":
		// A thread is stored as amp-thread-T-... or, when backfilled, amp-backfill-T-...
		return "amp", strings.TrimPrefix(strings.TrimPrefix(content, "amp-thread-"), "amp-backfill-")
	}
	return platform, content
}

// saveSession stores the session once per source and remembers its id.
func (im *importing) saveSession(se *session, summary [6]string) error {
	if se.id != 0 {
		return nil
	}
	f := summary
	// A session known from another machine takes this summary only when this copy got further.
	if f != [6]string{} {
		if _, err := im.tx.Exec(`update sessions set request = ?, investigated = ?, learned = ?, completed = ?, next_steps = ?, notes = ?
			where key = ? and (? > updated_at or request || investigated || learned || completed || next_steps || notes = '')`,
			f[0], f[1], f[2], f[3], f[4], f[5], se.key, se.last); err != nil {
			return err
		}
	}
	return im.tx.QueryRow(`insert into sessions
		(key, project, harness, machine, started_at, updated_at, request, investigated, learned, completed, next_steps, notes)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		on conflict(key) do update set
			started_at = min(started_at, excluded.started_at), updated_at = max(updated_at, excluded.updated_at)
		returning id`,
		se.key, se.project, se.harness, im.machine, se.started, se.last, f[0], f[1], f[2], f[3], f[4], f[5]).Scan(&se.id)
}

func (im *importing) summaries(src *sql.Tx) error {
	rows, err := src.Query(`select memory_session_id, request, investigated, learned, completed, next_steps, notes,
			created_at, created_at_epoch
		from (select *, row_number() over (partition by memory_session_id order by created_at_epoch desc, id desc) n
			from session_summaries)
		where n = 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var msid string
		var fields [6]sql.NullString
		var created sql.NullString
		var createdMS sql.NullInt64
		if err := rows.Scan(&msid, &fields[0], &fields[1], &fields[2], &fields[3], &fields[4], &fields[5], &created, &createdMS); err != nil {
			return err
		}
		se := im.sessions[msid]
		if se == nil {
			im.report.Skipped["summary_without_session"]++
			continue
		}
		var summary [6]string
		for i, f := range fields {
			text := f.String
			if outcome, raw := rawPrompt(text); raw {
				text = outcome
			}
			summary[i] = im.clean(text)
		}
		at, _ := timestamp(created.String, createdMS.Int64)
		se.last = max(se.last, at)
		if err := im.saveSession(se, summary); err != nil {
			return err
		}
		im.report.Summaries++
	}
	return rows.Err()
}

var types = []string{"bugfix", "change", "decision", "discovery", "feature", "refactor", "review"}

func (im *importing) observations(src *sql.Tx) error {
	rows, err := src.Query(`select memory_session_id, project, type, title, subtitle, narrative, text,
			facts, concepts, files_read, files_modified, generated_by_model, created_at, created_at_epoch
		from observations order by created_at_epoch, id`)
	if err != nil {
		return err
	}
	defer rows.Close()

	insert, err := im.tx.Prepare(`insert into memories
		(session_id, project, area, type, title, subtitle, narrative, facts, concepts, files_read, files_modified,
			harness, machine, model, created_at, content_hash)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		on conflict(content_hash) do nothing`)
	if err != nil {
		return err
	}
	earlier, err := im.tx.Prepare(`update memories set created_at = ?1 where content_hash = ?2 and created_at > ?1`)
	if err != nil {
		return err
	}

	for rows.Next() {
		var msid, project, typ, title, subtitle, narrative, text, facts, concepts, read, modified, model, created sql.NullString
		var createdMS sql.NullInt64
		if err := rows.Scan(&msid, &project, &typ, &title, &subtitle, &narrative, &text,
			&facts, &concepts, &read, &modified, &model, &created, &createdMS); err != nil {
			return err
		}
		im.report.Read++

		// Homes go first here too, so narrative and text compare the same way on every machine.
		body, extra := tilde(strings.TrimSpace(narrative.String), im.homes), tilde(strings.TrimSpace(text.String), im.homes)
		// A raw fallback holds the prompt in narrative, text and title. Only the outcome is kept.
		bodyOutcome, rawBody := rawPrompt(body)
		extraOutcome, rawExtra := rawPrompt(extra)
		raw := rawBody || rawExtra
		if rawBody {
			body, extra = bodyOutcome, ""
		} else if rawExtra {
			extra = ""
			if body == "" {
				body = extraOutcome
			}
		}
		if raw {
			title, subtitle, facts, concepts = sql.NullString{}, sql.NullString{}, sql.NullString{}, sql.NullString{}
			if body == "" {
				im.report.Skipped["raw_prompt_without_outcome"]++
				continue
			}
		}
		switch {
		case strings.Contains(extra, body):
			body = extra
		case !strings.Contains(body, extra):
			body += "\n\n" + extra
		}
		head := strings.TrimSpace(title.String)
		if head == "" && body == "" {
			im.report.Skipped["no_text"]++
			continue
		}
		at, ok := timestamp(created.String, createdMS.Int64)
		if !ok {
			im.report.Skipped["bad_timestamp"]++
			continue
		}

		body = im.clean(body)
		head = firstLine(cmp.Or(im.clean(head), body))
		name := fold(project.String, im.known)
		hash := store.ContentHash(name, head, body)

		var sessionID any
		harness, _ := liveKey("", "")
		if se := im.sessions[msid.String]; se != nil {
			if err := im.saveSession(se, [6]string{}); err != nil {
				return err
			}
			sessionID, harness = se.id, se.harness
		}
		kind := typ.String
		if !slices.Contains(types, kind) {
			kind = "discovery"
		}

		res, err := insert.Exec(sessionID, name, area.Of("", name, im.rules), kind, head, im.clean(subtitle.String), body,
			im.list(facts.String), im.list(concepts.String), im.list(read.String), im.list(modified.String),
			harness, im.machine, model.String, at, hash)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n > 0 {
			im.report.Imported++
			continue
		}
		im.report.Duplicates++
		if _, err := earlier.Exec(at, hash); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (im *importing) clean(s string) string {
	return scrub.Redact(tilde(strings.TrimSpace(s), im.homes), im.report.Redactions)
}

// tilde replaces each home directory with ~ where it is a whole path: /home/eric but not
// /home/erica or /mnt/home/eric.
func tilde(s string, homes []string) string {
	for _, home := range homes {
		var b strings.Builder
		last := 0
		for i := 0; ; {
			j := strings.Index(s[i:], home)
			if j < 0 {
				break
			}
			j += i
			i = j + len(home)
			before, _ := utf8.DecodeLastRuneInString(s[:j])
			after, n := utf8.DecodeRuneInString(s[i:])
			if after == '.' { // a full stop ends a sentence, el.bak is another directory
				after, _ = utf8.DecodeRuneInString(s[i+n:])
			}
			// A hyphen may precede: diffs write -/home/eric.
			if before == '.' || before != '-' && nameRune(before) || nameRune(after) {
				continue
			}
			b.WriteString(s[last:j])
			b.WriteByte('~')
			last = i
		}
		b.WriteString(s[last:])
		s = b.String()
	}
	return s
}

func nameRune(r rune) bool {
	return r == '_' || r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// list turns whatever a source column holds into a scrubbed JSON array of strings.
func (im *importing) list(column string) string {
	column = strings.TrimSpace(column)
	var value any
	if json.Unmarshal([]byte(column), &value) != nil {
		value = column // plain text or broken JSON is kept as one entry
	}
	items, ok := value.([]any)
	if !ok {
		items = []any{value}
	}
	out := []string{}
	for _, item := range items {
		s, ok := item.(string)
		if !ok && item != nil {
			b, _ := json.Marshal(item) // cannot fail for a decoded value
			s = string(b)
		}
		if s = im.clean(s); s != "" {
			out = append(out, s)
		}
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // \u003c would be indexed as a word
	enc.Encode(out)
	return strings.TrimSuffix(b.String(), "\n")
}

// rawPrompt recognises "Prompt: ...\n\nOutcome:\n..." and returns the outcome alone. The last
// marker is used, so a prompt that contains one itself cannot leak.
func rawPrompt(s string) (outcome string, raw bool) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if !strings.HasPrefix(s, "Prompt: ") {
		return "", false
	}
	const marker = "\n\nOutcome:\n"
	i := strings.LastIndex(s, marker)
	if i < 0 {
		return "", true
	}
	return strings.TrimSpace(s[i+len(marker):]), true
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > 200 {
		line = strings.TrimSpace(string(r[:200]))
	}
	return line
}

func timestamp(s string, epochMS int64) (string, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339), true
		}
	}
	if epochMS > 0 {
		return time.UnixMilli(epochMS).UTC().Format(time.RFC3339), true
	}
	return "", false
}

func printReport(out io.Writer, rep *report) error {
	if rep.DryRun {
		fmt.Fprintln(out, "dry run: nothing was written")
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SOURCE\tREAD\tIMPORTED\tDUPLICATES\tSKIPPED\tREDACTIONS")
	for _, s := range rep.Sources {
		fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%s\t%s\n", s.Name, s.Read, s.Imported, s.Duplicates, tally(s.Skipped), tally(s.Redactions))
	}
	fmt.Fprintln(w, "\nPROJECT\tAREA\tSOURCE ROWS\tBEFORE\tAFTER")
	for _, p := range rep.Projects {
		if p.Before > 0 || p.After > 0 {
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\n", p.Project, p.Area, p.SourceRows, p.Before, p.After)
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(out, "\nunfolded candidates (%d): %s\nmemories %d, sessions %d, from %s to %s\n",
		len(rep.Unfolded), strings.Join(rep.Unfolded, ", "), rep.Memories, rep.Sessions, rep.Oldest, rep.Newest)
	return err
}

func tally(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	var parts []string
	for k, n := range m {
		parts = append(parts, fmt.Sprintf("%s=%d", k, n))
	}
	slices.Sort(parts)
	return strings.Join(parts, " ")
}
