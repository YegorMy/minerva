CREATE TABLE memory_cards (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, kind TEXT NOT NULL,
 creator TEXT NOT NULL, head INTEGER NOT NULL CHECK(head>0),
 merged_into TEXT REFERENCES memory_cards(id)
);
CREATE TABLE card_revisions (
 card_id TEXT NOT NULL REFERENCES memory_cards(id), revision INTEGER NOT NULL,
 author TEXT NOT NULL, request_id TEXT NOT NULL, digest TEXT NOT NULL,
 title TEXT NOT NULL, publication TEXT NOT NULL, body TEXT NOT NULL,
 decision TEXT, recorded_at TEXT NOT NULL,
 PRIMARY KEY(card_id,revision), UNIQUE(author,request_id)
);
-- Current published names only; drafts and redirected cards have no entries.
CREATE TABLE card_alias_keys (
 space_id TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL,
 card_id TEXT NOT NULL REFERENCES memory_cards(id),
 PRIMARY KEY(space_id,kind,name,card_id)
);
CREATE INDEX card_alias_keys_card ON card_alias_keys(card_id);
-- Revision bodies refer to these bindings by ID. Quotes resolve from source revisions.
CREATE TABLE card_evidence (
 id TEXT PRIMARY KEY, space_id TEXT NOT NULL, author TEXT NOT NULL,
 conversation_id TEXT NOT NULL, state TEXT NOT NULL, source TEXT NOT NULL,
 reason TEXT NOT NULL, quote_length INTEGER NOT NULL, quote_hash BLOB
);
CREATE INDEX card_pending_sources ON card_evidence(conversation_id) WHERE state='pending';

-- Derived projections shared by writers and the owner's WAL reader.
CREATE TABLE card_graph_versions(space TEXT PRIMARY KEY, version INTEGER NOT NULL);
CREATE TABLE card_term_work(
 space TEXT NOT NULL, term TEXT NOT NULL, cursor INTEGER NOT NULL, stop INTEGER NOT NULL,
 PRIMARY KEY(space,term));
CREATE INDEX card_term_pending ON card_term_work(space,cursor) WHERE cursor<stop;
CREATE TABLE card_mentions(
 event TEXT PRIMARY KEY, space TEXT NOT NULL, conversation TEXT NOT NULL, revision INTEGER NOT NULL,
 words TEXT NOT NULL, stamp INTEGER NOT NULL, day INTEGER NOT NULL, mass REAL NOT NULL);
CREATE INDEX card_mentions_group ON card_mentions(space,words,day);
CREATE TABLE card_mention_mass(space TEXT,words TEXT,day INTEGER,n INTEGER NOT NULL,mass REAL NOT NULL,
 PRIMARY KEY(space,words,day));
CREATE TRIGGER card_mention_add AFTER INSERT ON card_mentions BEGIN
 INSERT INTO card_mention_mass VALUES(NEW.space,NEW.words,NEW.day,1,NEW.mass)
 ON CONFLICT(space,words,day) DO UPDATE SET n=n+1,mass=mass+excluded.mass;
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space;
END;
CREATE TRIGGER card_mention_remove AFTER DELETE ON card_mentions BEGIN
 UPDATE card_mention_mass SET n=n-1,mass=mass-OLD.mass WHERE space=OLD.space AND words=OLD.words AND day=OLD.day;
 DELETE FROM card_mention_mass WHERE space=OLD.space AND words=OLD.words AND day=OLD.day AND n=0;
 UPDATE card_graph_versions SET version=version+1 WHERE space=OLD.space;
END;
CREATE TABLE card_journal_signals(
 event TEXT NOT NULL, space TEXT NOT NULL, conversation TEXT NOT NULL, turn TEXT NOT NULL,ordinal INTEGER NOT NULL,
 card TEXT NOT NULL, path TEXT NOT NULL, stamp INTEGER NOT NULL,
 PRIMARY KEY(event,card,path));
CREATE INDEX card_signal_turn ON card_journal_signals(space,conversation,turn,card,ordinal);
CREATE INDEX card_source_event_lookup ON card_evidence(space_id,json_extract(source,'$.ref.event_id'));
-- Retain the earliest surviving receipt per conversation and pair of raw
-- endpoints. Old endpoints are canonicalized together after a card merge.
CREATE INDEX card_signal_path ON card_journal_signals(space,conversation,path);
-- Raw IDs can differ if a later merge joins the shown and read cards.
-- Preserve the earliest receipt per raw pair so that merge needs no journal
-- rescan. loadUses admits only pairs with equal canonical targets.
CREATE VIEW card_use_pairs AS
 SELECT s.space,s.conversation,s.turn,s.path,r.card,s.event AS shown,r.event AS opened,r.stamp,r.ordinal
 FROM card_journal_signals s JOIN card_journal_signals r
 ON r.space=s.space AND r.conversation=s.conversation AND r.turn=s.turn AND r.ordinal>s.ordinal
 WHERE s.path<>'' AND r.path='';
CREATE TABLE card_use_first(
 space TEXT,conversation TEXT,path TEXT,card TEXT,shown TEXT NOT NULL,opened TEXT NOT NULL,stamp INTEGER NOT NULL,ordinal INTEGER NOT NULL,
 PRIMARY KEY(space,conversation,path,card));
CREATE INDEX card_use_shown ON card_use_first(shown);
CREATE INDEX card_use_opened ON card_use_first(opened);
CREATE TRIGGER card_journal_add AFTER INSERT ON card_journal_signals BEGIN
 INSERT INTO card_use_first
 SELECT space,conversation,path,card,shown,opened,stamp,ordinal FROM card_use_pairs
 WHERE space=NEW.space AND conversation=NEW.conversation AND turn=NEW.turn
 AND (shown=NEW.event OR opened=NEW.event)
 ON CONFLICT(space,conversation,path,card) DO UPDATE SET
 shown=excluded.shown,opened=excluded.opened,stamp=excluded.stamp,ordinal=excluded.ordinal
 WHERE (excluded.ordinal,excluded.opened,excluded.shown)<(ordinal,opened,shown);
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space;
END;
CREATE TRIGGER card_journal_remove AFTER DELETE ON card_journal_signals BEGIN
 DELETE FROM card_use_first WHERE shown=OLD.event OR opened=OLD.event;
 UPDATE card_graph_versions SET version=version+1 WHERE space=OLD.space;
END;
CREATE TRIGGER card_use_fallback AFTER DELETE ON card_use_first BEGIN
 INSERT INTO card_use_first
 SELECT space,conversation,path,card,shown,opened,stamp,ordinal FROM card_use_pairs
 WHERE space=OLD.space AND conversation=OLD.conversation AND path=OLD.path AND card=OLD.card
 ORDER BY ordinal,opened,shown LIMIT 1;
END;
CREATE TRIGGER card_head_changed AFTER INSERT ON card_revisions BEGIN
 INSERT INTO card_graph_versions SELECT space_id,1 FROM memory_cards WHERE id=NEW.card_id
 ON CONFLICT(space) DO UPDATE SET version=version+1;
END;
CREATE TRIGGER card_basis_verified AFTER UPDATE ON card_evidence BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id;
END;
CREATE TRIGGER card_context_name_add AFTER INSERT ON owner_context_names BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id;
END;
CREATE TRIGGER card_context_name_remove AFTER DELETE ON owner_context_names BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=OLD.space_id;
END;
CREATE TRIGGER card_context_edit AFTER UPDATE ON owner_contexts BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id;
END;
CREATE TRIGGER card_context_mark_changed AFTER INSERT ON owner_context_marks BEGIN
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id;
END;
CREATE INDEX card_mark_anchor ON owner_context_marks(space_id,event_id);
CREATE TRIGGER card_change_insert AFTER INSERT ON evidence_changes BEGIN
 DELETE FROM card_mentions WHERE event=NEW.event_id;
 DELETE FROM card_journal_signals WHERE event=NEW.event_id;
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id AND (EXISTS
 (SELECT 1 FROM card_evidence WHERE space_id=NEW.space_id AND json_extract(source,'$.ref.event_id')=NEW.event_id) OR EXISTS
 (SELECT 1 FROM owner_context_marks WHERE space_id=NEW.space_id AND event_id=NEW.event_id));
END;
CREATE TRIGGER card_change_update AFTER UPDATE ON evidence_changes BEGIN
 DELETE FROM card_mentions WHERE event=NEW.event_id;
 DELETE FROM card_journal_signals WHERE event=NEW.event_id;
 UPDATE card_graph_versions SET version=version+1 WHERE space=NEW.space_id AND (EXISTS
 (SELECT 1 FROM card_evidence WHERE space_id=NEW.space_id AND json_extract(source,'$.ref.event_id')=NEW.event_id) OR EXISTS
 (SELECT 1 FROM owner_context_marks WHERE space_id=NEW.space_id AND event_id=NEW.event_id));
END;
CREATE INDEX card_mentions_conv ON card_mentions(space,conversation);
CREATE INDEX card_mentions_day ON card_mentions(space,day);

PRAGMA user_version=31;
