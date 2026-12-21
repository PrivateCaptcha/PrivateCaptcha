CREATE INDEX index_property_domain ON backend.properties (domain) WHERE deleted_at IS NULL;
