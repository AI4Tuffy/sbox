CREATE TABLE IF NOT EXISTS settings (
 id INTEGER PRIMARY KEY CHECK(id=1), max_concurrent_tasks INTEGER NOT NULL CHECK(max_concurrent_tasks BETWEEN 1 AND 256),
 master_idle_timeout_sec INTEGER NOT NULL CHECK(master_idle_timeout_sec BETWEEN 0 AND 86400),
 auto_release_on_report INTEGER NOT NULL
);
INSERT OR IGNORE INTO settings VALUES(1,4,1800,1);
CREATE TABLE IF NOT EXISTS task_boards(task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,phase TEXT NOT NULL,current TEXT NOT NULL,steps_json BLOB NOT NULL,updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS task_deliverables(id TEXT PRIMARY KEY,task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,kind TEXT NOT NULL,name TEXT NOT NULL,summary TEXT NOT NULL,sha256 TEXT NOT NULL,size_bytes INTEGER NOT NULL,created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS deliverable_task ON task_deliverables(task_id);
CREATE TABLE IF NOT EXISTS task_reports(id TEXT PRIMARY KEY,task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,status TEXT NOT NULL,summary TEXT NOT NULL,deliverable_ids_json BLOB NOT NULL,created_at TEXT NOT NULL,release_pending INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS report_task ON task_reports(task_id);
CREATE TABLE IF NOT EXISTS master_inbox(id INTEGER PRIMARY KEY AUTOINCREMENT,task_id TEXT NOT NULL,kind TEXT NOT NULL,payload BLOB NOT NULL,created_at TEXT NOT NULL,consumed_at TEXT,batch TEXT);
CREATE INDEX IF NOT EXISTS master_pending ON master_inbox(id) WHERE consumed_at IS NULL;
CREATE TABLE IF NOT EXISTS queued_prompts(seq INTEGER PRIMARY KEY AUTOINCREMENT,task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id) ON DELETE CASCADE,body BLOB NOT NULL,claimed INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS task_deletions(task_id TEXT PRIMARY KEY);

DROP INDEX IF EXISTS global_events;
CREATE INDEX IF NOT EXISTS global_events ON events(seq) WHERE kind IN ('task.created','task.updated','task.state','task.deleted','board.updated','master.unread','worker.report','deliverable.saved');
CREATE TRIGGER IF NOT EXISTS worker_attention AFTER UPDATE OF body ON tasks WHEN
 json_extract(NEW.body,'$.parent_task_id')='master' AND json_extract(OLD.body,'$.state') <> json_extract(NEW.body,'$.state') AND json_extract(NEW.body,'$.state') IN ('FAILED','PAUSED')
BEGIN
 INSERT INTO master_inbox(task_id,kind,payload,created_at) VALUES(NEW.id,CASE json_extract(NEW.body,'$.state') WHEN 'FAILED' THEN 'worker.failed' ELSE 'worker.paused' END,
 json_object('state',json_extract(NEW.body,'$.state'),'name',json_extract(NEW.body,'$.name'),'used_tokens',json_extract(NEW.body,'$.used_tokens'),'diagnostic',COALESCE((SELECT substr(json_extract(data,'$.text'),1,2048) FROM events WHERE task=NEW.id AND kind='runtime.error' ORDER BY seq DESC LIMIT 1),'')),strftime('%Y-%m-%dT%H:%M:%fZ','now'));
END;
CREATE TRIGGER IF NOT EXISTS master_notice AFTER INSERT ON master_inbox BEGIN
 INSERT INTO events(task,kind,at,data) VALUES('master','master.unread',NEW.created_at,json_object('count',(SELECT count(*) FROM master_inbox WHERE consumed_at IS NULL)));
END;
