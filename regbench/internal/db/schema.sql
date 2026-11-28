-- Schema for RegBench examination registration database.
DROP TABLE IF EXISTS payment_events, webhook_inbox, applications, exam_cities, dataset_meta CASCADE;

CREATE TABLE dataset_meta (
    seed        bigint  NOT NULL,
    candidates  integer NOT NULL,
    num_cities  integer NOT NULL,
    total_seats integer NOT NULL,
    zipf_alpha  double precision NOT NULL,
    doc_bytes   integer NOT NULL
);

CREATE TABLE exam_cities (
    city_id   integer PRIMARY KEY,
    city_name text    NOT NULL,
    capacity  integer NOT NULL,
    allocated integer NOT NULL DEFAULT 0
);

CREATE TABLE applications (
    app_id          bigserial PRIMARY KEY,
    candidate_id    bigint  NOT NULL UNIQUE,
    name            text    NOT NULL,
    category        text    NOT NULL,
    choice1         integer NOT NULL REFERENCES exam_cities(city_id),
    choice2         integer NOT NULL REFERENCES exam_cities(city_id),
    choice3         integer NOT NULL REFERENCES exam_cities(city_id),
    allocated_city  integer REFERENCES exam_cities(city_id),
    doc_sha256      text,
    doc_bytes       integer NOT NULL DEFAULT 0,
    status          text    NOT NULL DEFAULT 'DRAFT',
    payment_id      text,
    confirmed_at_ms bigint,
    confirmed_via   text,
    created_at_ms   bigint  NOT NULL,
    updated_at_ms   bigint  NOT NULL
);

CREATE INDEX idx_applications_status ON applications(status);
CREATE INDEX idx_applications_city   ON applications(allocated_city);

-- Idempotent webhook inbox (used by W2-W5), keyed by the payment gateway's unique event_id.
CREATE TABLE webhook_inbox (
    event_id        text    PRIMARY KEY,
    payment_id      text    NOT NULL,
    candidate_id    bigint  NOT NULL,
    amount_inr      integer NOT NULL,
    received_at_ms  bigint  NOT NULL,
    processed       boolean NOT NULL DEFAULT false,
    processed_at_ms bigint
);

CREATE INDEX idx_webhook_inbox_unprocessed ON webhook_inbox(processed, received_at_ms) WHERE NOT processed;

-- Authoritative portal-side record of processed payment callbacks and reconciliations.
CREATE TABLE payment_events (
    payment_id      text    PRIMARY KEY,
    event_id        text    NOT NULL UNIQUE,
    candidate_id    bigint  NOT NULL,
    amount_inr      integer NOT NULL,
    outcome         text    NOT NULL, -- 'CONFIRMED' or 'REFUND_QUEUED'
    via             text    NOT NULL, -- 'webhook_sync', 'webhook_inbox', 'reconcile', 'write_behind'
    settled_at_ms   bigint  NOT NULL
);

CREATE INDEX idx_payment_events_candidate ON payment_events(candidate_id);
