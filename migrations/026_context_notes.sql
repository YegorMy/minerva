-- Membership only. The canonical belief revisions own assignee, due and status.
CREATE TABLE context_notes (
 belief_id TEXT PRIMARY KEY REFERENCES beliefs(id),
 space_id TEXT NOT NULL, context_id TEXT NOT NULL,
 FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id)
);
CREATE INDEX context_notes_catalog ON context_notes(space_id,context_id,belief_id);
PRAGMA user_version = 26;
