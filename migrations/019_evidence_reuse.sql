-- Older generations have no verified manifest or adapter input limits.
ALTER TABLE generations ADD COLUMN manifest_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE generations ADD COLUMN embedding_input_policy TEXT NOT NULL DEFAULT '';
ALTER TABLE index_documents ADD COLUMN embedding_input_sha256 TEXT;
CREATE INDEX index_documents_embedding_input ON index_documents(generation_id, embedding_input_sha256)
 WHERE embedding_input_sha256 IS NOT NULL;
PRAGMA user_version = 19;
