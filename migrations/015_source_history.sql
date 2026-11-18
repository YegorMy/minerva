-- A session may span disconnected parent chains after compaction. Preserve each
-- event's first known positive source ordinal across replays and revisions.
CREATE TABLE IF NOT EXISTS session_event_order (
 event_id TEXT PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE, conversation_id TEXT NOT NULL, ordinal INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS session_event_page ON session_event_order(conversation_id, ordinal, event_id);
INSERT OR IGNORE INTO session_event_order(event_id,conversation_id,ordinal)
 SELECT e.id,e.conversation_id,COALESCE((SELECT o.ordinal FROM occurrences o
   WHERE o.event_id=e.id AND o.ordinal>0 ORDER BY o.rowid LIMIT 1),0)
 FROM events e WHERE e.deleted=0;

CREATE TRIGGER IF NOT EXISTS session_event_occurrence AFTER INSERT ON occurrences
 BEGIN
  INSERT INTO session_event_order(event_id,conversation_id,ordinal)
    SELECT id,conversation_id,NEW.ordinal FROM events WHERE id=NEW.event_id AND deleted=0
    ON CONFLICT(event_id) DO UPDATE SET ordinal=excluded.ordinal WHERE session_event_order.ordinal=0 AND excluded.ordinal>0;
 END;
CREATE TRIGGER IF NOT EXISTS session_event_deleted AFTER UPDATE OF deleted ON events WHEN NEW.deleted=1
 BEGIN DELETE FROM session_event_order WHERE event_id=NEW.id; END;

-- The initial heap build and subsequent sleep runs mark the revisions they publish.
CREATE TABLE IF NOT EXISTS sleep_receipts (
 event_id TEXT NOT NULL, revision INTEGER NOT NULL,
 PRIMARY KEY(event_id,revision),
 FOREIGN KEY(event_id,revision) REFERENCES event_revisions(event_id,revision) ON DELETE CASCADE
) WITHOUT ROWID;
PRAGMA user_version = 15;
