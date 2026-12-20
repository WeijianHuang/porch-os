# ADR-0030 · 结账后房间自动转待清理、有单禁改状态、首页改状态

- 状态：Accepted（2026-12-09）
- 关联：[ADR-0029](0029-room-type-state-and-occupancy.md)（房间类型/人工状态/占用读时投影；本 ADR 复审并扩展其 §5「不做结账自动转待清理」边界）、[ADR-0022](0022-order-card-binding-and-companion-groups.md)（一房多单不互斥）、[ADR-0013](0013-payment-and-refund-ownership.md) / [ADR-0014](0014-derived-amounts-and-refund-entries.md)（支付写路径与金额不可变）、[ADR-0008](0008-design-freeze-and-nq-resolutions.md)（冻结后受控扩展）
- 影响分册：修订 `design/11-rooms-and-floors.md`（新增 §10）
- 迁移：**无**（复用 `rooms.room_state`，schema 保持 17）

## 背景

ADR-0029 落地了房间类型、人工状态与占用读时投影，首页房间卡片能按状态着色。用户进一步提出三条需求：① 首页房间卡片要能直接改状态；② 有订单时房间只能是「使用中」（人工不可改）；③ 订单结账后房间自动变为「待清理」。

其中 ③ 正好是 ADR-0029 §5 明确排除的边界（当时理由是要动资金写路径）。本次需求确认后，本 ADR 复审并**有限扩展**该边界：只在支付成功事务内追加一步房间状态投影，不触碰金额计算与退款逻辑，保持 ADR-0013/0014 不变。

本 ADR 是 ADR-0008 冻结后的**第二十二次受控扩展**，不推翻 ADR-0001–0029 的任何有效条款；ADR-0029 §5 中「不做结账自动转待清理」一条由本 ADR 取代。

## 理解澄清

| 说法 | 准确含义 |
|---|---|
| 「首页卡片改状态」 | 卡片上下拉改 `room_state` 五个取值（free/reserved/unassigned/cleaning/maintenance）；复用 `PATCH /rooms/{id}`，不新增端点 |
| 「有订单只能使用中」 | 房间存在未结账订单（occupied=true）时：展示态恒为「使用中」（ADR-0029 已有），且**人工改 `room_state` 被后端拒绝**（`409 ROOM_IN_USE`）；前端同步禁用下拉并提示 |
| 「结账」 | 支付成功这一动作：`PayOrder` 中 `pending_payment → paid`（ADR-0014，唯一实际资金写路径）。取消订单不视为结账 |
| 「结账后自动待清理」 | 支付成功事务内，若该房间**已无任何未结账订单**，则把 `room_state` 置为 `cleaning`（幂等）；这是系统写入，走独立路径，不受「有单禁改」拦截 |
| 「一房多单何时清理」 | 用户确认「全部结清才置」：每次结账都检查一遍，仍有未结单则不动；最后一单结清时置 `cleaning`。因 ADR-0029 的占用投影优先，中间态展示仍为「使用中」，不产生误导 |
| 「结账触发点」 | 用户确认「整个房间的订单都支付完成才转」，落在支付成功写路径 + 全房无未结单检查，而非 `paid→completed`（系统无此端点） |
| 是否需要新权限点 | **不需要**。改状态仍属 `room.read` / `room.write`（ADR-0011 / ADR-0029） |
| 是否需要新端点 / 迁移 | **均不需要**。复用 `PATCH /rooms/{id}` 与已有 `room_state` 字段 |

## 备选方案

| 议题 | 方案 A（采用） | 方案 B | 不选 B 的原因 |
|---|---|---|---|
| 清理触发 | 支付事务内同步检查并投影 `cleaning` | 异步任务 / 定时扫描结账后房间 | 需求要求状态即时准确；异步会有一段「已结单但仍显示使用中」的窗口，且要引入任务表与重试机制，超出范围 |
| 一房多单 | 每次结账都查「房间是否还有未结单」，无则置 | 结账时无条件置 `cleaning` | 无条件置会在仍有未结单时把库状态改成 cleaning，虽被占用投影覆盖，但语义失真且取消后续单时会暴露错误状态 |
| 有单禁改 | 后端事务内 `EXISTS` 检查 + 前端禁用 | 仅前端禁用 | 前端约束可被直接调 API 绕过；B 端内部系统必须服务端兜底 |
| 清理状态回退 | 人工改回 free（打扫完成后手动） | 定时自动回 free | 无人确认的定时回退会在未打扫完时误置空闲；人工确认更符合现场流程 |
| 取消 / 退款触发 | 不触发清理 | 取消也置 cleaning | 取消未发生服务，无需清理；退款属资金冲正，与房间保洁无关 |

## 决策

### 1. 结账自动转待清理（后端 `PayOrder` 事务内）

复用 ADR-0029 §2 的未结账口径：`orders.status IN ('draft','open','pending_payment')`。

```sql
-- 新 Store 方法 markRoomCleaningIfIdle，在 PayOrder 事务内、releaseOrderCard 之后调用
SELECT EXISTS (
  SELECT 1 FROM orders
  WHERE shop_id=$1 AND room_id=$2
    AND status IN ('draft','open','pending_payment')
);                                   -- stillBusy=true 则直接返回，不改房间

UPDATE rooms SET room_state='cleaning', version=version+1, updated_at=now()
WHERE shop_id=$1 AND id=$2 AND status='active' AND room_state <> 'cleaning'
RETURNING public_id::text;           -- 无行则幂等返回
```

- 前置：订单必须绑定房间（`orders.room_id` 非空）；无房间绑定的订单直接跳过。
- 幂等：`room_state <> 'cleaning'` 条件 + 支付幂等键，重复支付/重放不会重复写。
- 乐观锁：`version=version+1`，与人工 `PATCH` 共用同一版本字段，避免旧版本覆盖系统写入。
- 审计：追加一条 `appendOrderAudit(action="room_state_changed", source="settlement")` 与一条 `appendOutbox(aggType="room", event="room.state_changed")`，携带房间与订单 public_id；沿用 ADR-0029「需要审计」口径，不新建房间审计表。
- 边界：不动 `orders` 金额、不动 `paid_amount`、不动退款逻辑（ADR-0013/0014 不变）。

### 2. 有未结单禁止手动改状态（后端 `PATCH /rooms/{id}`）

- 新增 `Store.RoomOccupied(ctx, q, shopID, roomID) (bool, error)`：同一 `EXISTS` 查询，可在事务内调用，避免读-写竞态。
- `UpdateRoom` handler 的 `runWrite` 闭包内：当请求包含 `room_state` 且 `RoomOccupied=true` 时，返回 `apierrors.New("ROOM_IN_USE", "房间使用中，不能修改状态")`（409，复用既有错误码，不新增）。
- 只拦截 `room_state` 字段；改类型 / 置顶 / 启停等其他字段不受影响（沿用 ADR-0029 的正交设计）。
- 系统写入（§1）走 `Store` 内部方法，不经过 handler 校验，因此结账自动置 `cleaning` 不受此拦截。

### 3. 首页卡片改状态（前端 `porch-console`）

- 房间卡片增加状态下拉（antd `Dropdown`），列出 5 个人工状态；`occupied=true` 或无 `room.write` 权限时禁用卡片下拉并提示原因。
- 提交调用 `roomsApi.update(shopId, public_id, { room_state, version })`，成功后 `refetch` 房间列表；沿用 ADR-0006 的 `X-Shop-Id` 与错误映射。
- 新增纯函数 `canEditRoomState(room, canWriteRoom)`（在 `src/shop/roomState.ts`）并配单测，保持 DA-01 纯函数约束。
- 状态展示逻辑不变：`finalRoomState` 仍按「停用 > 占用 > 人工状态 > 空闲」裁决（ADR-0029 §2）。

### 4. 明确不做（本期边界）

- 不做取消订单 / 退款触发清理；不做清理状态自动回退（由人工改回 free）。
- 不做新端点、新迁移、新权限点、新错误码。
- 不改 ADR-0029 的占用投影、分组、搜索与开单拦截逻辑。

## 影响与验证

- 受影响文件：`docs/decisions/0030-*.md`（新）、`docs/design/11-rooms-and-floors.md`（§10）、`internal/adapter/postgres/payments.go`、`internal/adapter/postgres/order_context.go`（或 rooms.go，新增 `RoomOccupied`）、`internal/adapter/http/handlers_rooms.go`、前端 `src/pages/HomePage.tsx`、`src/shop/roomState.ts`、`src/shop/roomState.test.ts`、`src/styles.css`。
- 验证：`go build/vet/test` 全绿；前端 `typecheck/lint/test/build` 全绿；schema 仍 17；API 冒烟覆盖：一房两单部分结账不转 / 全部结清转 cleaning、有单改 room_state 返回 409、无单改成功、无房单结账不报错、首页下拉仅无单可见。
- 回滚：本 ADR 仅改写路径行为，回滚代码即可；DB 无需回滚，已置的 `cleaning` 可人工改回。
