-- +goose Up
-- The download queue holds only what the user asked for. The scheduler's
-- automatic queueing of every wanted track (and of quality upgrades) is now
-- opt-in via auto_queue_enabled (default off).
INSERT INTO settings (key, value) VALUES ('auto_queue_enabled', 'false')
ON CONFLICT(key) DO NOTHING;

-- Drop auto-queued entries that haven't started. In-flight transfers
-- (searching/downloading/organizing) finish normally; completed history is
-- kept. Tracks stay 'wanted', so nothing is lost: queue them when wanted.
DELETE FROM download_queue
WHERE source = 'scheduler' AND status IN ('pending', 'failed', 'paused');

-- +goose Down
DELETE FROM settings WHERE key = 'auto_queue_enabled';
