CREATE TABLE IF NOT EXISTS gateway_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    mode TEXT NOT NULL,
    next_order_id INTEGER NOT NULL CHECK (next_order_id > 0)
) STRICT;

CREATE TABLE IF NOT EXISTS payments (
    order_id INTEGER PRIMARY KEY CHECK (order_id > 0),
    id TEXT NOT NULL UNIQUE,
    checkout_token TEXT NOT NULL UNIQUE,
    client TEXT NOT NULL,
    reference TEXT NOT NULL,
    amount INTEGER NOT NULL CHECK (amount > 0),
    description TEXT NOT NULL,
    return_url TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN
        ('PENDING','STARTING','REDIRECT_READY','REQUIRES_RECONCILIATION','PAID','FAILED')),
    bank_token TEXT UNIQUE,
    bank_code TEXT NOT NULL DEFAULT '',
    callback_reason TEXT NOT NULL DEFAULT '',
    bank_reference TEXT NOT NULL DEFAULT '',
    verify_after INTEGER,
    verify_lease_until INTEGER,
    bank_started_at INTEGER NOT NULL DEFAULT 0,
    callback_received_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (client, reference)
) STRICT;

CREATE INDEX IF NOT EXISTS payments_verify_due ON payments (verify_after)
    WHERE verify_after IS NOT NULL;

CREATE TABLE IF NOT EXISTS outbox (
    payment_id TEXT PRIMARY KEY REFERENCES payments (id),
    payload TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_at INTEGER NOT NULL,
    delivered_at INTEGER
) STRICT;

CREATE INDEX IF NOT EXISTS outbox_due ON outbox (next_at)
    WHERE delivered_at IS NULL;
