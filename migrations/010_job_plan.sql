-- P2.4a delta D1: the window plan a job observed for its own config, kept before any of its
-- windows is created, so a stopped job still counts the windows it never started. Per job, not
-- per conversation: another job or config never changes this denominator.
CREATE TABLE extraction_job_plan (
  job_id TEXT NOT NULL, conversation_id TEXT NOT NULL, window_key TEXT NOT NULL, ordinal INTEGER NOT NULL,
  PRIMARY KEY(job_id, conversation_id, window_key));
PRAGMA user_version = 10;
