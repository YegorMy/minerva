CREATE TABLE artifacts (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, digest TEXT NOT NULL,
 size INTEGER NOT NULL, blob TEXT NOT NULL, deleted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE conversations (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, provider TEXT NOT NULL,
 origin TEXT NOT NULL, external_id TEXT NOT NULL, title TEXT NOT NULL,
 parent_id TEXT NOT NULL, deleted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE events (
 id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL REFERENCES conversations(id),
 current_revision INTEGER NOT NULL, deleted INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE event_revisions (
 event_id TEXT NOT NULL REFERENCES events(id), revision INTEGER NOT NULL,
 artifact_id TEXT NOT NULL REFERENCES artifacts(id), digest TEXT NOT NULL,
 body TEXT NOT NULL, raw BLOB NOT NULL, part_raw TEXT NOT NULL,
 PRIMARY KEY(event_id, revision)
);
CREATE TABLE occurrences (
 event_id TEXT NOT NULL, revision INTEGER NOT NULL, artifact_id TEXT NOT NULL REFERENCES artifacts(id),
 locator TEXT NOT NULL,
 PRIMARY KEY(event_id, revision, artifact_id, locator),
 FOREIGN KEY(event_id, revision) REFERENCES event_revisions(event_id, revision)
);
CREATE TABLE import_runs (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, provider TEXT NOT NULL, origin TEXT NOT NULL,
 fingerprint TEXT NOT NULL, status TEXT NOT NULL, created INTEGER NOT NULL DEFAULT 0,
 revised INTEGER NOT NULL DEFAULT 0, unchanged INTEGER NOT NULL DEFAULT 0,
 warnings INTEGER NOT NULL DEFAULT 0, recorded_at TEXT NOT NULL
);
CREATE TABLE memory_items (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, current_revision INTEGER NOT NULL,
 quarantined INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE memory_revisions (
 item_id TEXT NOT NULL REFERENCES memory_items(id), revision INTEGER NOT NULL,
 body TEXT NOT NULL, PRIMARY KEY(item_id, revision)
);
CREATE TABLE memory_refs (
 item_id TEXT NOT NULL, item_revision INTEGER NOT NULL, event_id TEXT NOT NULL, event_revision INTEGER NOT NULL,
 PRIMARY KEY(item_id, item_revision, event_id, event_revision),
 FOREIGN KEY(item_id,item_revision) REFERENCES memory_revisions(item_id,revision)
);
CREATE TABLE write_requests (
 principal TEXT NOT NULL, request_id TEXT NOT NULL, digest TEXT NOT NULL,
 item_id TEXT NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(principal,request_id)
);
CREATE TABLE tombstones (
 kind TEXT NOT NULL, id TEXT NOT NULL, space_id TEXT NOT NULL, PRIMARY KEY(kind,id)
);
CREATE TABLE audit_events (
 id INTEGER PRIMARY KEY, principal TEXT NOT NULL, operation TEXT NOT NULL,
 target_id TEXT NOT NULL, recorded_at TEXT NOT NULL
);
CREATE VIRTUAL TABLE event_fts USING fts5(event_id UNINDEXED, space_id UNINDEXED, text, tokenize='unicode61');
CREATE INDEX events_conversation ON events(conversation_id);
CREATE INDEX occurrences_artifact ON occurrences(artifact_id);
CREATE INDEX refs_event ON memory_refs(event_id);
PRAGMA user_version = 1;
