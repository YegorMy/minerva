-- Test-only conversion of a current store to the pre-019 index layout.
DROP INDEX index_documents_embedding_input;
ALTER TABLE index_documents DROP COLUMN embedding_input_sha256;
ALTER TABLE generations DROP COLUMN embedding_input_policy;
ALTER TABLE generations DROP COLUMN manifest_sha256;
