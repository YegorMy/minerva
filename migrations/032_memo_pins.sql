-- Membership of active pinned heads. Text and evidence live in belief revisions.
CREATE TABLE memo_pins (
 space_id TEXT NOT NULL,
 belief_id TEXT NOT NULL REFERENCES beliefs(id) ON DELETE CASCADE,
 PRIMARY KEY(space_id,belief_id)
) WITHOUT ROWID;
PRAGMA user_version = 32;
