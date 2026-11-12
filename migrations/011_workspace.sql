-- Session working directory of agent transcripts: JSON model.Workspace per conversation.
-- IF NOT EXISTS keeps migrations re-runnable.
CREATE TABLE IF NOT EXISTS conversation_workspace (
 conversation_id TEXT PRIMARY KEY, workspace TEXT NOT NULL
);
PRAGMA user_version = 11;
