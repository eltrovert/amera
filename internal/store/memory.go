package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/eltrovert/amera/internal/scrub"
)

// stamp has a fixed width, so stored times sort as text; import writes the same format.
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

var (
	ErrNotFound     = errors.New("not found")
	ErrOtherProject = errors.New("a memory can only replace one of its own project")
	ErrSameMemory   = errors.New("the new text is the same as a memory that is already stored")
)

var Types = []string{"bugfix", "change", "decision", "discovery", "feature", "refactor", "review"}

type Memory struct {
	ID            int64    `json:"id"`
	Project       string   `json:"project"`
	Owner         string   `json:"owner"`
	Area          string   `json:"area"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	Subtitle      string   `json:"subtitle"`
	Narrative     string   `json:"narrative"`
	Facts         []string `json:"facts"`
	Concepts      []string `json:"concepts"`
	FilesRead     []string `json:"files_read"`
	FilesModified []string `json:"files_modified"`
	Harness       string   `json:"harness"`
	Machine       string   `json:"machine"`
	Model         string   `json:"model"`
	CreatedAt     string   `json:"created_at"`
	ReplacedBy    int64    `json:"replaced_by,omitempty"`
}

// Query filters a search. Empty fields match everything; an empty Text lists the newest.
type Query struct {
	Text, Project, Area, Type string
	Limit                     int
	// OneCompany keeps only memories of Owner, of the personal owners and of no known owner.
	Owner      string
	OneCompany bool
}

// Clip cuts s to at most n runes.
func Clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func scrubAll(list []string) []string {
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = scrub.Text(v)
	}
	return out
}

func encodeList(list []string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// Escaped <, > and & would not be found by search.
	enc.SetEscapeHTML(false)
	_ = enc.Encode(scrubAll(list))
	return strings.TrimSpace(b.String())
}

// Insert stores m and returns the id of the memory holding this content, new or not.
func (s *Store) Insert(m Memory) (id int64, created bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	if id, created, err = insert(tx, m, nil); err != nil {
		return 0, false, err
	}
	return id, created, tx.Commit()
}

func insert(tx *sql.Tx, m Memory, session *int64) (int64, bool, error) {
	// Scrub before clipping: a secret cut in half may no longer be recognised.
	m.Project = scrub.Text(m.Project)
	m.Title = Clip(scrub.Text(m.Title), 200)
	m.Subtitle = Clip(scrub.Text(m.Subtitle), 300)
	m.Narrative = scrub.Text(m.Narrative)
	if m.Type == "" {
		m.Type = "discovery"
	}
	if m.Area == "" {
		m.Area = "unknown"
	}
	if m.CreatedAt == "" {
		m.CreatedAt = stamp(time.Now())
	}
	hash := ContentHash(m.Project, m.Title, m.Narrative)

	var id int64
	err := tx.QueryRow(`insert into memories
		(session_id, project, owner, area, type, title, subtitle, narrative, facts, concepts, files_read, files_modified,
		 harness, machine, model, created_at, content_hash)
		values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(content_hash) do nothing returning id`,
		session, m.Project, scrub.Text(m.Owner), m.Area, m.Type, m.Title, m.Subtitle, m.Narrative,
		encodeList(m.Facts), encodeList(m.Concepts), encodeList(m.FilesRead), encodeList(m.FilesModified),
		scrub.Text(m.Harness), m.Machine, scrub.Text(m.Model), m.CreatedAt, hash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return id, false, tx.QueryRow(`select id from memories where content_hash = ?`, hash).Scan(&id)
	}
	return id, err == nil, err
}

const memoryColumns = `m.id, m.project, m.owner, m.area, m.type, m.title, m.subtitle, m.narrative, m.facts, m.concepts,
	m.files_read, m.files_modified, m.harness, m.machine, m.model, m.created_at, coalesce(m.replaced_by, 0)`

func (s *Store) memories(rest string, args ...any) ([]Memory, error) {
	rows, err := s.DB.Query(`select `+memoryColumns+` `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Memory{}
	for rows.Next() {
		var m Memory
		var lists [4]string
		if err := rows.Scan(&m.ID, &m.Project, &m.Owner, &m.Area, &m.Type, &m.Title, &m.Subtitle, &m.Narrative,
			&lists[0], &lists[1], &lists[2], &lists[3], &m.Harness, &m.Machine, &m.Model, &m.CreatedAt, &m.ReplacedBy); err != nil {
			return nil, err
		}
		for i, dst := range []*[]string{&m.Facts, &m.Concepts, &m.FilesRead, &m.FilesModified} {
			// The column may hold anything an import left there; a bad list reads as empty.
			if json.Unmarshal([]byte(lists[i]), dst) != nil || *dst == nil {
				*dst = []string{}
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

const visible = `m.hidden_at is null and m.replaced_by is null`

// Search ranks by FTS and falls back to a substring match when FTS finds nothing.
func (s *Store) Search(q Query) ([]Memory, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 10
	}
	limit = min(limit, 50)
	const filter = visible + ` and (? = '' or m.project = ?) and (? = '' or m.area = ?) and (? = '' or m.type = ?)
		and (not ? or m.owner = '' or m.owner in (select value from json_each(?)))`
	owners, _ := json.Marshal(append([]string{q.Owner}, s.Personal...))
	args := []any{q.Project, q.Project, q.Area, q.Area, q.Type, q.Type, q.OneCompany, string(owners)}
	text := strings.TrimSpace(q.Text)
	if text == "" {
		return s.memories(`from memories m where `+filter+` order by m.created_at desc, m.id desc limit ?`, append(args, limit)...)
	}
	match := ftsQuery(text, false)
	if match == "" {
		match = ftsQuery(text, true)
	}
	if match != "" {
		found, err := s.memories(`from memories_fts join memories m on m.id = memories_fts.rowid
			where memories_fts match ? and `+filter+` order by bm25(memories_fts), m.created_at desc limit ?`,
			append(append([]any{match}, args...), limit)...)
		if err != nil || len(found) > 0 {
			return found, err
		}
	}
	like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text) + "%"
	return s.memories(`from memories m where `+filter+` and (m.title like ? escape '\' or m.subtitle like ? escape '\'
		or m.narrative like ? escape '\' or m.facts like ? escape '\' or m.concepts like ? escape '\')
		order by m.created_at desc, m.id desc limit ?`, append(args, like, like, like, like, like, limit)...)
}

// common holds English and Indonesian words that match everything and mean nothing alone.
var common = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a an and any are as at be but by can could did do does for from get go got had has have
		he how i if in is it its just let me my no not now of ok okay on one or our please should so some that the their them
		then there these they this those to us was we were what when where which who why will with would yes you your
		ada aja aku apa atau bagaimana bisa boleh dan dari di gak ini itu iya jadi juga kalau kamu ke kenapa kita lagi
		mau nggak oke pada saja saya sudah tidak tolong udah untuk ya yang`) {
		m[w] = true
	}
	return m
}()

// ftsQuery turns any input into quoted terms joined by OR, so it is never read as FTS syntax.
// It leaves out common words unless told to keep them.
func ftsQuery(text string, keepCommon bool) string {
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	})
	var terms []string
	seen := map[string]bool{}
	for _, w := range words {
		for _, t := range append([]string{w}, splitCamel(w)...) {
			t = strings.ToLower(t)
			// ponytail: 64 terms bounds a long prompt; rank by rarity first if that ever matters.
			if !seen[t] && len(terms) < 64 && (keepCommon || !common[t]) {
				seen[t] = true
				terms = append(terms, `"`+t+`"`)
			}
		}
	}
	return strings.Join(terms, " OR ")
}

// splitCamel splits memoryStore into memory, Store and HTTPServer into HTTP, Server.
func splitCamel(word string) []string {
	r := []rune(word)
	var parts []string
	start := 0
	for i := 1; i < len(r); i++ {
		if unicode.IsUpper(r[i]) && (unicode.IsLower(r[i-1]) || unicode.IsNumber(r[i-1]) ||
			unicode.IsUpper(r[i-1]) && i+1 < len(r) && unicode.IsLower(r[i+1])) {
			parts = append(parts, string(r[start:i]))
			start = i
		}
	}
	return append(parts, string(r[start:]))
}

// Get returns the visible memories among ids.
func (s *Store) Get(ids ...int64) ([]Memory, error) {
	list, _ := json.Marshal(ids)
	return s.memories(`from memories m where m.hidden_at is null and m.id in (select value from json_each(?)) order by m.id`, string(list))
}

// Timeline returns a memory with its neighbours in the same project, oldest first.
func (s *Store) Timeline(id int64, before, after int) ([]Memory, error) {
	anchor, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if len(anchor) == 0 {
		return nil, ErrNotFound
	}
	a := anchor[0]
	older, err := s.memories(`from memories m where `+visible+` and m.project = ? and m.owner = ? and (m.created_at, m.id) < (?, ?)
		order by m.created_at desc, m.id desc limit ?`, a.Project, a.Owner, a.CreatedAt, a.ID, max(0, min(before, 20)))
	if err != nil {
		return nil, err
	}
	newer, err := s.memories(`from memories m where `+visible+` and m.project = ? and m.owner = ? and (m.created_at, m.id) > (?, ?)
		order by m.created_at, m.id limit ?`, a.Project, a.Owner, a.CreatedAt, a.ID, max(0, min(after, 20)))
	if err != nil {
		return nil, err
	}
	slices.Reverse(older)
	return append(append(older, a), newer...), nil
}

const contextMax = 2000

// Context is the plain text injected into an agent's prompt; empty when nothing fits. Lessons come
// first when asked for, with a limit of their own. ownerKnown is false for a client that does not
// send the owner; it gets the project's memories whatever their owner.
func (s *Store) Context(project, owner string, ownerKnown bool, q string, limit int, withLessons bool) (string, error) {
	var taught string
	if withLessons {
		var err error
		if taught, err = s.lessonText(project, owner); err != nil {
			return "", err
		}
	}
	memories, err := s.memoryText(project, owner, ownerKnown, q, limit)
	return taught + memories, err
}

func (s *Store) memoryText(project, owner string, ownerKnown bool, q string, limit int) (string, error) {
	if project == "" {
		return "", nil
	}
	if limit <= 0 {
		limit = 4
	}
	// A prompt such as "yes, do that" says nothing to look up.
	if strings.TrimSpace(q) != "" && ftsQuery(q, false) == "" {
		return "", nil
	}
	found, err := s.Search(Query{Text: q, Project: project, Limit: limit, Owner: owner, OneCompany: ownerKnown})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if strings.TrimSpace(q) == "" {
		// A summary may restate a hidden memory of its session, so such a session is left out.
		// So is a one-off run, a test or a scheduled job, which has nothing to tell a new session.
		rows, err := s.DB.Query(`select request, completed, next_steps, updated_at from sessions s
			where project = ? and (not ? or owner in ('', ?)) and request != '' and oneoff = 0
			and not exists (select 1 from memories m where m.session_id = s.id and m.hidden_at is not null)
			order by updated_at desc limit 2`, project, ownerKnown, owner)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var request, completed, next, at string
			if err := rows.Scan(&request, &completed, &next, &at); err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "- session %s: %s", Clip(at, 10), Clip(request, 150))
			if completed != "" {
				fmt.Fprintf(&b, " | done: %s", Clip(completed, 200))
			}
			if next != "" {
				fmt.Fprintf(&b, " | next: %s", Clip(next, 150))
			}
			b.WriteString("\n")
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
	}
	for _, m := range found {
		fmt.Fprintf(&b, "- #%d [%s] %s: %s\n", m.ID, m.Type, m.Title, Clip(strings.Join(strings.Fields(m.Narrative), " "), 350))
	}
	if b.Len() == 0 {
		return "", nil
	}
	return Clip("Memory from earlier sessions on "+project+":\n"+b.String(), contextMax), nil
}

// Hide keeps a memory out of search, context and timeline; undo brings it back, also when
// another memory had replaced it.
func (s *Store) Hide(id int64, undo bool) error {
	query, args := `update memories set hidden_at = coalesce(hidden_at, ?) where id = ?`, []any{stamp(time.Now()), id}
	if undo {
		query, args = `update memories set hidden_at = null, replaced_by = null where id = ?`, []any{id}
	}
	res, err := s.DB.Exec(query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Replace inserts m and puts it in the place of one older memory of the same project. Nothing is
// deleted: the old one stays readable by id and Hide with undo restores it.
func (s *Store) Replace(m Memory, old int64) (id int64, created bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	var project, owner string
	var replacedBy int64
	err = tx.QueryRow(`select project, owner, coalesce(replaced_by, 0) from memories where id = ? and hidden_at is null`, old).
		Scan(&project, &owner, &replacedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ErrNotFound
	}
	if err != nil {
		return 0, false, err
	}
	if project != scrub.Text(m.Project) || owner != "" && m.Owner != "" && !strings.EqualFold(owner, m.Owner) {
		return 0, false, ErrOtherProject
	}
	if id, created, err = insert(tx, m, nil); err != nil {
		return 0, false, err
	}
	// A client that got no answer sends the same write again.
	if replacedBy == id {
		return id, false, nil
	}
	if replacedBy != 0 {
		return 0, false, ErrNotFound
	}
	// The new text may already be stored, and may itself be hidden or replaced.
	var live bool
	if err := tx.QueryRow(`select `+visible+` from memories m where id = ?`, id).Scan(&live); err != nil {
		return 0, false, err
	}
	if id == old || !live {
		return 0, false, ErrSameMemory
	}
	if _, err := tx.Exec(`update memories set replaced_by = ? where id = ?`, id, old); err != nil {
		return 0, false, err
	}
	return id, created, tx.Commit()
}

// SetOwner names the git owner of stored memories and sessions that have none. project is a glob.
func (s *Store) SetOwner(owner, project string) (int64, error) {
	var n int64
	for _, table := range []string{"sessions", "memories"} {
		var err error
		if n, err = s.affected(`update `+table+` set owner = ? where owner = '' and lower(project) glob lower(?)`, owner, project); err != nil {
			return 0, err
		}
	}
	return n, nil
}

func (s *Store) Counts() (memories, queued, dead int, err error) {
	err = s.DB.QueryRow(`select (select count(*) from memories),
		(select count(*) from turns where dead_at is null),
		(select count(*) from turns where dead_at is not null)`).Scan(&memories, &queued, &dead)
	return
}
