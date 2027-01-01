// Package server is amera's HTTP and MCP API.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/eltrovert/amera/internal/area"
	"github.com/eltrovert/amera/internal/scrub"
	"github.com/eltrovert/amera/internal/store"
)

const maxBody = 2 << 20

type server struct {
	store *store.Store
	areas []string
	log   *slog.Logger
}

type machineKey struct{}

// remember is the body of POST /v1/memories and the arguments of memory_store.
type remember struct {
	Harness       string   `json:"harness"`
	Project       string   `json:"project"`
	Owner         string   `json:"owner"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	Subtitle      string   `json:"subtitle"`
	Narrative     string   `json:"narrative"`
	Facts         []string `json:"facts"`
	Concepts      []string `json:"concepts"`
	FilesRead     []string `json:"files_read"`
	FilesModified []string `json:"files_modified"`
	Replaces      int64    `json:"replaces"`
}

type stored struct {
	ID      int64 `json:"id"`
	Created bool  `json:"created"`
}

// invalid marks an error the caller caused and may be told about.
type invalid string

func (e invalid) Error() string { return string(e) }

// New serves the routes in the README. areas are the AMERA_WORK rules.
func New(st *store.Store, areas []string, log *slog.Logger) http.Handler {
	s := &server{st, areas, log}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /v1/turns", s.turns)
	mux.HandleFunc("GET /v1/context", s.context)
	mux.HandleFunc("POST /v1/memories", s.create)
	mux.HandleFunc("GET /v1/memories", s.search)
	mux.HandleFunc("GET /v1/memories/{id}", s.get)
	mux.HandleFunc("GET /v1/lessons", s.lessons)
	mux.Handle("/mcp", s.mcpHandler())
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { writeError(w, http.StatusNotFound, "not found") })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		if r.URL.Path != "/healthz" {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			machine, err := st.Machine(token)
			if errors.Is(err, store.ErrBadToken) {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			if err != nil {
				s.fail(w, err)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), machineKey{}, machine))
		}
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func callerFault(err error) bool {
	var bad invalid
	return errors.As(err, &bad) || errors.Is(err, store.ErrOtherProject) || errors.Is(err, store.ErrSameMemory)
}

func (s *server) fail(w http.ResponseWriter, err error) {
	switch {
	case callerFault(err):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	default:
		s.log.Error("request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	data, err := io.ReadAll(r.Body)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
	case err != nil:
		writeError(w, http.StatusBadRequest, "cannot read request body")
	case json.Unmarshal(data, v) != nil:
		writeError(w, http.StatusBadRequest, "invalid JSON")
	default:
		return true
	}
	return false
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	memories, queued, dead, err := s.store.Counts()
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "memories": memories, "queued": queued, "dead": dead})
}

func (s *server) turns(w http.ResponseWriter, r *http.Request) {
	var t store.Turn
	if !readJSON(w, r, &t) {
		return
	}
	if t.UID == "" || t.Harness == "" {
		writeError(w, http.StatusBadRequest, "uid and harness are required")
		return
	}
	if err := s.store.Enqueue(r.Context().Value(machineKey{}).(string), t); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"queued": true})
}

func (s *server) context(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intParam(w, q.Get("limit"))
	if !ok {
		return
	}
	text, err := s.store.Context(q.Get("project"), q.Get("owner"), q.Has("owner"), q.Get("q"), limit, q.Get("lessons") == "1")
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, text)
}

func intParam(w http.ResponseWriter, v string) (int, bool) {
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be a number")
	}
	return n, err == nil
}

func (s *server) remember(machine, harness string, in remember) (stored, error) {
	// Scrubbed before the title is cut from it, so the title cannot hold part of a secret.
	in.Narrative = scrub.Text(strings.TrimSpace(in.Narrative))
	if in.Narrative == "" {
		return stored{}, invalid("narrative is required")
	}
	if in.Type != "" && !slices.Contains(store.Types, in.Type) {
		return stored{}, invalid("type must be one of " + strings.Join(store.Types, ", "))
	}
	if strings.TrimSpace(in.Title) == "" {
		in.Title, _, _ = strings.Cut(in.Narrative, "\n")
	}
	if in.Harness != "" {
		harness = in.Harness
	}
	m := store.Memory{
		Project: in.Project, Owner: in.Owner, Area: area.Of(in.Owner, in.Project, s.areas), Type: in.Type,
		Title: strings.TrimSpace(in.Title), Subtitle: in.Subtitle, Narrative: in.Narrative,
		Facts: in.Facts, Concepts: in.Concepts, FilesRead: in.FilesRead, FilesModified: in.FilesModified,
		Harness: harness, Machine: machine,
	}
	if in.Replaces != 0 {
		id, created, err := s.store.Replace(m, in.Replaces)
		return stored{id, created}, err
	}
	id, created, err := s.store.Insert(m)
	return stored{id, created}, err
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	var in remember
	if !readJSON(w, r, &in) {
		return
	}
	out, err := s.remember(r.Context().Value(machineKey{}).(string), "api", in)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intParam(w, q.Get("limit"))
	if !ok {
		return
	}
	found, err := s.store.Search(store.Query{
		Text: q.Get("q"), Project: q.Get("project"), Area: q.Get("area"), Type: q.Get("type"), Limit: limit,
		Owner: q.Get("owner"), OneCompany: q.Has("owner"),
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": found})
}

func (s *server) lessons(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	found, err := s.store.Lessons(q.Get("project"), q.Get("owner"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"lessons": found})
}

func (s *server) get(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "id must be a number")
		return
	}
	found, err := s.store.Get(id)
	if err == nil && len(found) == 0 {
		err = store.ErrNotFound
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, found[0])
}
