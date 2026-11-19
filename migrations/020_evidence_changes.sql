-- One row per changed event. Replacing a row gives it a new, monotonic sequence.
CREATE TABLE IF NOT EXISTS evidence_changes (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, space_id TEXT NOT NULL, event_id TEXT NOT NULL,
 UNIQUE(space_id,event_id)
);
CREATE INDEX IF NOT EXISTS evidence_changes_since ON evidence_changes(space_id,seq);
-- A slot owns its FTS/vec table and index_documents for its entire lifetime.
-- applied advances only when its new public generation is published.
CREATE TABLE IF NOT EXISTS evidence_copies (
 slot TEXT PRIMARY KEY, generation_id TEXT NOT NULL UNIQUE, applied INTEGER NOT NULL, target INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS evidence_event_insert AFTER INSERT ON events BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT space_id,NEW.id FROM conversations WHERE id=NEW.conversation_id ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_event_update AFTER UPDATE OF current_revision,deleted,conversation_id ON events
WHEN (OLD.current_revision,OLD.deleted,OLD.conversation_id) IS NOT (NEW.current_revision,NEW.deleted,NEW.conversation_id) BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT space_id,NEW.id FROM conversations WHERE id IN (OLD.conversation_id,NEW.conversation_id) ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_event_delete BEFORE DELETE ON events BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT space_id,OLD.id FROM conversations WHERE id=OLD.conversation_id ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_revision_insert AFTER INSERT ON event_revisions BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT c.space_id,e.id FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=NEW.event_id AND e.current_revision=NEW.revision ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_revision_update AFTER UPDATE OF body ON event_revisions WHEN OLD.body IS NOT NEW.body BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT c.space_id,e.id FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=NEW.event_id AND e.current_revision=NEW.revision ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_revision_delete BEFORE DELETE ON event_revisions BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT c.space_id,e.id FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=OLD.event_id AND e.current_revision=OLD.revision ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_conversation_update AFTER UPDATE OF space_id,deleted ON conversations
WHEN (OLD.space_id,OLD.deleted) IS NOT (NEW.space_id,NEW.deleted) BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT OLD.space_id,id FROM events WHERE conversation_id=NEW.id ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
 INSERT INTO evidence_changes(space_id,event_id) SELECT NEW.space_id,id FROM events WHERE conversation_id=NEW.id ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_tombstone_insert AFTER INSERT ON tombstones WHEN NEW.kind='event' BEGIN
 INSERT INTO evidence_changes(space_id,event_id) VALUES(NEW.space_id,NEW.id) ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
CREATE TRIGGER IF NOT EXISTS evidence_tombstone_delete BEFORE DELETE ON tombstones WHEN OLD.kind='event' BEGIN
 INSERT INTO evidence_changes(space_id,event_id) VALUES(OLD.space_id,OLD.id) ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
-- The canonical eraser inserts tombstones. An update by another SQLite writer
-- must also invalidate both the former and the new event.
CREATE TRIGGER IF NOT EXISTS evidence_tombstone_update AFTER UPDATE ON tombstones
WHEN (OLD.kind,OLD.id,OLD.space_id) IS NOT (NEW.kind,NEW.id,NEW.space_id) BEGIN
 INSERT INTO evidence_changes(space_id,event_id) SELECT OLD.space_id,OLD.id WHERE OLD.kind='event' ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
 INSERT INTO evidence_changes(space_id,event_id) SELECT NEW.space_id,NEW.id WHERE NEW.kind='event' ON CONFLICT(space_id,event_id) DO UPDATE SET seq=excluded.seq;
END;
PRAGMA user_version = 20;
