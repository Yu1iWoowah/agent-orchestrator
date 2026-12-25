-- +goose Up
UPDATE app_settings SET archive_on_merge = 0;

-- +goose Down
