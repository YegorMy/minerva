CREATE TABLE space_tags (
 id TEXT PRIMARY KEY DEFAULT ('stag_' || lower(hex(randomblob(16)))),
 space_id TEXT NOT NULL, normalized TEXT NOT NULL, name TEXT NOT NULL,
 UNIQUE(space_id,normalized)
);
INSERT INTO space_tags(space_id,normalized,name)
 SELECT space_id,normalized,min(name) FROM task_tags GROUP BY space_id,normalized;
CREATE TRIGGER task_tag_dictionary_insert AFTER INSERT ON task_tags BEGIN
 INSERT INTO space_tags(space_id,normalized,name) VALUES(NEW.space_id,NEW.normalized,NEW.name)
 ON CONFLICT(space_id,normalized) DO NOTHING;
END;
CREATE TRIGGER task_tag_dictionary_rename AFTER UPDATE OF normalized,name ON task_tags BEGIN
 INSERT INTO space_tags(space_id,normalized,name) VALUES(NEW.space_id,NEW.normalized,NEW.name)
 ON CONFLICT(space_id,normalized) DO NOTHING;
END;

ALTER TABLE task_tags ADD COLUMN merged_into TEXT REFERENCES task_tags(id);
-- Local tag IDs remain valid for task history and conversation bindings.
CREATE TABLE current_task_tags (
 item_id TEXT NOT NULL REFERENCES beliefs(id), local_id TEXT NOT NULL REFERENCES task_tags(id),
 PRIMARY KEY(item_id,local_id)
) WITHOUT ROWID;
CREATE INDEX current_task_tag_items ON current_task_tags(local_id,item_id);
INSERT INTO current_task_tags
 SELECT b.id,t.id FROM beliefs b JOIN belief_revisions r ON r.belief_id=b.id AND r.revision=b.current_revision
 JOIN json_each(r.body,'$.note.tag_ids') j JOIN task_tags t ON t.space_id=b.space_id AND t.id=j.value
 WHERE r.record_kind IN ('commitment','plan');

CREATE TABLE object_tags (
 tag_id TEXT NOT NULL REFERENCES space_tags(id), kind TEXT NOT NULL, item_id TEXT NOT NULL,
 PRIMARY KEY(tag_id,kind,item_id)
) WITHOUT ROWID;
CREATE INDEX object_tag_list ON object_tags(kind,item_id,tag_id);
CREATE VIEW space_tag_members AS
 SELECT t.space_id,t.id AS tag_id,m.kind,m.item_id,'' AS binding_area,'' AS local_id FROM object_tags m JOIN space_tags t ON t.id=m.tag_id
 UNION ALL SELECT l.space_id,t.id,'task',m.item_id,l.context_id,l.id FROM current_task_tags m JOIN task_tags l ON l.id=m.local_id
 JOIN space_tags t ON t.space_id=l.space_id AND t.normalized=l.normalized
 UNION ALL SELECT l.space_id,t.id,'conversation',m.conversation_id,l.context_id,l.id FROM conversation_tags m JOIN task_tags l ON l.id=m.tag_id
 JOIN space_tags t ON t.space_id=l.space_id AND t.normalized=l.normalized;
CREATE TABLE tag_changes (
 id INTEGER PRIMARY KEY, tag_id TEXT NOT NULL REFERENCES space_tags(id), kind TEXT NOT NULL,item_id TEXT NOT NULL,
 binding_area TEXT, op TEXT NOT NULL, actor TEXT, basis TEXT, recorded_at TEXT DEFAULT CURRENT_TIMESTAMP
);
INSERT INTO tag_changes(tag_id,kind,item_id,binding_area,op,recorded_at)
 SELECT tag_id,kind,item_id,nullif(binding_area,''),'tag',NULL FROM space_tag_members;
CREATE TABLE tag_requests (
 space_id TEXT NOT NULL, actor TEXT NOT NULL, request_id TEXT NOT NULL, digest TEXT NOT NULL, receipt TEXT NOT NULL,
 PRIMARY KEY(space_id,actor,request_id)
) WITHOUT ROWID;
PRAGMA user_version=37;
