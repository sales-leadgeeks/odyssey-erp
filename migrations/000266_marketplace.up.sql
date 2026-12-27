-- What a shop has sold, what of it was taken over as sales orders, and what the shop was told since.
--
-- New tables. connector_connections is locked (ACCESS EXCLUSIVE) for a moment while its unique index is built; it has a
-- few rows for each company. connector_inbox_events gets a column, without being rewritten, and an index that is empty.
ALTER TABLE connector_connections ADD CONSTRAINT connector_connections_id_company_key UNIQUE (id, company_id);

-- Why a notice could not be read. What it was about is missing here until somebody knows.
ALTER TABLE connector_inbox_events ADD COLUMN problem TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_connector_inbox_refused ON connector_inbox_events (company_id, id DESC) WHERE NOT processed AND problem <> '';

-- What a company lets a shop do. Nothing happens by itself: every switch is off until somebody turns it on.
CREATE TABLE marketplace_settings (
    connection_id       BIGINT PRIMARY KEY,
    company_id          BIGINT NOT NULL,
    import_orders       BOOLEAN NOT NULL DEFAULT FALSE,
    import_from         DATE, -- of the orders at the shop
    tolerance           NUMERIC(18,2) NOT NULL DEFAULT 0 CHECK (tolerance >= 0), -- by which a sales order may differ
    shipping_product_id BIGINT REFERENCES products(id),
    send_shipments      BOOLEAN NOT NULL DEFAULT FALSE,
    tell_customers      BOOLEAN NOT NULL DEFAULT FALSE,
    send_stock          BOOLEAN NOT NULL DEFAULT FALSE,
    location_id         TEXT NOT NULL DEFAULT '', -- of the shop, where the mapped warehouse is
    keep_back           INTEGER NOT NULL DEFAULT 0 CHECK (keep_back >= 0), -- pieces of each product that are not offered
    -- How it went. After a failure of the shop it is left alone, longer each time.
    ran_at              TIMESTAMPTZ,
    busy_until          TIMESTAMPTZ, -- a worker has it until then, or until it says that it is done
    failures            INTEGER NOT NULL DEFAULT 0,
    paused_until        TIMESTAMPTZ,
    trouble             TEXT NOT NULL DEFAULT '',
    tidied_at           TIMESTAMPTZ,
    told_at             TIMESTAMPTZ, -- somebody was told of orders with a problem
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE,
    CHECK (NOT import_orders OR import_from IS NOT NULL),
    CHECK (NOT send_stock OR location_id <> '')
);
SELECT keep_numbers_finite('marketplace_settings');

-- One row for each order of a shop, however many notices came of it and in which order: the newest one counts, by the time
-- that the shop gives it.
CREATE TABLE marketplace_orders (
    id                BIGSERIAL PRIMARY KEY,
    company_id        BIGINT NOT NULL,
    connection_id     BIGINT NOT NULL,
    remote_id         TEXT NOT NULL CHECK (remote_id <> ''),
    name              TEXT NOT NULL,
    ordered_at        TIMESTAMPTZ NOT NULL,
    remote_updated_at TIMESTAMPTZ NOT NULL,
    cancelled_at      TIMESTAMPTZ, -- at the shop, where nothing takes that back
    currency          TEXT NOT NULL,
    total             NUMERIC(24,4) NOT NULL,
    snapshot          JSONB NOT NULL,
    contact           JSONB, -- who gets the goods. It goes some time after the order is done.
    state             TEXT NOT NULL CHECK (state IN ('WAITING', 'IMPORTED', 'PROBLEM', 'CANCELLED', 'SKIPPED')),
    problem           TEXT NOT NULL DEFAULT '', -- what somebody has to do, or why it was left out
    sales_order_id    BIGINT REFERENCES sales_orders(id),
    settled           JSONB, -- the content that the sales order has, or that somebody has dealt with
    reviewed_at       TIMESTAMPTZ, -- the remote_updated_at that was compared with it
    wanted            BOOLEAN NOT NULL DEFAULT FALSE, -- somebody has asked for it, whatever its day
    failures          INTEGER NOT NULL DEFAULT 0,
    next_attempt_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    trouble           TEXT NOT NULL DEFAULT '', -- why the last attempt failed, which is repeated
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (connection_id, remote_id),
    UNIQUE (id, company_id),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE,
    CHECK (state <> 'IMPORTED' OR sales_order_id IS NOT NULL)
);
SELECT keep_numbers_finite('marketplace_orders');
CREATE INDEX marketplace_orders_company ON marketplace_orders (company_id, ordered_at DESC, id DESC);
CREATE INDEX marketplace_orders_open ON marketplace_orders (connection_id, ordered_at) WHERE state IN ('WAITING', 'PROBLEM');
CREATE INDEX marketplace_orders_changed ON marketplace_orders (connection_id, id) WHERE sales_order_id IS NOT NULL AND reviewed_at IS DISTINCT FROM remote_updated_at;
CREATE UNIQUE INDEX marketplace_orders_sales_order ON marketplace_orders (sales_order_id) WHERE sales_order_id IS NOT NULL;

-- The deliveries that a shop knows of.
CREATE TABLE marketplace_shipments (
    order_id          BIGINT NOT NULL,
    company_id        BIGINT NOT NULL,
    delivery_order_id BIGINT NOT NULL REFERENCES delivery_orders(id) ON DELETE CASCADE,
    told_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (order_id, delivery_order_id),
    FOREIGN KEY (order_id, company_id) REFERENCES marketplace_orders(id, company_id) ON DELETE CASCADE
);

-- What the shop was told last about the stock of each mapped product.
CREATE TABLE marketplace_stock (
    connection_id   BIGINT NOT NULL,
    company_id      BIGINT NOT NULL,
    product_id      BIGINT NOT NULL REFERENCES products(id) ON DELETE CASCADE,
    variant_id      TEXT NOT NULL,
    item            TEXT NOT NULL DEFAULT '', -- under which the shop counts the variant
    location_id     TEXT NOT NULL DEFAULT '',
    quantity        BIGINT, -- NULL: nothing yet
    sent_at         TIMESTAMPTZ,
    failures        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    trouble         TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (connection_id, product_id),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE
);
