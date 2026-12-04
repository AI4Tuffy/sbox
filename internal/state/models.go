package state

import (
	"database/sql"
	_ "embed"
	"errors"
)

//go:embed migrations/002-model-profiles.sql
var modelSchema string

type ModelProfile struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	API             string `json:"api_type"`
	BaseURL         string `json:"base_url"`
	Upstream        string `json:"upstream_model"`
	ContextWindow   int64  `json:"context_window"`
	MaxOutput       int64  `json:"max_output"`
	Vision          bool   `json:"supports_vision"`
	Thinking        bool   `json:"supports_thinking"`
	DefaultThinking string `json:"default_thinking"`
	Input           int64  `json:"input_nusd"`
	Output          int64  `json:"output_nusd"`
	Cached          int64  `json:"cached_nusd"`
	CacheWrite      int64  `json:"cache_write_nusd"`
	Master          bool   `json:"is_master_default"`
	Worker          bool   `json:"is_worker_default"`
	Enabled         bool   `json:"enabled"`
	KeyVersion      string `json:"-"`
	Updated         string `json:"updated_at"`
}

const modelColumns = "id,name,api_type,base_url,upstream_model,context_window,max_output,supports_vision,supports_thinking,default_thinking,input_nusd,output_nusd,cached_nusd,cache_write_nusd,is_master_default,is_worker_default,enabled,key_version,updated_at"

func (s *Store) Profiles() ([]ModelProfile, error) {
	rows, err := s.reader.Query("SELECT " + modelColumns + " FROM model_profiles ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelProfile{}
	for rows.Next() {
		var p ModelProfile
		if err := rows.Scan(&p.ID, &p.Name, &p.API, &p.BaseURL, &p.Upstream, &p.ContextWindow, &p.MaxOutput, &p.Vision, &p.Thinking, &p.DefaultThinking, &p.Input, &p.Output, &p.Cached, &p.CacheWrite, &p.Master, &p.Worker, &p.Enabled, &p.KeyVersion, &p.Updated); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (s *Store) RegistryImported() (bool, error) {
	var n int
	err := s.reader.QueryRow("SELECT count(*) FROM model_registry_meta").Scan(&n)
	return n != 0, err
}
func (s *Store) SaveProfiles(profiles []ModelProfile, imported bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, p := range profiles {
		if p.Master {
			if _, err = tx.Exec("UPDATE model_profiles SET is_master_default=0 WHERE is_master_default=1 AND id<>?", p.ID); err != nil {
				return err
			}
		}
		if p.Worker {
			if _, err = tx.Exec("UPDATE model_profiles SET is_worker_default=0 WHERE is_worker_default=1 AND id<>?", p.ID); err != nil {
				return err
			}
		}
		_, err = tx.Exec("INSERT OR REPLACE INTO model_profiles ("+modelColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", p.ID, p.Name, p.API, p.BaseURL, p.Upstream, p.ContextWindow, p.MaxOutput, p.Vision, p.Thinking, p.DefaultThinking, p.Input, p.Output, p.Cached, p.CacheWrite, p.Master, p.Worker, p.Enabled, p.KeyVersion, p.Updated)
		if err != nil {
			return err
		}
	}
	if imported {
		if _, err = tx.Exec("INSERT OR IGNORE INTO model_registry_meta VALUES(1)"); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) DeleteProfile(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var used bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM tasks WHERE json_extract(body,'$.model_id')=?)", id).Scan(&used); err != nil {
		return err
	}
	if used {
		return errors.New("model is assigned to a task")
	}
	r, err := tx.Exec("DELETE FROM model_profiles WHERE id=?", id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}
