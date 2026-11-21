CREATE TABLE task_links (
 space_id TEXT NOT NULL, left_id TEXT NOT NULL REFERENCES beliefs(id), right_id TEXT NOT NULL REFERENCES beliefs(id),
 CHECK(left_id < right_id), PRIMARY KEY(space_id,left_id,right_id)
);
CREATE INDEX task_links_right ON task_links(space_id,right_id,left_id);
PRAGMA user_version = 28;
