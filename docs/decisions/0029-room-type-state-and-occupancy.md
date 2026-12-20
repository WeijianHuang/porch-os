# ADR-0029 · 房间类型、人工状态与订单占用读时投影

- 状态：Accepted（2026-12-09）
- 关联：[ADR-0003](0003-shop-level-isolation.md)（仅 `shop_id` 一层隔离）、[ADR-0008](0008-design-freeze-and-nq-resolutions.md)（冻结后先改设计再改代码）、[ADR-0011](0011-rooms-and-floors.md)（房间实体；本 ADR 复审并扩展其"不做占用状态机"边界）、[ADR-0022](0022-order-card-binding-and-companion-groups.md)（`orders.room_id` 绑定、一房多单不互斥）、[ADR-0028](0028-current-room-projection.md)（读时投影范式与未结账口径）
- 影响分册：修订 `design/11-rooms-and-floors.md`（§2 字段 / §4 契约 / §5 投影）、`design/02` 表字段、`design/03` DTO
- 迁移：新增 `migrations/00017_room_type_state_and_occupancy.sql`（`rooms` 加三列）；`EXPECTED_SCHEMA_VERSION` 由 16 → **17**

## 背景

首页房间看板需要按效果图呈现：房间按类型分组（如「沐足房(空15/总18)」「按摩房(空7/总10)」），并按状态着色（空闲 / 置顶 / 预约 / 未安排 / 使用中 / 待清理 / 维修中）。当前 `rooms` 只有 `active/inactive` 启停语义（ADR-0011 明确不做占用状态机），订单虽已绑房间（ADR-0022），但没有反向投影到房间卡片。

用户需求经澄清为三点：① 状态由「房间上是否有未结账订单」驱动（读时投影，不落库）；② 房间另可被人工设置为其他状态；③ 房间按类型分组。

本 ADR 是 ADR-0008 冻结后的**第二十一次受控扩展**，不推翻 ADR-0001–0028 的任何条款；它触发并满足 ADR-0011 §复审条件「需要房间占用状态机或与单据绑定」，把"占用"以**读时投影**方式实现，而非落库状态机。

## 理解澄清

| 说法 | 准确含义 |
|---|---|
| 「带订单信息就变更状态」 | 房间存在至少一张**未结账**订单绑定时，卡片显示「使用中」；这是读时投影，不写回 `rooms` |
| 「未结账」 | 沿用 ADR-0028 口径：`orders.status IN ('draft','open','pending_payment')`；已支付/完成/取消/退款均不算占用 |
| 「房间还能设置为其他状态」 | 房间有一个独立的人工状态字段 `room_state`，与启停 `status`、订单占用三者正交 |
| 「房间类型分组」 | 房间新增 `room_type` 自由文本字段（店员填「沐足房」「按摩房」等），首页按类型分组；不是枚举、不建 types 表 |
| 「置顶」 | 独立布尔标记 `pinned`，与状态正交：置顶只影响排序/强调，不改变状态语义 |
| 「空 X / 总 Y」 | 分组标题里的统计：总数=该类型房间数，空数=最终状态为「空闲」的房间数；前端纯函数计算 |
| 是否需要新权限点 | **不需要**。改类型/状态/置顶属于 `room.write`，投影只读属于 `room.read` |
| 是否需要新端点 | **不需要**。只扩展 `GET/POST/PATCH rooms` 的请求/响应字段 |
| 一房多单 | 沿用 ADR-0022：一房可同时多张活跃单，不互斥；占用只看「是否存在至少一张」 |

## 备选方案

| 议题 | 方案 A（采用） | 方案 B | 不选 B 的原因 |
|---|---|---|---|
| 占用状态存放 | 读时投影 `occupied`（一条聚合 SQL），不落库 | 给 `rooms` 加 `occupied` 列，开单/结账时维护 | 常驻列会在结账/取消后变陈旧，需写路径维护且与 ADR-0022 一房多单冲突；本需求只需读时回答"此刻是否占用" |
| 人工状态建模 | `rooms.room_state` 文本 + CHECK（非枚举） | PG ENUM | 与 ADR-0027 一致，CHECK 便于演进，不加新 schema 对象 |
| 类型建模 | `rooms.room_type` 自由文本，前端按首次出现分组 | 独立 `room_types` 表 + 外键 | 需求只要分组标题，自由文本足够；独立表引入 CRUD 与空组处理，超出范围 |
| 置顶 | 独立 `pinned` 布尔 | 复用 `room_state='pinned'` | 置顶与状态正交（占用中的房间也可置顶），合并会让语义互斥 |
| 待清理来源 | 人工设置 | 结账后自动置 `cleaning` | 自动触发要动支付写路径、冲击资金域与 ADR-0013/0014；本 ADR 不做 |

## 决策

### 1. 数据模型（迁移 `00017`，schema 16 → 17）

```sql
ALTER TABLE rooms
  ADD COLUMN room_type  text NOT NULL DEFAULT '',
  ADD COLUMN room_state text NOT NULL DEFAULT 'free',
  ADD COLUMN pinned     boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT ck_rooms_room_state CHECK (room_state IN ('free','reserved','unassigned','cleaning','maintenance')),
  ADD CONSTRAINT ck_rooms_room_type  CHECK (character_length(btrim(room_type)) <= 40);
```

- `room_state` 取值与展示：`free`=空闲、`reserved`=预约、`unassigned`=未安排、`cleaning`=待清理、`maintenance`=维修中。
- 「使用中」不是 `room_state` 的取值，而是 `occupied=true` 的投影结果，优先级高于 `room_state`。
- `room_type` 默认空串表示"未分类"；空串房间前端归入「未分组」。
- `pinned` 不影响任何状态判定，仅供前端排序/强调。

### 2. 领域规则（`internal/domain/room`）

```go
const (
    StateFree        = "free"
    StateReserved    = "reserved"
    StateUnassigned  = "unassigned"
    StateCleaning    = "cleaning"
    StateMaintenance = "maintenance"
)
func ValidState(s string) bool // 上述五个之一
```

最终展示状态是**前端纯函数**（不回写后端）：
```
if status == inactive        -> disabled   （灰色弱化）
else if occupied             -> occupied   （橙色，覆盖人工状态）
else if room_state != free   -> room_state  （对应颜色）
else                         -> free        （绿色）
```
`pinned` 作为附加标记叠加，不改变上述取舍。

### 3. 后端投影（不新增端点）

- `Room` DTO 增量：`room_type`、`room_state`、`pinned`、`occupied`（bool，读时算）；`Room` 保持扁平，无实体图（ADR-0002 / DA-01）。
- `ListRooms` 与 `RoomByPublicID` 用一条带相关子查询的 SELECT 投影 `occupied`：

```sql
SELECT r.public_id::text, r.floor, r.code, r.name, r.status,
       r.room_type, r.room_state, r.pinned,
       EXISTS (
         SELECT 1 FROM orders o
         WHERE o.shop_id = r.shop_id AND o.room_id = r.id
           AND o.status IN ('draft','open','pending_payment')
       ) AS occupied,
       r.version, r.created_at, r.updated_at, r.id
FROM rooms r
WHERE r.shop_id = $1
ORDER BY r.floor DESC, r.code ASC
```

- 子查询走 `idx_orders_shop_room`（ADR-0022 已建），无 N+1；`EXISTS` 遇一房多单短路，不受多单影响。
- `POST /rooms` 请求体增量可选 `{room_type?, room_state?, pinned?}`；`PATCH /rooms/{id}` 请求体增量可选同名字段，仍要求 `version`、仍要求至少一个可改字段。
- 校验：`room_state` 非法 → `400 INVALID_ARGUMENT`；`room_type` 超长/纯空白 → `400 INVALID_ARGUMENT`；`pinned` 为布尔。复用冻结错误码，不新增。
- 权限：不变（`room.read` / `room.write`），沿用 ADR-0011。

### 4. 前端（`porch-console`）

- `Room` 类型增量 `room_type` / `room_state` / `pinned` / `occupied`。
- 新增纯函数 `groupByType(rooms)` 与 `finalRoomState(room)`（分别在 `src/shop/roomGroup.ts` 与 `src/shop/roomState.ts`），并配单测；`groupByFloor` 保留供房间管理页使用。
- 首页房间区改为按类型分组，标题显示「{类型}(空 X/总 Y)」，带房号搜索框；状态色表与图例覆盖 8 种展示态（含停用）；点击「使用中」房间禁止开单。
- 房间管理页表单与卡片增加类型 / 状态 / 置顶的编辑入口。
- 沿用 ADR-0006：所有请求带 `X-Shop-Id`；缓存键含 `shop_id`。

### 5. 明确不做（本期边界）

- 不做房间占用/预订状态机落库；不做一房一单互斥（ADR-0022 不变）。
- 不做结账后自动转「待清理」（需改资金写路径，另立 ADR）。**2026-12-09 更新：本条已由 [ADR-0030](0030-room-cleaning-on-settlement.md) 复审并实现，在该 ADR 中于支付成功事务内投影 `cleaning`，不改金额语义。**
- 不做 `room_types` 表、类型 CRUD、按房间筛选订单、房间平面图 / 图腾。
- 不给 `occupied` 建索引或物化视图；规模增大后若性能不足，另立 ADR 评估。

## 影响与验证

- 受影响文件：`migrations/00017_*.sql`、`.env.example`（版本 17）、`internal/domain/room/room.go`、`internal/adapter/postgres/rooms.go`、`internal/adapter/http/handlers_rooms.go`、前端 `src/api/types.ts` / `src/api/rooms.ts` / `src/pages/HomePage.tsx` / `src/pages/RoomsPage.tsx` / `src/shop/roomGroup.ts` / `src/shop/roomState.ts` / `src/styles.css`。
- 验证：`go build/vet/test` 全绿；前端 `typecheck/lint/test/build` 全绿；`go run ./cmd/job migrate` 后 `/ready` 校验版本 17；API 冒烟确认无订单房间 `occupied=false`、有未结账订单房间 `occupied=true`、人工状态与置顶可写可读；浏览器实测分组、着色、搜索与开单拦截。

## 对 design/11 的契约增量（本节即该分册的第 9 节）

- §3 表结构：`rooms` 在 v6 基础上由迁移 `00017` 追加 `room_type text NOT NULL DEFAULT ''`、`room_state text NOT NULL DEFAULT 'free'`、`pinned boolean NOT NULL DEFAULT false`，并加 `ck_rooms_room_state` / `ck_rooms_room_type`；`EXPECTED_SCHEMA_VERSION` 由 16 → 17。
- §4 端点：`GET/POST/PATCH rooms` 的 DTO 增量上述三字段 + 只读 `occupied`；`POST` 请求体可选三字段，`PATCH` 请求体可选三字段且仍要求 `version` 与至少一个可改字段。错误码不新增，非法 `room_state` / 超长 `room_type` 归 `400 INVALID_ARGUMENT`。
- §5 事务：`occupied` 为读时投影、不写入、不占版本；人工三字段随原 `UPDATE ... WHERE version=$n` 同事务写。
- §6 流程：房间最终展示态由前端纯函数按「停用 > 占用 > 人工状态 > 空闲」裁决，`pinned` 正交叠加；不在后端计算展示态。
