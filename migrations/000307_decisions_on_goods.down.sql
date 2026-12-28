-- What was moved stays moved and what was let go stays free. Who decided what and why is lost; the audit trail has it. Whoever
-- has qms.hold.manage lets the rest go again. After 5 seconds of waiting for a lock it gives up and has changed nothing.
SET lock_timeout = '5s';
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name = 'qms.goods.decide');
DELETE FROM permissions WHERE name = 'qms.goods.decide';
DROP TABLE qms_goods_decisions;
RESET lock_timeout;
