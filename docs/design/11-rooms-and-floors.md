# 前期系统架构详细设计 · 11 房间与楼层

> 上游：[ADR-0002](../decisions/0002-go-backend-stack.md)（SQL 优先、无实体图）、[ADR-0003](../decisions/0003-shop-level-isolation.md)（只有 `shop_id` 一层隔离）、[ADR-0006](../decisions/0006-user-shops-and-current-shop.md)（当前门店请求期上下文）、[ADR-0008](../decisions/0008-design-freeze-and-nq-resolutions.md)（设计冻结）、[ADR-0011](../decisions/0011-rooms-and-floors.md)（第三次受控扩展：房间与楼层）、[ADR-0022](../decisions/0022-order-card-binding-and-companion-groups.md)（第十四次受控扩展：订单绑定房间，修订本册「不与单据绑定」边界）。本册与 `00`–`10` 同为契约基线。

## 1. 需求与范围

门店可维护多个房间；每个房间归属单一门店，并带一个**楼层**属性用于区分与分组；房间有房间号（门店内唯一）与名称；房间可启停。楼层是房间上的标量属性，不是实体；按楼层分区展示由前端完成。

| 在范围内 | 不在范围内 |
|---|---|
| 房间定义（房间号 / 名称 / 楼层 / 启停）的增删改查 | `floors` 表与楼层 CRUD |
| 楼层作为房间整数属性（`-5..200`，可负表示地下） | 楼层自定义名称 / 平面图 / 排序权重 |
| 列表按 `floor, code` 升序返回，前端按楼层分组 | 房间占用 / 预订 / 清洁状态机 |
| 房间与订单绑定（`orders.room_id`，ADR-0022；提交结账前必须绑定） | 按房间筛选订单 / 同房间活跃单互斥（未接受） |
| 房间号门店内唯一、版本乐观锁、幂等写 | 房间与队列 / 服务人员绑定 |
| 房间管理前端页面（按楼层分区的卡片） | 容纳人数 / 面积 / 设备属性、按楼层统计看板 |

## 2. 领域模型（概念层）

- **Room（房间）**：B 类门店实体。字段：`public_id`、`shop_id`、`floor`（整数，`-5..200`）、`code`（房间号，店内唯一）、`name`（房间名称，非空）、`status`（`active` / `inactive`）、`version`、`created_at`、`updated_at`。
- **Room ↔ Order（ADR-0022）**：房间 1:N 订单，**同一房间允许同时存在多张活跃订单**（多个客人同房，各自开单）；房间不参与「当前是否占用」判定，不做互斥唯一约束。客人分开买单时各单独立支付，合并买单时把多单放进同一同行组（`companion_groups`），组只做同屏结算编排。

不变量（领域纯函数可脱库单测，见 `internal/domain/room`）：

1. `floor` 在 `-5..200` 之间；
2. `code`、`name` 去空白后非空；
3. 同一门店内 `code` 不重复（数据库唯一约束兜底）；
4. `status` 仅 `active` / `inactive`；
5. 楼层不是实体：无 `floors` 表、无 `floor_id`，可见楼层由现有房间的 `floor` 值推导；
6. `PATCH` 至少改一个字段，`version` 必填且匹配，否则 `409 VERSION_CONFLICT`。

前端纯函数（`src/shop/roomGroup.ts`）：`groupByFloor(rooms)` 按 `floor` 降序分组、组内按 `code` 升序；`floorLabel(floor)` 仅做展示格式化（`1`→`1F`、`-1`→`B1`、`0`→`GF`），不回写后端。

## 3. 数据库设计

迁移 `00006_rooms.sql`（结构 + 权限点），`EXPECTED_SCHEMA_VERSION` 为 `6`。

```sql
CREATE TABLE rooms (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  public_id  uuid        NOT NULL DEFAULT uuidv7(),
  shop_id    bigint      NOT NULL REFERENCES shops(id),
  floor      integer     NOT NULL,
  code       text        NOT NULL,
  name       text        NOT NULL,
  status     text        NOT NULL DEFAULT 'active',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  version    integer     NOT NULL DEFAULT 0,
  CONSTRAINT uq_rooms_public_id UNIQUE (public_id),
  CONSTRAINT uq_rooms_shop_code UNIQUE (shop_id, code),
  CONSTRAINT uq_rooms_shop_id_id UNIQUE (shop_id, id),  -- 迁移 00011 补，供 orders 复合外键引用（ADR-0022）
  CONSTRAINT ck_rooms_floor  CHECK (floor BETWEEN -5 AND 200),
  CONSTRAINT ck_rooms_code   CHECK (length(btrim(code)) > 0),
  CONSTRAINT ck_rooms_name   CHECK (length(btrim(name)) > 0),
  CONSTRAINT ck_rooms_status CHECK (status IN ('active','inactive'))
);
CREATE INDEX idx_rooms_shop_floor_code ON rooms (shop_id, floor, code);
```

- 读查询以 `shop_id` 前导命中索引；`ORDER BY floor ASC, code ASC` 直接命中 `idx_rooms_shop_floor_code`，无额外排序。
- `floor` 是标量列，无外键；但 `orders.room_id` 通过复合外键 `(shop_id, room_id)` 引用本表（ADR-0022），因此迁移 `00011` 补 `uq_rooms_shop_id_id` 作为被引用键。
- 不建视图、不用 RLS、不加 `tenant_id`（ADR-0002 / 0003）。

## 4. 接口契约

`{shopId}` / `{roomId}` 均为 `public_id` 字符串。所有端点带 `X-Shop-Id`；写操作带 `Idempotency-Key`；响应沿用统一 `{data, meta, page?}` 信封。

| 方法与路径 | 说明 | 状态码 |
|---|---|---|
| `GET /api/v1/shops/{shopId}/rooms` | 房间列表，按 `floor, code` 升序 | 200 |
| `POST /api/v1/shops/{shopId}/rooms` | 新建：`{floor, code, name}` | 201 |
| `GET /api/v1/shops/{shopId}/rooms/{roomId}` | 房间详情 | 200 / 404 |
| `PATCH /api/v1/shops/{shopId}/rooms/{roomId}` | 修改：`{floor?, code?, name?, status?, version}` | 200 / 400 / 404 / 409 |
| `DELETE /api/v1/shops/{shopId}/rooms/{roomId}` | 删除房间；被订单引用时 `409 ROOM_IN_USE`（ADR-0022） | 204 / 404 / 409 |

错误码复用冻结表（`design/03` §4）：越店 / 无权限 `403 PERMISSION_DENIED`、缺 `X-Shop-Id` `400 SHOP_CONTEXT_REQUIRED`、不存在 `404 NOT_FOUND`、房间号冲突 `409 CONFLICT`、楼层越界或名称空白 `400 INVALID_ARGUMENT`、版本冲突 `409 VERSION_CONFLICT`；ADR-0022 新增 `409 ROOM_IN_USE`（被订单引用，不可删除）。

扁平 DTO（无嵌套实体图）：

- `Room`：`public_id / floor / code / name / status / version / created_at / updated_at`。
- 列表与详情同构（房间无子集合），不嵌楼层实体、不嵌队列 / 人员。

## 5. 事务与幂等

- 写操作走 `IdempotentWrite`（业务写入与幂等记录同事务提交，DP-07）；同幂等键重放返回首次结果。
- 版本号 `version` 用于 `PATCH` 乐观锁：`UPDATE ... WHERE id=$1 AND shop_id=$2 AND version=$6`，影响 0 行 → `409 VERSION_CONFLICT`。
- 唯一约束 `(shop_id, code)` 捕获房间号重复 → `409 CONFLICT`；`floor` 越界 / 空白字段由领域纯函数前置校验 → `400 INVALID_ARGUMENT`。
- 删除房间：无业务级联（不自动解绑订单）；`orders.room_id` 外键 `RESTRICT`，存在引用时 `DELETE ... WHERE id AND shop_id` 触发 FK 约束错误（SQLSTATE 23503）→ `409 ROOM_IN_USE`（ADR-0022）。

## 6. 关键流程

**F-14 房间加载与楼层分组**：进入房间页 → 带 `X-Shop-Id` 拉 `GET /shops/{shopId}/rooms`（按 `floor, code`）→ 前端 `groupByFloor` 按 `floor` 降序分组、组内按 `code` 升序 → 每个楼层分区显示楼层标签与房间卡片。切换门店按 ADR-0006 取消在途、失效 `shop-scope` 缓存并重拉。

**F-15 房间新建 / 编辑 / 启停**：填写楼层、房间号、名称 → `POST` / `PATCH`（带 `version`）→ 409 时提示冲突并重取详情；成功后失效本店 `rooms` 查询键。启停为 `PATCH {status, version}`，停用房间仍在列表弱化展示。

## 7. 可观测与测试

- 指标沿用 `design/07` 的通用 HTTP / DB 指标，不新增房间专属指标。
- 单测（后端）：楼层范围校验、房间号 / 名称空白校验、`status` 合法性；前端：楼层分组顺序、`floorLabel` 格式化、停用房间保留。
- 集成测试（PG 18.7）：一店两房间同号被拒、不同店同号允许、楼层越界被拒、升级 / 降级、`version` 乐观锁、迁移 up/down/up 与 v5→v6。
- 冒烟：登录后进入房间页、建房间（楼层 + 房间号 + 名称）、编辑楼层与名称、启停、删除、旧 `version` 修改 409、越店请求 403、缺 header 400。

## 8. 通用化边界

只用通用词 `room` / `floor` / `code`；不含占用状态、预订、清洁、容纳人数、面积、设备、业绩等业务规则。与既有冻结契约一致：单币种 CNY、UTC+8（`timestamptz` / UTC 传输）、不归档、不打印、不离线、无门店组、无 tenant、当前门店请求期上下文。

## 9. 房间类型、人工状态与订单占用投影（ADR-0029，schema 17）

迁移 `00017_room_type_state_and_occupancy.sql` 在本表 v6 之上追加三个字段，并把 `EXPECTED_SCHEMA_VERSION` 由 16 升为 17：

```sql
ALTER TABLE rooms
  ADD COLUMN room_type  text NOT NULL DEFAULT '',
  ADD COLUMN room_state text NOT NULL DEFAULT 'free',
  ADD COLUMN pinned     boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT ck_rooms_room_state CHECK (room_state IN ('free','reserved','unassigned','cleaning','maintenance')),
  ADD CONSTRAINT ck_rooms_room_type  CHECK (character_length(btrim(room_type)) <= 40);
```

- 三个正交维度：`status`（active/inactive 启停，ADR-0011）、`room_state`（free/reserved/unassigned/cleaning/maintenance 人工状态）、`pinned`（置顶标记）、以及读时投影 `occupied`（是否有未结账订单绑定，不落库）。
- 「使用中」不是 `room_state` 取值，而是 `occupied=true` 的展示结果，优先级高于 `room_state`；最终展示态由前端纯函数按「停用 > 占用 > 人工状态 > 空闲」裁决，`pinned` 正交叠加。
- `GET/POST/PATCH rooms` 的 DTO 增量 `room_type / room_state / pinned / occupied`（前三个可写，`occupied` 只读）；`POST` 请求体可选三字段，`PATCH` 可选三字段且仍要求 `version` 与至少一个可改字段；非法 `room_state` / 超长 `room_type` → `400 INVALID_ARGUMENT`，错误码不新增。
- `ListRooms` / `RoomByPublicID` 用 `EXISTS (SELECT 1 FROM orders WHERE o.shop_id=r.shop_id AND o.room_id=r.id AND o.status IN ('draft','open','pending_payment'))` 投影 `occupied`，复用 `idx_orders_shop_room`，无 N+1，一房多单短路。
- 未结账口径沿用 ADR-0028；本期不做占用状态机落库、不做一房一单互斥、不做结账自动转待清理、不做 `room_types` 表；详见 [ADR-0029](../decisions/0029-room-type-state-and-occupancy.md)。

## 10. 结账转待清理与有单禁改（ADR-0030，2026-12-09）

- 用户新需求经 ADR-0030 复审并扩展 ADR-0029 §5 边界：结账后房间自动转「待清理」、有未结账订单时人工禁改状态、首页卡片下拉改状态；**schema 保持 17，无新迁移**。
- 结账触发：`PayOrder` 支付成功（`pending_payment → paid`）事务内、释放卡牌之后，检查该房间是否还有 `status IN ('draft','open','pending_payment')` 的订单；无则 `UPDATE rooms SET room_state='cleaning', version=version+1`（幂等，`room_state<>'cleaning'` 条件），并追加审计 `room_state_changed`（source=settlement）与 outbox `room.state_changed`。取消订单 / 退款不触发；清理状态由人工改回 `free`。
- 一房多单（ADR-0022）：每次结账都检查一遍，仍有未结单不改；最后一单结清才置 `cleaning`。中间态因 `occupied` 投影优先，展示仍为「使用中」。
- 有单禁改：`PATCH /rooms/{id}` 请求含 `room_state` 时，事务内 `EXISTS` 检查未结单，有则返回 `409 ROOM_IN_USE`（复用既有错误码，不新增）；仅拦截 `room_state`，类型 / 置顶 / 启停不受影响。系统写入走 Store 内部方法，不受此拦截。
- 前端：首页房间卡片加状态下拉（5 个 `room_state` 人工态），`occupied` 或无 `room.write` 时禁用并提示；新增纯函数 `canEditRoomState(room, canWriteRoom)`；`finalRoomState` 优先级不变。
- 细节与取舍见 [ADR-0030](../decisions/0030-room-cleaning-on-settlement.md)。

## 11. 房间未结订单明细端点与首页点击弹窗（ADR-0031，2026-12-09）

- 用户新需求：首页房间已有订单时点击要弹出订单信息。经 [ADR-0031](../decisions/0031-room-order-detail-endpoint.md) 定案：**schema 保持 17，无新迁移**，新增一个只读端点。
- 端点：`GET /api/v1/shops/{shopId}/rooms/{roomId}/orders`（`order.read`），返回该房间 `status IN ('draft','open','pending_payment')` 且未软删的订单，每单带 `lines[]`，按 `created_at DESC, id DESC`；空房间返回 `[]` 而非 404。房间不存在也返回空数组（不泄漏存在性差异）。
- 实现：`Store.ListRoomOrders` 先由 `shop_id + public_id` 解析房间内部 id，查订单复用 `orderCols` / `scanOrder`，再一次性 `order_id=ANY(...)` 批量取 `lines` 在内存分组（无 N+1，DA-01）；复用 `idx_orders_shop_room`。只读投影，不改状态、不写审计 / outbox。
- 未结口径与 ADR-0029 `occupied` / ADR-0030 结账检查**完全同口径**；已结账 / 取消 / 退款单不出现。
- 前端：新增 `ordersApi.listByRoom` + `queryKeys.roomOrders` + `RoomOrdersModal`（内嵌明细，纯展示）；首页 `occupied` 房间点击弹窗、无单房间点击仍开单（二者互斥）；`···` 状态下拉与卡片点击正交（下拉 `stopPropagation`）；无 `order.read` 时卡片不响应点击。
- 增补（2026-12-09，按手牌合并勾选与跨房隔离）：端点每单新增 `card_cross_room: boolean`（`omitempty`）——该单手牌是否被本店其他房间未结单占用；后端一次 `SELECT DISTINCT card_id ... room_id <> 本房` 批量打标，无 N+1，**schema 仍为 17**。前端弹窗把订单按 `card.public_id` 聚合成手牌组，勾选框只显示手牌名称；手牌组按 `card_cross_room` 分成"本房间"与"非本房间（已隔离）"两段，勾选控制合并明细表，明细加来源手牌/来源订单列。隔离仅展示分组，不改状态、不写审计/outbox。详见 [ADR-0031 增补](../decisions/0031-room-order-detail-endpoint.md)。
- 增补（2026-12-09，统一入口为开单页）：首页点房间统一打开开单页 `OrderEntryModal`，其顶部内嵌"手牌组"面板 `RoomCardGroupsPanel`（原只读弹窗能力迁移），下方保留开单表单；独立只读弹窗 `RoomOrdersModal` 移除。权限：`order.write` → 完整页；仅 `order.read` → 同页只读模式（标题"房间订单"）；`roomClickMode` 改为 `entry`/`view`/`none`。可写用户对使用中房间也可进入继续加单（房间非锁，ADR-0022）。端点与 `card_cross_room` 不变，schema 仍 17。
- 增补（2026-12-09，合并明细并入「明细」）：手牌组面板只做勾选与统计，不再自带"合并明细"表；已勾选手牌的既有明细行通过 `onLinesChange` 交给开单页，与本次新增行合成**一张明细表**——既有行只读（带来源手牌/单号），新增行可编辑可删除，添加服务/商品的能力在同一表头保留；表尾按"已有 + 本次新增 = 合计"定点求和，提交仍只含本次新增行。纯函数 `mergedLinesOfOrders` 负责摊平订单行并标注来源。端点与 schema 不变。
- 细节与取舍见 [ADR-0031](../decisions/0031-room-order-detail-endpoint.md)。

返回 [00 总览](00-overview.md) 查看完整分册地图与已关闭的 OQ / NQ 清单。
