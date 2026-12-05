-- A name belongs to an area. Adjacent areas share a namespace under each parent.
CREATE TABLE area_names_new (
 space_id TEXT NOT NULL, normalized TEXT NOT NULL, label TEXT NOT NULL, context_id TEXT NOT NULL,
 PRIMARY KEY(space_id, context_id, normalized),
 FOREIGN KEY(space_id,context_id) REFERENCES owner_contexts(space_id,id)
);
INSERT INTO area_names_new SELECT space_id,normalized,label,context_id FROM owner_context_names;
DROP TABLE owner_context_names;
ALTER TABLE area_names_new RENAME TO owner_context_names;
CREATE INDEX owner_context_lookup ON owner_context_names(space_id, normalized, context_id);
CREATE TRIGGER card_context_name_add AFTER INSERT ON owner_context_names BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id;
END;
CREATE TRIGGER card_context_name_remove AFTER DELETE ON owner_context_names BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=OLD.space_id;
END;
CREATE TABLE area_edges (
 space_id TEXT NOT NULL, parent_id TEXT NOT NULL, child_id TEXT NOT NULL CHECK(child_id<>parent_id),
 PRIMARY KEY(space_id,parent_id,child_id),
 FOREIGN KEY(space_id,parent_id) REFERENCES owner_contexts(space_id,id),
 FOREIGN KEY(space_id,child_id) REFERENCES owner_contexts(space_id,id)
);
CREATE INDEX area_parents ON area_edges(space_id,child_id,parent_id);
CREATE TABLE area_changes (
 id INTEGER PRIMARY KEY, space_id TEXT NOT NULL, author TEXT NOT NULL, request_id TEXT,
 digest TEXT NOT NULL, action TEXT NOT NULL, area_id TEXT NOT NULL, arguments TEXT NOT NULL,
 source TEXT NOT NULL, response TEXT NOT NULL, recorded_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 UNIQUE(space_id,author,request_id),
 FOREIGN KEY(space_id,area_id) REFERENCES owner_contexts(space_id,id)
);
PRAGMA user_version=35;
