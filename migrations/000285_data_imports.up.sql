-- Files with master data. One that somebody sent waits here while they look at what it would change, and goes once they
-- have taken it over or thrown it away. What stays is who took over which file, and how many records it made or changed.
SET lock_timeout='5s';

CREATE TABLE data_imports (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id   BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL CHECK (kind<>'' AND LENGTH(kind)<=40),         -- the keys in internal/masterdata/imports
    file_name    TEXT NOT NULL CHECK (file_name<>'' AND LENGTH(file_name)<=200),
    content      BYTEA,
    uploaded_by  BIGINT NOT NULL REFERENCES users(id),
    uploaded_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    taken_at     TIMESTAMPTZ,
    rows_new     INTEGER CHECK (rows_new>=0),
    rows_changed INTEGER CHECK (rows_changed>=0),
    rows_same    INTEGER CHECK (rows_same>=0),
    CONSTRAINT data_imports_waits_or_is_done CHECK (
        (taken_at IS NULL AND content IS NOT NULL AND rows_new IS NULL AND rows_changed IS NULL AND rows_same IS NULL) OR
        (taken_at IS NOT NULL AND content IS NULL AND rows_new IS NOT NULL AND rows_changed IS NOT NULL AND rows_same IS NOT NULL))
);
CREATE INDEX data_imports_done ON data_imports(company_id, taken_at DESC) WHERE taken_at IS NOT NULL;
CREATE INDEX data_imports_waiting ON data_imports(company_id, uploaded_at) WHERE taken_at IS NULL;

-- The right has been in the lists of the program for a long time, and opened nothing. Installations from before have it
-- with nobody.
INSERT INTO permissions(name,description) VALUES('master.import','Import master data from files') ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions(role_id,permission_id)
SELECT r.id,p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin','administrator') AND p.name='master.import'
ON CONFLICT DO NOTHING;
