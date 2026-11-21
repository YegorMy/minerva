-- Authored working memory is outside the evidence and belief search indexes.
CREATE TABLE project_notes (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, context_id TEXT NOT NULL, author TEXT NOT NULL,
 head INTEGER NOT NULL CHECK(head > 0),
 FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id),
 UNIQUE(id,author)
);
CREATE INDEX project_notes_context ON project_notes(space_id,context_id);
CREATE TABLE project_note_revisions (
 note_id TEXT NOT NULL, revision INTEGER NOT NULL CHECK(revision > 0),
 author TEXT NOT NULL, session_id TEXT NOT NULL, request_id TEXT NOT NULL, digest TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('draft','published','retired')),
 topic TEXT NOT NULL, title TEXT NOT NULL, body TEXT NOT NULL, sources TEXT NOT NULL,
 recorded_at TEXT NOT NULL,
 PRIMARY KEY(note_id,revision), UNIQUE(author,request_id),
 FOREIGN KEY(note_id,author) REFERENCES project_notes(id,author)
);
PRAGMA user_version = 29;
