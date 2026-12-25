-- +goose Up
-- The table as IssuerBindings' comment documents it.
CREATE TABLE global_auth_providers (
    name   TEXT PRIMARY KEY,
    issuer TEXT NOT NULL
);

-- +goose Down
DROP TABLE IF EXISTS global_auth_providers;
