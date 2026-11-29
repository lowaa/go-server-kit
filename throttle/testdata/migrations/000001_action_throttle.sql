-- +goose Up
-- The table throttle's package doc says a service creates.
CREATE TABLE global_action_throttle_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    action text NOT NULL,
    subject text NOT NULL,
    at timestamptz NOT NULL
);

CREATE INDEX global_action_throttle_events_subject_idx
    ON global_action_throttle_events (action, subject, at);

CREATE INDEX global_action_throttle_events_sweep_idx
    ON global_action_throttle_events (action, at);

-- +goose Down
DROP TABLE global_action_throttle_events;
