package client

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/eltrovert/amera/internal/scrub"
	"github.com/eltrovert/amera/internal/store"
)

// promptLine is one message a person typed in a Claude Code session.
type promptLine struct {
	Project string `json:"project"`
	Session string `json:"session"`
	At      string `json:"at"`
	Text    string `json:"text"`
}

// Prompts reads what a person typed in the Claude Code sessions under root, from the given
// date on, scrubs every prompt and writes them to out as one JSON object per line. Nothing is
// sent anywhere: the caller lets a model read the scrubbed output, never the transcripts.
// A prompt a program sent, a session summary, or a very short one is left out.
func Prompts(root, project, since string, every bool, out, errOut io.Writer) error {
	start, err := time.Parse("2006-01-02", since)
	if err != nil {
		return fmt.Errorf("since must be a date like 2026-11-01: %w", err)
	}
	folders, err := filepath.Glob(filepath.Join(root, "*"))
	if err != nil {
		return err
	}
	sort.Strings(folders)
	var kept, dropped int
	for _, folder := range folders {
		name := filepath.Base(folder)
		if project != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(project)) {
			continue
		}
		files, err := filepath.Glob(filepath.Join(folder, "*.jsonl"))
		if err != nil {
			return err
		}
		for _, file := range files {
			k, d, err := promptsOf(file, name, start, every, out)
			kept, dropped = kept+k, dropped+d
			if err != nil {
				return err
			}
		}
	}
	_, err = fmt.Fprintf(errOut, "amera prompts: wrote %d, left out %d\n", kept, dropped)
	return err
}

func promptsOf(file, project string, start time.Time, every bool, out io.Writer) (kept, dropped int, err error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	seen := map[string]bool{}
	session := strings.TrimSuffix(filepath.Base(file), ".jsonl")
	in := bufio.NewScanner(f)
	in.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for in.Scan() {
		var l line
		if json.Unmarshal(in.Bytes(), &l) != nil || l.Type != "user" || l.Sidechain || l.Meta || l.Compacted {
			continue
		}
		at, err := time.Parse(time.RFC3339, l.Timestamp)
		if err != nil || at.Before(start) {
			continue
		}
		if l.UUID == "" {
			l.UUID = l.Message.ID
		}
		if seen[l.UUID] {
			continue
		}
		seen[l.UUID] = true
		// A program started the turn, as `claude -p` does. A person typing gives "typed".
		if !every && l.Entrypoint == "sdk-cli" && l.PromptSource == "sdk" && l.TurnOrigin == "sdk" {
			dropped++
			continue
		}
		text := strings.TrimSpace(text(blocks(l.Message.Content)))
		if text == "" || strings.HasPrefix(text, "[Request interrupted") || strings.HasPrefix(text, "<local-command-") ||
			strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "This session is being continued") ||
			len([]rune(text)) < 12 {
			dropped++
			continue
		}
		p := promptLine{project, session, at.UTC().Format("2006-01-02T15:04Z"), scrub.Text(store.Clip(text, 2000))}
		if err := json.NewEncoder(out).Encode(p); err != nil {
			return kept, dropped, err
		}
		kept++
	}
	return kept, dropped, in.Err()
}
