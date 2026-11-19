-- Owner-defined contexts have independent identities within each private space.
CREATE TABLE owner_contexts (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL,
 merged_into TEXT REFERENCES owner_contexts(id), UNIQUE(space_id,id)
);
CREATE INDEX owner_context_catalog ON owner_contexts(space_id,merged_into,name,id);
CREATE TABLE owner_context_names (
 space_id TEXT NOT NULL, normalized TEXT NOT NULL, label TEXT NOT NULL, context_id TEXT NOT NULL,
 PRIMARY KEY(space_id,normalized), FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id)
);
CREATE INDEX owner_context_aliases ON owner_context_names(space_id,context_id,normalized);
PRAGMA user_version = 24;
