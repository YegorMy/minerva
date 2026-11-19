-- The vector generation is provenance. Its physical slot can be recycled while
-- Leiden works on the frozen input.
CREATE TABLE heap_generations (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, input_vector TEXT NOT NULL,
 projection TEXT NOT NULL, embedding TEXT NOT NULL, algorithm TEXT NOT NULL,
 corpus_wm INTEGER NOT NULL, control_wm INTEGER NOT NULL, expected_active TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('draft','writing','staged','published','obsolete')),
 UNIQUE(space_id,id)
);
CREATE TABLE heap_active (
 space_id TEXT PRIMARY KEY, generation TEXT NOT NULL,
 FOREIGN KEY(space_id,generation) REFERENCES heap_generations(space_id,id)
);
CREATE TABLE heap_nodes (
 generation TEXT NOT NULL REFERENCES heap_generations(id) ON DELETE CASCADE,
 level INTEGER NOT NULL CHECK(level BETWEEN 1 AND 4), node INTEGER NOT NULL CHECK(node>=0),
 parent_level INTEGER, parent INTEGER,
 CHECK((level=4 AND parent_level IS NULL AND parent IS NULL) OR
       (level<4 AND parent_level IS NOT NULL AND parent_level=level+1 AND parent IS NOT NULL)),
 PRIMARY KEY(generation,level,node),
 FOREIGN KEY(generation,parent_level,parent) REFERENCES heap_nodes(generation,level,node)
) WITHOUT ROWID;
CREATE TABLE heap_members (
 generation TEXT NOT NULL REFERENCES heap_generations(id) ON DELETE CASCADE,
 event_id TEXT NOT NULL, revision INTEGER NOT NULL, conversation_id TEXT NOT NULL, ordinal INTEGER NOT NULL,
 short_parent TEXT, level INTEGER NOT NULL DEFAULT 1 CHECK(level=1), leaf INTEGER, how TEXT NOT NULL DEFAULT 'unassigned',
 CHECK((how='unassigned' AND leaf IS NULL) OR (how IN ('vector','attached') AND leaf IS NOT NULL)),
 PRIMARY KEY(generation,event_id),
 FOREIGN KEY(generation,level,leaf) REFERENCES heap_nodes(generation,level,node)
) WITHOUT ROWID;
CREATE INDEX heap_children ON heap_nodes(generation,parent_level,parent);
CREATE INDEX heap_leaves ON heap_members(generation,level,leaf) WHERE leaf IS NOT NULL;
CREATE INDEX heap_previous ON heap_members(generation,conversation_id,ordinal,event_id) WHERE how='vector';
CREATE VIEW heap_current_members AS
 SELECT m.* FROM heap_members m JOIN heap_generations g ON g.id=m.generation
 JOIN events e ON e.id=m.event_id AND e.current_revision=m.revision AND e.deleted=0
 JOIN conversations c ON c.id=e.conversation_id AND c.id=m.conversation_id AND c.space_id=g.space_id AND c.deleted=0
 WHERE NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
 AND NOT EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='conversation' AND t.id=c.id);
CREATE VIEW heap_active_members AS
 SELECT m.generation,m.event_id,m.revision,m.conversation_id,m.ordinal,m.level,m.leaf,m.how
 FROM heap_active a JOIN heap_current_members m ON m.generation=a.generation;
PRAGMA user_version = 21;
