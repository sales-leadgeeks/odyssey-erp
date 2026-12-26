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

-- Limits of nothing and a bank that closes after the end of the day were never rules, and the page could not show them.
UPDATE treasury_payment_policies SET max_batch_amount = CASE WHEN max_batch_amount > 0 THEN max_batch_amount END, max_item_amount = CASE WHEN max_item_amount > 0 THEN max_item_amount END,
    cut_off_time = CASE WHEN cut_off_time < '24:00' THEN cut_off_time END
WHERE max_batch_amount <= 0 OR max_item_amount <= 0 OR cut_off_time = '24:00';
ALTER TABLE treasury_payment_policies ADD CONSTRAINT treasury_payment_policies_values_check CHECK (max_batch_amount > 0 AND max_item_amount > 0 AND cut_off_time < '24:00');
-- Whether somebody may approve what they proposed was kept twice. Where the two disagree the strict one holds; the page
-- writes both. To see where:
--   SELECT s.company_id FROM finance_automation_settings s JOIN treasury_payment_policies p USING (company_id) WHERE s.payment_maker_checker_enabled <> p.requires_maker_checker;
UPDATE treasury_payment_policies p SET requires_maker_checker = TRUE FROM finance_automation_settings s WHERE s.company_id = p.company_id AND s.payment_maker_checker_enabled AND NOT p.requires_maker_checker;
UPDATE finance_automation_settings s SET payment_maker_checker_enabled = TRUE FROM treasury_payment_policies p WHERE s.company_id = p.company_id AND p.requires_maker_checker AND NOT s.payment_maker_checker_enabled;
