-- Decisions without which production does not go on. A company says for which events, and by whom; without a policy that
-- is in force nothing changes.
--
-- Locks: ACCESS EXCLUSIVE on mrp_boms and mrp_work_orders while the unique index of each is built, which takes seconds for
-- a million rows. (id, company_id) is unique already, as id is.
ALTER TABLE mrp_boms ADD CONSTRAINT mrp_boms_id_company_key UNIQUE (id, company_id);
ALTER TABLE mrp_work_orders ADD CONSTRAINT mrp_work_orders_id_company_key UNIQUE (id, company_id);

CREATE TABLE mrp_decision_policies (
    id             BIGSERIAL PRIMARY KEY,
    company_id     BIGINT NOT NULL REFERENCES companies(id),
    event          TEXT NOT NULL CHECK (event IN ('BOM_APPROVE', 'ORDER_RELEASE', 'ORDER_RECEIVE', 'ORDER_CLOSE')),
    name           TEXT NOT NULL CHECK (BTRIM(name) <> ''),
    active         BOOLEAN NOT NULL DEFAULT FALSE,
    -- One after the other: [{"name": "", "roles": [""], "evidence": "NONE, REFERENCE, FILE or ANY"}]
    steps          JSONB NOT NULL CHECK (JSONB_TYPEOF(steps) = 'array' AND JSONB_ARRAY_LENGTH(steps) BETWEEN 1 AND 5),
    -- 0 hours: a step waits for as long as it takes. After them it goes on waiting, or its decision has lapsed, or people
    -- with one of the other roles may take it as well. Nothing is approved because nobody answered.
    timeout_hours  INT NOT NULL DEFAULT 0 CHECK (timeout_hours BETWEEN 0 AND 8760),
    on_timeout     TEXT NOT NULL DEFAULT 'WAIT' CHECK (on_timeout IN ('WAIT', 'LAPSE', 'OTHERS')),
    other_roles    TEXT[] NOT NULL DEFAULT '{}',
    retention_days INT NOT NULL DEFAULT 0 CHECK (retention_days BETWEEN 0 AND 36500), -- 0: for ever
    updated_by     BIGINT NOT NULL REFERENCES users(id),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (company_id, event),
    CHECK (on_timeout <> 'OTHERS' OR CARDINALITY(other_roles) > 0)
);

CREATE TABLE mrp_decisions (
    id            BIGSERIAL PRIMARY KEY,
    company_id    BIGINT NOT NULL REFERENCES companies(id),
    event         TEXT NOT NULL,
    bom_id        BIGINT,
    work_order_id BIGINT,
    record_hash   TEXT NOT NULL, -- of the record as it was when somebody asked, for a draft with what its release would give it
    recipe        TEXT NOT NULL DEFAULT '', -- the versions of the recipe and the steps that this would be
    steps         TEXT NOT NULL DEFAULT '',
    -- The policy as it was then, by which the decision is taken. It has steps: without one nobody would have to approve.
    rule          JSONB NOT NULL CHECK (CASE WHEN JSONB_TYPEOF(rule -> 'steps') = 'array' THEN JSONB_ARRAY_LENGTH(rule -> 'steps') BETWEEN 1 AND 5 ELSE FALSE END),
    step          INT NOT NULL DEFAULT 1 CHECK (step BETWEEN 1 AND 5), -- that is waiting, or was the last
    step_since    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    status        TEXT NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN', 'APPROVED', 'REFUSED', 'LAPSED', 'WITHDRAWN')),
    note          TEXT NOT NULL DEFAULT '',
    asked_by      BIGINT NOT NULL REFERENCES users(id),
    asked_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    closed_at     TIMESTAMPTZ,
    UNIQUE (id, company_id),
    FOREIGN KEY (bom_id, company_id) REFERENCES mrp_boms(id, company_id),
    FOREIGN KEY (work_order_id, company_id) REFERENCES mrp_work_orders(id, company_id),
    CHECK (CASE event WHEN 'BOM_APPROVE' THEN bom_id IS NOT NULL AND work_order_id IS NULL WHEN 'ORDER_RELEASE' THEN bom_id IS NULL AND work_order_id IS NOT NULL
        WHEN 'ORDER_RECEIVE' THEN bom_id IS NULL AND work_order_id IS NOT NULL WHEN 'ORDER_CLOSE' THEN bom_id IS NULL AND work_order_id IS NOT NULL ELSE FALSE END),
    CHECK ((status = 'OPEN') = (closed_at IS NULL))
);
CREATE UNIQUE INDEX mrp_decisions_open ON mrp_decisions (company_id, event, COALESCE(bom_id, work_order_id)) WHERE status = 'OPEN';
CREATE INDEX mrp_decisions_record ON mrp_decisions (company_id, event, COALESCE(bom_id, work_order_id), id);

-- Who decided a step. One person decides one step.
CREATE TABLE mrp_decision_votes (
    decision_id  BIGINT NOT NULL,
    company_id   BIGINT NOT NULL,
    step         INT NOT NULL,
    approved     BOOLEAN NOT NULL,
    reason       TEXT NOT NULL,
    decided_by   BIGINT NOT NULL REFERENCES users(id),
    decided_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    signature_id BIGINT NOT NULL REFERENCES mrp_electronic_signatures(id),
    PRIMARY KEY (decision_id, step),
    UNIQUE (decision_id, decided_by),
    FOREIGN KEY (decision_id, company_id) REFERENCES mrp_decisions(id, company_id) ON DELETE CASCADE
);

CREATE TABLE mrp_decision_evidence (
    id           BIGSERIAL PRIMARY KEY,
    decision_id  BIGINT NOT NULL,
    company_id   BIGINT NOT NULL,
    step         INT NOT NULL,
    reference    TEXT NOT NULL DEFAULT '',
    file_name    TEXT NOT NULL DEFAULT '',
    content_type TEXT NOT NULL DEFAULT '',
    content      BYTEA,
    sha256       TEXT NOT NULL DEFAULT '',
    added_by     BIGINT NOT NULL REFERENCES users(id),
    added_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (decision_id, company_id) REFERENCES mrp_decisions(id, company_id) ON DELETE CASCADE,
    CHECK ((content IS NULL) = (reference <> '')), -- either a reference or a file
    CHECK (OCTET_LENGTH(content) BETWEEN 1 AND 10485760)
);
CREATE INDEX mrp_decision_evidence_decision ON mrp_decision_evidence (decision_id, step);

-- Whether a decision is older than the policy that is in force keeps it: counted from the day on which it was taken, or on
-- which its order ended or its recipe was approved, if that was later. A policy that keeps less from now on does not
-- shorten what was promised before, and what was promised for ever stays for ever. So does what still protects something.
CREATE FUNCTION mrp_decision_expired(d mrp_decisions) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT d.status <> 'OPEN' AND EXISTS (
        SELECT 1 FROM mrp_decision_policies p LEFT JOIN mrp_work_orders o ON o.id = d.work_order_id LEFT JOIN mrp_boms b ON b.id = d.bom_id
        WHERE p.company_id = d.company_id AND p.event = d.event AND p.active AND p.retention_days > 0 AND (d.rule ->> 'retention_days')::int > 0
            AND (d.status <> 'APPROVED' OR o.status IN ('CLOSED', 'CANCELLED') OR b.revision_status <> 'DRAFT')
            AND GREATEST(d.closed_at, CASE WHEN d.status = 'APPROVED' THEN COALESCE(o.updated_at, b.approved_at) END)
                < NOW() - MAKE_INTERVAL(days => GREATEST(p.retention_days, (d.rule ->> 'retention_days')::int)))
$$;

-- A decision begins open, goes on from step to step with the vote of each, and ends with those that it takes, whoever writes
-- to the table. What was decided stays as it is, and so does what it was decided by.
CREATE FUNCTION keep_mrp_decision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF NOT mrp_decision_expired(OLD) THEN
            RAISE EXCEPTION 'a decision about production is kept for as long as its policy says';
        END IF;
        RETURN OLD;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'OPEN' OR NEW.step <> 1 THEN
            RAISE EXCEPTION 'a decision about production begins with its first step';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'OPEN' OR (OLD.company_id, OLD.event, OLD.bom_id, OLD.work_order_id, OLD.record_hash, OLD.recipe, OLD.steps, OLD.rule, OLD.note, OLD.asked_by, OLD.asked_at)
        IS DISTINCT FROM (NEW.company_id, NEW.event, NEW.bom_id, NEW.work_order_id, NEW.record_hash, NEW.recipe, NEW.steps, NEW.rule, NEW.note, NEW.asked_by, NEW.asked_at) THEN
        RAISE EXCEPTION 'a decision about production is immutable';
    END IF;
    IF NEW.step <> OLD.step AND NOT (NEW.step = OLD.step + 1 AND EXISTS (SELECT 1 FROM mrp_decision_votes v WHERE v.decision_id = OLD.id AND v.step = OLD.step AND v.approved))
        OR NEW.status = 'APPROVED' AND (SELECT COUNT(*) FROM mrp_decision_votes v WHERE v.decision_id = OLD.id AND v.approved) <> JSONB_ARRAY_LENGTH(OLD.rule -> 'steps')
        OR NEW.status = 'REFUSED' AND NOT EXISTS (SELECT 1 FROM mrp_decision_votes v WHERE v.decision_id = OLD.id AND NOT v.approved) THEN
        RAISE EXCEPTION 'a decision about production needs its votes';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER keep_mrp_decision BEFORE INSERT OR UPDATE OR DELETE ON mrp_decisions FOR EACH ROW EXECUTE FUNCTION keep_mrp_decision();

-- Votes and evidence come while their step is waiting, and go with the decision only.
CREATE FUNCTION keep_mrp_decision_part() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NOT EXISTS (SELECT 1 FROM mrp_decisions d WHERE d.id = NEW.decision_id AND d.status = 'OPEN' AND d.step = NEW.step) THEN
            RAISE EXCEPTION 'this step has been decided, or is not yet to be decided';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' OR EXISTS (SELECT 1 FROM mrp_decisions d WHERE d.id = OLD.decision_id) THEN
        RAISE EXCEPTION 'votes and evidence of a decision about production are immutable';
    END IF;
    RETURN OLD;
END $$;
CREATE TRIGGER keep_mrp_decision_vote BEFORE INSERT OR UPDATE OR DELETE ON mrp_decision_votes FOR EACH ROW EXECUTE FUNCTION keep_mrp_decision_part();
CREATE TRIGGER keep_mrp_decision_evidence BEFORE INSERT OR UPDATE OR DELETE ON mrp_decision_evidence FOR EACH ROW EXECUTE FUNCTION keep_mrp_decision_part();

INSERT INTO permissions (name, description) VALUES ('mrp.policy.manage', 'Say which steps of production need a decision, and whose')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name = 'mrp.policy.manage'
ON CONFLICT DO NOTHING;
