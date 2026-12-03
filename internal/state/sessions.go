package state

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"sync"
	"time"
)

type sessionWatch struct {
	done    chan struct{}
	readers int
}
type browserSessions struct {
	mu      sync.RWMutex
	revoked map[[sha256.Size]byte]int64
	watches map[[sha256.Size]byte]*sessionWatch
}

func (s *browserSessions) load(db *sql.DB) error {
	s.revoked = make(map[[sha256.Size]byte]int64)
	s.watches = make(map[[sha256.Size]byte]*sessionWatch)
	now := time.Now().Unix()
	if _, err := db.Exec("DELETE FROM revoked_sessions WHERE expires<=?", now); err != nil {
		return err
	}
	rows, err := db.Query("SELECT digest,expires FROM revoked_sessions")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var expiry int64
		if err := rows.Scan(&raw, &expiry); err != nil {
			return err
		}
		if len(raw) != sha256.Size {
			return errors.New("invalid stored session digest")
		}
		s.revoked[[sha256.Size]byte(raw)] = expiry
	}
	return rows.Err()
}

func (s *Store) SessionRevoked(cookie string) bool {
	key := sha256.Sum256([]byte(cookie))
	s.sessions.mu.RLock()
	defer s.sessions.mu.RUnlock()
	_, revoked := s.sessions.revoked[key]
	return revoked
}

// WatchSession atomically subscribes a live terminal or event stream to logout.
func (s *Store) WatchSession(cookie string) (<-chan struct{}, func(), bool) {
	key := sha256.Sum256([]byte(cookie))
	b := &s.sessions
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, revoked := b.revoked[key]; revoked {
		return nil, nil, false
	}
	w := b.watches[key]
	if w == nil {
		w = &sessionWatch{done: make(chan struct{})}
		b.watches[key] = w
	}
	w.readers++
	return w.done, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		w.readers--
		if w.readers == 0 {
			delete(b.watches, key)
		}
	}, true
}

func (s *Store) RevokeSession(cookie string, expiry int64) error {
	key := sha256.Sum256([]byte(cookie))
	b := &s.sessions
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM revoked_sessions WHERE expires<=?", now); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO revoked_sessions(digest,expires) VALUES(?,?)", key[:], expiry); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for k, exp := range b.revoked {
		if exp <= now {
			delete(b.revoked, k)
		}
	}
	if _, seen := b.revoked[key]; !seen {
		b.revoked[key] = expiry
		if w := b.watches[key]; w != nil {
			close(w.done)
			delete(b.watches, key)
		}
	}
	return nil
}
