-- An email address is the same in capitals. Two accounts could differ in nothing else, and somebody whose address was
-- stored with a capital letter could not sign in without it.
--
-- To see beforehand whether two accounts have the same address, which stops this migration:
--   SELECT LOWER(BTRIM(email)), ARRAY_AGG(id) FROM users GROUP BY 1 HAVING COUNT(*) > 1;
-- Decide which account the person uses, and give the other one another address.
DO $$
DECLARE
    twice TEXT;
BEGIN
    SELECT STRING_AGG(ids, '; ') INTO twice FROM (SELECT STRING_AGG(id::text, ', ' ORDER BY id) AS ids FROM users GROUP BY LOWER(BTRIM(email)) HAVING COUNT(*) > 1) x;
    IF twice IS NOT NULL THEN
        RAISE EXCEPTION 'the same email address, but for capital letters, is in the accounts with these ids: %', twice;
    END IF;
END $$;
CREATE FUNCTION keep_email_lower() RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.email := LOWER(BTRIM(NEW.email));
    RETURN NEW;
END;
$$;
CREATE TRIGGER users_email_lower BEFORE INSERT OR UPDATE OF email ON users FOR EACH ROW EXECUTE FUNCTION keep_email_lower();
UPDATE users SET email = LOWER(BTRIM(email)) WHERE email <> LOWER(BTRIM(email));
