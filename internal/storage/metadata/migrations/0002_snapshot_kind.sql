-- Distinguish snapshots the user asked for from recovery snapshots that
-- restore creates automatically, so retention policies can treat them
-- differently.
ALTER TABLE snapshots ADD COLUMN kind TEXT NOT NULL DEFAULT 'user' CHECK (kind IN ('user', 'recovery'));
