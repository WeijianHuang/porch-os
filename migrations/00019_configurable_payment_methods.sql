-- +goose Up
-- ADR-0033 / design/02 §3: shop-scoped payment-method dictionary.
-- Payment channels become configurable labels per shop (cash / card / balance
-- built in, plus shop-defined ones) used only for bookkeeping — no third-party
-- SDK or callback (ADR-0007 R1). payment_entries / refund_entries keep the
-- method as a TEXT snapshot; this migration relaxes the three-value CHECK so
-- arbitrary shop-defined codes can be recorded while historical rows (which
-- already hold 'cash'/'card'/'balance') stay byte-for-byte unchanged.
-- Money / derived amounts / order & payment state machines are untouched.

CREATE TABLE payment_methods (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  shop_id     bigint      NOT NULL,
  public_id   uuid        NOT NULL DEFAULT uuidv7(),
  code        text        NOT NULL,
  name        text        NOT NULL,
  sort_order  integer     NOT NULL DEFAULT 0,
  status      text        NOT NULL DEFAULT 'active',
  builtin     boolean     NOT NULL DEFAULT false,
  version     integer     NOT NULL DEFAULT 1,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_payment_methods_shop_id   UNIQUE (shop_id, id),
  CONSTRAINT uq_payment_methods_shop_code UNIQUE (shop_id, code),
  CONSTRAINT ck_payment_methods_status    CHECK (status IN ('active','disabled')),
  CONSTRAINT ck_payment_methods_code      CHECK (btrim(code) <> '')
);
CREATE INDEX idx_payment_methods_shop ON payment_methods (shop_id, sort_order, code);

-- Seed the three built-in channels for every shop that already exists. `code`
-- is stable and protected (builtin=true): 'balance' keeps its member-balance
-- deduction semantics, driven by method == 'balance' in PayOrder.
INSERT INTO payment_methods (shop_id, code, name, sort_order, status, builtin)
SELECT s.id, v.code, v.name, v.sort_order, 'active', true
FROM shops s
CROSS JOIN (VALUES
  ('cash',    '现金',   10),
  ('card',    '刷卡',   20),
  ('balance', '会员余额', 30)
) AS v(code, name, sort_order)
WHERE NOT EXISTS (
  SELECT 1 FROM payment_methods pm WHERE pm.shop_id = s.id AND pm.code = v.code
);

-- Relax the three-value CHECK to a non-empty text snapshot. New rows carry a
-- payment_methods.code; the application validates it belongs to the shop's
-- active dictionary at payment time. Coupon / rounding never enter this table.
ALTER TABLE payment_entries DROP CONSTRAINT ck_payment_entries_method;
ALTER TABLE payment_entries ADD CONSTRAINT ck_payment_entries_method_nonempty
  CHECK (btrim(method) <> '');
ALTER TABLE refund_entries DROP CONSTRAINT ck_refund_entries_method;
ALTER TABLE refund_entries ADD CONSTRAINT ck_refund_entries_method_nonempty
  CHECK (btrim(method) <> '');

-- +goose Down
ALTER TABLE refund_entries DROP CONSTRAINT IF EXISTS ck_refund_entries_method_nonempty;
ALTER TABLE refund_entries ADD CONSTRAINT ck_refund_entries_method
  CHECK (method IN ('cash','balance','card'));
ALTER TABLE payment_entries DROP CONSTRAINT IF EXISTS ck_payment_entries_method_nonempty;
ALTER TABLE payment_entries ADD CONSTRAINT ck_payment_entries_method
  CHECK (method IN ('cash','balance','card'));

DROP TABLE IF EXISTS payment_methods;
