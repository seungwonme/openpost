ALTER TABLE post_import_states ADD COLUMN history_phase TEXT NOT NULL DEFAULT ''
  CHECK (history_phase IN ('', 'queued', 'running', 'complete', 'expired'));
