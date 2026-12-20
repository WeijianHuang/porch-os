-- +goose Up
-- ADR-0029 / design/11 §9: room type grouping, manual state and pin flag.
-- 'occupied' is NOT stored: it is projected at read time from unresolved orders
-- (ADR-0022 one-room-many-orders, ADR-0028 unsettled status vocabulary).
-- room_state uses a CHECK, not a PG ENUM, for forward-compatible evolution.

ALTER TABLE rooms
  ADD COLUMN room_type  text NOT NULL DEFAULT '',
  ADD COLUMN room_state text NOT NULL DEFAULT 'free',
  ADD COLUMN pinned     boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT ck_rooms_room_state CHECK (
    room_state IN ('free','reserved','unassigned','cleaning','maintenance')
  ),
  ADD CONSTRAINT ck_rooms_room_type CHECK (
    character_length(btrim(room_type)) <= 40
  );

-- +goose Down
ALTER TABLE rooms DROP CONSTRAINT IF EXISTS ck_rooms_room_type;
ALTER TABLE rooms DROP CONSTRAINT IF EXISTS ck_rooms_room_state;
ALTER TABLE rooms DROP COLUMN IF EXISTS pinned;
ALTER TABLE rooms DROP COLUMN IF EXISTS room_state;
ALTER TABLE rooms DROP COLUMN IF EXISTS room_type;
