-- One set of payment rules for a company, that a page can keep. Nothing wrote these tables until now, so there is only
-- what somebody put there by hand. Programs read the newest rules of a company; older ones go. To see what goes:
--   SELECT * FROM treasury_payment_policies p WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = p.company_id)
--      OR EXISTS (SELECT 1 FROM treasury_payment_policies n WHERE n.company_id = p.company_id AND (n.updated_at, n.id) > (p.updated_at, p.id));
DELETE FROM treasury_payment_policies p WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = p.company_id)
    OR EXISTS (SELECT 1 FROM treasury_payment_policies n WHERE n.company_id = p.company_id AND (n.updated_at, n.id) > (p.updated_at, p.id));
UPDATE treasury_payment_policies p SET calendar_id = NULL
WHERE calendar_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM treasury_payment_calendars c WHERE c.id = p.calendar_id AND c.company_id = p.company_id);
DELETE FROM treasury_payment_calendars c WHERE NOT EXISTS (SELECT 1 FROM companies o WHERE o.id = c.company_id);
DELETE FROM treasury_payment_calendar_holidays h WHERE EXISTS (SELECT 1 FROM treasury_payment_calendar_holidays o WHERE o.calendar_id = h.calendar_id AND o.holiday_date = h.holiday_date AND o.id < h.id);

ALTER TABLE treasury_payment_calendars
    ADD CONSTRAINT treasury_payment_calendars_company_fkey FOREIGN KEY (company_id) REFERENCES companies(id) ON DELETE CASCADE,
    ADD CONSTRAINT treasury_payment_calendars_of_company_key UNIQUE (company_id, id);
ALTER TABLE treasury_payment_calendar_holidays ADD CONSTRAINT treasury_payment_calendar_holidays_day_key UNIQUE (calendar_id, holiday_date);
ALTER TABLE treasury_payment_policies
    ADD CONSTRAINT treasury_payment_policies_company_key UNIQUE (company_id),
    ADD CONSTRAINT treasury_payment_policies_company_fkey FOREIGN KEY (company_id) REFERENCES companies(id) ON DELETE CASCADE,
    ADD CONSTRAINT treasury_payment_policies_calendar_fkey FOREIGN KEY (company_id, calendar_id) REFERENCES treasury_payment_calendars(company_id, id);
