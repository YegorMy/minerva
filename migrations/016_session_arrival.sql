-- Keep positions backfilled by 015. Append each new event in adapter stream
-- order even when a rotated file or an independent import restarts its ordinal.
DROP TRIGGER IF EXISTS session_event_occurrence;
CREATE TRIGGER session_event_occurrence AFTER INSERT ON occurrences
 WHEN NOT EXISTS(SELECT 1 FROM session_event_order WHERE event_id=NEW.event_id)
 BEGIN
  INSERT INTO session_event_order(event_id,conversation_id,ordinal)
   SELECT e.id,e.conversation_id,
     (SELECT COALESCE(MAX(o.ordinal),0)+1 FROM session_event_order o WHERE o.conversation_id=e.conversation_id)
   FROM events e WHERE e.id=NEW.event_id AND e.deleted=0;
 END;
PRAGMA user_version = 16;
