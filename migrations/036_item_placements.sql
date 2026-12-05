-- Current homes remain in context_notes and project_notes. Old homes have no invented history.
CREATE TABLE item_placements (
 space_id TEXT NOT NULL, kind TEXT NOT NULL, item_id TEXT NOT NULL, version INTEGER NOT NULL CHECK(version>0),
 action TEXT NOT NULL CHECK(action IN ('created','moved')),
 from_area_id TEXT, to_area_id TEXT NOT NULL, actor TEXT NOT NULL, basis TEXT NOT NULL,
 recorded_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(space_id,kind,item_id,version),
 FOREIGN KEY(space_id,from_area_id) REFERENCES owner_contexts(space_id,id),
 FOREIGN KEY(space_id,to_area_id) REFERENCES owner_contexts(space_id,id)
) WITHOUT ROWID;
-- Also remember explicit same-home requests; they do not create a placement.
CREATE TABLE item_move_receipts (
 space_id TEXT NOT NULL, actor TEXT NOT NULL, request_id TEXT NOT NULL,
 digest TEXT NOT NULL, response TEXT NOT NULL, PRIMARY KEY(space_id,actor,request_id)
) WITHOUT ROWID;
PRAGMA user_version=36;
