package client

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eltrovert/amera/internal/store"
)

// Project names the project of dir: the repository of the git origin and its owner, else the folder.
func Project(dir string) (project, owner string) {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	git := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if repo, owner := parseRemote(git("remote", "get-url", "origin")); repo != "" {
		return repo, owner
	}
	if top := git("rev-parse", "--show-toplevel"); top != "" {
		dir = top
	}
	if base := filepath.Base(dir); base != "." && base != string(filepath.Separator) {
		return base, ""
	}
	return "", ""
}

func parseRemote(remote string) (repo, owner string) {
	path, hosted := remote, false
	if u, err := url.Parse(remote); err == nil && strings.Contains(remote, "://") {
		path, hosted = u.Path, u.Host != "" && u.Scheme != "file"
	} else if host, rest, ok := strings.Cut(remote, ":"); ok && !strings.Contains(host, "/") {
		path, hosted = rest, true // git@host:owner/repo
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(strings.TrimRight(path, "/"), ".git"), "/"), "/")
	if hosted && len(parts) > 1 {
		owner = parts[0]
	}
	return parts[len(parts)-1], owner
}

// Turn reads what a harness passes its end-of-turn hook. It returns nil when there is nothing
// worth keeping: not an end of turn, or no tool calls and a very short reply.
func Turn(harness string, args []string, stdin io.Reader) (*store.Turn, error) {
	var t store.Turn
	var cwd string
	switch harness {
	case "claude-code":
		var in struct {
			SessionID      string `json:"session_id"`
			TranscriptPath string `json:"transcript_path"`
			Cwd            string `json:"cwd"`
			LastReply      string `json:"last_assistant_message"`
		}
		if err := json.NewDecoder(stdin).Decode(&in); err != nil {
			return nil, fmt.Errorf("read hook input: %w", err)
		}
		f, err := os.Open(in.TranscriptPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		cwd = in.Cwd
		promptID, turn, err := lastTurn(f, cwd)
		if err != nil || promptID == "" {
			return nil, err
		}
		t = turn
		// The transcript may not hold the last message yet when the hook runs.
		if in.LastReply != "" {
			t.Reply = in.LastReply
		}
		t.Harness, t.SessionID, t.UID = harness, in.SessionID, uid(harness, in.SessionID, promptID)
	case "codex":
		if len(args) == 0 {
			return nil, errors.New("codex passes the notification as an argument")
		}
		var in struct {
			Type      string   `json:"type"`
			ThreadID  string   `json:"thread-id"`
			TurnID    string   `json:"turn-id"`
			Cwd       string   `json:"cwd"`
			Input     []string `json:"input-messages"`
			LastReply string   `json:"last-assistant-message"`
		}
		if err := json.Unmarshal([]byte(args[len(args)-1]), &in); err != nil {
			return nil, fmt.Errorf("read notification: %w", err)
		}
		if in.Type != "agent-turn-complete" {
			return nil, nil
		}
		cwd = in.Cwd
		t = store.Turn{Harness: harness, SessionID: in.ThreadID, Prompt: strings.Join(in.Input, "\n\n"), Reply: in.LastReply}
		turnID := in.TurnID
		if turnID == "" {
			turnID = t.Prompt + "\x00" + t.Reply
		}
		t.UID = uid(harness, in.ThreadID, turnID)
	case "json":
		var in struct {
			store.Turn
			Cwd string `json:"cwd"`
		}
		if err := json.NewDecoder(stdin).Decode(&in); err != nil {
			return nil, fmt.Errorf("read turn: %w", err)
		}
		t, cwd = in.Turn, in.Cwd
		if t.Harness == "" {
			t.Harness = harness
		}
		if t.UID == "" {
			t.UID = rand.Text()
		}
	default:
		return nil, fmt.Errorf("unknown hook %q", harness)
	}

	if len(t.ToolCalls) == 0 && utf8.RuneCountInString(strings.TrimSpace(t.Reply)) < 60 {
		return nil, nil
	}
	if t.Project == "" || t.Owner == "" {
		project, owner := Project(cwd)
		if t.Project == "" {
			t.Project = project
		}
		// The owner of this folder says nothing about another project.
		if t.Owner == "" && t.Project == project {
			t.Owner = owner
		}
	}
	if t.At == "" {
		t.At = time.Now().UTC().Format(time.RFC3339)
	}
	return limit(t), nil
}

func uid(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// limit scrubs and then shortens a turn, so no half secret reaches the queue or the server.
func limit(t store.Turn) *store.Turn {
	id := t.UID
	t = t.Scrub()
	t.UID = id
	t.Prompt = store.Clip(t.Prompt, 4000)
	t.Reply = store.Clip(t.Reply, 6000)
	t.ToolCalls = t.ToolCalls[max(0, len(t.ToolCalls)-80):]
	for i := range t.ToolCalls {
		t.ToolCalls[i].Input = store.Clip(t.ToolCalls[i].Input, 400)
		t.ToolCalls[i].Output = store.Clip(t.ToolCalls[i].Output, 600)
	}
	t.FilesRead = t.FilesRead[:min(len(t.FilesRead), 200)]
	t.FilesModified = t.FilesModified[:min(len(t.FilesModified), 200)]
	return &t
}

type line struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	// Where the prompt of a user row came from. All three together mean a program started the
	// turn, as `claude -p` does; a person typing gives promptSource "typed".
	Entrypoint   string `json:"entrypoint"`
	PromptSource string `json:"promptSource"`
	TurnOrigin   string `json:"turnOrigin"`
	UUID         string `json:"uuid"`
	Sidechain    bool   `json:"isSidechain"`
	Meta         bool   `json:"isMeta"`
	Compacted    bool   `json:"isCompactSummary"`
	APIError     bool   `json:"isApiErrorMessage"`
	Message      struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// blocks reads message content, which is either a string or a list of blocks.
func blocks(raw json.RawMessage) []block {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []block{{Type: "text", Text: s}}
	}
	var out []block
	_ = json.Unmarshal(raw, &out)
	return out
}

func text(list []block) string {
	var parts []string
	for _, b := range list {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

// lastTurn reads a Claude Code transcript from its last real prompt on. promptID is that
// line's uuid, empty when the transcript has no prompt.
func lastTurn(r io.Reader, cwd string) (promptID string, t store.Turn, err error) {
	var replyID string
	var reply []string
	var paths []string // file of each tool call, parallel to t.ToolCalls
	oneOff := true
	calls := map[string]int{}
	in := bufio.NewReader(r)
	for {
		data, readErr := in.ReadBytes('\n')
		var l line
		if json.Unmarshal(data, &l) == nil && !l.Sidechain {
			content := blocks(l.Message.Content)
			switch l.Type {
			case "user":
				results := false
				for _, b := range content {
					if b.Type != "tool_result" {
						continue
					}
					results = true
					if i, ok := calls[b.ToolUseID]; ok {
						t.ToolCalls[i].Output = text(blocks(b.Content))
						t.ToolCalls[i].Status = "done"
						if b.IsError {
							t.ToolCalls[i].Status = "error"
						}
					}
				}
				said := text(content)
				if !results && !l.Meta && !l.Compacted && said != "" && !strings.HasPrefix(said, "[Request interrupted") &&
					!strings.HasPrefix(said, "<local-command-") {
					promptID, t = l.UUID, store.Turn{Prompt: said}
					if l.PromptSource == "typed" {
						t.Author = store.PersonAuthor
					}
					oneOff = l.Entrypoint == "sdk-cli" && l.PromptSource == "sdk" && l.TurnOrigin == "sdk"
					replyID, reply, paths, calls = "", nil, nil, map[string]int{}
				}
			case "assistant":
				if l.APIError {
					break
				}
				// One message is split over several lines, one block each.
				if said := text(content); said != "" {
					if l.Message.ID != replyID {
						replyID, reply = l.Message.ID, nil
					}
					reply = append(reply, said)
				}
				for _, b := range content {
					// What came out of memory must not go back in as something new.
					if b.Type != "tool_use" || strings.HasPrefix(b.Name, "mcp__amera__") {
						continue
					}
					var input struct {
						File     string `json:"file_path"`
						Notebook string `json:"notebook_path"`
					}
					_ = json.Unmarshal(b.Input, &input)
					calls[b.ID] = len(t.ToolCalls)
					t.ToolCalls = append(t.ToolCalls, store.ToolCall{Tool: b.Name, Input: string(b.Input), Status: "pending"})
					path := input.File + input.Notebook
					if rel, err := filepath.Rel(cwd, path); err == nil && cwd != "" && filepath.IsLocal(rel) {
						path = filepath.ToSlash(rel)
					}
					paths = append(paths, path)
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", t, readErr
		}
	}
	for i, c := range t.ToolCalls {
		if paths[i] == "" || c.Status == "error" {
			continue
		}
		switch c.Tool {
		case "Read", "NotebookRead":
			t.FilesRead = appendNew(t.FilesRead, paths[i])
		case "Edit", "MultiEdit", "Write", "NotebookEdit":
			t.FilesModified = appendNew(t.FilesModified, paths[i])
		}
	}
	t.FilesRead = slices.DeleteFunc(t.FilesRead, func(f string) bool { return slices.Contains(t.FilesModified, f) })
	t.Reply = strings.Join(reply, "\n")
	// Only a transcript that has a prompt can say where it came from.
	t.OneOff = oneOff && promptID != ""
	return promptID, t, nil
}

func appendNew(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}
