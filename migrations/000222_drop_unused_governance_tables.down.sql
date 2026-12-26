-- The tables as migrations 000081 and 000118 left them.
CREATE TABLE audit_events (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    correlation_id uuid NOT NULL,
    causation_id uuid,
    decision_id bigint,
    entity_type character varying(50),
    entity_id bigint,
    action character varying(50),
    actor_id bigint,
    details jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE audit_events_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE audit_events_id_seq OWNED BY audit_events.id;
CREATE TABLE compliance_decisions (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    policy_version_id bigint NOT NULL,
    record_type character varying(50) NOT NULL,
    record_id bigint NOT NULL,
    action character varying(50) NOT NULL,
    actor_id bigint NOT NULL,
    reason text,
    decision_id uuid NOT NULL,
    record_version character varying(50),
    record_hash character varying(64),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    snapshot_id bigint
);
CREATE SEQUENCE compliance_decisions_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE compliance_decisions_id_seq OWNED BY compliance_decisions.id;
CREATE TABLE evidence_records (
    id bigint NOT NULL,
    decision_id bigint NOT NULL,
    evidence_type character varying(50),
    content jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE evidence_records_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE evidence_records_id_seq OWNED BY evidence_records.id;
CREATE TABLE policy_versions (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    record_type character varying(50) NOT NULL,
    decision_name character varying(50) NOT NULL,
    effective_from timestamp with time zone NOT NULL,
    effective_to timestamp with time zone,
    enforcement_mode character varying(20) NOT NULL,
    signature_required boolean NOT NULL,
    approver_roles text[] NOT NULL,
    separation_of_duties boolean,
    required_evidence text[] NOT NULL,
    retention_period_days integer,
    version integer NOT NULL,
    status character varying(20) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    created_by bigint NOT NULL
);
CREATE SEQUENCE policy_versions_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE policy_versions_id_seq OWNED BY policy_versions.id;
CREATE TABLE quality_capas (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    number character varying(50) NOT NULL,
    status character varying(20) NOT NULL,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE quality_capas_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE quality_capas_id_seq OWNED BY quality_capas.id;
CREATE TABLE quality_holds (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    inspection_id bigint,
    record_type character varying(50),
    record_id bigint,
    status character varying(20) NOT NULL,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE quality_holds_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE quality_holds_id_seq OWNED BY quality_holds.id;
CREATE TABLE quality_inspections (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    product_id bigint NOT NULL,
    work_order_id bigint,
    operation_id bigint,
    inspection_plan_id bigint,
    status character varying(20) NOT NULL,
    result_snapshot jsonb,
    result_version character varying(50),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE quality_inspections_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE quality_inspections_id_seq OWNED BY quality_inspections.id;
CREATE TABLE quality_ncrs (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    number character varying(50) NOT NULL,
    status character varying(30) NOT NULL,
    created_by bigint NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE quality_ncrs_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE quality_ncrs_id_seq OWNED BY quality_ncrs.id;
CREATE TABLE signature_challenges (
    id bigint NOT NULL,
    challenge_id uuid NOT NULL,
    policy_version_id bigint NOT NULL,
    record_id bigint NOT NULL,
    record_version character varying(50),
    expiry timestamp with time zone NOT NULL,
    reauthentication_required boolean NOT NULL,
    used boolean DEFAULT false NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    company_id bigint,
    record_type text,
    signer_id bigint,
    record_hash character(64),
    reauthentication_method text,
    reauthenticated_at timestamp with time zone
);
CREATE SEQUENCE signature_challenges_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE signature_challenges_id_seq OWNED BY signature_challenges.id;
CREATE TABLE subcontract_receipts (
    id bigint NOT NULL,
    company_id bigint NOT NULL,
    work_order_id bigint NOT NULL,
    operation_id bigint NOT NULL,
    status character varying(20) NOT NULL,
    sent_qty numeric(12,4) NOT NULL,
    received_qty numeric(12,4),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);
CREATE SEQUENCE subcontract_receipts_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;
ALTER SEQUENCE subcontract_receipts_id_seq OWNED BY subcontract_receipts.id;
ALTER TABLE ONLY audit_events ALTER COLUMN id SET DEFAULT nextval('audit_events_id_seq'::regclass);
ALTER TABLE ONLY compliance_decisions ALTER COLUMN id SET DEFAULT nextval('compliance_decisions_id_seq'::regclass);
ALTER TABLE ONLY evidence_records ALTER COLUMN id SET DEFAULT nextval('evidence_records_id_seq'::regclass);
ALTER TABLE ONLY policy_versions ALTER COLUMN id SET DEFAULT nextval('policy_versions_id_seq'::regclass);
ALTER TABLE ONLY quality_capas ALTER COLUMN id SET DEFAULT nextval('quality_capas_id_seq'::regclass);
ALTER TABLE ONLY quality_holds ALTER COLUMN id SET DEFAULT nextval('quality_holds_id_seq'::regclass);
ALTER TABLE ONLY quality_inspections ALTER COLUMN id SET DEFAULT nextval('quality_inspections_id_seq'::regclass);
ALTER TABLE ONLY quality_ncrs ALTER COLUMN id SET DEFAULT nextval('quality_ncrs_id_seq'::regclass);
ALTER TABLE ONLY signature_challenges ALTER COLUMN id SET DEFAULT nextval('signature_challenges_id_seq'::regclass);
ALTER TABLE ONLY subcontract_receipts ALTER COLUMN id SET DEFAULT nextval('subcontract_receipts_id_seq'::regclass);
ALTER TABLE ONLY audit_events
    ADD CONSTRAINT audit_events_pkey PRIMARY KEY (id);
ALTER TABLE ONLY compliance_decisions
    ADD CONSTRAINT compliance_decisions_decision_id_key UNIQUE (decision_id);
ALTER TABLE ONLY compliance_decisions
    ADD CONSTRAINT compliance_decisions_pkey PRIMARY KEY (id);
ALTER TABLE ONLY evidence_records
    ADD CONSTRAINT evidence_records_pkey PRIMARY KEY (id);
ALTER TABLE ONLY policy_versions
    ADD CONSTRAINT policy_versions_company_id_record_type_decision_name_effect_key UNIQUE (company_id, record_type, decision_name, effective_from, version);
ALTER TABLE ONLY policy_versions
    ADD CONSTRAINT policy_versions_pkey PRIMARY KEY (id);
ALTER TABLE ONLY quality_capas
    ADD CONSTRAINT quality_capas_company_id_number_key UNIQUE (company_id, number);
ALTER TABLE ONLY quality_capas
    ADD CONSTRAINT quality_capas_pkey PRIMARY KEY (id);
ALTER TABLE ONLY quality_holds
    ADD CONSTRAINT quality_holds_pkey PRIMARY KEY (id);
ALTER TABLE ONLY quality_inspections
    ADD CONSTRAINT quality_inspections_pkey PRIMARY KEY (id);
ALTER TABLE ONLY quality_ncrs
    ADD CONSTRAINT quality_ncrs_company_id_number_key UNIQUE (company_id, number);
ALTER TABLE ONLY quality_ncrs
    ADD CONSTRAINT quality_ncrs_pkey PRIMARY KEY (id);
ALTER TABLE ONLY signature_challenges
    ADD CONSTRAINT signature_challenges_challenge_id_key UNIQUE (challenge_id);
ALTER TABLE ONLY signature_challenges
    ADD CONSTRAINT signature_challenges_pkey PRIMARY KEY (id);
ALTER TABLE ONLY subcontract_receipts
    ADD CONSTRAINT subcontract_receipts_pkey PRIMARY KEY (id);
CREATE INDEX idx_challenge_id ON signature_challenges USING btree (challenge_id);
CREATE INDEX idx_company_causation ON audit_events USING btree (company_id, causation_id);
CREATE INDEX idx_company_record ON compliance_decisions USING btree (company_id, record_type, record_id);
CREATE INDEX idx_correlation ON audit_events USING btree (correlation_id);
CREATE INDEX idx_decision ON evidence_records USING btree (decision_id);
CREATE INDEX idx_decision_id ON compliance_decisions USING btree (decision_id);
CREATE INDEX idx_entity ON audit_events USING btree (entity_type, entity_id);
CREATE INDEX idx_expiry ON signature_challenges USING btree (expiry);
CREATE INDEX idx_policy_versions_company_active ON policy_versions USING btree (company_id, status) WHERE ((status)::text = 'ACTIVE'::text);
CREATE INDEX idx_policy_versions_effective ON policy_versions USING btree (company_id, record_type, decision_name, effective_from);
CREATE INDEX idx_quality_capas_company_status ON quality_capas USING btree (company_id, status);
CREATE INDEX idx_quality_holds_company_status ON quality_holds USING btree (company_id, status);
CREATE INDEX idx_quality_holds_record ON quality_holds USING btree (record_type, record_id);
CREATE INDEX idx_quality_inspections_company_status ON quality_inspections USING btree (company_id, status);
CREATE INDEX idx_quality_inspections_operation ON quality_inspections USING btree (operation_id);
CREATE INDEX idx_quality_inspections_work_order ON quality_inspections USING btree (work_order_id);
CREATE INDEX idx_quality_ncrs_company_status ON quality_ncrs USING btree (company_id, status);
CREATE INDEX idx_signature_challenges_actor ON signature_challenges USING btree (company_id, signer_id, expiry) WHERE (used = false);
CREATE INDEX idx_subcontract_receipts_company_status ON subcontract_receipts USING btree (company_id, status);
CREATE INDEX idx_subcontract_receipts_operation ON subcontract_receipts USING btree (operation_id);
CREATE INDEX idx_subcontract_receipts_work_order ON subcontract_receipts USING btree (work_order_id);
CREATE TRIGGER trg_prevent_mrp_audit_event_mutation BEFORE DELETE OR UPDATE ON audit_events FOR EACH ROW EXECUTE FUNCTION prevent_mrp_compliance_mutation();
CREATE TRIGGER trg_prevent_mrp_decision_mutation BEFORE DELETE OR UPDATE ON compliance_decisions FOR EACH ROW EXECUTE FUNCTION prevent_mrp_compliance_mutation();
ALTER TABLE ONLY audit_events
    ADD CONSTRAINT audit_events_actor_id_fkey FOREIGN KEY (actor_id) REFERENCES users(id);
ALTER TABLE ONLY audit_events
    ADD CONSTRAINT audit_events_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY audit_events
    ADD CONSTRAINT audit_events_decision_id_fkey FOREIGN KEY (decision_id) REFERENCES compliance_decisions(id);
ALTER TABLE ONLY compliance_decisions
    ADD CONSTRAINT compliance_decisions_actor_id_fkey FOREIGN KEY (actor_id) REFERENCES users(id);
ALTER TABLE ONLY compliance_decisions
    ADD CONSTRAINT compliance_decisions_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY compliance_decisions
    ADD CONSTRAINT compliance_decisions_policy_version_id_fkey FOREIGN KEY (policy_version_id) REFERENCES policy_versions(id);
ALTER TABLE ONLY compliance_decisions
    ADD CONSTRAINT compliance_decisions_snapshot_id_fkey FOREIGN KEY (snapshot_id) REFERENCES mrp_record_snapshots(id) ON DELETE RESTRICT;
ALTER TABLE ONLY evidence_records
    ADD CONSTRAINT evidence_records_decision_id_fkey FOREIGN KEY (decision_id) REFERENCES compliance_decisions(id);
ALTER TABLE ONLY policy_versions
    ADD CONSTRAINT policy_versions_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY policy_versions
    ADD CONSTRAINT policy_versions_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id);
ALTER TABLE ONLY quality_capas
    ADD CONSTRAINT quality_capas_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY quality_capas
    ADD CONSTRAINT quality_capas_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id);
ALTER TABLE ONLY quality_holds
    ADD CONSTRAINT quality_holds_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY quality_holds
    ADD CONSTRAINT quality_holds_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id);
ALTER TABLE ONLY quality_holds
    ADD CONSTRAINT quality_holds_inspection_id_fkey FOREIGN KEY (inspection_id) REFERENCES quality_inspections(id);
ALTER TABLE ONLY quality_inspections
    ADD CONSTRAINT quality_inspections_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY quality_ncrs
    ADD CONSTRAINT quality_ncrs_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
ALTER TABLE ONLY quality_ncrs
    ADD CONSTRAINT quality_ncrs_created_by_fkey FOREIGN KEY (created_by) REFERENCES users(id);
ALTER TABLE ONLY signature_challenges
    ADD CONSTRAINT signature_challenges_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id) ON DELETE CASCADE;
ALTER TABLE ONLY signature_challenges
    ADD CONSTRAINT signature_challenges_policy_version_id_fkey FOREIGN KEY (policy_version_id) REFERENCES policy_versions(id);
ALTER TABLE ONLY signature_challenges
    ADD CONSTRAINT signature_challenges_signer_id_fkey FOREIGN KEY (signer_id) REFERENCES users(id) ON DELETE RESTRICT;
ALTER TABLE ONLY subcontract_receipts
    ADD CONSTRAINT subcontract_receipts_company_id_fkey FOREIGN KEY (company_id) REFERENCES companies(id);
