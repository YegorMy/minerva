-- M0b evidence index: watermarks, content-addressed profiles, per-space generations,
-- documents with exact source spans.
CREATE TABLE watermarks (name TEXT PRIMARY KEY, value INTEGER NOT NULL);
INSERT INTO watermarks(name,value) VALUES('corpus',0),('control',0);
CREATE TABLE projection_profiles (id TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE embedding_profiles (id TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE generations (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, kind TEXT NOT NULL, state TEXT NOT NULL,
 projection_profile_id TEXT NOT NULL, embedding_profile_id TEXT NOT NULL DEFAULT '',
 corpus_wm INTEGER NOT NULL, control_wm INTEGER NOT NULL,
 documents INTEGER, vectors INTEGER, fail_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL, ready_at TEXT
);
CREATE TABLE active_generations (
 space_id TEXT NOT NULL, kind TEXT NOT NULL, generation_id TEXT NOT NULL,
 PRIMARY KEY(space_id, kind)
);
CREATE TABLE index_documents (
 rowid INTEGER PRIMARY KEY, id TEXT NOT NULL, generation_id TEXT NOT NULL,
 projection_profile_id TEXT NOT NULL, lexical_text TEXT NOT NULL,
 lexical_sha256 TEXT NOT NULL, source_sha256 TEXT NOT NULL,
 UNIQUE(generation_id, id)
);
CREATE TABLE index_document_spans (
 doc_rowid INTEGER NOT NULL, event_id TEXT NOT NULL, revision INTEGER NOT NULL,
 part_index INTEGER NOT NULL, utf8_start INTEGER NOT NULL, utf8_end INTEGER NOT NULL
);
CREATE INDEX index_document_spans_event ON index_document_spans(event_id);
CREATE INDEX index_document_spans_doc ON index_document_spans(doc_rowid);
-- Lexical text is indexed per generation in fts_g_<id> (FTS5, rowid = index_documents.rowid),
-- created by BeginGeneration, so BM25 statistics never depend on other generations.
PRAGMA user_version = 4;
