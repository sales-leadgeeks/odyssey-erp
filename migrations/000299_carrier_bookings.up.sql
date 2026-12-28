-- Parcels that a carrier is asked to carry through its interface: for documents of a load that go to one place.
--
-- New tables. load_documents gets a column, without being rewritten; it is locked (ACCESS EXCLUSIVE). companies, carriers,
-- connector_connections, loads and users are locked against changes while the new tables refer to them. After
-- 5 seconds of waiting the migration gives up and has changed nothing; run "migrate force" with the version before and then
-- the migration again.
SET lock_timeout = '5s';
ALTER TABLE load_documents ADD COLUMN tracking_number TEXT NOT NULL DEFAULT ''; -- of its own parcels, in the place of that of the load

-- What a company lets a connection to a carrier do. Both switches are off until somebody turns them on.
CREATE TABLE carrier_settings (
    connection_id    BIGINT PRIMARY KEY,
    company_id       BIGINT NOT NULL REFERENCES companies(id),
    carrier_id       BIGINT REFERENCES carriers(id), -- whose loads can be booked
    book             BOOLEAN NOT NULL DEFAULT FALSE,
    follow           BOOLEAN NOT NULL DEFAULT FALSE, -- ask what has happened, and record it on the loads
    product_domestic TEXT NOT NULL DEFAULT 'N',
    product_abroad   TEXT NOT NULL DEFAULT 'P',
    ran_at           TIMESTAMPTZ,
    failures         INTEGER NOT NULL DEFAULT 0,
    paused_until     TIMESTAMPTZ,
    trouble          TEXT NOT NULL DEFAULT '',
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE,
    CHECK (NOT (book OR follow) OR carrier_id IS NOT NULL)
);
CREATE UNIQUE INDEX carrier_settings_carrier ON carrier_settings (carrier_id) WHERE book;

-- WAITING until the worker asks the carrier, once: ASKING. UNCLEAR if no answer came, and then nobody asks again until it is
-- known whether the carrier has it.
CREATE TABLE carrier_bookings (
    id              BIGSERIAL PRIMARY KEY,
    company_id      BIGINT NOT NULL REFERENCES companies(id),
    connection_id   BIGINT NOT NULL,
    load_id         BIGINT NOT NULL,
    reference       TEXT NOT NULL UNIQUE, -- under which the carrier can find it
    state           TEXT NOT NULL DEFAULT 'WAITING' CHECK (state IN ('WAITING', 'ASKING', 'BOOKED', 'REFUSED', 'UNCLEAR', 'CANCELLED')),
    asked           JSONB NOT NULL, -- without who gets it, some time after it is over
    asked_at        TIMESTAMPTZ,
    booked_at       TIMESTAMPTZ,
    tracking_number TEXT NOT NULL DEFAULT '',
    proven          BOOLEAN NOT NULL DEFAULT TRUE, -- that the number is that of these parcels; not until the carrier names our reference, if somebody has entered it
    typed           BOOLEAN NOT NULL DEFAULT FALSE, -- somebody has entered the number; otherwise it is from the carrier
    missing_at      TIMESTAMPTZ, -- somebody has said that the carrier does not have it. It is looked for nevertheless, for a week.
    price           NUMERIC(18,2) CHECK (price >= 0), -- as the carrier estimates it. It is in no ledger.
    currency        TEXT NOT NULL DEFAULT '',
    trouble         TEXT NOT NULL DEFAULT '',
    pickup          TEXT NOT NULL DEFAULT '' CHECK (pickup IN ('', 'WAITING', 'ASKING', 'BOOKED', 'REFUSED', 'UNCLEAR', 'CANCELLING', 'CANCELLED')),
    pickup_number   TEXT NOT NULL DEFAULT '',
    pickup_trouble  TEXT NOT NULL DEFAULT '',
    pickup_reason   TEXT NOT NULL DEFAULT '', -- why nobody is to come
    -- What has happened to the parcels, worked out anew from carrier_news.
    standing        TEXT NOT NULL DEFAULT '' CHECK (standing IN ('', 'MOVING', 'FAILED', 'RETURNED', 'DELIVERED')),
    standing_at     TIMESTAMPTZ,
    recorded_at     TIMESTAMPTZ, -- the standing_at that is on the load
    record_after    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    pieces          INTEGER NOT NULL DEFAULT 0, -- that there are
    pieces_arrived  INTEGER NOT NULL DEFAULT 0,
    next_look_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by      BIGINT NOT NULL REFERENCES users(id),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    tidied_at       TIMESTAMPTZ,
    UNIQUE (company_id, id),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id),
    FOREIGN KEY (company_id, load_id) REFERENCES loads(company_id, id),
    CHECK (state <> 'BOOKED' OR tracking_number <> ''),
    CHECK (pickup NOT IN ('BOOKED', 'CANCELLING') OR pickup_number <> '')
);
SELECT keep_numbers_finite('carrier_bookings');
CREATE INDEX carrier_bookings_load ON carrier_bookings (load_id, id);
CREATE INDEX carrier_bookings_connection ON carrier_bookings (connection_id, id DESC);
CREATE INDEX carrier_bookings_tracking ON carrier_bookings (connection_id, tracking_number) WHERE tracking_number <> '';
-- A number is that of one booking. Carriers use them again after a long time.
CREATE UNIQUE INDEX carrier_bookings_number ON carrier_bookings (connection_id, tracking_number) WHERE state = 'BOOKED' AND tidied_at IS NULL;
CREATE INDEX carrier_bookings_company ON carrier_bookings (company_id, id DESC);

-- What the parcels are for. open says that nobody else can book the document.
CREATE TABLE carrier_booking_documents (
    booking_id       BIGINT NOT NULL,
    company_id       BIGINT NOT NULL,
    load_document_id BIGINT NOT NULL REFERENCES load_documents(id) ON DELETE CASCADE,
    open             BOOLEAN NOT NULL DEFAULT TRUE,
    PRIMARY KEY (booking_id, load_document_id),
    FOREIGN KEY (company_id, booking_id) REFERENCES carrier_bookings(company_id, id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX carrier_booking_documents_once ON carrier_booking_documents (load_document_id) WHERE open;

-- The label and other papers of the carrier.
CREATE TABLE carrier_papers (
    booking_id BIGINT NOT NULL,
    company_id BIGINT NOT NULL,
    kind       TEXT NOT NULL,
    format     TEXT NOT NULL,
    content    BYTEA NOT NULL,
    PRIMARY KEY (booking_id, kind),
    FOREIGN KEY (company_id, booking_id) REFERENCES carrier_bookings(company_id, id) ON DELETE CASCADE
);

CREATE TABLE carrier_news (
    booking_id  BIGINT NOT NULL,
    company_id  BIGINT NOT NULL,
    happened_at TIMESTAMPTZ NOT NULL,
    code        TEXT NOT NULL,
    said        TEXT NOT NULL,
    place       TEXT NOT NULL DEFAULT '',
    signed_by   TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (booking_id, happened_at, code, place),
    FOREIGN KEY (company_id, booking_id) REFERENCES carrier_bookings(company_id, id) ON DELETE CASCADE
);
RESET lock_timeout;
