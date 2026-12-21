package syncer

import (
	"database/sql"
	"errors"
	"strings"

	_ "modernc.org/sqlite" // database/sql driver
)

// Base is what both sides looked like when a path was last in sync. Comparing
// against it is how a new file is told from one deleted on the other side.
type Base struct {
	Dir        bool
	Size       int64
	Hash       string // SHA-256 of the contents
	LocalMTime int64  // nanoseconds
	RemoteTime int64  // seconds
	Kept       bool   // removed here on purpose, while the NAS keeps it
}

type store struct{ db *sql.DB }

func openStore(file string) (*store, error) {
	db, err := sql.Open("sqlite", "file:"+file+"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS base (path TEXT PRIMARY KEY, dir INTEGER, size INTEGER, hash TEXT, lmtime INTEGER, rtime INTEGER) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS uploads (path TEXT PRIMARY KEY, id TEXT, hash TEXT, offset INTEGER, replace INTEGER) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS downloads (path TEXT PRIMARY KEY, size INTEGER, rtime INTEGER) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	var n int
	err = db.QueryRow(`SELECT count(*) FROM pragma_table_info('base') WHERE name = 'kept'`).Scan(&n)
	if err == nil && n == 0 { // written by an older version
		_, err = db.Exec(`ALTER TABLE base ADD COLUMN kept INTEGER NOT NULL DEFAULT 0`)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &store{db}, nil
}

func (s *store) load() (map[string]Base, error) {
	rows, err := s.db.Query(`SELECT path, dir, size, hash, lmtime, rtime, kept FROM base`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Base{}
	for rows.Next() {
		var p string
		var b Base
		if err := rows.Scan(&p, &b.Dir, &b.Size, &b.Hash, &b.LocalMTime, &b.RemoteTime, &b.Kept); err != nil {
			return nil, err
		}
		out[p] = b
	}
	return out, rows.Err()
}

func (s *store) put(p string, b Base) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO base (path, dir, size, hash, lmtime, rtime, kept) VALUES (?,?,?,?,?,?,?)`,
		p, b.Dir, b.Size, b.Hash, b.LocalMTime, b.RemoteTime, b.Kept)
	return err
}

func below(p string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(p) + "/%"
}

// forget drops p and everything below it.
func (s *store) forget(p string) error {
	_, err := s.db.Exec(`DELETE FROM base WHERE path = ? OR path LIKE ? ESCAPE '\'`, p, below(p))
	return err
}

func (s *store) keep(p string) error {
	_, err := s.db.Exec(`UPDATE base SET kept = 1 WHERE path = ?`, p)
	return err
}

// unkeep forgets kept entries at or below p ("" for all) and counts the files.
func (s *store) unkeep(p string) (files int, err error) {
	where, args := `kept = 1`, []any{}
	if p != "" {
		where, args = `kept = 1 AND (path = ? OR path LIKE ? ESCAPE '\')`, []any{p, below(p)}
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM base WHERE dir = 0 AND `+where, args...).Scan(&files); err != nil {
		return 0, err
	}
	_, err = s.db.Exec(`DELETE FROM base WHERE `+where, args...)
	return files, err
}

type upload struct {
	id, hash string
	offset   int64
	replace  bool
}

func (s *store) getUpload(p string) (u upload, err error) {
	err = s.db.QueryRow(`SELECT id, hash, offset, replace FROM uploads WHERE path = ?`, p).Scan(&u.id, &u.hash, &u.offset, &u.replace)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return u, err
}

func (s *store) putUpload(p string, u upload) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO uploads VALUES (?,?,?,?,?)`, p, u.id, u.hash, u.offset, u.replace)
	return err
}

func (s *store) dropUpload(p string) error {
	_, err := s.db.Exec(`DELETE FROM uploads WHERE path = ?`, p)
	return err
}

func (s *store) getDownload(p string) (size, rtime int64, err error) {
	err = s.db.QueryRow(`SELECT size, rtime FROM downloads WHERE path = ?`, p).Scan(&size, &rtime)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, -1, nil
	}
	return size, rtime, err
}

func (s *store) putDownload(p string, size, rtime int64) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO downloads VALUES (?,?,?)`, p, size, rtime)
	return err
}

func (s *store) dropDownload(p string) error {
	_, err := s.db.Exec(`DELETE FROM downloads WHERE path = ?`, p)
	return err
}

func (s *store) get(k string) (v string, err error) {
	err = s.db.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

func (s *store) set(k, v string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO kv VALUES (?,?)`, k, v)
	return err
}
