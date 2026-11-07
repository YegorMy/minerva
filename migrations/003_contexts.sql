-- Minimal contexts (store root, one per imported conversation) and the
-- provider-selected active leaf of a branching conversation.
CREATE TABLE contexts (
 id TEXT PRIMARY KEY, kind TEXT NOT NULL, label TEXT NOT NULL,
 external_provider TEXT NOT NULL DEFAULT '', external_key TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 UNIQUE(kind, external_provider, external_key)
);
ALTER TABLE conversations ADD COLUMN active_leaf_event_id TEXT NOT NULL DEFAULT '';
PRAGMA user_version = 3;
