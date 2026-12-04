package state

import (
	"database/sql"
	"errors"
)

func (s *Store) MarkDelete(id string) error {
	if id == "master" {
		return errors.New("master is permanent")
	}
	_, e := s.db.Exec("INSERT OR IGNORE INTO task_deletions(task_id) SELECT id FROM tasks WHERE id=?", id)
	return e
}
func (s *Store) Deletions() ([]string, error) {
	return s.snapshotIDs("SELECT task_id FROM task_deletions")
}
func (s *Store) Deleting(id string) (bool, error) {
	var b bool
	e := s.reader.QueryRow("SELECT EXISTS(SELECT 1 FROM task_deletions WHERE task_id=?)", id).Scan(&b)
	return b, e
}
func (s *Store) FinishDelete(id string) error {
	return s.transaction(id, true, func(tx *sql.Tx) error {
		if id == "master" {
			return errors.New("master is permanent")
		}
		for _, table := range []string{"events", "retired_snapshots", "snapshots", "restore_commits", "pi_active_sessions"} {
			if _, e := tx.Exec("DELETE FROM "+table+" WHERE task=?", id); e != nil {
				return e
			}
		}
		if _, e := tx.Exec("DELETE FROM master_inbox WHERE task_id=?", id); e != nil {
			return e
		}
		if _, e := tx.Exec("DELETE FROM tasks WHERE id=?", id); e != nil {
			return e
		}
		if _, e := tx.Exec("DELETE FROM task_deletions WHERE task_id=?", id); e != nil {
			return e
		}
		return emit(tx, "master", "task.deleted", map[string]string{"id": id})
	})
}
