-- +goose Up
-- ADR-0032 / design/16 §12: per-line service session.
-- A service line snapshots its nominal duration when it is added (ADR-0018 keeps
-- the catalogue value authoritative for new lines only). The session itself is
-- two timestamps, not a state column: 'not started / in service / ended' is
-- derived on read, so a timestamp can never disagree with a stored state.
-- extra_count / extra_minutes accumulate "extend service" actions; the money for
-- an extension is added to amount (and to orders.total_amount when it is frozen).

ALTER TABLE order_lines
  ADD COLUMN duration_minutes   integer,
  ADD COLUMN service_started_at timestamptz,
  ADD COLUMN service_ended_at   timestamptz,
  ADD COLUMN extra_count        integer NOT NULL DEFAULT 0,
  ADD COLUMN extra_minutes      integer NOT NULL DEFAULT 0,
  ADD CONSTRAINT ck_order_lines_duration CHECK (
    duration_minutes IS NULL OR duration_minutes BETWEEN 1 AND 1440
  ),
  ADD CONSTRAINT ck_order_lines_service_time CHECK (
    service_ended_at IS NULL
    OR (service_started_at IS NOT NULL AND service_ended_at >= service_started_at)
  ),
  ADD CONSTRAINT ck_order_lines_extra CHECK (extra_count >= 0 AND extra_minutes >= 0);

-- Backfill the duration snapshot for existing service lines only; product lines
-- stay NULL, which the CHECK above already guarantees for new rows.
UPDATE order_lines l
SET duration_minutes = c.duration_minutes
FROM catalog_items c
WHERE c.id = l.catalog_item_id
  AND c.type = 'service'
  AND c.duration_minutes IS NOT NULL;

-- +goose Down
ALTER TABLE order_lines DROP CONSTRAINT IF EXISTS ck_order_lines_extra;
ALTER TABLE order_lines DROP CONSTRAINT IF EXISTS ck_order_lines_service_time;
ALTER TABLE order_lines DROP CONSTRAINT IF EXISTS ck_order_lines_duration;
ALTER TABLE order_lines DROP COLUMN IF EXISTS extra_minutes;
ALTER TABLE order_lines DROP COLUMN IF EXISTS extra_count;
ALTER TABLE order_lines DROP COLUMN IF EXISTS service_ended_at;
ALTER TABLE order_lines DROP COLUMN IF EXISTS service_started_at;
ALTER TABLE order_lines DROP COLUMN IF EXISTS duration_minutes;
