// Package worker turns queued turns into memories with a language model.
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eltrovert/amera/internal/area"
	"github.com/eltrovert/amera/internal/store"
)

const concurrency = 2

type Worker struct {
	Store           *store.Store
	URL, Model, Key string
	Areas           []string
	Log             *slog.Logger
	// Poll and Backoff default to 2s and 30s.
	Poll, Backoff time.Duration
}

// transient marks a failure that says nothing about the turn, so no attempt is counted.
type transient string

func (e transient) Error() string { return string(e) }

type result struct {
	session string
	err     error
}

// Run processes the queue until ctx ends, then waits for the calls in flight.
func (w *Worker) Run(ctx context.Context) {
	poll, backoff := w.Poll, w.Backoff
	if poll == 0 {
		poll = 2 * time.Second
	}
	if backoff == 0 {
		backoff = 30 * time.Second
	}
	if w.Key == "" {
		w.Log.Warn("no AMERA_LLM_KEY or AMERA_LLM_KEY_FILE; turns wait in the queue")
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	done := make(chan result)
	busy := map[string]bool{}
	var pauseUntil, purged time.Time
	outages := 0
	for ctx.Err() == nil {
		if time.Since(purged) > time.Hour {
			if n, err := w.Store.PurgeDead(); err != nil {
				w.Log.Error("purge dead turns", "err", err)
			} else if n > 0 {
				w.Log.Info("purged dead turns", "count", n)
			}
			purged = time.Now()
		}
		for w.Key != "" && len(busy) < concurrency && !time.Now().Before(pauseUntil) {
			job, err := w.Store.Next(busy)
			if err != nil {
				w.Log.Error("read queue", "err", err)
			}
			if job == nil || err != nil {
				break
			}
			busy[job.Session()] = true
			go func() { done <- result{job.Session(), w.process(ctx, job, backoff)} }()
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case r := <-done:
			delete(busy, r.session)
			var down transient
			if errors.As(r.err, &down) {
				// The whole service is unwell, so every turn waits, longer each time.
				delay := min(backoff<<min(outages, 10), max(backoff, 10*time.Minute))
				pauseUntil = time.Now().Add(delay)
				outages++
				w.Log.Warn("model unavailable", "err", r.err, "retry_in", delay)
			} else {
				outages = 0
			}
		}
	}
	for range len(busy) {
		<-done
	}
}

func (w *Worker) process(ctx context.Context, job *store.Job, backoff time.Duration) error {
	err := w.compress(ctx, job)
	// A shutdown in mid-call leaves the turn as it was.
	if err == nil || ctx.Err() != nil {
		return nil
	}
	var down transient
	if errors.As(err, &down) {
		if e := w.Store.Postpone(job.ID, err.Error(), backoff); e != nil {
			w.Log.Error("postpone turn", "turn", job.ID, "err", e)
		}
		return err
	}
	dead, e := w.Store.Fail(job.ID, err.Error(), backoff<<job.Attempts)
	if e != nil {
		w.Log.Error("fail turn", "turn", job.ID, "err", e)
	}
	w.Log.Warn("turn failed", "turn", job.ID, "err", err, "dead", dead)
	return nil
}

type reply struct {
	Observations []observation `json:"observations"`
	Summary      store.Summary `json:"summary"`
	// Left unparsed here, so a bad list costs the lessons and not the whole turn.
	Corrections json.RawMessage `json:"corrections"`
}

type observation struct {
	Type      string   `json:"type"`
	Title     string   `json:"title"`
	Subtitle  string   `json:"subtitle"`
	Facts     []string `json:"facts"`
	Narrative string   `json:"narrative"`
	Concepts  []string `json:"concepts"`
}

func (w *Worker) compress(ctx context.Context, job *store.Job) error {
	previous, err := w.Store.SessionSummary(job.Session())
	if err != nil {
		return transient("read session: " + err.Error())
	}
	var known []store.Lesson
	if !job.Turn.OneOff {
		if known, err = w.Store.KnownLessons(job.Turn.Owner); err != nil {
			return transient("read lessons: " + err.Error())
		}
	}
	content, err := w.ask(ctx, job, prompt(job.Turn, previous, known))
	if err != nil {
		return err
	}
	out, err := parse(content)
	if err != nil {
		return err
	}

	t := job.Turn
	var memories []store.Memory
	for _, o := range out.Observations {
		title, narrative := strings.TrimSpace(o.Title), strings.TrimSpace(o.Narrative)
		if title == "" || narrative == "" || len(memories) == 5 {
			continue
		}
		if !slices.Contains(store.Types, o.Type) {
			o.Type = "discovery"
		}
		memories = append(memories, store.Memory{
			Project: t.Project, Owner: t.Owner, Area: area.Of(t.Owner, t.Project, w.Areas), Type: o.Type,
			Title: title, Subtitle: o.Subtitle, Narrative: store.Clip(narrative, 4000),
			Facts: clipList(o.Facts, 20, 500), Concepts: clipList(o.Concepts, 8, 50),
			FilesRead: t.FilesRead, FilesModified: t.FilesModified,
			Harness: t.Harness, Machine: job.Machine, Model: w.Model, CreatedAt: t.At,
		})
	}
	sum := out.Summary
	if strings.TrimSpace(sum.Request) == "" {
		sum = previous
	}
	for _, field := range []*string{&sum.Request, &sum.Investigated, &sum.Learned, &sum.Completed, &sum.NextSteps, &sum.Notes} {
		*field = store.Clip(*field, 2000)
	}
	var corrections []store.Correction
	_ = json.Unmarshal(out.Corrections, &corrections)
	var offered []int64
	for _, l := range known {
		offered = append(offered, l.ID)
	}
	if err := w.Store.Complete(job, sum, memories, corrections[:min(len(corrections), 3)], offered); err != nil {
		return transient("save memories: " + err.Error())
	}
	return nil
}

func clipList(list []string, n, runes int) []string {
	list = list[:min(len(list), n)]
	for i := range list {
		list[i] = store.Clip(list[i], runes)
	}
	return list
}

// ask returns the model's message. Errors never carry the reply body, which may echo the turn.
func (w *Worker) ask(ctx context.Context, job *store.Job, user string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": w.Model,
		// Some OpenAI-compatible servers stream unless told not to, and a streamed reply is not JSON.
		"stream":          false,
		"response_format": map[string]string{"type": "json_object"},
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
	})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(w.URL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", transient("bad AMERA_LLM_URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+w.Key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", transient("llm request: " + err.Error())
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return "", transient("llm reply: " + err.Error())
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Total      int `json:"total_tokens"`
		} `json:"usage"`
	}
	decodeErr := json.Unmarshal(data, &out)
	w.Log.Info("llm call", "turn", job.ID, "model", w.Model, "status", res.StatusCode,
		"prompt_tokens", out.Usage.Prompt, "completion_tokens", out.Usage.Completion, "total_tokens", out.Usage.Total)
	switch code := res.StatusCode; {
	// Gemini answers 400, not 401, to a wrong key.
	case code == 400 && bytes.Contains(data, []byte("API key")):
		return "", transient("llm: HTTP 400, API key refused")
	// A wrong key, URL or model name is a setup mistake and must not kill the queue either.
	case code == 401 || code == 403 || code == 404 || code == 408 || code == 429 || code >= 500:
		return "", transient(fmt.Sprintf("llm: HTTP %d", code))
	case code != http.StatusOK:
		return "", fmt.Errorf("llm: HTTP %d", code)
	case decodeErr != nil || len(out.Choices) == 0:
		return "", errors.New("llm: reply has no choices")
	}
	return out.Choices[0].Message.Content, nil
}

// parse tolerates code fences and prose around the object.
func parse(content string) (reply, error) {
	var out reply
	start, end := strings.Index(content, "{"), strings.LastIndex(content, "}")
	if start < 0 || end < start || json.Unmarshal([]byte(content[start:end+1]), &out) != nil {
		return out, errors.New("llm: reply is not the expected JSON")
	}
	if out.Observations == nil {
		return out, errors.New("llm: reply has no observations array")
	}
	return out, nil
}

func prompt(t store.Turn, previous store.Summary, known []store.Lesson) string {
	var digest strings.Builder
	for _, c := range t.ToolCalls[max(0, len(t.ToolCalls)-80):] {
		fmt.Fprintf(&digest, "- %s %s -> %s %s\n", store.Clip(c.Tool, 80), store.Clip(c.Input, 300), store.Clip(c.Status, 20), store.Clip(c.Output, 400))
	}
	calls := store.Clip(digest.String(), 12000)
	if calls == "" {
		calls = "(none)"
	}
	before := "This is the first captured turn of this session."
	if previous.Request != "" {
		data, _ := json.Marshal(previous)
		before = "Previous summary of this session:\n" + string(data)
	}
	files, _ := json.Marshal(clipList(slices.Clone(t.FilesModified), 100, 300))
	var taught strings.Builder
	for _, l := range known {
		fmt.Fprintf(&taught, "%d: %s\n", l.ID, l.Rule)
	}
	lessons := taught.String()
	if lessons == "" {
		lessons = "(none)"
	}
	return fmt.Sprintf("Project: %s\n\n%s\n\nKnown lessons:\n%s\n\nUser request:\n%s\n\nTool calls (%d):\n%s\n\nFiles modified: %s\n\nFinal reply:\n%s",
		t.Project, before, lessons, store.Clip(t.Prompt, 4000), len(t.ToolCalls), calls, files, store.Clip(t.Reply, 3000))
}

const system = `You compress one turn of a coding agent's work into long-term engineering memory.
Record only knowledge a future session on this project would want: how the system works, root causes, decisions and their reasons, changes made, gotchas, and environment facts such as resource names, versions, and commands.
Most turns produce zero to two observations. Return an empty observations array when the turn taught nothing durable, such as chit-chat, failed exploration with no conclusion, or restating known facts.
Write in third person with the agent as the subject, for example "the agent found that...". Never refer to "the user" or "I"; name people only when the work itself is about them.
Never copy secrets, tokens, API keys, passwords, or credentials into any field.
The summary covers the whole session so far: merge the previous summary with this turn instead of describing only this turn.
Separately, list corrections: words in the user request that say how the agent should work and that still hold in a later task. They often sit inside a request for this task, in any language, and may be phrased as an order, a habit, a preference, a policy or a complaint about what the agent just did: "ask before you push", "we always squash before merging", "I prefer short replies", "the client reads this on a phone, so leave out tables". Decide by asking whether an agent starting another task, without having seen this one, should know it.
What to build, change or fix now, a bug report, a question, a changed requirement, approval for one action, and text the request quotes from a file, a log or another agent are not corrections. Many turns have none; return an empty array then.
For each, copy the exact words into quote, unchanged and in their own language. Write rule as one general instruction in English that makes sense in another repository, and say only what the quote says: add nothing from the tool calls or the final reply. Give why only when the request says it. Set lesson to the number of the known lesson that says the same, or 0. Set remember to true only when the request asks to keep it for later sessions, such as "remember this"; "don't forget to run the tests" is an order, not such a request.
Respond with a single JSON object matching this JSON Schema and nothing else:
{"type":"object","properties":{"observations":{"type":"array","maxItems":5,"items":{"type":"object","properties":{"type":{"type":"string","enum":["bugfix","change","decision","discovery","feature","refactor","review"]},"title":{"type":"string","description":"One line stating the finding or change itself, not the activity"},"subtitle":{"type":"string","description":"One sentence of supporting detail"},"facts":{"type":"array","items":{"type":"string"},"description":"Concrete, independently useful facts: names, values, paths, versions, commands"},"narrative":{"type":"string","description":"A short paragraph: what was found or changed, why, and how"},"concepts":{"type":"array","items":{"type":"string","enum":["how-it-works","why-it-exists","what-changed","problem-solution","gotcha","pattern","trade-off","performance"]}}},"required":["type","title","narrative","facts","concepts"]}},"summary":{"type":"object","description":"Cumulative summary of the whole session so far, updating the previous summary","properties":{"request":{"type":"string"},"investigated":{"type":"string"},"learned":{"type":"string"},"completed":{"type":"string"},"next_steps":{"type":"string"},"notes":{"type":"string"}},"required":["request","investigated","learned","completed","next_steps"]},"corrections":{"type":"array","maxItems":3,"items":{"type":"object","properties":{"quote":{"type":"string"},"rule":{"type":"string"},"why":{"type":"string"},"lesson":{"type":"integer"},"remember":{"type":"boolean"}},"required":["quote","rule","lesson","remember"]}}},"required":["observations","summary","corrections"]}`
