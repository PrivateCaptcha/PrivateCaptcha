ALTER TABLE backend.properties DROP COLUMN domain_ascii;
CREATE INDEX index_property_domain ON backend.properties (domain) WHERE deleted_at IS NULL;
