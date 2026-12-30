package importer

import (
	"cmp"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/eltrovert/amera/internal/area"
	"github.com/eltrovert/amera/internal/store"
)

// notesPrefix marks a source that is a folder of notes instead of a database:
// <name>=notes:<folder>, where folder is Claude Code's projects folder on a machine. Claude Code
// keeps its own notes for a working folder under projects/<its name for the working folder>/memory,
// one .md file per note. The same note is often on several machines, so a note is stored once, by
// its text.
const notesPrefix = "notes:"

// note is one note file. folder is Claude Code's name for the folder the note belongs to.
type note struct {
	folder, name, description, body string
	modified                        time.Time
}

var noteFront = regexp.MustCompile(`(?s)\A---\n(.*?)\n---\n`)

// readNotes collects the notes below root. Claude Code keeps them under
// projects/<its name for a folder>/memory, and the folder's own name is the project of its notes.
// The second value lists the files that are not notes of Claude Code's, by file name.
func readNotes(root string) ([]note, []string, error) {
	var out []note
	var skipped []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// MEMORY.md is Claude Code's index of a folder's notes, not a note.
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".md") || d.Name() == "MEMORY.md" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		m := noteFront.FindStringSubmatch(text)
		if m == nil {
			skipped = append(skipped, d.Name())
			return nil
		}
		n := note{name: strings.TrimSuffix(d.Name(), ".md"), body: strings.TrimSpace(text[len(m[0]):])}
		if dir := filepath.Dir(path); filepath.Base(dir) == "memory" {
			n.folder = filepath.Base(filepath.Dir(dir))
		}
		for line := range strings.Lines(m[1]) {
			key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
			if !ok {
				continue
			}
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			switch strings.TrimSpace(key) {
			case "name":
				n.name = value
			case "description":
				n.description = value
			case "modified":
				// Under metadata:, for example 2026-09-30T06:01:42.570Z.
				if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
					n.modified = t
				}
			}
		}
		if n.name == "" {
			n.name = strings.TrimSuffix(d.Name(), ".md")
		}
		out = append(out, n)
		return nil
	})
	return out, skipped, err
}

// placedByHand are the folders whose project cannot be read from the name: a hidden folder, whose
// dot becomes a dash in Claude Code's name, or a folder whose own name has a dash in it. Each user
// supplies their own, as a file of "<Claude Code's name for the folder> <project>" lines. With
// none, such a note is left out.
var placedByHand = map[string]string{}

// loadPlacedByHand reads the file named by AMERA_NOTE_PLACEMENT, one folder and one project per
// line, separated by a space or a tab. A line that starts with # is a comment.
func loadPlacedByHand(file string) error {
	// Start from an empty table, so a placement from an earlier run in the same process is not kept.
	placedByHand = map[string]string{}
	if file == "" {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	for n, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// A project name may contain a space only if it is the last word, so the folder ends at
		// the first run of spaces or tabs.
		parts := strings.Fields(line)
		if len(parts) != 2 {
			return fmt.Errorf("line %d: want <folder> <project>", n+1)
		}
		folder, project := parts[0], parts[1]
		placedByHand[folder] = strings.TrimSpace(project)
	}
	return nil
}

// projectOfNote finds the project a note's folder stands for. Claude Code's name for a folder is
// its path with every separator turned into a dash, so a dash in the name may be part of the
// folder's own name or may be a separator, and the path cannot be read back. What is known is that
// the name ends with the folder's own name, and amera calls a project by the repository's name or,
// without one, by the folder's name. So the project is the longest known project whose name the
// folder's name ends with, after a dash. Taking the longest keeps a folder for vendor-service from
// being taken for the project service when both are known. A folder that fits no project is left
// out, since a note under the wrong project is worse than a note that is missing. A folder placed
// by hand goes where the file says.
//
// A folder whose own name has a dash in it, such as vendor-service, can only be filed by this
// rule once its project is known, because until then the name also fits the shorter project
// service. Since that cannot be told apart from a real match, such a folder is left out and
// counted, and goes in the placement file until its project exists.
func projectOfNote(folder string, known map[string]bool) string {
	if p, ok := placedByHand[folder]; ok {
		return p
	}
	best, shorter := "", ""
	for p := range known {
		if p == "" || !strings.HasSuffix(folder, "-"+p) {
			continue
		}
		switch {
		case len(p) > len(best):
			best, shorter = p, best
		case len(p) > len(shorter):
			shorter = p
		}
	}
	if best == "" {
		return ""
	}
	// The longer match wins when there is one. With only the shorter match, the name in front of
	// it may be the first part of a longer project that is not known yet.
	if strings.Contains(best, "-") {
		return best
	}
	if before := folder[:len(folder)-len(best)-1]; strings.Contains(before, "-") {
		if word := before[strings.LastIndex(before, "-")+1:]; word != "" && known[word] {
			return best
		}
		return ""
	}
	return best
}

// importNotes stores each note as one memory of its project. A note whose folder matches no
// project, or more than one, is left out and counted, since a note under the wrong project is
// worse than a note that is missing. A note without a date of its own takes today's.
func importNotes(db *sql.DB, name, folder string, known map[string]bool, rules, homes []string, sr *sourceReport) error {
	notes, skipped, err := readNotes(folder)
	if err != nil {
		return fmt.Errorf("source %s: %w", name, err)
	}
	if len(skipped) > 0 {
		sr.Skipped["not_a_note"] = len(skipped)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	insert, err := tx.Prepare(`insert into memories
		(project, area, type, title, subtitle, narrative, facts, concepts, files_read, files_modified,
			harness, machine, model, created_at, content_hash)
		values (?, ?, ?, ?, ?, ?, '[]', '[]', '[]', '[]', 'claude-code', ?, 'claude-code-note', ?, ?)
		on conflict(content_hash) do nothing`)
	if err != nil {
		return err
	}
	im := &importing{tx: tx, machine: name, known: known, rules: rules, homes: homes, report: sr}
	for _, n := range notes {
		proj := projectOfNote(n.folder, known)
		if proj == "" {
			sr.Skipped["folder_matches_no_project:"+n.folder]++
			continue
		}
		sr.Read++
		body := im.clean(n.body)
		if body == "" {
			sr.Skipped["no_text"]++
			continue
		}
		head := firstLine(cmp.Or(im.clean(n.name), body))
		at := n.modified
		if at.IsZero() {
			at = time.Now()
		}
		res, err := insert.Exec(proj, area.Of("", proj, rules), "discovery", head, im.clean(n.description), body, name,
			at.UTC().Format(time.RFC3339), store.ContentHash(proj, head, body))
		if err != nil {
			return err
		}
		cnt, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if cnt > 0 {
			sr.Imported++
		} else {
			sr.Duplicates++
		}
	}
	return tx.Commit()
}

// dateInName reads a day from a name such as camera_sn_cleanup_2026_09_23.
func dateInName(name string) (int, time.Month, int, bool) {
	var y, m, d int
	if _, err := fmt.Sscanf(name, "%*[^0-9]%d_%d_%d", &y, &m, &d); err != nil {
		return 0, 0, 0, false
	}
	if y < 2000 || m < 1 || m > 12 || d < 1 || d > 31 {
		return 0, 0, 0, false
	}
	return y, time.Month(m), d, true
}
