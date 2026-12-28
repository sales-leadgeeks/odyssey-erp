-- What a company has on the day before the first one that it keeps its books here. People fill in a draft by parts, and
-- all of it is posted at once against one account, which has nothing left afterwards. The rows stay as the record of it.
SET lock_timeout='5s';

CREATE TABLE company_openings (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id    BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    -- Names it in the ledger and in the codes of its stock, which stay when it is undone, and when this table is made anew
    -- and counts from 1 again.
    key           UUID NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    day           DATE NOT NULL CHECK (day=(DATE_TRUNC('month',day)+INTERVAL '1 month'-INTERVAL '1 day')::date),
    status        TEXT NOT NULL DEFAULT 'DRAFT' CHECK (status IN ('DRAFT','POSTED','UNDONE')),
    version       INTEGER NOT NULL DEFAULT 1,                          -- counts the changes of the draft
    created_by    BIGINT NOT NULL REFERENCES users(id),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    changed_by    BIGINT NOT NULL REFERENCES users(id),
    changed_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    posted_by     BIGINT REFERENCES users(id),
    posted_at     TIMESTAMPTZ,
    undone_by     BIGINT REFERENCES users(id),
    undone_at     TIMESTAMPTZ,
    undone_reason TEXT NOT NULL DEFAULT '',
    UNIQUE (company_id,id),
    CONSTRAINT company_openings_says_who CHECK ((status='DRAFT')=(posted_at IS NULL) AND (posted_at IS NULL)=(posted_by IS NULL)
        AND (status='UNDONE')=(undone_at IS NOT NULL) AND (undone_at IS NULL)=(undone_by IS NULL) AND (undone_at IS NULL OR undone_reason<>''))
);
CREATE UNIQUE INDEX company_openings_one ON company_openings(company_id) WHERE status<>'UNDONE';

-- Whether whoever has changed the draft last may post it as well, and since when. Normally somebody else has to.
ALTER TABLE companies ADD COLUMN opening_by_one_since TIMESTAMPTZ;

CREATE TABLE opening_accounts (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id BIGINT NOT NULL,
    company_id BIGINT NOT NULL,
    account_id BIGINT NOT NULL REFERENCES accounts(id),
    debit      NUMERIC(18,2) NOT NULL CHECK (debit>=0),
    credit     NUMERIC(18,2) NOT NULL CHECK (credit>=0),
    CHECK (debit=0 OR credit=0),
    UNIQUE (opening_id,account_id),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
CREATE TABLE opening_banks (
    id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id      BIGINT NOT NULL,
    company_id      BIGINT NOT NULL,
    bank_account_id BIGINT NOT NULL REFERENCES bank_accounts(id),
    amount          NUMERIC(15,2) NOT NULL,                            -- in the currency of the account
    before          NUMERIC(15,2),                                     -- what the account had before this was posted
    UNIQUE (opening_id,bank_account_id),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
CREATE TABLE opening_invoices (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id  BIGINT NOT NULL,
    company_id  BIGINT NOT NULL,
    side        TEXT NOT NULL CHECK (side IN ('ar','ap')),
    customer_id BIGINT REFERENCES customers(id),
    supplier_id BIGINT REFERENCES suppliers(id),
    number      TEXT NOT NULL CHECK (number<>'' AND LENGTH(number)<=100),
    issued_on   DATE NOT NULL,
    due_on      DATE NOT NULL CHECK (due_on>=issued_on),
    currency    CHAR(3) NOT NULL,
    rate        NUMERIC(20,10) NOT NULL CHECK (rate>0),                -- at which the old books have it
    amount      NUMERIC(14,2) NOT NULL CHECK (amount>0),               -- still open, in its currency
    base_amount NUMERIC(14,2) NOT NULL CHECK (base_amount>0),          -- the same in that of the company
    CHECK ((side='ar')=(customer_id IS NOT NULL) AND (side='ap')=(supplier_id IS NOT NULL)),
    UNIQUE NULLS NOT DISTINCT (opening_id,side,supplier_id,number),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
CREATE TABLE opening_stock (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id   BIGINT NOT NULL,
    company_id   BIGINT NOT NULL,
    warehouse_id BIGINT NOT NULL REFERENCES warehouses(id),
    product_id   BIGINT NOT NULL REFERENCES products(id),
    lot          TEXT NOT NULL DEFAULT '',
    expiry       DATE,
    serials      TEXT[] NOT NULL DEFAULT '{}',
    quantity     NUMERIC(14,4) NOT NULL CHECK (quantity>0),
    value        NUMERIC(18,2) NOT NULL CHECK (value>=0),
    UNIQUE (opening_id,warehouse_id,product_id,lot),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
CREATE TABLE opening_assets (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id    BIGINT NOT NULL,
    company_id    BIGINT NOT NULL,
    category_id   BIGINT NOT NULL REFERENCES fixed_asset_categories(id),
    number        TEXT NOT NULL CHECK (number<>''),
    name          TEXT NOT NULL CHECK (name<>''),
    acquired_on   DATE NOT NULL,
    in_service_on DATE NOT NULL,
    cost          NUMERIC(14,2) NOT NULL CHECK (cost>0),
    residual      NUMERIC(14,2) NOT NULL CHECK (residual>=0),
    life_months   INTEGER NOT NULL CHECK (life_months>0),
    depreciated   NUMERIC(14,2) NOT NULL CHECK (depreciated>=0),
    CHECK (depreciated<=cost-residual),
    UNIQUE (opening_id,number),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
CREATE TABLE opening_leave (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    opening_id    BIGINT NOT NULL,
    company_id    BIGINT NOT NULL,
    employee_id   BIGINT NOT NULL REFERENCES hr_employees(id),
    leave_type_id BIGINT NOT NULL REFERENCES hr_leave_types(id),
    year          INTEGER NOT NULL,
    entitled      NUMERIC(8,2) NOT NULL CHECK (entitled>=0),
    used          NUMERIC(8,2) NOT NULL CHECK (used BETWEEN 0 AND entitled),
    UNIQUE (opening_id,employee_id,leave_type_id,year),
    FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id) ON DELETE CASCADE
);
SELECT keep_numbers_finite('opening_accounts');
SELECT keep_numbers_finite('opening_banks');
SELECT keep_numbers_finite('opening_invoices');
SELECT keep_numbers_finite('opening_stock');
SELECT keep_numbers_finite('opening_assets');
SELECT keep_numbers_finite('opening_leave');

-- The records that come of it. An open invoice from the time before is no sale and no purchase of this company's books:
-- it has no tax and no journal of its own, so it cannot be voided alone, and nothing is withheld from it.
ALTER TABLE ar_invoices ADD COLUMN opening_id BIGINT, ADD COLUMN issued_on DATE,
    ADD CONSTRAINT ar_invoices_of_an_opening FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id),
    ADD CONSTRAINT ar_invoices_opening_stands CHECK (opening_id IS NULL OR (status IN ('POSTED','PAID') AND tax_amount=0 AND issued_on IS NOT NULL AND company_id IS NOT NULL));
ALTER TABLE ap_invoices ADD COLUMN opening_id BIGINT,
    ADD CONSTRAINT ap_invoices_of_an_opening FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id),
    ADD CONSTRAINT ap_invoices_opening_stands CHECK (opening_id IS NULL OR (status IN ('POSTED','PAID') AND tax_amount=0 AND withholding_type_id IS NULL AND company_id IS NOT NULL));
ALTER TABLE fixed_assets ADD COLUMN opening_id BIGINT,
    ADD CONSTRAINT fixed_assets_of_an_opening FOREIGN KEY (company_id,opening_id) REFERENCES company_openings(company_id,id);
CREATE INDEX idx_ar_invoices_opening ON ar_invoices(opening_id) WHERE opening_id IS NOT NULL;
CREATE INDEX idx_ap_invoices_opening ON ap_invoices(opening_id) WHERE opening_id IS NOT NULL;
CREATE INDEX idx_fixed_assets_opening ON fixed_assets(opening_id) WHERE opening_id IS NOT NULL;

-- The day of the opening balance of a bank account. Without it, it is that on which somebody has added the account.
ALTER TABLE bank_accounts ADD COLUMN initial_on DATE;
