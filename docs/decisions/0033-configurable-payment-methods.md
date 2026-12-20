# ADR-0033 · 门店可配置收款方式与开单抹零

- 状态：Accepted（2026-12-13）
- 关联：[ADR-0003](0003-shop-level-isolation.md)（仅 `shop_id` 一层隔离、复合外键锁同店）、[ADR-0004](0004-money-timezone-and-ranges.md)（金额 decimal / CNY / UTC+8）、[ADR-0007](0007-design-freeze-and-nq-resolutions.md)（R1 不接外部支付 SDK / 回调）、[ADR-0008](0008-design-freeze-and-nq-resolutions.md)（冻结后先改设计再改代码）、[ADR-0013](0013-payment-and-refund-ownership.md) / [ADR-0014](0014-derived-amounts-and-refund-entries.md)（收款归属、组合支付 `payment_entries`、派生金额）、[ADR-0020](0020-structured-price-adjustments.md) / [ADR-0021](0021-order-price-adjustment-allocation.md)（结构化让利与抹零分摊）
- 影响分册：修订 `design/02`（§2 表清单 / §3 DDL：`payment_methods` 新表、`payment_entries` / `refund_entries.method` 约束放宽）、`design/03`（§端点表新增收款方式管理端点、错误码）、`design/06`（F-01 阶段 D 校验来源）、`design/16`（R5/R6/R7 收银区：抹零落点 + 动态收款方式 + 组合收款）
- 迁移：新增 `migrations/00019_configurable_payment_methods.sql`；`EXPECTED_SCHEMA_VERSION` 由 18 → **19**

## 背景

用户要求：开单弹窗支持「收款方式不对接第三方、可动态添加；付款时指定各方式付多少钱；并可设置抹零金额」。

现状与缺口：

1. 收款方式在 `payment_entries.method` / `refund_entries.method` 上以 CHECK 硬编码为 `('cash','balance','card')`，门店不能自行增删；`design/16` 的「8 种收款方式原型」被收敛为后端 3 个渠道（NQ-15），第三方本期不接。
2. 抹零在契约里已有完整模型（`order_price_adjustments(type='rounding')` + `SubmitOrder` 接收 `adjustments[]`），但开单弹窗从未暴露入口（`adjustments` 恒为空）。
3. 组合支付链路已就绪：`POST /orders/{id}/payments` 接收 `entries[]`，`PayOrder` 校验 `Σ entries.amount = total_amount` 并落 `payment_entries`；只是前端收款弹窗仍用单一方式。

按 ADR-0008，schema、端点清单与错误语义的改动必须先有 ADR / 设计来源；本 ADR 即该来源。它是冻结后的**第十六次受控扩展**，不推翻 ADR-0001–0032 的任何条款：隔离仍只有 `shop_id` 一层，金额仍 CNY / decimal、抹零仍走结构化让利、派生金额口径不变、订单 / 支付 / 退款状态机不变、仍不接任何第三方 SDK 或回调（ADR-0007 R1）。

## 理解澄清

| 说法 | 准确含义 |
|---|---|
| 「收款方式可动态添加」 | 门店自行维护一张**收款方式字典**（B 类店内行，`shop_id` 隔离）：启用 / 停用、改名、排序、新增自定义方式。它是**展示与记账用的渠道标签**，不绑定任何第三方账户、不触发任何外部调用 |
| 「不对接第三方」 | 延续 ADR-0007 R1：新增方式只用于把一笔实收记到某个渠道名下，供对账 / 日报按渠道汇总；不接入微信 / 支付宝 / 银行的 SDK、回调、下单或查单接口。是否有真实资金到账由操作员线下确认 |
| 「付款时指定各方式付多少钱」 | 即既有**组合支付** `entries[]`：一次收款按启用方式拆多笔，`method` 取字典项的 `code`，`Σ amount = 抹零后应付`。系统只校验、不自动分摊（ADR-0014） |
| 「抹零金额设置」 | 抹零在**开单提交时**录入，作为一笔 `rounding` 让利进 `adjustments[]`；`SubmitOrder` 从行合计扣减后冻结 `total_amount`（抹零后应付）。收款时各方式合计须等于该值。这是让利，不是支付渠道，不进 `payment_entries`（ADR-0016） |
| `method` 从枚举变字典后历史单怎么办 | `payment_entries.method` / `refund_entries.method` 由枚举 CHECK 放宽为**自由文本快照**：历史行保留原 `cash`/`card`/`balance` 文本不变，仍可读；新行写字典 `code`。字典项改名 / 停用 / 删除都**不回写**历史支付记录 |
| `balance` 方式的特殊性 | 内置 `balance` 保留：订单须有会员、余额不足整笔拒绝、扣减 + 流水语义完全不变（ADR-0014/0016）。字典只决定「可选 / 显示名 / 排序」，`balance` 的扣款逻辑仍由 `method == 'balance'` 触发，因此内置 `balance` **不可删除、不可改 code**，仅可停用 |
| 内置方式如何落地 | 每个门店 seed 三个内置项：`cash`（现金）、`card`（刷卡）、`balance`（会员余额）。`builtin=true` 的行不可删除、不可改 code，可改名 / 停用。自定义项 `builtin=false`，可删可改 |
| 权限 | 不新增权限点。管理字典用既有 `shop.write`（读 `shop.read`），与门店设置同层；开单选方式沿用 `order.read` / `order.write`；收款仍 `order.write`。与 ADR-0024 分类字典一致 |
| 停用 / 删除的边界 | 停用只阻止**新收款**选用，历史支付不受影响；删除仅允许未被任何 `payment_entries` 引用的自定义项，被引用时返回 409，改走停用。内置项不可删除 |

## 备选方案

| 议题 | 方案 A（采用） | 方案 B | 不选 B 的原因 |
|---|---|---|---|
| 收款方式来源 | 门店字典表 `payment_methods`，`method` 存 `code` 快照 | 继续在 CHECK 里枚举，用户要加方式就改代码 / 迁移 | 无法运行时配置，违背「可动态添加」；店内差异（有的店走挂账 / 券柜）无法表达 |
| `method` 约束 | 放宽为自由文本快照 + 应用层校验属于本店启用字典 | 保留枚举 CHECK，把自定义方式塞进 `card` 再靠备注区分 | 破坏按渠道对账，历史数据无法区分真实渠道；且无法支持任意名称 |
| 抹零落点 | 开单提交时进 `adjustments[]`，冻结应付 | 收款时直接少收（`Σ entries < total`） | 会让 `total_amount` 与实收长期不等，破坏 ADR-0014「应付不可变 + 派生实付」模型，退款 / 对账口径全乱 |
| 抹零实现 | 复用 `SubmitOrder` 既有 adjustment 通道，后端零改动 | 新增抹零字段 / 端点 | 已有结构化让利模型，重复造字段形成双真源 |
| 内置方式 | seed 为字典行，`builtin` 标记保护 | 前端硬编码 3 项 + 只存自定义项 | 两套真源，启用 / 停用 / 排序无法统一；`balance` 语义分散 |
| 删除被引用方式 | 409 拒绝，引导停用 | 级联删除 `payment_entries` | 会篡改历史收款事实，违反审计不可变 |
| 字典归属 | B 类 `shop_id` 隔离，复合主键 | 全局 A 类字典 | 各店渠道不同（挂账 / 内部结算），全局字典会污染别店 |

## 决策

### 1. 数据模型（迁移 `00019`，schema 18 → 19）

```sql
-- 门店收款方式字典（B 类，shop_id 隔离）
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

-- 每店 seed 三个内置项（迁移对已有门店回填）
-- cash / card / balance, builtin=true

-- 放宽 method：历史文本不变，新值来自本店字典 code
ALTER TABLE payment_entries DROP CONSTRAINT ck_payment_entries_method;
ALTER TABLE refund_entries  DROP CONSTRAINT ck_refund_entries_method;
ALTER TABLE payment_entries ADD CONSTRAINT ck_payment_entries_method_nonempty
  CHECK (btrim(method) <> '');
ALTER TABLE refund_entries  ADD CONSTRAINT ck_refund_entries_method_nonempty
  CHECK (btrim(method) <> '');
```

`code` 规范：内置保留 `cash` / `card` / `balance`；自定义项创建时由服务端按 `shop_id + code` 唯一约束校验，建议小写 ASCII（不强制，避免业务名称受限）。`method` 在支付 / 退款表存 `code` 文本快照。

### 2. 端点（design/03 新增，均带幂等键）

| 方法 | 路径 | 权限 | 说明 |
|---|---|---|---|
| GET | `/shops/{shopId}/payment-methods` | `shop.read` | 列出本店全部方式（含停用），`sort_order, code` 排序 |
| POST | `/shops/{shopId}/payment-methods` | `shop.write` | `{code,name,sort_order?}`；`code` 店内唯一，内置保留字冲突返回 409 |
| PATCH | `/shops/{shopId}/payment-methods/{methodId}` | `shop.write` | `{name?,sort_order?,status?,version}`；内置项禁止改 `code`（请求体不含 code）；乐观锁 |
| DELETE | `/shops/{shopId}/payment-methods/{methodId}` | `shop.write` | 仅自定义项；被 `payment_entries` / `refund_entries` 引用返回 409；内置项返回 409 |

`POST /orders/{id}/payments` 契约不变：`entries[]` 每项 `{method, amount}`，`method` 必须是**本店启用**字典项的 `code`（`balance` 仍须会员 + 余额充足）；`Σ amount = total_amount` 仍强制。

### 3. 错误处理

- `PAYMENT_METHOD_NOT_FOUND`（400）：收款 `method` 不在本店启用字典。
- `PAYMENT_METHOD_CONFLICT`（409）：`code` 与已有项（含内置保留字）重复；删除被引用项 / 内置项。
- 其余沿用 `errUnprocessable`（合计不符）、`errInsufficient`（余额不足）、`errVersion`（乐观锁）。

### 4. 前端（porch-console）

- 门店设置新增「收款方式」区：列表 + 新增 / 改名 / 排序 / 启停 / 删除（内置项禁删、禁改 code）。
- 开单弹窗金额区新增抹零输入；提交时把抹零组装成 `{type:'rounding', title:'抹零', amount}` 让利项，`total_amount` 用服务端试算扣除后的应付（客户端仅展示，最终以服务端快照为准）。
- 收款弹窗改为组合收款：按启用字典逐项填金额，实时显示合计与应付差额，合计相等才可确认；`balance` 行提示需会员。

## 后果与限制

- `payment_methods` 是 B 类店内行，查询一律带 `shop_id`；不引入上层隔离维度（ADR-0003）。
- `method` 变为文本快照后，DB 不再保证引用完整性；应用层在收款时校验「属于本店启用字典」，字典删除时校验「未被引用」，二者共同约束。
- 抹零仍是让利，不能为负、不能大于行合计（`SubmitOrder` 已有 `total.IsNegative()` 校验）；前端按「抹零 ≤ 行合计」限制输入。
- 自定义收款方式不产生任何外部副作用；真实到账由操作员线下确认，系统只记账。
- 不新增支付渠道的第三方对接、不新增币种 / 汇率、不改班次与日报粒度。
- `refund_entries.method` 同步放宽，使自定义方式的原单可按原渠道退款；退款仍只退实际支付部分，券 / 抹零不进渠道。
