-- name: OpenMessagingSettings :exec
INSERT INTO messaging_settings (connection_id, company_id)
SELECT c.id, c.company_id FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id) DO NOTHING;

-- name: MessagingSettings :one
SELECT * FROM messaging_settings WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: MessageAddressChecked :exec
INSERT INTO messaging_settings (connection_id, company_id, address_checked_at)
SELECT c.id, c.company_id, NOW() FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id) DO UPDATE SET address_checked_at = NOW();

-- name: MessagingNews :exec
UPDATE messaging_settings SET news_at = NOW() WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: LockMessagingSettings :one
SELECT * FROM messaging_settings WHERE connection_id = @connection_id AND company_id = @company_id FOR UPDATE;

-- name: SaveMessagingSettings :exec
UPDATE messaging_settings SET switched_on = @switched_on, month_limit = @month_limit, updated_at = NOW() WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: SenderAsked :exec
UPDATE messaging_settings SET asked_at = NOW(), trouble = '', number_shown = @number_shown, number_name = @number_name, number_quality = @number_quality
WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: SenderNotAsked :exec
UPDATE messaging_settings SET asked_at = NOW(), trouble = @trouble WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: SendersToAsk :many
-- Every hour, whether a text has been withdrawn.
SELECT s.connection_id, s.company_id FROM messaging_settings s JOIN connector_connections c ON c.id = s.connection_id AND c.company_id = s.company_id
WHERE c.type = 'messaging' AND c.status <> 'disabled' AND s.switched_on AND (s.asked_at IS NULL OR s.asked_at < NOW() - INTERVAL '1 hour')
ORDER BY s.asked_at NULLS FIRST, s.connection_id LIMIT 50;

-- name: SaveMessageTemplate :exec
INSERT INTO message_templates (connection_id, company_id, name, language, status, content)
SELECT c.id, c.company_id, @name, @language, @status, @content FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id, name, language) DO UPDATE SET status = EXCLUDED.status, content = EXCLUDED.content, seen_at = NOW();

-- name: MessageTemplatesGone :exec
-- Those that were not saved in the same transaction: the provider has not listed them any more. One that was chosen stays,
-- so that the page can say what is missing.
UPDATE message_templates SET status = 'GONE' WHERE connection_id = @connection_id AND company_id = @company_id AND seen_at < NOW() AND status <> 'GONE';

-- name: ForgetMessageTemplates :exec
DELETE FROM message_templates t WHERE t.connection_id = @connection_id AND t.company_id = @company_id AND t.status = 'GONE'
	AND NOT EXISTS (SELECT 1 FROM message_choices x WHERE x.connection_id = t.connection_id AND x.template = t.name AND x.language = t.language);

-- name: MessageTemplateChanged :exec
UPDATE message_templates SET status = @status WHERE connection_id = @connection_id AND company_id = @company_id AND name = @name AND language = @language;

-- name: MessageTemplates :many
SELECT * FROM message_templates WHERE connection_id = @connection_id AND company_id = @company_id ORDER BY name, language;

-- name: MessageChoices :many
SELECT * FROM message_choices WHERE connection_id = @connection_id AND company_id = @company_id ORDER BY kind;

-- name: ForgetMessageChoices :exec
DELETE FROM message_choices WHERE connection_id = @connection_id AND company_id = @company_id AND kind = ANY(@kinds::text[]);

-- name: SaveMessageChoice :exec
INSERT INTO message_choices (connection_id, company_id, kind, template, language)
SELECT c.id, c.company_id, @kind, @template, @language FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id, kind) DO UPDATE SET template = EXCLUDED.template, language = EXCLUDED.language;

-- name: SendersForUser :many
-- The connections that can send now of the companies in which somebody works, or of one of them, with every choice. Without
-- news of the provider nobody would learn that a message has failed, or that somebody wants no more of them. With company 0,
-- which means that it is not known which one a notice is about, only for somebody who works in a single one: another
-- company is not to send it.
WITH senders AS MATERIALIZED (
	SELECT s.connection_id, s.company_id, o.name AS company, s.month_limit,
		(SELECT COUNT(*) FROM phone_messages m WHERE m.connection_id = s.connection_id AND m.created_at >= @month_start AND (m.state <> 'FAILED' OR m.reason = 'UNCLEAR')) AS used
	FROM messaging_settings s JOIN connector_connections c ON c.id = s.connection_id AND c.company_id = s.company_id JOIN companies o ON o.id = s.company_id
	WHERE c.type = 'messaging' AND c.status = 'healthy' AND s.switched_on AND s.address_checked_at IS NOT NULL
		AND (s.company_id = @company_id::bigint OR @company_id = 0 AND 1 = (SELECT COUNT(DISTINCT a.company_id) FROM rbac_user_role_assignments a
			WHERE a.user_id = @user_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())))
		AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = @user_id AND a.company_id = s.company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
)
SELECT s.connection_id, s.company_id, s.company, s.month_limit, s.used, x.kind, x.template, x.language, t.content
FROM senders s JOIN message_choices x ON x.connection_id = s.connection_id
LEFT JOIN message_templates t ON t.connection_id = x.connection_id AND t.name = x.template AND t.language = x.language AND t.status = 'APPROVED'
ORDER BY s.company_id, s.connection_id, x.kind;

-- name: SenderUsage :many
-- What was sent since a day, by what the provider bills it as.
SELECT category, COUNT(*) AS messages, COUNT(*) FILTER (WHERE billed) AS billed FROM phone_messages
WHERE connection_id = @connection_id AND company_id = @company_id AND created_at >= @since AND (state <> 'FAILED' OR reason = 'UNCLEAR') GROUP BY category ORDER BY category;

-- name: LatestMessages :many
SELECT m.id, m.kind, m.number_shown, m.state, m.reason, m.code, m.said, m.mailed_at, m.created_at, m.sent_at, m.delivered_at, m.read_at, m.failed_at, m.template, m.language, COALESCE(u.email, '')::text AS person
FROM phone_messages m LEFT JOIN users u ON u.id = m.user_id
WHERE m.connection_id = @connection_id AND m.company_id = @company_id ORDER BY m.id DESC LIMIT 50;

-- name: MessageTroubles :many
-- Why messages of the last day have failed, the most frequent reason first.
SELECT reason, code, COUNT(*) AS messages, MAX(failed_at)::timestamptz AS latest FROM phone_messages
WHERE connection_id = @connection_id AND company_id = @company_id AND state = 'FAILED' AND failed_at > NOW() - INTERVAL '1 day' GROUP BY reason, code ORDER BY COUNT(*) DESC, reason, code;

-- name: InsertPhoneMessage :one
-- Once for each key, for somebody whose number is good.
INSERT INTO phone_messages (company_id, connection_id, kind, user_id, dedupe_key, number_shown, number_hash, template, language, instead)
SELECT c.company_id, c.id, @kind, @user_id, @dedupe_key, @number_shown, @number_hash, @template, @language, @instead
FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (user_id, company_id, dedupe_key) WHERE user_id IS NOT NULL DO NOTHING RETURNING id;

-- name: PhoneMessageCommand :exec
UPDATE phone_messages SET command_id = @command_id WHERE id = @id AND company_id = @company_id;

-- name: CloseLateMessages :exec
-- What could not be sent for so long goes another way: a connection that is off, or a provider that wants to be left alone.
UPDATE connector_outbox_commands o SET state = 'failed', last_error = 'it could not be sent in time',
	answer = CASE WHEN o.state = 'pending' THEN '{"reason":"LATE"}'::jsonb ELSE '{"reason":"UNCLEAR"}' END, updated_at = NOW() -- the worker has stopped while it sent it
FROM phone_messages m WHERE m.command_id = o.id AND m.company_id = o.company_id AND (o.state = 'pending' OR o.state = 'processing' AND o.next_attempt <= NOW()) AND m.created_at < NOW() - CASE WHEN m.kind = 'code' THEN INTERVAL '10 minutes' ELSE INTERVAL '1 hour' END;

-- name: SettleMessages :many
-- What has become of the commands that have ended. News of the provider may have been faster.
WITH ended AS (
	SELECT o.id, o.state, o.last_error, o.answer FROM connector_outbox_commands o
	WHERE o.command_type = 'messaging.send' AND o.state IN ('completed', 'failed', 'dead_letter') AND EXISTS (SELECT 1 FROM phone_messages w WHERE w.command_id = o.id)
	ORDER BY o.id LIMIT 1000 FOR UPDATE SKIP LOCKED
), emptied AS (
	UPDATE connector_outbox_commands o SET payload = '{}', state = CASE WHEN o.state = 'dead_letter' THEN 'failed' ELSE o.state END FROM ended WHERE o.id = ended.id RETURNING o.id
), orphans AS (
	-- Those of somebody who is not here any more: their messages went with them.
	UPDATE connector_outbox_commands o SET payload = '{}', state = CASE WHEN o.state = 'completed' THEN o.state ELSE 'failed' END, updated_at = NOW()
	WHERE o.command_type = 'messaging.send' AND o.payload <> '{}' AND (o.state <> 'processing' OR o.next_attempt <= NOW()) AND NOT EXISTS (SELECT 1 FROM phone_messages w WHERE w.command_id = o.id)
)
UPDATE phone_messages m SET command_id = NULL, provider_id = COALESCE(m.provider_id, ended.answer->>'id'),
	state = CASE WHEN m.state <> 'WAITING' THEN m.state WHEN ended.state = 'completed' THEN 'ACCEPTED' ELSE 'FAILED' END,
	reason = CASE WHEN m.state <> 'WAITING' THEN m.reason WHEN ended.state = 'completed' THEN '' ELSE COALESCE(ended.answer->>'reason', 'UNCLEAR') END,
	code = CASE WHEN m.state <> 'WAITING' THEN m.code ELSE COALESCE((ended.answer->>'code')::int, 0) END,
	said = CASE WHEN m.state <> 'WAITING' OR ended.state = 'completed' THEN m.said ELSE COALESCE(ended.last_error, '') END,
	failed_at = CASE WHEN m.state = 'WAITING' AND ended.state <> 'completed' THEN NOW() ELSE m.failed_at END
FROM ended JOIN emptied ON emptied.id = ended.id WHERE m.command_id = ended.id
RETURNING m.id, m.connection_id, m.company_id, m.state, m.reason, m.template, m.language;

-- name: NoteMessageNews :one
-- News come in any order, and twice. What has arrived has not failed; what was read has arrived.
UPDATE phone_messages m SET provider_id = COALESCE(m.provider_id, NULLIF(@provider_id::text, '')),
	sent_at = CASE WHEN @what::text = 'SENT' THEN COALESCE(m.sent_at, @at::timestamptz) ELSE m.sent_at END,
	delivered_at = CASE WHEN @what = 'DELIVERED' THEN COALESCE(m.delivered_at, @at) ELSE m.delivered_at END,
	read_at = CASE WHEN @what = 'READ' THEN COALESCE(m.read_at, @at) ELSE m.read_at END,
	failed_at = CASE WHEN @what = 'FAILED' THEN COALESCE(m.failed_at, @at) ELSE m.failed_at END,
	state = next.state,
	reason = CASE WHEN next.state <> 'FAILED' THEN '' WHEN m.state = 'FAILED' AND m.reason <> 'UNCLEAR' THEN m.reason ELSE @reason END,
	code = CASE WHEN next.state <> 'FAILED' THEN 0 WHEN m.state = 'FAILED' AND m.reason <> 'UNCLEAR' THEN m.code ELSE @code END,
	said = CASE WHEN next.state <> 'FAILED' THEN '' WHEN m.state = 'FAILED' AND m.reason <> 'UNCLEAR' THEN m.said ELSE @said END,
	instead = CASE WHEN next.state IN ('DELIVERED', 'READ') THEN NULL ELSE m.instead END,
	category = COALESCE(NULLIF(@category::text, ''), m.category), billed = COALESCE(sqlc.narg(billed)::boolean, m.billed)
FROM (SELECT p.id, CASE
		WHEN @what = 'READ' OR @what = 'DELIVERED' AND p.state <> 'READ' OR @what = 'FAILED' AND p.state NOT IN ('DELIVERED', 'READ')
			OR @what = 'SENT' AND (p.state IN ('WAITING', 'ACCEPTED') OR p.state = 'FAILED' AND p.reason = 'UNCLEAR') THEN @what
		ELSE p.state END AS state
	FROM phone_messages p WHERE p.company_id = @company_id AND p.connection_id = @connection_id
		AND (p.provider_id = @provider_id OR p.id = @id::bigint AND p.provider_id IS NULL) ORDER BY p.id LIMIT 1 FOR UPDATE) next
WHERE m.id = next.id AND m.company_id = @company_id
RETURNING m.id, m.user_id, m.state, m.reason, m.template, m.language;

-- name: MessagesToMail :many
-- What did not arrive, and nobody has got by email yet. If it is not known whether it was sent, the provider has some time
-- to say so. One that was taken and of which nothing is heard is not among them: the provider repeats its news for days, and
-- nobody is to get the same twice.
SELECT id, company_id FROM phone_messages WHERE instead IS NOT NULL AND (state = 'FAILED' AND (reason <> 'UNCLEAR' OR failed_at < NOW() - INTERVAL '30 minutes'))
ORDER BY id LIMIT 500;

-- name: TakeMessageToMail :one
UPDATE phone_messages m SET instead = NULL
FROM (SELECT p.id, p.instead FROM phone_messages p WHERE p.id = @id AND p.company_id = @company_id AND p.instead IS NOT NULL AND p.state NOT IN ('DELIVERED', 'READ') FOR UPDATE SKIP LOCKED) was
WHERE m.id = was.id AND m.company_id = @company_id RETURNING m.user_id, m.reason, was.instead::text AS instead;

-- name: MessageMailed :exec
UPDATE phone_messages SET mailed_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: EmailOfColleague :one
-- Of somebody who works in a company now.
SELECT u.email FROM users u WHERE u.id = @user_id AND u.is_active
	AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = @company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()));

-- name: MessagesThisMonth :one
-- Codes are among them, and those of which nobody knows whether they were sent.
SELECT COUNT(*) FROM phone_messages WHERE connection_id = @connection_id AND company_id = @company_id AND created_at >= @month_start AND (state <> 'FAILED' OR reason = 'UNCLEAR');

-- name: MessageStillWanted :one
-- Why a message is not to be sent any more, right before it would be; empty if it is. Much may have happened since it was
-- written: it can have waited for an hour.
SELECT (CASE WHEN NOT s.switched_on THEN 'OFF'
	WHEN NOT u.is_active OR NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = o.company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())) THEN 'WITHDRAWN'
	WHEN o.payload->>'to' IS DISTINCT FROM CASE WHEN m.kind = 'code' THEN n.pending ELSE n.number END THEN 'WITHDRAWN'
	WHEN m.kind <> 'code' AND EXISTS (SELECT 1 FROM stopped_numbers x WHERE x.number_hash = m.number_hash AND x.stopped_at >= DATE_TRUNC('second', n.proved_at) AND x.stopped_at > COALESCE(n.proved_after, 'epoch'))
		OR m.kind = 'code' AND n.number IS DISTINCT FROM n.pending AND EXISTS (SELECT 1 FROM stopped_numbers x WHERE x.number_hash = m.number_hash AND x.stopped_at > COALESCE(x.codes_at, 'epoch')) THEN 'STOPPED' ELSE '' END)::text AS reason
FROM connector_outbox_commands o JOIN phone_messages m ON m.command_id = o.id AND m.company_id = o.company_id JOIN messaging_settings s ON s.connection_id = o.connection_id AND s.company_id = o.company_id
JOIN users u ON u.id = m.user_id LEFT JOIN user_numbers n ON n.user_id = u.id
WHERE o.id = @id AND o.company_id = @company_id;

-- name: ForgetMessages :exec
WITH old AS (UPDATE phone_messages SET instead = NULL WHERE instead IS NOT NULL AND created_at < NOW() - INTERVAL '30 days')
DELETE FROM phone_messages WHERE created_at < NOW() - INTERVAL '400 days';

-- name: CheckConnectionSoon :exec
-- What a message was refused for may be about the whole connection.
UPDATE connector_connections SET checked_at = NULL WHERE id = @id AND company_id = @company_id AND status <> 'disabled';

-- name: AskSenderSoon :exec
UPDATE messaging_settings SET asked_at = NULL WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: UserNumber :one
-- stopped_at is that of a STOP that is not older than the proof, which does not count any more then.
SELECT n.*, x.stopped_at FROM user_numbers n
LEFT JOIN LATERAL (SELECT y.stopped_at FROM stopped_numbers y WHERE y.number_hash = encode(sha256(convert_to(n.number, 'UTF8')), 'hex') AND y.stopped_at >= DATE_TRUNC('second', n.proved_at) AND y.stopped_at > COALESCE(n.proved_after, 'epoch')
	ORDER BY y.stopped_at DESC LIMIT 1) x ON TRUE
WHERE n.user_id = @user_id;

-- name: LockUserNumber :one
SELECT * FROM user_numbers WHERE user_id = @user_id FOR UPDATE;

-- name: AskUserNumber :exec
-- The one that was proved stays until this one is, too.
INSERT INTO user_numbers (user_id, pending, code_hash, code_until) VALUES (@user_id, @number::text, @code_hash, @code_until)
ON CONFLICT (user_id) DO UPDATE SET pending = EXCLUDED.pending, code_hash = EXCLUDED.code_hash, code_until = EXCLUDED.code_until, code_tries = 0, updated_at = NOW();

-- name: WrongCode :exec
UPDATE user_numbers SET code_tries = code_tries + 1, updated_at = NOW() WHERE user_id = @user_id;

-- name: UserNumberProved :exec
-- It counts after every STOP that is known now, also one of the same second.
UPDATE user_numbers SET number = pending, pending = NULL, code_hash = '', code_until = NULL, code_tries = 0, updated_at = NOW(), proved_at = NOW(),
	proved_after = (SELECT MAX(x.stopped_at) FROM stopped_numbers x WHERE x.number_hash = @number_hash)
WHERE user_id = @user_id;

-- name: ForgetUserNumber :exec
DELETE FROM user_numbers WHERE user_id = @user_id;

-- name: NoCodesTo :one
-- Whether somebody has said STOP and nobody has allowed codes since where it was said.
SELECT EXISTS (SELECT 1 FROM stopped_numbers x WHERE x.number_hash = @number_hash AND x.stopped_at > COALESCE(x.codes_at, 'epoch'));

-- name: StopNumber :exec
INSERT INTO stopped_numbers (number_hash, company_id, stopped_at) VALUES (@number_hash, @company_id, LEAST(@at::timestamptz, NOW()))
ON CONFLICT (number_hash, company_id) DO UPDATE SET stopped_at = GREATEST(stopped_numbers.stopped_at, EXCLUDED.stopped_at);

-- name: AllowCodes :exec
-- START, which counts for the STOP that was said to the same company. No proof comes to life by it.
UPDATE stopped_numbers SET codes_at = GREATEST(codes_at, LEAST(@at::timestamptz, NOW())) WHERE number_hash = @number_hash AND company_id = @company_id;

-- name: NumberProvedAgain :exec
-- Whoever has the phone has asked for a code and entered it.
UPDATE stopped_numbers SET codes_at = GREATEST(codes_at, stopped_at) WHERE number_hash = @number_hash;

-- name: OwnersOfNumber :many
-- Those whose proof counts now.
SELECT n.user_id, n.number::text AS number FROM user_numbers n WHERE n.number IS NOT NULL AND encode(sha256(convert_to(n.number, 'UTF8')), 'hex') = @number_hash::text
	AND NOT EXISTS (SELECT 1 FROM stopped_numbers x WHERE x.number_hash = @number_hash AND x.stopped_at >= DATE_TRUNC('second', n.proved_at) AND x.stopped_at > COALESCE(n.proved_after, 'epoch')) ORDER BY n.user_id;

-- name: OneCodeAtATime :exec
-- For a number, whoever asks and in whichever company.
SELECT pg_advisory_xact_lock(hashtextextended('phone code ' || @number_hash::text, 0));

-- name: NoteUserConsent :exec
INSERT INTO number_consents (user_id, number_shown, given, how) VALUES (@user_id, @number_shown, @given, @how);

-- name: CodesSent :one
-- Those that somebody has asked for, or that went to a number, whichever are more.
SELECT GREATEST(COUNT(*) FILTER (WHERE user_id = @user_id AND created_at > NOW() - INTERVAL '1 hour'), COUNT(*) FILTER (WHERE number_hash = @number_hash AND created_at > NOW() - INTERVAL '1 hour'))::bigint AS hour,
	GREATEST(COUNT(*) FILTER (WHERE user_id = @user_id), COUNT(*) FILTER (WHERE number_hash = @number_hash))::bigint AS day, COALESCE(MAX(created_at), 'epoch')::timestamptz AS latest
FROM phone_messages WHERE (user_id = @user_id OR number_hash = @number_hash) AND kind = 'code' AND created_at > NOW() - INTERVAL '1 day';

-- name: LatestMessageOfUser :one
-- What became of the last message that is known to have arrived or failed, or of the last one.
SELECT state, reason, created_at, kind FROM phone_messages WHERE user_id = @user_id AND (@codes::boolean = (kind = 'code')) ORDER BY state IN ('WAITING', 'ACCEPTED', 'SENT'), id DESC LIMIT 1;

-- name: CompaniesOfUser :many
SELECT DISTINCT a.company_id FROM rbac_user_role_assignments a WHERE a.user_id = @user_id AND a.company_id IS NOT NULL AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()) ORDER BY a.company_id;
