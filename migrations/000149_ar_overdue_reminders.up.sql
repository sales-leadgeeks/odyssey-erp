-- Overdue reminders to customers are off until a company sets how many days
-- lie between two reminders for the same invoice.
ALTER TABLE companies ADD COLUMN ar_reminder_interval_days INTEGER
    CHECK (ar_reminder_interval_days BETWEEN 1 AND 365);
COMMENT ON COLUMN companies.ar_reminder_interval_days IS
    'Days between overdue reminders for one AR invoice; NULL sends none';

ALTER TABLE ar_invoices ADD COLUMN last_reminded_at TIMESTAMPTZ;
