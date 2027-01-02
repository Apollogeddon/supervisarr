package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const pausedSchema = `
CREATE TABLE IF NOT EXISTS paused (
	key      TEXT PRIMARY KEY,
	kind     TEXT NOT NULL,
	indexers TEXT NOT NULL,
	at       INTEGER NOT NULL
);`

// SetWithout notes that the last search for key, of a kind of title, came to nothing without some indexers.
// With none of them, it forgets that.
func (s *Store) SetWithout(ctx context.Context, key, kind string, indexers []string, at time.Time) error {
	if len(indexers) == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM paused WHERE key = ?`, key)
		return err
	}
	text, err := json.Marshal(indexers)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR REPLACE INTO paused VALUES (?, ?, ?, ?)`, key, kind, string(text), at.Unix())
	return err
}

// Without returns what SetWithout noted for key, or no indexers.
func (s *Store) Without(ctx context.Context, key string) (kind string, indexers []string, err error) {
	var text string
	err = s.db.QueryRowContext(ctx, `SELECT kind, indexers FROM paused WHERE key = ?`, key).Scan(&kind, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(text), &indexers)
	}
	return kind, indexers, err
}
