-- How many days before something is due a company wants its people to hear of it. Without a row it is three.
CREATE TABLE notice_settings (
    company_id BIGINT PRIMARY KEY REFERENCES companies(id) ON DELETE CASCADE,
    days_ahead INT NOT NULL CHECK (days_ahead BETWEEN 0 AND 60),
    changed_by BIGINT NOT NULL REFERENCES users(id),
    changed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
