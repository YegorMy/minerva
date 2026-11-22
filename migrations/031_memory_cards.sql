CREATE TABLE memory_cards (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, kind TEXT NOT NULL,
 creator TEXT NOT NULL, head INTEGER NOT NULL CHECK(head>0),
 merged_into TEXT REFERENCES memory_cards(id)
);
CREATE TABLE card_revisions (
 card_id TEXT NOT NULL REFERENCES memory_cards(id), revision INTEGER NOT NULL,
 author TEXT NOT NULL, request_id TEXT NOT NULL, digest TEXT NOT NULL,
 title TEXT NOT NULL, publication TEXT NOT NULL, body TEXT NOT NULL,
 decision TEXT, recorded_at TEXT NOT NULL,
 PRIMARY KEY(card_id,revision), UNIQUE(author,request_id)
);
-- Current published names only; drafts and redirected cards have no entries.
CREATE TABLE card_alias_keys (
 space_id TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL,
 card_id TEXT NOT NULL REFERENCES memory_cards(id),
 PRIMARY KEY(space_id,kind,name,card_id)
);
CREATE INDEX card_alias_keys_card ON card_alias_keys(card_id);
-- Revision bodies refer to these bindings by ID. Quotes resolve from source revisions.
CREATE TABLE card_evidence (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, author TEXT NOT NULL,
 conversation_id TEXT NOT NULL, state TEXT NOT NULL, source TEXT NOT NULL,
 reason TEXT NOT NULL, quote_length INTEGER NOT NULL, quote_hash BLOB
);
CREATE INDEX card_pending_sources ON card_evidence(conversation_id) WHERE state='pending';
PRAGMA user_version=31;
