-- Price lists of a company. A list has a name and a currency. What it costs is in its validities, each with a first and
-- perhaps a last day and its own prices; from its release on nobody changes those prices. A new price is a new validity:
-- on a day the one that began last counts. A customer has at most one list, a group of customers too, and one list of a
-- company is for everybody else.
--
-- sales.price.manage writes lists, and administrators get it. sales.price.override types another price into a quotation
-- or an order. Everybody could who may write one, so every role that may keeps it; take it away where the lists decide.
--
-- Locks: customers entirely, for two columns that rewrite nothing, and its rows are read once for the new keys; companies,
-- users and products against changes. After 5 seconds of waiting the migration gives up and has changed nothing; run
-- "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

CREATE TABLE price_lists (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    name TEXT NOT NULL CHECK (name <> ''),
    currency TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    is_default BOOLEAN NOT NULL DEFAULT FALSE,
    created_by BIGINT NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (company_id, id)
);
CREATE UNIQUE INDEX price_lists_name ON price_lists (company_id, LOWER(name));
CREATE UNIQUE INDEX price_lists_default ON price_lists (company_id) WHERE is_default;

CREATE TABLE price_list_periods (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL,
    price_list_id BIGINT NOT NULL,
    valid_from DATE NOT NULL,
    valid_to DATE,
    released_at TIMESTAMPTZ,
    released_by BIGINT REFERENCES users(id),
    created_by BIGINT NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (company_id, id),
    FOREIGN KEY (company_id, price_list_id) REFERENCES price_lists (company_id, id),
    CHECK (valid_to >= valid_from),
    CHECK ((released_at IS NULL) = (released_by IS NULL))
);
CREATE INDEX price_list_periods_list ON price_list_periods (price_list_id, valid_from DESC);

CREATE TABLE price_list_lines (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL,
    period_id BIGINT NOT NULL,
    product_id BIGINT NOT NULL REFERENCES products(id),
    min_quantity NUMERIC(14,4) NOT NULL DEFAULT 0 CHECK (min_quantity >= 0),
    price NUMERIC(14,2) NOT NULL CHECK (price > 0),
    UNIQUE (period_id, product_id, min_quantity),
    FOREIGN KEY (company_id, period_id) REFERENCES price_list_periods (company_id, id)
);
SELECT keep_numbers_finite('price_list_lines');

CREATE TABLE customer_groups (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    name TEXT NOT NULL CHECK (name <> ''),
    price_list_id BIGINT,
    created_by BIGINT NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (company_id, id),
    FOREIGN KEY (company_id, price_list_id) REFERENCES price_lists (company_id, id)
);
CREATE UNIQUE INDEX customer_groups_name ON customer_groups (company_id, LOWER(name));

ALTER TABLE customers
    ADD COLUMN customer_group_id BIGINT,
    ADD COLUMN price_list_id BIGINT,
    ADD CONSTRAINT customers_group_fkey FOREIGN KEY (company_id, customer_group_id) REFERENCES customer_groups (company_id, id),
    ADD CONSTRAINT customers_price_list_fkey FOREIGN KEY (company_id, price_list_id) REFERENCES price_lists (company_id, id);

INSERT INTO permissions (name, description) VALUES
    ('sales.price.manage', 'Write price lists and choose whose they are'),
    ('sales.price.override', 'Type another price or a discount into a quotation or an order')
ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name IN ('sales.price.manage', 'sales.price.override')
ON CONFLICT DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT DISTINCT h.role_id, n.id FROM role_permissions h JOIN permissions p ON p.id = h.permission_id CROSS JOIN permissions n
WHERE p.name IN ('sales.quotation.create', 'sales.quotation.edit', 'sales.order.create', 'sales.order.edit', 'crm.convert') AND n.name = 'sales.price.override'
ON CONFLICT DO NOTHING;
RESET lock_timeout;
