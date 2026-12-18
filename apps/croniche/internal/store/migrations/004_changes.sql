-- job_id has no foreign key: a proposal outlives its job and is then stale.
CREATE TABLE pending_changes (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id INTEGER,
  action TEXT NOT NULL CHECK (action IN ('create','update','delete')),
  payload TEXT NOT NULL,
  base_updated_at INTEGER,
  proposed_by_token INTEGER NOT NULL REFERENCES api_tokens(id),
  status TEXT NOT NULL CHECK (status IN ('pending','approved','rejected','stale')),
  reason TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  reviewed_at INTEGER) STRICT;
CREATE INDEX pending_changes_status ON pending_changes(status, id);
