DROP TABLE card_alias_keys;
DROP TABLE card_evidence;
DROP TABLE card_revisions;
DROP TABLE memory_cards;
DROP TABLE IF EXISTS project_note_revisions;
DROP TABLE IF EXISTS project_notes;
DROP TABLE IF EXISTS task_links;
DROP TABLE IF EXISTS task_tags;
DROP TABLE IF EXISTS context_notes;
DROP TABLE IF EXISTS owner_context_marks;
DROP TABLE IF EXISTS owner_context_names;
DROP TABLE IF EXISTS owner_contexts;
DROP TABLE IF EXISTS heap_term_vocab;
DROP TABLE IF EXISTS heap_node_terms;
DROP VIEW IF EXISTS heap_active_members;
DROP VIEW IF EXISTS heap_current_members;
DROP TABLE IF EXISTS heap_active;
DROP TABLE IF EXISTS heap_members;
DROP TABLE IF EXISTS heap_nodes;
DROP TABLE IF EXISTS heap_generations;
-- Test-only conversion of a current store to the pre-019 index layout.
DROP INDEX index_documents_embedding_input;
ALTER TABLE index_documents DROP COLUMN embedding_input_sha256;
ALTER TABLE generations DROP COLUMN embedding_input_policy;
ALTER TABLE generations DROP COLUMN manifest_sha256;

-- Tables introduced after v18 that older test snapshots also omit.
DROP TABLE task_source_corrections;
DROP TABLE task_transitions;
DROP TABLE conversation_tags;
