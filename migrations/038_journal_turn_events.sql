-- Sparse index of the Aluna journal events that resolve an assistant_turn source:
-- complete aluna messages and turn-end markers, keyed by conversation and turn.
-- It holds no raw or body and no ordinal; the query joins the live revision
-- and session_event_order, so deletion, revision changes and late arrival stay correct.
CREATE TABLE journal_turn_events (
 event_id TEXT NOT NULL, revision INTEGER NOT NULL, conversation_id TEXT NOT NULL,
 turn_id TEXT NOT NULL, ends INTEGER NOT NULL,
 PRIMARY KEY(event_id,revision),
 FOREIGN KEY(event_id,revision) REFERENCES event_revisions(event_id,revision) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX journal_turn_lookup ON journal_turn_events(conversation_id,turn_id,event_id,revision,ends);

CREATE TRIGGER journal_turn_revision AFTER INSERT ON event_revisions
WHEN EXISTS(SELECT 1 FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=NEW.event_id AND c.provider='aluna') BEGIN
 DELETE FROM journal_turn_events WHERE event_id=NEW.event_id;
 INSERT INTO journal_turn_events(event_id,revision,conversation_id,turn_id,ends)
 SELECT NEW.event_id,NEW.revision,e.conversation_id,d.doc->>'$.turn_id',d.doc->>'$.role'='system'
 FROM events e, (SELECT CASE WHEN json_valid(CAST(NEW.raw AS TEXT)) THEN CAST(NEW.raw AS TEXT) ELSE '{}' END AS doc) d
 WHERE e.id=NEW.event_id AND json_type(d.doc,'$.turn_id')='text' AND (
  (d.doc->>'$.role'='system' AND d.doc->>'$.kind' IN ('turn_completed','turn_interrupted','turn_failed')) OR
  (d.doc->>'$.role'='aluna' AND d.doc->>'$.kind'='message' AND COALESCE(json_extract(d.doc,'$.data.partial'),0)=0));
END;

-- Only current revisions of live Aluna events can resolve a source.
-- CROSS JOIN keeps the order conversations, events, revisions, so non-Aluna raw is never parsed.
INSERT INTO journal_turn_events(event_id,revision,conversation_id,turn_id,ends)
SELECT x.id,x.revision,x.conversation_id,x.doc->>'$.turn_id',x.doc->>'$.role'='system' FROM (
 SELECT e.id,r.revision,e.conversation_id,
  CASE WHEN json_valid(CAST(r.raw AS TEXT)) THEN CAST(r.raw AS TEXT) ELSE '{}' END AS doc
 FROM conversations c CROSS JOIN events e ON e.conversation_id=c.id AND e.deleted=0
 CROSS JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
 WHERE c.provider='aluna') x
WHERE json_type(x.doc,'$.turn_id')='text' AND (
 (x.doc->>'$.role'='system' AND x.doc->>'$.kind' IN ('turn_completed','turn_interrupted','turn_failed')) OR
 (x.doc->>'$.role'='aluna' AND x.doc->>'$.kind'='message' AND COALESCE(json_extract(x.doc,'$.data.partial'),0)=0));
PRAGMA user_version=38;
