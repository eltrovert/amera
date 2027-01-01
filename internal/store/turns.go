package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/eltrovert/amera/internal/scrub"
)

const (
	maxAttempts = 5
	deadKept    = 14 * 24 * time.Hour
)

// Turn is one finished agent turn, as described in the README.
type Turn struct {
	UID           string     `json:"uid"`
	Harness       string     `json:"harness"`
	SessionID     string     `json:"session_id"`
	Project       string     `json:"project"`
	Owner         string     `json:"owner"`
	Prompt        string     `json:"prompt"`
	ToolCalls     []ToolCall `json:"tool_calls"`
	FilesRead     []string   `json:"files_read"`
	FilesModified []string   `json:"files_modified"`
	Reply         string     `json:"reply"`
	At            string     `json:"at"`
	// OneOff is set by a tool that starts a session on its own, such as a test or a scheduled job,
	// so its summary stays out of what a new session is shown.
	OneOff bool `json:"oneoff,omitempty"`
	// Author is "person" when the harness says a person typed the prompt, "agent" when it says
	// another agent sent it, and empty when it cannot tell.
	Author string `json:"author,omitempty"`
}

type ToolCall struct {
	Tool   string `json:"tool"`
	Input  string `json:"input"`
	Status string `json:"status"`
	Output string `json:"output"`
}

// Summary is the rolling summary of a session.
type Summary struct {
	Request      string `json:"request"`
	Investigated string `json:"investigated"`
	Learned      string `json:"learned"`
	Completed    string `json:"completed"`
	NextSteps    string `json:"next_steps"`
	Notes        string `json:"notes"`
}

// Job is a queued turn taken by the worker.
type Job struct {
	ID       int64
	Machine  string
	Attempts int
	Turn     Turn
}

// Session keys the job's session, so two harnesses cannot collide.
func (j *Job) Session() string { return j.Turn.Harness + ":" + j.Turn.SessionID }

// Scrub removes secrets from every text field of t.
func (t Turn) Scrub() Turn {
	for _, field := range []*string{&t.Harness, &t.SessionID, &t.Project, &t.Owner, &t.Prompt, &t.Reply, &t.At, &t.Author} {
		*field = scrub.Text(*field)
	}
	calls := make([]ToolCall, len(t.ToolCalls))
	for i, c := range t.ToolCalls {
		calls[i] = ToolCall{scrub.Text(c.Tool), scrub.Text(c.Input), scrub.Text(c.Status), scrub.Text(c.Output)}
	}
	t.ToolCalls, t.FilesRead, t.FilesModified = calls, scrubAll(t.FilesRead), scrubAll(t.FilesModified)
	return t
}

// Enqueue queues a turn once: a uid that is waiting or already processed is ignored.
func (s *Store) Enqueue(machine string, t Turn) error {
	// Only a digest of the client's uid is kept, so it needs no scrubbing that could merge two uids.
	sum := sha256.Sum256([]byte(t.UID))
	uid := hex.EncodeToString(sum[:])
	t = t.Scrub()
	t.UID = uid
	// A turn without a session must not share a rolling summary with other such turns.
	if t.SessionID == "" {
		t.SessionID = uid
	}
	at, err := time.Parse(time.RFC3339, t.At)
	if err != nil {
		at = time.Now()
	}
	t.At = stamp(at)
	payload, err := json.Marshal(t)
	if err != nil {
		return err
	}
	now := stamp(time.Now())
	_, err = s.DB.Exec(`insert into turns (uid, machine, payload, not_before, created_at)
		select ?, ?, ?, ?, ? where not exists (select 1 from turns_done where uid = ?)
		on conflict(uid) do nothing`, uid, machine, string(payload), now, now, uid)
	return err
}

// Next returns the next turn that is due, or nil. Turns of one session run oldest first, so only
// the head of each session not in busy can be picked. Among those, the longest due goes first, so
// a postponed turn queues behind the ones not tried yet.
func (s *Store) Next(busy map[string]bool) (*Job, error) {
	rows, err := s.DB.Query(`select id, not_before,
		json_extract(payload, '$.harness') || ':' || json_extract(payload, '$.session_id')
		from turns where dead_at is null order by id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := stamp(time.Now())
	seen := map[string]bool{}
	var pick int64
	var due string
	for rows.Next() {
		var id int64
		var notBefore, session string
		if err := rows.Scan(&id, &notBefore, &session); err != nil {
			return nil, err
		}
		if !seen[session] && !busy[session] && notBefore <= now && (pick == 0 || notBefore < due) {
			pick, due = id, notBefore
		}
		seen[session] = true
	}
	if err := rows.Err(); err != nil || pick == 0 {
		return nil, err
	}
	rows.Close()
	job := &Job{ID: pick}
	var payload string
	if err := s.DB.QueryRow(`select machine, attempts, payload from turns where id = ?`, pick).Scan(&job.Machine, &job.Attempts, &payload); err != nil {
		return nil, err
	}
	return job, json.Unmarshal([]byte(payload), &job.Turn)
}

// SessionSummary returns the summary so far; zero for a new session.
func (s *Store) SessionSummary(key string) (Summary, error) {
	var v Summary
	err := s.DB.QueryRow(`select request, investigated, learned, completed, next_steps, notes from sessions where key = ?`, key).
		Scan(&v.Request, &v.Investigated, &v.Learned, &v.Completed, &v.NextSteps, &v.Notes)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	return v, err
}

// Complete writes the memories and summary of a job and removes its turn, all or nothing.
// offered are the ids of the lessons the model was shown, the only ones a correction may repeat.
func (s *Store) Complete(job *Job, sum Summary, memories []Memory, corrections []Correction, offered []int64) error {
	for _, field := range []*string{&sum.Request, &sum.Investigated, &sum.Learned, &sum.Completed, &sum.NextSteps, &sum.Notes} {
		*field = scrub.Text(*field)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := job.Turn
	var session int64
	err = tx.QueryRow(`insert into sessions
		(key, project, harness, machine, started_at, updated_at, request, investigated, learned, completed, next_steps, notes, oneoff, owner)
		values (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(key) do update set updated_at = excluded.updated_at, request = excluded.request,
			investigated = excluded.investigated, learned = excluded.learned, completed = excluded.completed,
			next_steps = excluded.next_steps, notes = excluded.notes, oneoff = excluded.oneoff, owner = excluded.owner
		returning id`,
		job.Session(), t.Project, t.Harness, job.Machine, t.At, t.At,
		sum.Request, sum.Investigated, sum.Learned, sum.Completed, sum.NextSteps, sum.Notes, t.OneOff, t.Owner).Scan(&session)
	if err != nil {
		return err
	}
	for _, m := range memories {
		if _, _, err := insert(tx, m, &session); err != nil {
			return err
		}
	}
	if err := learn(tx, job, corrections, offered); err != nil {
		return err
	}
	if _, err := tx.Exec(`insert or ignore into turns_done (uid, done_at) select uid, ? from turns where id = ?`, stamp(time.Now()), job.ID); err != nil {
		return err
	}
	res, err := tx.Exec(`delete from turns where id = ?`, job.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// Postpone delays a turn without counting an attempt, for failures that are not the turn's fault.
func (s *Store) Postpone(id int64, reason string, delay time.Duration) error {
	_, err := s.DB.Exec(`update turns set last_error = ?, not_before = ? where id = ?`,
		scrub.Text(reason), stamp(time.Now().Add(delay)), id)
	return err
}

// Fail counts a failed attempt and reports whether the turn is now dead.
func (s *Store) Fail(id int64, reason string, delay time.Duration) (dead bool, err error) {
	now := time.Now()
	err = s.DB.QueryRow(`update turns set attempts = attempts + 1, last_error = ?, not_before = ?,
		dead_at = case when attempts + 1 >= ? then ? end where id = ? returning dead_at is not null`,
		scrub.Text(reason), stamp(now.Add(delay)), maxAttempts, stamp(now), id).Scan(&dead)
	return dead, err
}

// MarkOneOff flags the stored sessions whose request contains text (case-insensitive), so runs
// that were made before the flag existed stop being shown to new sessions. It returns how many
// changed, and never clears the flag.
func (s *Store) MarkOneOff(text string) (int64, error) {
	res, err := s.DB.Exec(`update sessions set oneoff = 1 where oneoff = 0 and instr(lower(request), lower(?)) > 0`, text)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PurgeDead drops turns that have been dead for 14 days.
func (s *Store) PurgeDead() (int64, error) {
	return s.affected(`delete from turns where dead_at < ?`, stamp(time.Now().Add(-deadKept)))
}

func (s *Store) RetryDead() (int64, error) {
	return s.affected(`update turns set dead_at = null, attempts = 0, not_before = ? where dead_at is not null`, stamp(time.Now()))
}

func (s *Store) affected(query string, args ...any) (int64, error) {
	res, err := s.DB.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
