package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eltrovert/amera/internal/scrub"
)

// Scopes say where a lesson applies. Only the server's own commands set a scope wider than project.
var Scopes = []string{"project", "company", "everywhere"}

// PersonAuthor is Turn.Author for a prompt that the harness says a person typed.
const PersonAuthor = "person"

const (
	lessonsShown = 12
	lessonsMax   = 1500
	// Separate sessions in which a person gave the same correction before it applies by itself.
	lessonSessions = 2
)

type Lesson struct {
	ID         int64  `json:"id"`
	Rule       string `json:"rule"`
	Why        string `json:"why"`
	Scope      string `json:"scope"`
	Project    string `json:"project"`
	Owner      string `json:"owner"`
	Status     string `json:"status"`
	EnforcedBy string `json:"enforced_by"`
	ReplacedBy int64  `json:"replaced_by,omitempty"`
	Sessions   int    `json:"sessions"`
	// Projects it came up in; more than one suggests a wider scope.
	Projects []string `json:"projects"`
	Quote    string   `json:"quote"`
	LastSeen string   `json:"last_seen"`
}

// Correction is a rule the model found in a prompt. Quote must be the prompt's own words.
type Correction struct {
	Quote string `json:"quote"`
	Rule  string `json:"rule"`
	Why   string `json:"why"`
	// Lesson is the id of the known lesson it repeats, or 0.
	Lesson int64 `json:"lesson"`
	// Remember is set when the person asked for it to be remembered.
	Remember bool `json:"remember"`
}

func words(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// quoted reports whether quote is really in prompt, whatever its case and line breaks.
func quoted(prompt, quote string) bool {
	quote = words(quote)
	return utf8.RuneCountInString(quote) >= 8 && strings.Contains(words(prompt), quote)
}

const lessonColumns = `l.id, l.rule, l.why, l.scope, l.project, l.owner, l.status, l.enforced_by, coalesce(l.replaced_by, 0),
	(select count(*) from lesson_cases c where c.lesson_id = l.id),
	coalesce((select group_concat(distinct c.project) from lesson_cases c where c.lesson_id = l.id), ''),
	coalesce((select c.quote from lesson_cases c where c.lesson_id = l.id order by c.at desc, c.id desc limit 1), ''),
	coalesce((select max(c.at) from lesson_cases c where c.lesson_id = l.id), l.created_at) as seen`

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func lessons(db queryer, rest string, args ...any) ([]Lesson, error) {
	rows, err := db.Query(`select `+lessonColumns+` from lessons l `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Lesson{}
	for rows.Next() {
		var l Lesson
		var projects string
		if err := rows.Scan(&l.ID, &l.Rule, &l.Why, &l.Scope, &l.Project, &l.Owner, &l.Status, &l.EnforcedBy, &l.ReplacedBy,
			&l.Sessions, &projects, &l.Quote, &l.LastSeen); err != nil {
			return nil, err
		}
		l.Projects = strings.FieldsFunc(projects, func(r rune) bool { return r == ',' })
		out = append(out, l)
	}
	return out, rows.Err()
}

// applies matches the lessons that hold in a project. Its arguments are project, owner, owner.
const applies = `(l.scope = 'everywhere' or (l.scope = 'project' and l.project = ? and l.owner = ?)
	or (l.scope = 'company' and l.owner = ? and l.owner != ''))`

// Lessons lists every lesson, or with a project or owner only those that could apply there.
func (s *Store) Lessons(project, owner string) ([]Lesson, error) {
	const order = ` order by l.status = 'retired', l.status = 'active', seen desc, l.id desc`
	if project == "" && owner == "" {
		return lessons(s.DB, order)
	}
	return lessons(s.DB, `where `+applies+order, project, owner, owner)
}

// KnownLessons are offered to the model, so that a repeat is counted and not stored again. Lessons
// of other companies are left out. Retired ones are included, so they do not come back as new.
func (s *Store) KnownLessons(owner string) ([]Lesson, error) {
	return lessons(s.DB, `where l.replaced_by is null and (l.scope = 'everywhere' or l.owner = ?) order by seen desc, l.id desc limit 60`, owner)
}

// lessonText is what a new session is told. A lesson that a check enforces is left out.
func (s *Store) lessonText(project, owner string) (string, error) {
	found, err := lessons(s.DB, `where l.status = 'active' and l.enforced_by = '' and `+applies+`
		order by case l.scope when 'project' then 0 when 'company' then 1 else 2 end,
			(select count(*) from lesson_cases c where c.lesson_id = l.id) desc, seen desc, l.id`, project, owner, owner)
	if err != nil || len(found) == 0 {
		return "", err
	}
	var b strings.Builder
	b.WriteString("Lessons from earlier corrections; follow them unless told otherwise now:\n")
	shown := 0
	for _, l := range found {
		line := "- " + l.Rule
		if l.Why != "" {
			line += " Why: " + l.Why
		}
		line = Clip(strings.Join(strings.Fields(line), " "), 400) + fmt.Sprintf(" (lesson %d)\n", l.ID)
		if shown == lessonsShown || utf8.RuneCountInString(b.String()+line) > lessonsMax {
			continue
		}
		b.WriteString(line)
		shown++
	}
	if left := len(found) - shown; left > 0 {
		fmt.Fprintf(&b, "%d more: amera lessons\n", left)
	}
	return b.String(), nil
}

// learn records the corrections of a turn. It drops any that the prompt does not contain.
func learn(tx *sql.Tx, job *Job, found []Correction, offered []int64) error {
	t := job.Turn
	if t.OneOff || t.Project == "" {
		return nil
	}
	for _, c := range found {
		// The stored prompt is scrubbed, so a quote that holds a secret does not match it.
		if strings.TrimSpace(c.Rule) == "" || !quoted(t.Prompt, c.Quote) {
			continue
		}
		person := t.Author == PersonAuthor
		id := c.Lesson
		if !slices.Contains(offered, id) {
			id = 0
			rule := Clip(scrub.Text(strings.TrimSpace(c.Rule)), 300)
			// The same words again are the same lesson, whether or not the model noticed.
			err := tx.QueryRow(`select id from lessons where owner = ? and project = ? and lower(rule) = lower(?) and replaced_by is null`,
				t.Owner, t.Project, rule).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				err = tx.QueryRow(`insert into lessons (rule, why, project, owner, created_at) values (?,?,?,?,?) returning id`,
					rule, Clip(scrub.Text(strings.TrimSpace(c.Why)), 300), t.Project, t.Owner, t.At).Scan(&id)
			}
			if err != nil {
				return err
			}
		}
		if err := addCase(tx, id, job.Session(), c.Quote, t, job.Machine, person); err != nil {
			return err
		}
		if _, err := tx.Exec(`update lessons set status = 'active' where id = ?1 and status = 'proposed'
			and (?2 or (select count(*) from lesson_cases where lesson_id = ?1 and person = 1) >= ?3)`,
			id, c.Remember && person, lessonSessions); err != nil {
			return err
		}
	}
	return nil
}

func addCase(tx *sql.Tx, lesson int64, session, quote string, t Turn, machine string, person bool) error {
	_, err := tx.Exec(`insert into lesson_cases (lesson_id, session_key, project, quote, harness, machine, person, at)
		values (?,?,?,?,?,?,?,?) on conflict(lesson_id, session_key) do update set person = max(person, excluded.person)`,
		lesson, session, t.Project, Clip(scrub.Text(quote), 400), t.Harness, machine, person, t.At)
	return err
}

// AddLesson stores a lesson that was approved before it was entered, so it applies at once.
func (s *Store) AddLesson(l Lesson) (int64, error) {
	rule := strings.TrimSpace(scrub.Text(l.Rule))
	if rule == "" {
		return 0, errors.New("a lesson needs a rule")
	}
	if err := checkScope(l.Scope, l.Project, l.Owner); err != nil {
		return 0, err
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	now := stamp(time.Now())
	if err := tx.QueryRow(`insert into lessons (rule, why, scope, project, owner, status, created_at) values (?,?,?,?,?,'active',?) returning id`,
		Clip(rule, 300), Clip(scrub.Text(l.Why), 300), l.Scope, l.Project, l.Owner, now).Scan(&id); err != nil {
		return 0, err
	}
	if l.Quote != "" {
		t := Turn{Project: l.Project, Harness: "cli", At: now}
		if err := addCase(tx, id, fmt.Sprintf("cli:lesson-%d", id), l.Quote, t, "server", true); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func checkScope(scope, project, owner string) error {
	switch {
	case !slices.Contains(Scopes, scope):
		return errors.New("scope must be one of " + strings.Join(Scopes, ", "))
	case scope == "company" && owner == "":
		return errors.New("a lesson without a git owner cannot apply to a company")
	case scope == "project" && project == "":
		return errors.New("a lesson without a project cannot apply to a project")
	}
	return nil
}

// ApproveLesson makes a lesson active, also a retired one. An empty scope keeps the one it has.
func (s *Store) ApproveLesson(id int64, scope string) error {
	found, err := lessons(s.DB, `where l.id = ?`, id)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return ErrNotFound
	}
	l := found[0]
	if scope == "" {
		scope = l.Scope
	}
	if err := checkScope(scope, l.Project, l.Owner); err != nil {
		return err
	}
	return s.one(`update lessons set status = 'active', scope = ?, replaced_by = null where id = ?`, scope, id)
}

// RetireLesson stops showing a lesson. by is the lesson that replaces it, or 0.
func (s *Store) RetireLesson(id, by int64) error {
	if by == id {
		return errors.New("a lesson cannot replace itself")
	}
	if by != 0 {
		found, err := lessons(s.DB, `where l.id = ? and l.status = 'active'`, by)
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return fmt.Errorf("lesson %d is not active, so it cannot replace another", by)
		}
	}
	return s.one(`update lessons set status = 'retired', replaced_by = nullif(?, 0) where id = ?`, by, id)
}

// EnforceLesson records the check that enforces a lesson, which is then no longer shown. An empty
// check shows it again.
func (s *Store) EnforceLesson(id int64, check string) error {
	return s.one(`update lessons set enforced_by = ? where id = ?`, Clip(scrub.Text(strings.TrimSpace(check)), 300), id)
}

func (s *Store) one(query string, args ...any) error {
	n, err := s.affected(query, args...)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
