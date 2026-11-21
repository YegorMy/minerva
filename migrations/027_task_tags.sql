CREATE TABLE task_tags (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, context_id TEXT NOT NULL,
 name TEXT NOT NULL, normalized TEXT NOT NULL, description TEXT NOT NULL,
 FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id),
 UNIQUE(space_id,context_id,normalized)
);
PRAGMA user_version = 27;
