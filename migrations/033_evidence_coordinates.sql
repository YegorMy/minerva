-- The physical slot survives changes of the public generation ID. Keep its
-- coordinates ordered without copying document text, hashes or vectors.
CREATE TABLE evidence_coordinates (
 slot TEXT NOT NULL, event_id TEXT NOT NULL, revision INTEGER NOT NULL,
 part_index INTEGER NOT NULL, utf8_start INTEGER NOT NULL, utf8_end INTEGER NOT NULL,
 doc_rowid INTEGER NOT NULL,
 PRIMARY KEY(slot,event_id,revision,part_index,utf8_start,utf8_end,doc_rowid)
) WITHOUT ROWID;

INSERT INTO evidence_coordinates
 SELECT d.generation_id,p.event_id,p.revision,p.part_index,p.utf8_start,p.utf8_end,p.doc_rowid
 FROM index_document_spans p CROSS JOIN index_documents d ON d.rowid=p.doc_rowid;

-- Generation cleanup and per-event replacement both remove spans before
-- removing their documents. The coordinate follows the same transaction.
CREATE TRIGGER evidence_coordinate_insert AFTER INSERT ON index_document_spans BEGIN
 INSERT INTO evidence_coordinates VALUES (
  (SELECT generation_id FROM index_documents WHERE rowid=NEW.doc_rowid),
  NEW.event_id,NEW.revision,NEW.part_index,NEW.utf8_start,NEW.utf8_end,NEW.doc_rowid);
END;
CREATE TRIGGER evidence_coordinate_delete BEFORE DELETE ON index_document_spans BEGIN
 DELETE FROM evidence_coordinates
 WHERE slot=(SELECT generation_id FROM index_documents WHERE rowid=OLD.doc_rowid)
 AND (event_id,revision,part_index,utf8_start,utf8_end,doc_rowid)=
 (OLD.event_id,OLD.revision,OLD.part_index,OLD.utf8_start,OLD.utf8_end,OLD.doc_rowid);
END;
PRAGMA user_version=33;
