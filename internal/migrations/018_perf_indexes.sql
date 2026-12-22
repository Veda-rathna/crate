-- +goose Up
-- Covering index for the per-artist track counts on the Library page and the
-- artist page: COUNT/SUM over status per album no longer touches table rows.
CREATE INDEX IF NOT EXISTS idx_tracks_album_status ON tracks(album_id, status);
-- Downloads list: per-status, newest-first, without a sort step.
CREATE INDEX IF NOT EXISTS idx_download_queue_status_created ON download_queue(status, created_at);
-- Refresh planner statistics so SQLite actually uses the new indexes.
ANALYZE;

-- +goose Down
DROP INDEX IF EXISTS idx_download_queue_status_created;
DROP INDEX IF EXISTS idx_tracks_album_status;
