CREATE TABLE IF NOT EXISTS model_profiles (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, api_type TEXT NOT NULL, base_url TEXT NOT NULL, upstream_model TEXT NOT NULL,
 context_window INTEGER NOT NULL, max_output INTEGER NOT NULL,
 supports_vision INTEGER NOT NULL, supports_thinking INTEGER NOT NULL, default_thinking TEXT NOT NULL,
 input_nusd INTEGER NOT NULL, output_nusd INTEGER NOT NULL, cached_nusd INTEGER NOT NULL, cache_write_nusd INTEGER NOT NULL,
 is_master_default INTEGER NOT NULL, is_worker_default INTEGER NOT NULL, enabled INTEGER NOT NULL,
 key_version TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS model_master_default ON model_profiles(is_master_default) WHERE is_master_default = 1;
CREATE UNIQUE INDEX IF NOT EXISTS model_worker_default ON model_profiles(is_worker_default) WHERE is_worker_default = 1;
CREATE TABLE IF NOT EXISTS model_registry_meta (id INTEGER PRIMARY KEY CHECK (id=1));
