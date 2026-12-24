SET lock_timeout = '5s';
DROP INDEX idx_documents_recent;
DROP FUNCTION documents_hidden(BIGINT, BIGINT, BOOLEAN);
DROP FUNCTION document_may(BIGINT, BIGINT, TEXT, BOOLEAN);
DROP FUNCTION document_entries(BIGINT, BIGINT, BOOLEAN);
RESET lock_timeout;
