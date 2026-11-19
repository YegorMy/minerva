-- A mark's coordinates are immutable. Removing it adds a revision.
CREATE TABLE owner_context_marks (
 id TEXT NOT NULL, revision INTEGER NOT NULL, space_id TEXT NOT NULL,
 context_id TEXT NOT NULL, conversation_id TEXT NOT NULL, scope TEXT NOT NULL CHECK(scope IN ('conversation','point')),
 event_id TEXT NOT NULL, event_revision INTEGER NOT NULL,
 active INTEGER NOT NULL, author TEXT NOT NULL, recorded_at TEXT NOT NULL,
 PRIMARY KEY(id,revision), FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id)
);
-- Coordinates remain available for history when an underlying revision is erased.
CREATE INDEX owner_marks_conversation ON owner_context_marks(space_id,conversation_id,scope,event_id);
CREATE INDEX owner_marks_context ON owner_context_marks(space_id,context_id,id);
PRAGMA user_version = 25;
