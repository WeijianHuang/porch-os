# ADR-0032 · 订单明细的开始服务 / 结束服务 / 加时与明细删除约束

- 状态：Accepted（2026-12-09）
- 关联：[ADR-0018](0018-service-duration.md)（服务项标称时长）、[ADR-0015](0015-staff-state-and-position-controls.md)（执行者状态与人工流转）、[ADR-0012](0012-scheduling-engine.md)（调度引擎）、[ADR-0023](0023-service-item-qualifications-and-line-staff.md)（明细执行服务员）、[ADR-0004](0004-scope-baseline.md)（东八区）
- 分册：[design/16-order-entry-and-checkout.md](../design/16-order-entry-and-checkout.md)、[design/03-api-design.md](../design/03-api-design.md)
- 迁移：`00018_order_line_service_sessions.sql`；`EXPECTED_SCHEMA_VERSION` 由 17 → **18**

> 术语：本文只用通用术语——「开始服务 / 结束服务 / 加时（追加一次服务）」。原型界面对应的行业称谓不在本仓库保留（沿用 design/16 §2 的脱钩规则）；前端按钮文案由 `porch-console` 自行决定，不构成契约。

## 背景

开单页已经把「房间已有订单」和「本次开单」合成同一张明细表（ADR-0031 增补）。服务类明细在现场还需要**开始服务 / 结束服务 / 加时 / 删除**四个动作，但库里此前只有加行与删行：

| 现状 | 缺口 |
|---|---|
| `POST /orders/{id}/lines` 加行、`DELETE /orders/{id}/lines` 删行（仅 `draft`/`open`） | 无服务开始/结束时间，无法知道「这行服务在不在进行中」 |
| `order_lines` 没有时长快照，时长只挂目录项（ADR-0018），目录改档会污染历史 | 加时无法确定「加多久」 |
| `staff.executor_state` 的 `executing` 只由派单产生（ADR-0015 §1 的明确约束） | 订单侧开始服务没有可用的状态联动路径 |

本次业务口径（拍板）：

1. **加时 = 再追加一次该服务**：金额 +该明细快照单价，时长 +该明细快照时长；同一执行人、同一行累加，不新开一行。
2. **开始 / 结束服务联动执行者状态**：开始时把人置为「服务中」，结束时恢复「可调度」。
3. **删除**：正在服务的行不能删；已结束服务的行可以删，但前端要二次确认。

## 决策

### 1. `order_lines` 增加服务会话字段（schema 18）

```sql
ALTER TABLE order_lines
  ADD COLUMN duration_minutes   integer,
  ADD COLUMN service_started_at timestamptz,
  ADD COLUMN service_ended_at   timestamptz,
  ADD COLUMN extra_count        integer NOT NULL DEFAULT 0,
  ADD COLUMN extra_minutes      integer NOT NULL DEFAULT 0;
```

- `duration_minutes`：加行时从 `catalog_items.duration_minutes` **快照**，商品行为 `NULL`；`CHECK (duration_minutes IS NULL OR duration_minutes BETWEEN 1 AND 1440)`。目录项改档不影响历史行（与 `unit_price` / `item_name_snapshot` 同思路）。
- `service_started_at` / `service_ended_at`：开始、结束时间戳，服务端取 `now()`。`CHECK (service_ended_at IS NULL OR (service_started_at IS NOT NULL AND service_ended_at >= service_started_at))`。
- `extra_count` / `extra_minutes`：加时次数与累计加时分钟；`CHECK (extra_count >= 0 AND extra_minutes >= 0)`。
- **不加** `service_state` 枚举列：状态由两个时间戳派生（`未开始 / 进行中 / 已结束`），避免时间戳与状态列两处真源（与 ADR-0029 的读时投影同思路）。
- 回填：迁移内只回填服务行的 `duration_minutes`（商品行留 `NULL`）。

### 2. 三个新端点，全部 `order.write`

| 方法 | 路径 | 语义 |
|---|---|---|
| `POST` | `/api/v1/shops/{shopId}/orders/{id}/lines/{lineNo}/service/start` | 开始服务（记 `service_started_at=now()`，执行者置服务中） |
| `POST` | `/api/v1/shops/{shopId}/orders/{id}/lines/{lineNo}/service/end` | 结束服务（记 `service_ended_at=now()`，执行者恢复可调度） |
| `POST` | `/api/v1/shops/{shopId}/orders/{id}/lines/{lineNo}/service/extend` | 加时（+1 次：金额 +单价、时长 +快照时长） |

- 请求体为空对象 `{}`；沿用 `Idempotency-Key`、`X-Shop-Id` 与单店隔离；响应 `200` + **订单详情**（含 `lines`），与 `PUT .../lines/{lineNo}/staff` 一致，前端一次拿到新状态。
- 行定位沿用现有 `lineNo`（删行会密集重排，调用方以最新详情为准）。
- **不加**「批量开始」「按单整体开始」：本期只按明细行操作。

### 3. 状态规则

可操作状态：订单 `draft` / `open` / `pending_payment`（未结口径，与 ADR-0029 / 0031 一致）；其余（`paid` / 已退款 / `cancelled`）→ `409 ORDER_SETTLED`。

| 动作 | 前提 | 违反时的错误码 |
|---|---|---|
| 开始服务 | 服务行；未开始；该行已有执行服务员 | `422 ORDER_LINE_NOT_SERVICE` / `409 ORDER_LINE_SERVICE_STARTED` / `422 ORDER_LINE_STAFF_REQUIRED` |
| 结束服务 | 服务行；进行中（已开始未结束） | `422 ORDER_LINE_NOT_SERVICE` / `409 ORDER_LINE_SERVICE_NOT_ACTIVE` |
| 加时 | 服务行；进行中；有快照时长 | `422 ORDER_LINE_NOT_SERVICE` / `409 ORDER_LINE_SERVICE_NOT_ACTIVE` / `422 ORDER_LINE_NO_DURATION` |
| 删除 | 非进行中（商品行不受限） | `409 ORDER_LINE_SERVICE_ACTIVE` |

新增错误码（沿用 `internal/platform/errors` 映射）：`ORDER_LINE_NOT_SERVICE`（422）、`ORDER_LINE_SERVICE_STARTED`（409）、`ORDER_LINE_SERVICE_NOT_ACTIVE`（409）、`ORDER_LINE_SERVICE_ACTIVE`（409）、`ORDER_LINE_NO_DURATION`（422）。

### 4. 加时的金额口径

- `order_lines.amount += unit_price`（快照单价，不重新取价、不叠加折让）、`extra_count += 1`、`extra_minutes += duration_minutes`。
- 订单为 `pending_payment`（已提交、总额已冻结）时：同事务 `orders.total_amount += unit_price`、`version+1`，保证「收款金额 = 明细之和 + 调整」，不出现少收。`draft` / `open` 的 `total_amount` 尚未冻结（`submit` 时按行快照重算），不改动。
- 加时**不**触发折让重算：折让是订单级结构化调整（ADR-0020），属于已发生的事实；加时是新增服务，按原价追加。
- 一次加时只加「一次服务」，不支持一次加 N 次；需要多次就点多次（每次都可审计、可追溯）。

### 5. 执行者状态联动（关键取舍）

开始服务：

1. `SELECT ... FOR UPDATE` 锁 `staff` 行。
2. 要求 `status='active'`、`duty_status='on'`、`executor_state ∈ {available, standby, pinned, cross_group_support, overtime}` 且无在途派单事件（`current_event_id` 为空）；否则 `409 EXECUTOR_BUSY` / `409 STAFF_INACTIVE`。
3. 置 `executor_state='executing'`、`version+1`。

结束服务：

- 仅当该执行者当前仍是 `executing` 时恢复为 `available`；若期间被人工改成 `leave` / `off_duty` / `disabled` 等，**不覆盖**人工判断（只记 `service_ended_at`）。

**为什么不写 `scheduling_events`**：订单服务会话不是派单，没有队列来源、判定链与位次快照；伪造一条事件会污染调度回放（ADR-0012 的 restore/cancel/complete 全部按 `event_id` 读取快照）。因此：

- `executing` 从此有**两个合法来源**：派单事件、订单明细服务会话。两者互斥靠 `staff` 行本身：派单要求 `IsDispatchable()`（已拒绝 `executing`），开始服务要求 `current_event_id` 为空。
- 调度侧的 `complete` / `cancel` 只按自己的 `event_id` 操作，不会误释放订单会话占用的执行者；订单侧结束服务也不会去动派单事件。
- 审计把来源写清：`staff_state_changed` 的 `payload.source='order_line_service'`，并带 `order_id` / `line_no`，可与派单来源区分。

### 6. 审计与事件

同一事务内：

- `audit_logs`：`order_line_service_started` / `order_line_service_ended` / `order_line_extended`（`target_type='order'`，payload 含 `line_no`、`staff_public_id`、`extra_count` 等）；执行者状态另写 `staff_state_changed`（`target_type='staff'`，含 `from` / `to` / `source`）。
- `outbox_events`：`order.line_service_changed`（`aggregate_type='order'`，payload 含 `action`、`line_no`、`staff_public_id`），供后续看板订阅；不改变现有消费方行为。

### 7. 删除

沿用现有 `DELETE /api/v1/shops/{shopId}/orders/{id}/lines?line_no=`，本次改三件事：

- **可删状态扩到 `pending_payment`**：开单流程提交后即进入 `pending_payment`，明细若只能 `draft`/`open` 删，现场的「删错项」几乎无法挽回。删除时同事务 `total_amount -= 该行 amount`（不得为负，否则 `422 UNPROCESSABLE`）、`version+1`，审计记录 `total_after`。
- **进行中的行拒绝删除**（`409 ORDER_LINE_SERVICE_ACTIVE`），必须先生成结束服务记录，避免服务中的单据被误删。
- 删除写一条 `order_line_removed` 审计（此前无审计），payload 含 `line_no`、`item_name_snapshot`、`amount`。
- 「已结束服务的行删除需要二次确认」属前端交互，不是契约；后端只保证不在进行中。
- 已结算（`paid` / 已退款 / `cancelled`）仍不可删，保持金额不可变。

### 8. 前端（开单页明细表）

- 服务行显示服务状态：`未开始` / `进行中 · 开始 12:03` / `已结束 12:31 · 服务 28 分钟`；有加时追加 `加时 2 次 · +120 分钟`。
- **增补（2026-12-10，明细行就地改派）**：开单页明细表的「执行服务员」列对既有服务行给出就地改派下拉（ADR-0023 的 `PUT .../lines/{lineNo}/staff`），候选项按该行的 `catalog_item_id` 过滤有资质人员；未上钟 / 已下钟且订单为 `draft` / `open` 时可改，**进行中**的行只读并提示「先下钟再换人」；商品行、只读权限、已提交订单均不出现下拉。改派不写服务会话与调度事件，不触碰服务员 `executor_state`。
- 行操作：`开始服务`（未开始且已有执行人）、`结束服务`（进行中）、`加时`（进行中）、`删除`（非进行中；已结束时二次确认）。只读权限（仅 `order.read`）不显示操作按钮。
- **界面文案**：`porch-console` 面向具体门店，按钮可用行业惯用称谓；本仓库的端点名、字段名、文档一律保持通用术语。
- 操作成功后失效 `roomOrders` / `orders` / `staff` 缓存：房间弹窗、订单页与状态墙同步刷新。
- 开始服务前先选执行人：未选时按钮禁用并提示（不做自动指派）。

## 边界与明确不做

- 不做倒计时 / 到点自动结束 / 超时提醒。
- 不做按分钟计费、按实际时长改价；加时只加「一次原价服务」。
- 不做跨行合并加时、批量开始/结束、按单整体操作。
- 不做服务时长统计报表、提成与工时（沿用 ADR-0004 范围基线）。
- 不把 `service_*` 字段写进 `scheduling` 域，也不让调度引擎读取它们（引擎只认 `scheduling_events` 与 `staff.executor_state`）。

## 验收标准

1. 迁移可上可下；`EXPECTED_SCHEMA_VERSION=18` 时 `/ready` 200，设为 17 时 503；既有服务行 `duration_minutes` 已回填、商品行为 `NULL`。
2. 开始服务：未开始的服务行 200，`service_started_at` 有值、执行者变 `executing`、审计与 outbox 各一条；重复开始 409；无执行人 422；商品行 422；已结单 409。
3. 结束服务：进行中 200，`service_ended_at` 有值、执行者回 `available`；未开始或已结束 409；执行者期间被改为请假时只记时间、不改状态。
4. 加时：进行中 200，`amount` 增一个单价、`extra_count` / `extra_minutes` 递增；订单 `pending_payment` 时 `total_amount` 同步增加、`version` 递增；收款金额与明细之和一致。
5. 删除：进行中的行 409 `ORDER_LINE_SERVICE_ACTIVE`；已结束的行可删并重排 `line_no`；删除写审计。
6. 前端：服务行显示三种状态与加时信息；四个按钮按状态可用/禁用；已结束删除弹二次确认；只读账号无操作按钮。
7. 改派（ADR-0023 增补）：未开始 / 已结束的服务行可改派，进行中的行 409 `ORDER_LINE_SERVICE_ACTIVE`；清空改派后 `staff_public_id` 与 `staff_name_snapshot` 同时为空，审计 `order_line_staff_changed` 保留记录。
