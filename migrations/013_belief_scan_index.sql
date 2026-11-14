-- ScanBeliefs paginates by ID within a space; the range and order need both keys.
DROP INDEX beliefs_space;
CREATE INDEX beliefs_space ON beliefs(space_id, id);
PRAGMA user_version = 13;
