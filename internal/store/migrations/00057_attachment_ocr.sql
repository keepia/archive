-- +goose Up
-- OCR of scanned PDF attachments (pklnx/archivum#23, part 2). 0: not
-- tried; an attempt of store.AttachmentOCRVersion sets it, with or without
-- text found. Rows that are not PDFs are inserted with that version, so
-- they never wait. ocr_version > 0 on an ok or truncated row marks text
-- that came from OCR. A constant default only changes the catalog.
ALTER TABLE attachment_texts ADD COLUMN ocr_version SMALLINT NOT NULL DEFAULT 0;
-- The rows OCR still has to try: few next to all attachment texts. The
-- index build scans the table once (docs/guide/operations.md, "One-time
-- steps").
CREATE INDEX attachment_texts_ocr_pending_idx ON attachment_texts (store_id, message_sha256)
    WHERE status = 'no_text' AND ocr_version = 0;

-- +goose Down
-- Only the OCR state goes; text OCR wrote stays as ordinary ok text.
DROP INDEX attachment_texts_ocr_pending_idx;
ALTER TABLE attachment_texts DROP COLUMN ocr_version;
