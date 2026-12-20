# ADR-0031 · 房间未结订单明细端点与首页点击弹窗

- 状态：Accepted（2026-12-09）
- 关联：[ADR-0003](0003-shop-level-isolation.md)（门店隔离）、[ADR-0006](0006-shop-context-and-switch.md)（门店上下文）、[ADR-0022](0022-order-card-binding-and-companion-groups.md)（订单-房间绑定）、[ADR-0028](0028-current-room-projection.md)（未结口径与读时投影范式）、[ADR-0029](0029-room-type-state-and-occupancy.md)（房间 `occupied` 投影）、[ADR-0030](0030-room-cleaning-on-settlement.md)（有单禁改状态）
- 影响分册：`design/03` §8 端点清单、`design/11` §11；**schema 版本不变（仍为 17）**

## 背景

首页房间卡片在 ADR-0029 后带 `occupied`（读时投影的"有未结单"布尔），但店员只能看到"使用中，不能开单"，无法从这个入口看到**房间里到底有哪些单据、做了什么项目、谁在执行**。用户提出：房间已有订单时，点击房间要弹出订单信息。

现状缺口：

- `GET /rooms` 只投影 `occupied` 布尔，没有订单列表，也没有明细。
- `GET /orders` 只支持 `status` 过滤与游标分页，**不能按房间过滤**，也没有 `lines`（列表端点刻意不带明细，见 design/03 §8）。
- `GET /orders/{id}` 带明细，但需要逐单调，且要先知道 `public_id`。
- 直接在前端按 `occupied` 拉全店订单再本地过滤既浪费带宽又违反 DA-01（无 N+1 / 无冗余拉取）。

## 理解澄清

| 概念 | 本 ADR 的定义 |
|---|---|
| "房间已有订单" | 与 ADR-0029 / ADR-0030 完全同口径：`orders.room_id = 该房间` 且 `status IN ('draft','open','pending_payment')` 且 `deleted_at IS NULL`。**已结账 / 已取消 / 已退款单不出现**。 |
| "订单信息" | 每单返回 `OrderDetail` 同形投影：单号、状态、总额、优惠、创建时间、房间/ID 卡/同行组引用 + `lines[]`（项目快照、数量、单价、金额、执行人快照）。不新增字段。 |
| 一房多单 | 全部未结单都返回，按 `created_at DESC, id DESC`（与 `ListOrders` 同序），前端逐单卡片展示。 |
| 点击行为 | `occupied=true` 的房间可点击 → 打开房间订单弹窗；无单房间点击行为**不变**，仍走 `OrderEntryModal` 开单。两者互斥，避免混淆。 |
| 权限 | 读订单数据要求 `order.read`（与 `GET /orders` 一致）；无权限者房间卡片不响应点击。房间状态下拉仍由 `room.write` 控制，二者正交。 |

## 备选方案

| 方案 | 优点 | 缺点 | 结论 |
|---|---|---|---|
| 扩展 `GET /rooms` 直接内联订单明细 | 零新增端点，一次请求拿全 | 房间列表会随订单/明细膨胀；`lines` 让列表重量不可控；`occupied` 布尔的成本优势丧失 | 不选 |
| 前端拉 `GET /orders` 本地按 `room_id` 过滤 + 逐单调详情 | 不动后端 | 违反 DA-01（N+1 + 冗余拉取），分页下可能漏单；无 `order.read` 时全店单都暴露给前端过滤 | 不选 |
| 新增 `GET /rooms/{roomId}/orders` 只读端点，返回未结单 + 明细 | 专职只读、按房间隔离、明细一次拿齐、`order.read` 可控 | 新增一个端点契约 | **采用** |

## 决策

### 1. 后端端点

- 新增 `GET /api/v1/shops/{shopId}/rooms/{roomId}/orders`（`roomId` 为房间 `public_id`）。
- 权限：`order.read`；租户/门店隔离走 `Current(c).ShopID` + 路径 `shopId` 双层，房间与订单查询均带 `shop_id`。
- `Store.ListRoomOrders(ctx, q, shopID, roomPublicID)`:
  1. 先按 `shop_id + public_id` 解析房间内部 id，房间不存在 → 空数组（与"无单房间"一致，不泄漏存在性差异）；
  2. 查 `orders` where `shop_id=$1 AND room_id=$2 AND status IN ('draft','open','pending_payment') AND deleted_at IS NULL`，order by `created_at DESC, id DESC`，用现有 `orderCols` / `scanOrder` 投影；
  3. 一次查出这批订单的 `lines`（`WHERE shop_id=$1 AND order_id=ANY($2)`），按 order id 在内存分组挂到各单，**无 N+1**（DA-01）；明细查询与 `OrderDetail` 同列同序。
- 响应：`ok(c, 200, orders, nil)`，即 `{data:[...], meta}`；空房间返回空数组（非 404）。
- 复用 `idx_orders_shop_room` 索引；不新增迁移、不改 schema。

### 2. 前端

- `ordersApi.listByRoom(shopId, roomPublicId)`；`queryKeys.roomOrders(shopId, roomId)`。
- 新组件 `RoomOrdersModal`：无写操作，纯展示。每张订单一个卡片：单号 / 状态（复用 `STATUS_OPTIONS` 文案）/ 总额 / 创建时间 + 明细表（项目名快照、数量、单价、金额、执行人快照）；金额为固定小数字符串，用 `formatCNY` 展示。
- `HomePage`：`canOpenRoom`（无单）保持原开单逻辑；新增 `canViewRoomOrders(room, canReadOrder)` 纯函数——`occupied && canReadOrder` 时卡片可点击打开订单弹窗。两张弹窗互斥，同一房间不会同时打开。
- 卡片提示文案：`occupied` 时由"使用中，不能开单"改为"点击查看 N 张单据"（N 由端点返回，等待期间用"使用中"占位）。
- 无 `order.read` 时 `occupied` 卡片不可点、提示"无权限查看订单"。

### 3. 边界

- 本端点是**只读投影**：不改变任何订单/房间状态，不触发审计或 outbox。
- 与 ADR-0030 的"有单禁改状态"叠加：`occupied` 房间的 `···` 状态下拉仍禁用，但**卡片主体点击可看单**——互不干扰（下拉按钮 `stopPropagation`）。
- 已结账转 `cleaning` 后房间无未结单，端点返回空，点击回到开单逻辑；如需查看历史单仍走订单列表页。

## 增补（2026-12-09）：按手牌合并勾选与跨房手牌隔离

用户细化弹窗交互：勾选框只显示**手牌（ID 卡）名称**；同一手牌下的多张订单合并为一个勾选单元；若该手牌同时被**本店其他房间的未结单**占用，则把这些单据隔离到另一组展示，不与本房间单据混在一起。

理解澄清（用户拍板）：

| 概念 | 定义 |
|---|---|
| "本房间手牌" | 当前房间未结单里出现的手牌，且**没有**同时被其他房间的未结单占用。 |
| "非本房间手牌"（隔离） | 当前房间未结单里出现的手牌，**同时**也被其他房间的未结单占用；该手牌下的所有单据归入隔离组。 |
| 判定口径 | 按"当前房间订单出现"取手牌集合；跨房与否看同一 `card_id` 是否在别的 `room_id` 下还有未结单。无 `card_id` 的单据不参与跨房判定。 |
| 隔离语义 | 仅**展示分组**，不改订单/房间状态，不写审计或 outbox；"隔离"不是权限或数据过滤，两组单据都完整可见、都可勾选。 |

契约变更（**schema 仍为 17，无新迁移**）：

- `GET /rooms/{roomId}/orders` 响应中每张订单新增 `card_cross_room: boolean`（`omitempty`，默认省略）——该单绑定手牌是否被本店其他房间未结单占用，与房间 `occupied`/未结口径完全同谓词（`status IN ('draft','open','pending_payment')`、`deleted_at IS NULL`、`shop_id` 相同、`room_id` 不同）。
- 既有端点不受影响：该字段为场景字段，未计算时省略；沿用 `Order` 场景 DTO 的 `omitempty` 模式（与 `lines` 一致），不新增实体关联（DA-01）。
- 后端实现：`Store.ListRoomOrders` 在取到本房订单后，收集非空 `card_id`，一次 `SELECT DISTINCT card_id ... room_id<>$roomID ...` 批量取跨房手牌集合，在内存给订单打标；一次查询，无 N+1。

前端（ADR-0031 原 §2 的增量）：

- `RoomOrdersModal` 按 `card.public_id` 把订单聚合为"手牌组"，勾选框只显示手牌 `name`（用 `code` 辅助区分）；同手牌多单共用一个勾选框。
- 手牌组按 `card_cross_room` 分成"本房间"与"非本房间（已隔离）"两段展示，隔离段加警示样式；无卡单据归入本房间段并标注"未绑卡"。
- 默认全部勾选；取消勾选即把该手牌所有单据的明细从合并表移除，重新勾选则合入；切换房间/重开弹窗恢复全选。合并明细表增加"来源手牌"与"来源订单"列，金额合计按已勾选订单定点求和。

## 增补（2026-12-09）：统一房间入口为开单页

用户要求"订单详情跟开单页面是同一个页面，以开单页面为准"。原 §2 的"有单开只读弹窗、无单才开开单页"两套弹窗**作废**，改为：

- 首页点房间只有**一个入口**：开单页（`OrderEntryModal`）。该页顶部内嵌"手牌组"面板（`RoomCardGroupsPanel`，原只读弹窗能力迁移而来），展示本房间未结订单并按手牌分组、勾选合并明细；下方仍是开单表单。
- 权限：`order.write` 打开完整页（手牌组 + 开单表单 + 提交）；只有 `order.read` 时同一页进入只读模式（只显示手牌组，无 ID 卡选择/明细/提交，标题"房间订单"）。两者都无则不响应点击。
- 纯函数 `roomClickMode` 返回值由 `view-orders`/`open-entry` 改为 `entry`/`view`/`none`：`billable && order.write → entry`；否则 `occupied && order.read → view`；其余 `none`。可写用户对**使用中房间**也可进入开单页继续加单（ADR-0022 房间非锁）。
- 独立只读组件 `RoomOrdersModal` 移除；后端端点与 `card_cross_room` 字段不变，schema 仍 17。
- 只读投影语义不变：开单页不因"看单"而写任何状态、审计或 outbox。

## 增补（2026-12-09）：合并明细不独立成块，并入开单页「明细」

用户要求"不需要单独将合并明细加进去，就把合并明细放明细就行，包括有明细的功能"。即原 §2 增补里，手牌组面板内部自带一张"合并明细"表的结构**作废**，改为：

- `RoomCardGroupsPanel` 只负责"选手牌"：手牌分组勾选（全选 / 分组两段 / 隔离段）+ 头部统计（已选手牌数、单据数、单据合计），**不再渲染自己的明细表**；勾选结果的明细行通过 `onLinesChange` 上报给开单页。
- 开单页把两处明细合成**一张表**（`明细` 区）：已勾选手牌的既有明细行（只读）在前，本次新加的明细行在后。来源列沿用"来源手牌 + 来源订单"，新增行标"本次新增"；既有行数量/执行人只读、无删除按钮，新增行仍可改数量、选执行人、删除。
- 添加明细能力不变：`添加服务员 / 添加服务 / 添加商品 / 搜索项目` 仍在同一表头上方，新增行直接追加进这张表。
- 合计口径：表尾显示"已有 N 项 ¥A · 本次新增 M 项 ¥B → 合计 ¥A+B"，金额均按明细行定点求和；提交仍只提交本次新增行组成的订单（既有单据不动）。
- 只读模式（仅 `order.read`）仍显示同一张明细表，但无添加按钮、无提交，说明文案改为"可查看手牌组与明细"。
- 纯函数 `mergedLinesOfOrders`（`shop/roomOrderGroups.ts`）负责把订单的 `lines` 摊平并贴上手牌名 / 单号，含单测；无新增端点、无 schema 变更（仍 17）。

## 影响与验证

- `go build/vet/test`、`go test ./...` 全绿；前端 typecheck/lint/test/build 全绿。
- 真实 API 冒烟：无单房间 → `data: []`；一房多单 → 全部未结单 + `lines`；已结账/取消单不出现；跨店 `roomId` 不串数据。
- 浏览器实测：有单房间点击弹窗展示明细、明细金额与订单页一致；无单房间点击仍打开开单弹窗；`···` 改状态下拉与卡片点击不冲突。
- 跨房冒烟：同一手牌在两间房各有未结单时，两间房弹窗都带 `card_cross_room=true` 并显示隔离分组；把别房那单结算后该字段恢复缺省、隔离分组消失。
