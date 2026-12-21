-- NULL: unchecked, empty: use domain, otherwise: canonical ASCII hostname.
ALTER TABLE backend.properties ADD COLUMN domain_ascii TEXT;
CREATE INDEX index_property_domain_ascii ON backend.properties (COALESCE(NULLIF(domain_ascii, ''), domain))
WHERE deleted_at IS NULL;
