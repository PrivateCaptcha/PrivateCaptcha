ALTER TABLE backend.properties ADD COLUMN domain_ascii TEXT NOT NULL DEFAULT '';
DROP INDEX backend.index_property_domain;
CREATE INDEX index_property_domain_ascii ON backend.properties (domain_ascii) WHERE deleted_at IS NULL;
