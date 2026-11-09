-- M1a belief store. One memory, not two: legacy memory_* rows are transferred into
-- these tables and the old tables dropped by the Go step that runs in the same
-- transaction as this script (see internal/storage/sqlite/migrate005.go and
-- DropLegacyMemory below); a failure rolls back both, leaving the database at version 4.
CREATE TABLE beliefs (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, current_revision INTEGER NOT NULL,
 quarantined INTEGER NOT NULL DEFAULT 0, legacy INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE belief_revisions (
 belief_id TEXT NOT NULL REFERENCES beliefs(id), revision INTEGER NOT NULL,
 body TEXT NOT NULL, status TEXT NOT NULL, basis TEXT NOT NULL, record_kind TEXT NOT NULL,
 attribution TEXT NOT NULL, author TEXT NOT NULL, recorded_at TEXT NOT NULL,
 PRIMARY KEY(belief_id, revision)
);
-- part_index/utf8_start/utf8_end NULL = event-level evidence.
CREATE TABLE belief_evidence (
 belief_id TEXT NOT NULL, revision INTEGER NOT NULL, ord INTEGER NOT NULL,
 event_id TEXT NOT NULL, event_revision INTEGER NOT NULL,
 part_index INTEGER, utf8_start INTEGER, utf8_end INTEGER,
 PRIMARY KEY(belief_id, revision, ord),
 FOREIGN KEY(belief_id, revision) REFERENCES belief_revisions(belief_id, revision)
);
CREATE TABLE belief_premises (
 belief_id TEXT NOT NULL, revision INTEGER NOT NULL, ord INTEGER NOT NULL,
 premise_kind TEXT NOT NULL, premise_id TEXT NOT NULL, premise_revision INTEGER NOT NULL,
 PRIMARY KEY(belief_id, revision, ord),
 FOREIGN KEY(belief_id, revision) REFERENCES belief_revisions(belief_id, revision)
);
CREATE TABLE belief_supersedes (
 belief_id TEXT NOT NULL, revision INTEGER NOT NULL,
 target_id TEXT NOT NULL, target_revision INTEGER NOT NULL,
 PRIMARY KEY(belief_id, revision, target_id, target_revision),
 FOREIGN KEY(belief_id, revision) REFERENCES belief_revisions(belief_id, revision)
);
CREATE TABLE corrections (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, body TEXT NOT NULL, outcome TEXT NOT NULL,
 author TEXT NOT NULL, recorded_at TEXT NOT NULL, quarantined INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE correction_targets (
 correction_id TEXT NOT NULL, belief_id TEXT NOT NULL, revision INTEGER NOT NULL,
 PRIMARY KEY(correction_id, belief_id, revision)
);
-- Guard rows (anchors plus the evidence of the targets) outlive quarantine of the correction text.
CREATE TABLE correction_guard (
 correction_id TEXT NOT NULL, event_id TEXT NOT NULL, event_revision INTEGER NOT NULL,
 part_index INTEGER, utf8_start INTEGER, utf8_end INTEGER
);
CREATE TABLE correction_resulting (
 correction_id TEXT NOT NULL, belief_id TEXT NOT NULL, revision INTEGER NOT NULL
);
-- One namespace (principal, request_id) for every write scheme; scheme names the digest form
-- (legacy_memory_v1, belief_v1, revise_v1), kind the receipt shape, receipt its JSON.
CREATE TABLE request_receipts (
 principal TEXT NOT NULL, request_id TEXT NOT NULL, digest TEXT NOT NULL,
 scheme TEXT NOT NULL, kind TEXT NOT NULL, receipt TEXT NOT NULL,
 PRIMARY KEY(principal, request_id)
);
-- Belief index documents (RFC-014 section 9, R4): the target revision and its transitive roots.
CREATE TABLE index_document_memory (
 doc_rowid INTEGER NOT NULL, belief_id TEXT NOT NULL, revision INTEGER NOT NULL
);
CREATE TABLE index_document_roots (
 doc_rowid INTEGER NOT NULL, ord INTEGER NOT NULL, event_id TEXT NOT NULL, event_revision INTEGER NOT NULL,
 part_index INTEGER, utf8_start INTEGER, utf8_end INTEGER
);
CREATE INDEX belief_evidence_event ON belief_evidence(event_id);
CREATE INDEX belief_premises_target ON belief_premises(premise_id, premise_revision);
CREATE INDEX belief_supersedes_target ON belief_supersedes(target_id, target_revision);
CREATE INDEX beliefs_space ON beliefs(space_id);
CREATE INDEX correction_targets_belief ON correction_targets(belief_id);
CREATE INDEX correction_guard_event ON correction_guard(event_id);
CREATE INDEX correction_resulting_belief ON correction_resulting(belief_id);
CREATE INDEX corrections_space ON corrections(space_id);
CREATE INDEX index_document_memory_doc ON index_document_memory(doc_rowid);
CREATE INDEX index_document_memory_belief ON index_document_memory(belief_id, revision);
CREATE INDEX index_document_roots_doc ON index_document_roots(doc_rowid);
CREATE INDEX index_document_roots_event ON index_document_roots(event_id);
INSERT INTO watermarks(name,value) VALUES('memory',0);
ALTER TABLE generations ADD COLUMN memory_wm INTEGER NOT NULL DEFAULT 0;
PRAGMA user_version = 5;
