CREATE INDEX IF NOT EXISTS deleted_apikeys_user_id_idx
ON backend.deleted_records ((data->>'user_id')) WHERE table_name = 'apikeys';
