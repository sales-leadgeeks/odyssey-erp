ALTER TABLE treasury_payment_policies
    DROP CONSTRAINT treasury_payment_policies_values_check,
    DROP CONSTRAINT treasury_payment_policies_calendar_fkey,
    DROP CONSTRAINT treasury_payment_policies_company_fkey,
    DROP CONSTRAINT treasury_payment_policies_company_key;
ALTER TABLE treasury_payment_calendar_holidays DROP CONSTRAINT treasury_payment_calendar_holidays_day_key;
ALTER TABLE treasury_payment_calendars
    DROP CONSTRAINT treasury_payment_calendars_of_company_key,
    DROP CONSTRAINT treasury_payment_calendars_company_fkey;
