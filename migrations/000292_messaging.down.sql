-- What was emptied stays empty. Messages that wait are not sent by an earlier release, which would write them differently.
SET lock_timeout='5s';
UPDATE connector_outbox_commands SET state = 'failed', payload = '{}' WHERE command_type = 'messaging.send' AND state IN ('pending', 'processing');
UPDATE outbox_events SET published_at = NOW() WHERE event_type IN ('messaging.stopped', 'messaging.resumed', 'messaging.template') AND published_at IS NULL;
-- An earlier release sends to users.phone, which nobody has proved.
UPDATE notification_preferences SET whatsapp_enabled = FALSE WHERE whatsapp_enabled;
DROP INDEX connector_outbox_messages;
DROP TABLE phone_messages, number_consents, stopped_numbers, user_numbers, message_choices, message_templates, messaging_settings;
