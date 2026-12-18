ALTER TABLE jobs ADD COLUMN retry_max INTEGER NOT NULL DEFAULT 0 CHECK (retry_max BETWEEN 0 AND 10);
ALTER TABLE jobs ADD COLUMN retry_backoff_sec INTEGER NOT NULL DEFAULT 60 CHECK (retry_backoff_sec BETWEEN 1 AND 3600);
ALTER TABLE jobs ADD COLUMN tags TEXT NOT NULL DEFAULT '';
-- Revoking a token now rejects its pending changes; do the same for tokens revoked before.
UPDATE pending_changes SET status='rejected', reason='token revoked', reviewed_at=CAST(unixepoch('subsec') * 1000 AS INTEGER)
  WHERE status='pending' AND proposed_by_token IN (SELECT id FROM api_tokens WHERE revoked_at IS NOT NULL);
