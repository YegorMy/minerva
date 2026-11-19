-- Keep bounded navigation independent of subtree size, including generation 021 trees.
-- This numeric position is local to the frozen snapshot. A cursor may advance
-- past a hidden member without disclosing its source ID.
ALTER TABLE heap_members ADD COLUMN position INTEGER;
UPDATE heap_members SET position=(SELECT rowid FROM events WHERE id=heap_members.event_id);
DROP INDEX heap_leaves;
CREATE INDEX heap_member_page ON heap_members(generation,level,leaf,position);
ALTER TABLE heap_nodes ADD COLUMN member_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE heap_generations ADD COLUMN unassigned_count INTEGER NOT NULL DEFAULT 0;
CREATE INDEX heap_nonempty_children ON heap_nodes(generation,parent_level,parent,node) WHERE member_count>0;
CREATE TRIGGER heap_sizes_staged AFTER UPDATE OF state ON heap_generations
 WHEN NEW.state='staged' OR (OLD.state='published' AND NEW.state='published')
 BEGIN
  UPDATE heap_generations SET unassigned_count=(SELECT count(*) FROM heap_members WHERE generation=NEW.id AND leaf IS NULL) WHERE id=NEW.id;
  UPDATE heap_nodes SET member_count=(SELECT count(*) FROM heap_members m WHERE m.generation=NEW.id AND m.level=1 AND m.leaf=heap_nodes.node)
   WHERE generation=NEW.id AND level=1;
  UPDATE heap_nodes SET member_count=(SELECT coalesce(sum(c.member_count),0) FROM heap_nodes c WHERE c.generation=NEW.id AND c.parent_level=2 AND c.parent=heap_nodes.node)
   WHERE generation=NEW.id AND level=2;
  UPDATE heap_nodes SET member_count=(SELECT coalesce(sum(c.member_count),0) FROM heap_nodes c WHERE c.generation=NEW.id AND c.parent_level=3 AND c.parent=heap_nodes.node)
   WHERE generation=NEW.id AND level=3;
  UPDATE heap_nodes SET member_count=(SELECT coalesce(sum(c.member_count),0) FROM heap_nodes c WHERE c.generation=NEW.id AND c.parent_level=4 AND c.parent=heap_nodes.node)
   WHERE generation=NEW.id AND level=4;
 END;
UPDATE heap_generations SET state=state WHERE state IN ('staged','published');
PRAGMA user_version = 23;
