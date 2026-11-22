CREATE TABLE task_transitions (
 task_id TEXT NOT NULL, number INTEGER NOT NULL CHECK(number > 0),
 belief_revision INTEGER NOT NULL,
 previous_status TEXT NOT NULL DEFAULT '', task_status TEXT NOT NULL,
 author TEXT NOT NULL DEFAULT '', recorded_at TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
 baseline INTEGER NOT NULL DEFAULT 0,
 decision_conversation_id TEXT NOT NULL DEFAULT '', decision_turn_id TEXT NOT NULL DEFAULT '',
 decision TEXT NOT NULL DEFAULT '{}',
 source_conversation_id TEXT NOT NULL DEFAULT '', source_state TEXT NOT NULL DEFAULT '',
 source TEXT NOT NULL DEFAULT '{}', source_event_id TEXT NOT NULL DEFAULT '', source_version INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(task_id,number),
 FOREIGN KEY(task_id,belief_revision) REFERENCES belief_revisions(belief_id,revision)
);
CREATE INDEX task_transitions_decision ON task_transitions(decision_conversation_id,task_id,number)
 WHERE decision_conversation_id <> '';
CREATE INDEX task_transitions_source ON task_transitions(source_conversation_id,source_state,task_id,number)
 WHERE source_conversation_id <> '';

-- Old evidence and older revisions remain intact. Neither tells us why a status changed.
INSERT INTO task_transitions(task_id,number,belief_revision,task_status,recorded_at,baseline)
 SELECT b.id,1,b.current_revision,
  CASE r.status WHEN 'active' THEN 'created' WHEN 'archived' THEN 'archived_unknown' ELSE r.status END,
  strftime('%Y-%m-%dT%H:%M:%f','now') || '000000Z',1
 FROM context_notes n JOIN beliefs b ON b.id=n.belief_id
 JOIN belief_revisions r ON r.belief_id=b.id AND r.revision=b.current_revision
 WHERE b.quarantined=0 AND r.record_kind IN ('commitment','plan');

CREATE INDEX task_transitions_event ON task_transitions(source_event_id) WHERE source_event_id <> '';

CREATE TABLE task_source_corrections (
 task_id TEXT NOT NULL, number INTEGER NOT NULL, previous_source_version INTEGER NOT NULL,
 previous_source_conversation_id TEXT NOT NULL, previous_source_event_id TEXT NOT NULL,
 previous_source_state TEXT NOT NULL, previous_source TEXT NOT NULL,
 author TEXT NOT NULL, recorded_at TEXT NOT NULL,
 PRIMARY KEY(task_id,number,previous_source_version),
 FOREIGN KEY(task_id,number) REFERENCES task_transitions(task_id,number)
);
CREATE INDEX task_source_corrections_event ON task_source_corrections(previous_source_event_id)
 WHERE previous_source_event_id <> '';

CREATE TABLE conversation_tags (
 space_id TEXT NOT NULL, conversation_id TEXT NOT NULL, tag_id TEXT NOT NULL REFERENCES task_tags(id),
 PRIMARY KEY(space_id,conversation_id,tag_id)
);
CREATE INDEX conversation_tags_lookup ON conversation_tags(space_id,tag_id,conversation_id);

PRAGMA user_version = 30;
