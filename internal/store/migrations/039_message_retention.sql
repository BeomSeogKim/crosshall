-- How long the hall keeps finished message threads, like Kafka's
-- retention.ms: the daily retention pass deletes a thread whose newest
-- activity is older than message_ms. NULL keeps every message. The default
-- of 7 days applies to new and upgraded halls alike. expired_through_id is
-- the largest message ID the pass deleted, so a read of a smaller missing
-- ID can say it expired.
CREATE TABLE hall_retention (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    message_ms INTEGER CHECK (message_ms IS NULL OR message_ms >= 3600000),
    changed_at_ms INTEGER,
    expired_through_id INTEGER NOT NULL DEFAULT 0 CHECK (expired_through_id >= 0)
);

INSERT INTO hall_retention (id, message_ms) VALUES (1, 604800000);
