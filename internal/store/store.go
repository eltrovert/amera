package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

type Store struct {
	DB *sql.DB
	// Personal holds the git owners whose memories a search finds from every company.
	Personal []string
}

// Open creates the database at file when it is missing. Only the server and the import command
// may open it; every other tool goes through the API.
func Open(file string) (*Store, error) {
	q := url.Values{"_pragma": {"busy_timeout(5000)", "journal_mode(wal)", "synchronous(normal)", "foreign_keys(on)"}, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: file}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", file, err)
	}
	// Columns added after a database exists need their own statement, since the schema above
	// only creates what is missing as a whole.
	for _, col := range [][3]string{
		{"sessions", "oneoff", "integer not null default 0"},
		{"sessions", "owner", "text not null default '' collate nocase"},
		{"memories", "owner", "text not null default '' collate nocase"},
		{"memories", "replaced_by", "integer"},
	} {
		var present int
		if err := db.QueryRow(`select count(*) from pragma_table_info(?) where name = ?`, col[0], col[1]).Scan(&present); err != nil {
			db.Close()
			return nil, err
		}
		if present == 0 {
			if _, err := db.Exec(fmt.Sprintf(`alter table %s add column %s %s`, col[0], col[1], col[2])); err != nil {
				db.Close()
				return nil, fmt.Errorf("add %s.%s: %w", col[0], col[1], err)
			}
		}
	}
	return &Store{DB: db}, nil
}

func (s *Store) Close() error { return s.DB.Close() }
