-- Which area of the owner's memory an Aluna journal row was said in. No text is kept.
-- journal_area_marks holds the few facts of a live revision that the area follows:
--   op: in (owner input), out (Aluna answer), agent (supplemental chat's input), begin (a turn the
--       harness began), end (turn end), pick (a choice of area; by says who).
--   area_id: NULL when unknown, '' when the choice was "none", else the area. An old name is
--       resolved once, when its revision is first read, and the ID kept; a name is not kept.
-- journal_area_segments is derived from the marks in the order of session_event_order:
-- conversation, first and last ordinal inclusive, area. A row with no known area is no segment.
CREATE TABLE journal_area_marks (
 event_id TEXT NOT NULL, revision INTEGER NOT NULL, conversation_id TEXT NOT NULL,
 op TEXT NOT NULL, turn_id TEXT NOT NULL, by TEXT NOT NULL, area_id TEXT,
 PRIMARY KEY(event_id,revision),
 FOREIGN KEY(event_id,revision) REFERENCES event_revisions(event_id,revision) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX journal_area_mark_conversation ON journal_area_marks(conversation_id,event_id);
CREATE TABLE journal_area_segments (
 conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
 first_ordinal INTEGER NOT NULL, last_ordinal INTEGER NOT NULL, area_id TEXT NOT NULL,
 PRIMARY KEY(conversation_id,first_ordinal)
) WITHOUT ROWID;
CREATE INDEX journal_area_segment_area ON journal_area_segments(area_id,conversation_id,first_ordinal,last_ordinal);
-- journal_area_state is where the fold of a conversation can go on from: the last mark after which no
-- turn is open. Segments up to it are final; a later import folds only the marks after it.
--   cur_area, later_*: the area in force and the owner's choice that waits for the next input;
--   seed_*: the last segment up to it, which the next row may join (seed_area '' after a break).
CREATE TABLE journal_area_state (
 conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
 ordinal INTEGER NOT NULL, cur_area TEXT, later_set INTEGER NOT NULL, later_area TEXT,
 seed_first INTEGER NOT NULL, seed_last INTEGER NOT NULL, seed_area TEXT NOT NULL
) WITHOUT ROWID;
PRAGMA user_version=39;
