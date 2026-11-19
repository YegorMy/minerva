-- A term is evidence-derived. Erasure deletes its supporting row atomically.
ALTER TABLE heap_generations ADD COLUMN label_version TEXT NOT NULL DEFAULT '';
CREATE TABLE heap_node_terms (
 generation TEXT NOT NULL,level INTEGER NOT NULL,node INTEGER NOT NULL,rank INTEGER NOT NULL,
 term TEXT NOT NULL,event_id TEXT NOT NULL,revision INTEGER NOT NULL,
 PRIMARY KEY(generation,level,node,rank),
 FOREIGN KEY(generation,level,node) REFERENCES heap_nodes(generation,level,node) ON DELETE CASCADE,
 FOREIGN KEY(event_id,revision) REFERENCES event_revisions(event_id,revision) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX heap_term_source ON heap_node_terms(event_id,revision);
CREATE VIRTUAL TABLE heap_term_vocab USING fts5vocab(event_fts,instance);
PRAGMA user_version = 22;
