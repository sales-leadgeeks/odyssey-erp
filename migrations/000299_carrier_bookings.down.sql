-- The numbers of what a carrier has taken, and its papers, are lost. The numbers of deliveries that have left stay with them.
-- After 5 seconds of waiting for a lock it gives up and has changed nothing.
SET lock_timeout = '5s';
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM carrier_bookings b JOIN v_loads v ON v.id = b.load_id WHERE b.state IN ('WAITING', 'ASKING', 'UNCLEAR') OR b.state = 'BOOKED' AND v.state IN ('PLANNED', 'IN_TRANSIT')) THEN
        RAISE EXCEPTION 'there are parcels that a carrier is asked for or is carrying; cancel them, or wait until they have arrived';
    END IF;
END $$;
DROP TABLE carrier_news;
DROP TABLE carrier_papers;
DROP TABLE carrier_booking_documents;
DROP TABLE carrier_bookings;
DROP TABLE carrier_settings;
ALTER TABLE load_documents DROP COLUMN tracking_number;
RESET lock_timeout;
