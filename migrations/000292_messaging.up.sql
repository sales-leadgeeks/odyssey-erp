-- Notices go to phones by WhatsApp: with texts that Meta has approved, to numbers that their owners have proved.
--
-- New tables, and what was kept until now of messages is emptied: neither what people have written nor their numbers are
-- needed. That locks the rows of WhatsApp connections, of which there are few; nobody could send through them yet.
SET lock_timeout='5s';

-- One row for each connection through which messages go out.
CREATE TABLE messaging_settings (
    connection_id      BIGINT PRIMARY KEY,
    company_id         BIGINT NOT NULL,
    switched_on        BOOLEAN NOT NULL DEFAULT FALSE, -- nothing is sent until somebody says so
    month_limit        INTEGER NOT NULL DEFAULT 1000 CHECK (month_limit BETWEEN 0 AND 1000000), -- each message costs money
    address_checked_at TIMESTAMPTZ, -- by the provider, which sends nothing there before
    news_at            TIMESTAMPTZ, -- when it last sent something
    -- What it said about itself.
    asked_at           TIMESTAMPTZ,
    trouble            TEXT NOT NULL DEFAULT '', -- why it could not be asked
    number_shown       TEXT NOT NULL DEFAULT '',
    number_name        TEXT NOT NULL DEFAULT '',
    number_quality     TEXT NOT NULL DEFAULT '',
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE
);

-- The texts that the provider has, whatever has become of them.
CREATE TABLE message_templates (
    connection_id BIGINT NOT NULL,
    company_id    BIGINT NOT NULL,
    name          TEXT NOT NULL,
    language      TEXT NOT NULL,
    status        TEXT NOT NULL, -- APPROVED, or what the provider calls it; GONE if it does not have it any more
    content       JSONB NOT NULL, -- connectors.MessageTemplate
    seen_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (connection_id, name, language),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE
);

-- Which text says which kind of news. The kind '' is for all that have no row; a row without a template goes by email.
CREATE TABLE message_choices (
    connection_id BIGINT NOT NULL,
    company_id    BIGINT NOT NULL,
    kind          TEXT NOT NULL,
    template      TEXT NOT NULL DEFAULT '',
    language      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (connection_id, kind),
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE,
    CHECK ((template = '') = (language = ''))
);

-- The phone of somebody who works here. users.phone is what anybody has typed at some time; this one has proved itself. Another
-- one waits beside it until it has done so, too.
CREATE TABLE user_numbers (
    user_id    BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    number     TEXT CHECK (number ~ '^[1-9][0-9]{7,14}$'), -- with the code of its country, without a plus
    proved_at  TIMESTAMPTZ,
    proved_after TIMESTAMPTZ, -- the last STOP that was known then
    pending    TEXT CHECK (pending ~ '^[1-9][0-9]{7,14}$'),
    code_hash  TEXT NOT NULL DEFAULT '',
    code_until TIMESTAMPTZ,
    code_tries INTEGER NOT NULL DEFAULT 0, -- wrong ones
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK ((number IS NULL) = (proved_at IS NULL))
);

-- Numbers from which somebody has written STOP, whoever had entered them, also if nobody has. Only by their hash: the owner of
-- a number that a colleague has typed does not have to be known here. A STOP holds for all companies: no proof of a number that
-- is older counts any more. The company to which it was said can be told that codes may go there again, and no other one.
CREATE TABLE stopped_numbers (
    number_hash TEXT NOT NULL,
    company_id  BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    stopped_at  TIMESTAMPTZ NOT NULL, -- as the provider says, in whole seconds, but not later than now
    codes_at    TIMESTAMPTZ,          -- START was written there, or the number was proved by a new code
    PRIMARY KEY (number_hash, company_id)
);

-- Who has agreed to messages, or does not want them any more, when and how. Nothing changes it.
CREATE TABLE number_consents (
    id           BIGSERIAL PRIMARY KEY,
    user_id      BIGINT REFERENCES users(id) ON DELETE CASCADE,
    number_shown TEXT NOT NULL, -- its last digits
    given        BOOLEAN NOT NULL,
    how          TEXT NOT NULL,
    at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT number_consents_whose CHECK (user_id IS NOT NULL)
);
CREATE INDEX number_consents_user ON number_consents (user_id, id DESC);

-- Each message that was to go out, and what became of it. What it says is only in the command that sends it, until that has
-- ended, and in the email that goes instead.
CREATE TABLE phone_messages (
    id            BIGSERIAL PRIMARY KEY,
    company_id    BIGINT NOT NULL,
    connection_id BIGINT NOT NULL,
    kind          TEXT NOT NULL,
    user_id       BIGINT REFERENCES users(id) ON DELETE CASCADE,
    dedupe_key    TEXT NOT NULL,
    number_shown  TEXT NOT NULL,
    number_hash   TEXT NOT NULL,
    template      TEXT NOT NULL,
    language      TEXT NOT NULL,
    command_id    BIGINT REFERENCES connector_outbox_commands(id) ON DELETE SET NULL, -- until it has ended
    provider_id   TEXT,
    state         TEXT NOT NULL DEFAULT 'WAITING' CHECK (state IN ('WAITING', 'ACCEPTED', 'SENT', 'DELIVERED', 'READ', 'FAILED')),
    reason        TEXT NOT NULL DEFAULT '', -- of a failure, see connectors.MessageFailure
    code          INTEGER NOT NULL DEFAULT 0,
    said          TEXT NOT NULL DEFAULT '',
    category      TEXT NOT NULL DEFAULT '', -- by which it is billed
    billed        BOOLEAN,
    instead       JSONB, -- the emails that go if it does not arrive, see messaging.instead
    mailed_at     TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at       TIMESTAMPTZ,
    delivered_at  TIMESTAMPTZ,
    read_at       TIMESTAMPTZ,
    failed_at     TIMESTAMPTZ,
    FOREIGN KEY (connection_id, company_id) REFERENCES connector_connections(id, company_id) ON DELETE CASCADE,
    CONSTRAINT phone_messages_whose CHECK (user_id IS NOT NULL),
    CHECK (instead IS NULL OR mailed_at IS NULL)
);
CREATE UNIQUE INDEX phone_messages_once ON phone_messages (user_id, company_id, dedupe_key) WHERE user_id IS NOT NULL;
CREATE INDEX phone_messages_provider ON phone_messages (connection_id, provider_id) WHERE provider_id IS NOT NULL;
CREATE INDEX phone_messages_latest ON phone_messages (connection_id, id DESC);
CREATE INDEX phone_messages_month ON phone_messages (connection_id, created_at);
CREATE INDEX phone_messages_codes ON phone_messages (number_hash, created_at) WHERE kind = 'code';
CREATE INDEX phone_messages_age ON phone_messages (created_at);
CREATE INDEX phone_messages_sending ON phone_messages (command_id) WHERE command_id IS NOT NULL;
CREATE INDEX phone_messages_instead ON phone_messages (id) WHERE instead IS NOT NULL;

-- Commands whose text is still there.
CREATE INDEX connector_outbox_messages ON connector_outbox_commands (id) WHERE command_type = 'messaging.send' AND payload <> '{}';

-- What an earlier release has kept. Its messages were not of the form that Meta takes, and nothing here waits for their end.
UPDATE connector_outbox_commands SET state = CASE WHEN state = 'completed' THEN state ELSE 'failed' END, payload = '{}', answer = NULL WHERE command_type = 'messaging.send';
UPDATE connector_inbox_events e SET raw_payload = '{}' FROM connector_connections c WHERE c.id = e.connection_id AND c.provider = 'whatsapp';
UPDATE connector_canonical_events SET payload = '{}' WHERE event_type LIKE 'messaging.%';
UPDATE outbox_events SET payload = '{}', published_at = COALESCE(published_at, NOW()) WHERE event_type LIKE 'messaging.%';
