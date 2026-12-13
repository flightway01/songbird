-- A key may be locked to its default repo: requests naming another repo in
-- the x-songbird-repo header are refused. 0 = not locked, 1 = locked.
ALTER TABLE api_keys ADD COLUMN repo_locked INTEGER NOT NULL DEFAULT 0;
