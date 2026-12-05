-- Restore the flat context catalog used by pre-035 fixtures.
DROP TABLE item_move_receipts;
DROP TABLE item_placements;
DROP TABLE area_changes;
DROP TABLE area_edges;
CREATE TABLE flat_names (
 space_id TEXT NOT NULL, normalized TEXT NOT NULL, label TEXT NOT NULL, context_id TEXT NOT NULL,
 PRIMARY KEY(space_id,normalized), FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id)
);
INSERT INTO flat_names SELECT space_id,normalized,label,context_id FROM owner_context_names;
DROP TABLE owner_context_names;
ALTER TABLE flat_names RENAME TO owner_context_names;
CREATE INDEX owner_context_aliases ON owner_context_names(space_id,context_id,normalized);
CREATE TRIGGER card_context_name_add AFTER INSERT ON owner_context_names BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id;
END;
CREATE TRIGGER card_context_name_remove AFTER DELETE ON owner_context_names BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=OLD.space_id;
END;
PRAGMA user_version=34;
