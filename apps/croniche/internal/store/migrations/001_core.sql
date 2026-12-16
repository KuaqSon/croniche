CREATE TABLE jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
  schedule TEXT NOT NULL, timezone TEXT NOT NULL, command TEXT NOT NULL,
  workdir TEXT NOT NULL, env TEXT NOT NULL, timeout_sec INTEGER NOT NULL,
  enabled INTEGER NOT NULL, last_scheduled_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL) STRICT;
CREATE TABLE variables (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL CHECK (kind IN ('plain','secret')),
  value BLOB NOT NULL, description TEXT NOT NULL,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL) STRICT;
CREATE TABLE job_variables (
  job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
  variable_id INTEGER NOT NULL REFERENCES variables(id) ON DELETE RESTRICT,
  PRIMARY KEY (job_id, variable_id)) STRICT;
CREATE TABLE runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id INTEGER NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
  trigger TEXT NOT NULL CHECK (trigger IN ('schedule','manual')),
  scheduled_at INTEGER, attempt INTEGER NOT NULL DEFAULT 1,
  started_at INTEGER NOT NULL, finished_at INTEGER, exit_code INTEGER,
  status TEXT NOT NULL CHECK (status IN ('running','success','failed','timeout',
    'cancelled','interrupted','skipped','missed')),
  reason TEXT NOT NULL DEFAULT '', missed_count INTEGER NOT NULL DEFAULT 0,
  log_path TEXT NOT NULL DEFAULT '', log_bytes INTEGER NOT NULL DEFAULT 0,
  UNIQUE (job_id, scheduled_at, attempt)) STRICT;
CREATE INDEX runs_job_started ON runs(job_id, started_at);
CREATE TABLE settings (key TEXT PRIMARY KEY, value BLOB NOT NULL) STRICT;
CREATE TABLE audit_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT, actor_type TEXT NOT NULL,
  actor_id INTEGER NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL,
  before TEXT, after TEXT, created_at INTEGER NOT NULL) STRICT;
