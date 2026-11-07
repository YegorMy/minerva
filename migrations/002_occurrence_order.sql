-- Ordering belongs to an occurrence of evidence, not its logical identity.
ALTER TABLE occurrences ADD COLUMN ordinal INTEGER NOT NULL DEFAULT 0;
PRAGMA user_version = 2;
