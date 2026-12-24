-- A quotation number is unique in its company; see 000152. The constraint it
-- replaces already keeps a number from occurring twice, so nothing can stop this.
--
-- Locks: quotations is not readable while the index is built.
ALTER TABLE quotations DROP CONSTRAINT quotations_doc_number_key,
    ADD CONSTRAINT quotations_company_number_key UNIQUE (company_id, doc_number);
