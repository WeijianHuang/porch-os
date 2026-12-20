package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/squirrel"
	"github.com/WeijianHuang/porch-os/internal/domain/money"
	domorder "github.com/WeijianHuang/porch-os/internal/domain/order"
	"github.com/WeijianHuang/porch-os/internal/domain/servicestaff"
	apierrors "github.com/WeijianHuang/porch-os/internal/platform/errors"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Order / OrderLine are flat, scenario-specific DTOs (DA-01): the detail
// projection carries its lines but no entity graph, and derived amounts are
// computed from immutable records on read, never persisted (ADR-0014).
type Order struct {
	PublicID         string                  `json:"public_id"`
	OrderNo          string                  `json:"order_no"`
	Status           string                  `json:"status"`
	MemberID         *string                 `json:"member_id"`
	ShiftID          *string                 `json:"shift_id"`
	OperatorID       int64                   `json:"operator_id"`
	TotalAmount      string                  `json:"total_amount"`
	DiscountAmount   string                  `json:"discount_amount"`
	Version          int                     `json:"version"`
	CreatedAt        time.Time               `json:"created_at"`
	UpdatedAt        time.Time               `json:"updated_at"`
	Card             *OrderCardRef           `json:"card"`
	CardBinding      *OrderCardBinding       `json:"card_binding_history,omitempty"`
	Room             *OrderRoomRef           `json:"room"`
	CompanionGroup   *OrderCompanionGroupRef `json:"companion_group,omitempty"`
	ID               int64                   `json:"-"`
	Lines            []OrderLine             `json:"lines,omitempty"`
	PaidAmount       string                  `json:"paid_amount,omitempty"`
	RefundedAmount   string                  `json:"refunded_amount,omitempty"`
	RefundableAmount string                  `json:"refundable_amount,omitempty"`
	// CardCrossRoom is a room-popup-only flag (ADR-0031): true when this order's
	// active card is also held by an unsettled order of a DIFFERENT room in the
	// same shop. Populated only by ListRoomOrders, omitted by every other
	// projection. Derived on read, never persisted (no schema change).
	CardCrossRoom bool `json:"card_cross_room,omitempty"`
}

// OrderCardRef is the active card binding projection. A released binding is
// returned as Card=nil plus CardBinding, so callers never mistake a historical
// card for a currently held one (ADR-0022 §1).
type OrderCardRef struct {
	PublicID string `json:"public_id"`
	Code     string `json:"code"`
	Name     string `json:"name"`
}

type OrderCardBinding struct {
	Card       OrderCardRef `json:"card"`
	ReleasedAt time.Time    `json:"released_at"`
	Reason     string       `json:"reason"`
}

// OrderRoomRef is read from the current rooms row; ADR-0022 deliberately does
// not snapshot room code/name on the order.
type OrderRoomRef struct {
	PublicID string `json:"public_id"`
	Floor    int    `json:"floor"`
	Code     string `json:"code"`
	Name     string `json:"name"`
}

// OrderCompanionGroupRef is the order-side view of group membership (ADR-0022
// §5). Group detail only answers "which orders are in this group", so checkout
// needs the reverse direction to render the order's own context. A single
// value, not a slice: uq_cgm_active_order allows one active group per order.
type OrderCompanionGroupRef struct {
	PublicID string `json:"public_id"`
	Status   string `json:"status"`
}

type OrderLine struct {
	LineNo            int     `json:"line_no"`
	CatalogItemID     string  `json:"catalog_item_id"`
	ItemNameSnapshot  string  `json:"item_name_snapshot"`
	Quantity          string  `json:"quantity"`
	UnitPrice         string  `json:"unit_price"`
	Amount            string  `json:"amount"`
	StaffPublicID     *string `json:"staff_public_id"`
	StaffNameSnapshot *string `json:"staff_name_snapshot"`
	// ItemType is the catalogue type of the line ('service' / 'product'). The
	// console needs it to decide which line actions exist (ADR-0032); it is a
	// read-time join value, never stored on the line.
	ItemType string `json:"item_type"`
	// ADR-0032: service session. Duration is snapshotted for service lines only
	// (product lines stay null). Started/ended are nil until the action happens;
	// extra_* accumulate "extend service" actions on the same line.
	DurationMinutes  *int       `json:"duration_minutes"`
	ServiceStartedAt *time.Time `json:"service_started_at"`
	ServiceEndedAt   *time.Time `json:"service_ended_at"`
	ExtraCount       int        `json:"extra_count"`
	ExtraMinutes     int        `json:"extra_minutes"`
}

// GetCursor enables keyset pagination for ListOrders. It is exported so the
// http layer's pageResponse type assertion can see it across packages; an
// unexported method can never satisfy an interface declared in another package.
func (v Order) GetCursor() (time.Time, int64) { return v.CreatedAt, v.ID }

const orderCols = `public_id::text, order_no, status,
  (SELECT public_id::text FROM members WHERE members.id=orders.member_id),
  (SELECT public_id::text FROM shifts WHERE shifts.id=orders.shift_id),
  operator_id, total_amount::text, discount_amount::text, version, created_at, updated_at, id,
  card_released_at, card_release_reason,
  (SELECT public_id::text FROM id_cards WHERE id_cards.id=orders.card_id),
  (SELECT code FROM id_cards WHERE id_cards.id=orders.card_id),
  (SELECT name FROM id_cards WHERE id_cards.id=orders.card_id),
  (SELECT public_id::text FROM rooms WHERE rooms.id=orders.room_id),
  (SELECT floor FROM rooms WHERE rooms.id=orders.room_id),
  (SELECT code FROM rooms WHERE rooms.id=orders.room_id),
  (SELECT name FROM rooms WHERE rooms.id=orders.room_id),
  (SELECT g.public_id::text FROM companion_group_members m
     JOIN companion_groups g ON g.id=m.group_id AND g.shop_id=m.shop_id
    WHERE m.shop_id=orders.shop_id AND m.order_id=orders.id AND m.left_at IS NULL),
  (SELECT g.status FROM companion_group_members m
     JOIN companion_groups g ON g.id=m.group_id AND g.shop_id=m.shop_id
    WHERE m.shop_id=orders.shop_id AND m.order_id=orders.id AND m.left_at IS NULL)`

func scanOrder(row pgx.Row) (Order, error) {
	var v Order
	var member, shift sql.NullString
	var releasedAt sql.NullTime
	var releaseReason sql.NullString
	var cardPub, cardCode, cardName sql.NullString
	var roomPub, roomCode, roomName sql.NullString
	var roomFloor sql.NullInt64
	var groupPub, groupStatus sql.NullString
	err := row.Scan(&v.PublicID, &v.OrderNo, &v.Status, &member, &shift, &v.OperatorID,
		&v.TotalAmount, &v.DiscountAmount, &v.Version, &v.CreatedAt, &v.UpdatedAt, &v.ID,
		&releasedAt, &releaseReason, &cardPub, &cardCode, &cardName,
		&roomPub, &roomFloor, &roomCode, &roomName, &groupPub, &groupStatus)
	if err != nil {
		return v, err
	}
	if member.Valid {
		v.MemberID = &member.String
	}
	if shift.Valid {
		v.ShiftID = &shift.String
	}
	// cardId is non-null whenever cardPub is; a released binding is projected
	// as history only, so a settled order never advertises a usable card.
	if cardPub.Valid {
		ref := OrderCardRef{PublicID: cardPub.String, Code: cardCode.String, Name: cardName.String}
		if releasedAt.Valid {
			v.CardBinding = &OrderCardBinding{
				Card:       ref,
				ReleasedAt: utc(releasedAt.Time),
				Reason:     releaseReason.String,
			}
		} else {
			v.Card = &ref
		}
	}
	if roomPub.Valid {
		v.Room = &OrderRoomRef{
			PublicID: roomPub.String,
			Floor:    int(roomFloor.Int64),
			Code:     roomCode.String,
			Name:     roomName.String,
		}
	}
	// A left/closed membership never projects: the order is standalone again.
	if groupPub.Valid {
		v.CompanionGroup = &OrderCompanionGroupRef{PublicID: groupPub.String, Status: groupStatus.String}
	}
	v.CreatedAt, v.UpdatedAt = utc(v.CreatedAt), utc(v.UpdatedAt)
	return v, nil
}

var (
	errInvalidState  = apierrors.New("PRECONDITION_FAILED", "单据状态不允许该操作")
	errVersion       = apierrors.New("VERSION_CONFLICT", "并发冲突，请重读后重试")
	errUnprocessable = apierrors.New("UNPROCESSABLE", "金额校验不通过")
	errConflict      = apierrors.New("CONFLICT", "业务规则冲突")
	errInsufficient  = apierrors.New("INSUFFICIENT_BALANCE", "余额不足，整笔拒绝")
)

// PriceLineInput is one full-cart line of a preview request (ADR-0019 §2).
// catalog_item_id is the item's public_id; the client never supplies a price.
type PriceLineInput struct {
	CatalogItemID string `json:"catalog_item_id"`
	Quantity      string `json:"quantity"`
}

// PricePreview is the read-only quote shared with submit. It resolves each
// item's effective price from the shop override (整价替换) or base price,
// rejects unavailable items, and allocates merged adjustments to lines.
// Nothing is written: no order, no number, no transaction, no idempotency.
func (s *Store) PricePreview(ctx context.Context, shopID int64, in []PriceLineInput, adjustments []money.Money) (domorder.QuoteResult, error) {
	var result domorder.QuoteResult
	if len(in) == 0 {
		return result, apierrors.InvalidArgument
	}
	qlines := make([]domorder.QuoteLine, 0, len(in))
	meta := make([]domorder.QuoteLineResult, 0, len(in))
	for i, l := range in {
		if l.CatalogItemID == "" {
			return result, apierrors.InvalidArgument
		}
		qty, err := decimal.NewFromString(l.Quantity)
		if err != nil || !qty.IsPositive() {
			return result, apierrors.InvalidArgument
		}
		// Effective price and availability: an override row wins over the
		// global base price / active flag (ADR-0019 §2). One query per line,
		// no N+1 into other aggregates, and no write of any kind.
		var price, name string
		var available bool
		err = s.Pool.QueryRow(ctx, `
			SELECT c.name, COALESCE(o.price, c.base_price)::text,
			       COALESCE(o.available, c.active)
			FROM catalog_items c
			LEFT JOIN shop_catalog_overrides o
			  ON o.catalog_item_id=c.id AND o.shop_id=$1
			WHERE c.public_id=$2::uuid`, shopID, l.CatalogItemID).
			Scan(&name, &price, &available)
		if err != nil {
			return result, err
		}
		if !available {
			return result, apierrors.WithDetails(apierrors.InvalidArgument,
				apierrors.Detail{Field: "lines[" + strconv.Itoa(i) + "]", Reason: "item_unavailable"})
		}
		unit, err := money.FromString(price)
		if err != nil {
			return result, err
		}
		amount, err := domorder.LineAmount(unit, qty)
		if err != nil {
			return result, apierrors.InvalidArgument
		}
		qlines = append(qlines, domorder.QuoteLine{LineNo: i + 1, Amount: amount})
		meta = append(meta, domorder.QuoteLineResult{
			LineNo:           i + 1,
			CatalogItemID:    l.CatalogItemID,
			ItemNameSnapshot: name,
			Quantity:         qty.String(),
		})
	}
	result, err := domorder.Quote(qlines, adjustments)
	if err != nil {
		return result, errUnprocessable
	}
	for i := range result.Lines {
		result.Lines[i].CatalogItemID = meta[i].CatalogItemID
		result.Lines[i].ItemNameSnapshot = meta[i].ItemNameSnapshot
		result.Lines[i].Quantity = meta[i].Quantity
	}
	return result, nil
}

// OrderByPublic resolves a public_id to its internal id within a shop.
func (s *Store) OrderByPublic(ctx context.Context, q DBTX, shopID int64, publicID string) (Order, error) {
	if q == nil {
		q = s.Pool
	}
	v, err := scanOrder(q.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE shop_id=$1 AND public_id=$2::uuid AND deleted_at IS NULL`, shopID, publicID))
	return v, err
}

// OrderDetail returns the order plus its immutable lines and derived amounts
// (paid / refunded / refundable) aggregated from succeeded records.
func (s *Store) OrderDetail(ctx context.Context, q DBTX, shopID int64, publicID string) (Order, error) {
	if q == nil {
		q = s.Pool
	}
	v, err := s.OrderByPublic(ctx, q, shopID, publicID)
	if err != nil {
		return v, err
	}
	rows, err := q.Query(ctx, `
		SELECT line_no, catalog_item_public::text, item_name_snapshot, quantity::text,
		       unit_price::text, amount::text, staff_public::text, staff_name_snapshot,
		       duration_minutes, service_started_at, service_ended_at, extra_count, extra_minutes,
		       item_type
		FROM (SELECT l.line_no, c.public_id AS catalog_item_public, l.item_name_snapshot,
		             l.quantity, l.unit_price, l.amount, l.staff_name_snapshot,
		             l.duration_minutes, l.service_started_at, l.service_ended_at,
		             l.extra_count, l.extra_minutes, c.type AS item_type,
		             (SELECT public_id::text FROM staff WHERE id=l.staff_id) AS staff_public
		      FROM order_lines l JOIN catalog_items c ON c.id=l.catalog_item_id
		      WHERE l.shop_id=$1 AND l.order_id=$2) x
		ORDER BY line_no`, shopID, v.ID)
	if err != nil {
		return v, err
	}
	v.Lines = make([]OrderLine, 0)
	for rows.Next() {
		var l OrderLine
		var staffPub, staffName sql.NullString
		var duration sql.NullInt64
		var started, ended sql.NullTime
		if err := rows.Scan(&l.LineNo, &l.CatalogItemID, &l.ItemNameSnapshot, &l.Quantity,
			&l.UnitPrice, &l.Amount, &staffPub, &staffName,
			&duration, &started, &ended, &l.ExtraCount, &l.ExtraMinutes, &l.ItemType); err != nil {
			rows.Close()
			return v, err
		}
		if staffPub.Valid {
			l.StaffPublicID = &staffPub.String
		}
		if staffName.Valid {
			l.StaffNameSnapshot = &staffName.String
		}
		if duration.Valid {
			d := int(duration.Int64)
			l.DurationMinutes = &d
		}
		if started.Valid {
			t := utc(started.Time)
			l.ServiceStartedAt = &t
		}
		if ended.Valid {
			t := utc(ended.Time)
			l.ServiceEndedAt = &t
		}
		v.Lines = append(v.Lines, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return v, err
	}
	rows.Close()
	paid, refunded, err := s.OrderDerived(ctx, q, shopID, v.ID)
	if err != nil {
		return v, err
	}
	d := domorder.DeriveAmounts(paid, refunded)
	v.PaidAmount, v.RefundedAmount, v.RefundableAmount = d.Paid.String(), d.Refunded.String(), d.Refundable.String()
	return v, nil
}

// ListRoomOrders returns the room's unsettled orders with their lines in one
// batch (ADR-0031). The unsettled predicate is identical to the roomCols
// occupied projection (ADR-0029) and the settlement check (ADR-0030), so the
// popup can never disagree with the card colour. lines are loaded with a single
// order_id=ANY query and folded in memory (DA-01: no N+1). An unknown room or a
// room with no open orders both yield an empty slice, never a 404 — the popup
// is a best-effort read from a card that may be stale.
func (s *Store) ListRoomOrders(ctx context.Context, q DBTX, shopID int64, roomPublicID string) ([]Order, error) {
	if q == nil {
		q = s.Pool
	}
	out := make([]Order, 0)
	var roomID int64
	if err := q.QueryRow(ctx,
		`SELECT id FROM rooms WHERE shop_id=$1 AND public_id::text=$2`, shopID, roomPublicID).
		Scan(&roomID); err != nil {
		if err == pgx.ErrNoRows {
			return out, nil
		}
		return out, err
	}
	rows, err := q.Query(ctx, `SELECT `+orderCols+` FROM orders
		WHERE shop_id=$1 AND room_id=$2 AND deleted_at IS NULL
		  AND status IN ('draft','open','pending_payment')
		ORDER BY created_at DESC, id DESC`, shopID, roomID)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		v, err := scanOrder(rows)
		if err != nil {
			rows.Close()
			return out, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(out))
	for _, v := range out {
		ids = append(ids, v.ID)
	}
	lineRows, err := q.Query(ctx, `
		SELECT l.order_id, l.line_no, c.public_id::text, l.item_name_snapshot,
		       l.quantity::text, l.unit_price::text, l.amount::text,
		       (SELECT public_id::text FROM staff WHERE id=l.staff_id), l.staff_name_snapshot,
		       l.duration_minutes, l.service_started_at, l.service_ended_at,
		       l.extra_count, l.extra_minutes, c.type
		FROM order_lines l JOIN catalog_items c ON c.id=l.catalog_item_id
		WHERE l.shop_id=$1 AND l.order_id=ANY($2)
		ORDER BY l.order_id, l.line_no`, shopID, ids)
	if err != nil {
		return out, err
	}
	byOrder := make(map[int64][]OrderLine, len(out))
	for lineRows.Next() {
		var orderID int64
		var l OrderLine
		var staffPub, staffName sql.NullString
		var duration sql.NullInt64
		var started, ended sql.NullTime
		if err := lineRows.Scan(&orderID, &l.LineNo, &l.CatalogItemID, &l.ItemNameSnapshot,
			&l.Quantity, &l.UnitPrice, &l.Amount, &staffPub, &staffName,
			&duration, &started, &ended, &l.ExtraCount, &l.ExtraMinutes, &l.ItemType); err != nil {
			lineRows.Close()
			return out, err
		}
		if staffPub.Valid {
			l.StaffPublicID = &staffPub.String
		}
		if staffName.Valid {
			l.StaffNameSnapshot = &staffName.String
		}
		if duration.Valid {
			d := int(duration.Int64)
			l.DurationMinutes = &d
		}
		if started.Valid {
			t := utc(started.Time)
			l.ServiceStartedAt = &t
		}
		if ended.Valid {
			t := utc(ended.Time)
			l.ServiceEndedAt = &t
		}
		byOrder[orderID] = append(byOrder[orderID], l)
	}
	if err := lineRows.Err(); err != nil {
		lineRows.Close()
		return out, err
	}
	lineRows.Close()
	for i := range out {
		lines := byOrder[out[i].ID]
		if lines == nil {
			lines = []OrderLine{}
		}
		out[i].Lines = lines
	}
	// ADR-0031 increment: flag orders whose active card is ALSO held by an
	// unsettled order of another room in this shop. One batch DISTINCT query
	// over the room's own card public ids — no N+1, no schema change. Orders
	// with no room binding are not "another room", so they are excluded.
	if len(out) > 0 {
		cardPublicIDs := make([]string, 0, len(out))
		for _, v := range out {
			if v.Card != nil && v.Card.PublicID != "" {
				cardPublicIDs = append(cardPublicIDs, v.Card.PublicID)
			}
		}
		if len(cardPublicIDs) > 0 {
			rows, err := q.Query(ctx, `
				SELECT DISTINCT ic.public_id::text
				FROM orders o
				JOIN id_cards ic ON ic.id=o.card_id AND ic.shop_id=o.shop_id
				WHERE o.shop_id=$1 AND o.room_id IS NOT NULL AND o.room_id<>$2
				  AND o.deleted_at IS NULL
				  AND o.status IN ('draft','open','pending_payment')
				  AND ic.public_id=ANY($3)`, shopID, roomID, cardPublicIDs)
			if err != nil {
				return out, err
			}
			crossRoom := make(map[string]bool, len(cardPublicIDs))
			for rows.Next() {
				var pub string
				if err := rows.Scan(&pub); err != nil {
					rows.Close()
					return out, err
				}
				crossRoom[pub] = true
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return out, err
			}
			rows.Close()
			for i := range out {
				if out[i].Card != nil && crossRoom[out[i].Card.PublicID] {
					out[i].CardCrossRoom = true
				}
			}
		}
	}
	return out, nil
}

// OrderDerived computes paid - refunded from succeeded rows only, and filters
// refunds to kind='sale' so a topup refund never reduces an order's balance.
func (s *Store) OrderDerived(ctx context.Context, q DBTX, shopID, orderID int64) (money.Money, money.Money, error) {
	if q == nil {
		q = s.Pool
	}
	var paidText, refundedText string
	if err := q.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount),0)::text FROM payments
		WHERE shop_id=$1 AND order_id=$2 AND kind='sale' AND status='succeeded'`, shopID, orderID).Scan(&paidText); err != nil {
		return money.Zero(), money.Zero(), err
	}
	if err := q.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount),0)::text FROM refunds
		WHERE shop_id=$1 AND order_id=$2 AND kind='sale' AND status='succeeded'`, shopID, orderID).Scan(&refundedText); err != nil {
		return money.Zero(), money.Zero(), err
	}
	paid, err := money.FromString(paidText)
	if err != nil {
		return money.Zero(), money.Zero(), err
	}
	refunded, err := money.FromString(refundedText)
	return paid, refunded, err
}

// ListOrders is a keyset list; status is an optional whitelisted filter.
func (s *Store) ListOrders(ctx context.Context, q DBTX, shopID int64, limit int, cursorTime *time.Time, cursorID int64, status string) ([]Order, Page, error) {
	if q == nil {
		q = s.Pool
	}
	b := squirrel.Select(orderCols).From("orders").
		Where("shop_id = ?", shopID).Where("deleted_at IS NULL").
		OrderBy("created_at DESC", "id DESC").Limit(uint64(limit + 1)).
		PlaceholderFormat(squirrel.Dollar)
	if status != "" {
		b = b.Where("status = ?", status)
	}
	if cursorTime != nil && cursorID > 0 {
		b = b.Where(squirrel.Expr("(created_at, id) < (?, ?)", *cursorTime, cursorID))
	}
	sqlText, args, err := b.ToSql()
	if err != nil {
		return nil, Page{}, err
	}
	rows, err := q.Query(ctx, sqlText, args...)
	if err != nil {
		return nil, Page{}, err
	}
	defer rows.Close()
	out := make([]Order, 0, limit+1)
	for rows.Next() {
		v, err := scanOrder(rows)
		if err != nil {
			return nil, Page{}, err
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, Page{}, err
	}
	page := Page{}
	if len(out) > limit {
		page.HasMore = true
		out = out[:limit]
	}
	return out, page, nil
}

// CreateOrder writes an order in draft with an explicit next_order_no value.
func (s *Store) CreateOrder(ctx context.Context, tx pgx.Tx, shopID, operatorID int64, memberID *int64, shiftID *int64) (Order, error) {
	var orderNo string
	if err := tx.QueryRow(ctx, `SELECT next_order_no($1)`, shopID).Scan(&orderNo); err != nil {
		return Order{}, err
	}
	var id int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO orders (shop_id, order_no, status, member_id, shift_id, operator_id)
		VALUES ($1,$2,'draft',$3,$4,$5) RETURNING id`, shopID, orderNo, memberID, shiftID, operatorID).Scan(&id); err != nil {
		return Order{}, err
	}
	v, err := scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE id=$1`, id))
	if err != nil {
		return v, err
	}
	if err := appendOrderAudit(ctx, tx, shopID, operatorID, "order_created", v.PublicID, nil); err != nil {
		return v, err
	}
	return v, appendOutbox(ctx, tx, shopID, "order", v.PublicID, "order.created", nil)
}

// AddOrderLine snapshots the catalog item name and effective (overridden)
// price at order time. draft → open is the only allowed state move here.
func (s *Store) AddOrderLine(ctx context.Context, tx pgx.Tx, shopID, operatorID int64, orderPub, itemPub, quantity, staffPub string) (Order, error) {
	v, err := s.OrderByPublic(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	// A second line keeps the order in `open`: draft → open is a transition,
	// open → open is not. The state machine must not be used as a membership
	// check here, otherwise only the first line of an order could be added.
	if v.Status != domorder.StatusDraft && v.Status != domorder.StatusOpen {
		return v, errInvalidState
	}
	qty, err := decimal.NewFromString(quantity)
	if err != nil || !qty.IsPositive() {
		return v, apierrors.InvalidArgument
	}
	var itemID int64
	var name, price, itemType string
	var duration sql.NullInt64
	err = tx.QueryRow(ctx, `
		SELECT c.id, c.name, c.type, COALESCE(o.price, c.base_price)::text, c.duration_minutes
		FROM catalog_items c
		LEFT JOIN shop_catalog_overrides o
		  ON o.catalog_item_id=c.id AND o.shop_id=$1 AND o.available
		WHERE c.public_id=$2::uuid`, shopID, itemPub).Scan(&itemID, &name, &itemType, &price, &duration)
	if err != nil {
		return v, err
	}
	// ADR-0023: product lines never carry an executor. A service line may be
	// added without one (draft) but a supplied staff member must be qualified.
	if !servicestaff.CanAssign(itemType, staffPub) {
		return v, apierrors.WithDetails(apierrors.InvalidArgument,
			apierrors.Detail{Field: "staff_public_id", Reason: "product_line_cannot_have_staff"})
	}
	var staffID *int64
	var staffName *string
	if staffPub != "" {
		id, name, err := s.ResolveQualifiedStaff(ctx, tx, shopID, staffPub, itemID)
		if err != nil {
			return v, err
		}
		staffID, staffName = &id, &name
	}
	unitPrice, err := money.FromString(price)
	if err != nil {
		return v, err
	}
	amount, err := domorder.LineAmount(unitPrice, qty)
	if err != nil {
		return v, apierrors.InvalidArgument
	}
	var next int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(line_no),0)+1 FROM order_lines WHERE shop_id=$1 AND order_id=$2`, shopID, v.ID).Scan(&next); err != nil {
		return v, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE orders SET status='open', version=version+1, updated_at=now()
		WHERE shop_id=$1 AND id=$2 AND version=$3 AND status IN ('draft','open')`, shopID, v.ID, v.Version)
	if err != nil {
		return v, err
	}
	if tag.RowsAffected() == 0 {
		return v, errVersion
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO order_lines (shop_id,order_id,line_no,catalog_item_id,item_name_snapshot,
		                         quantity,unit_price,amount,staff_id,staff_name_snapshot,duration_minutes)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		shopID, v.ID, next, itemID, name, qty.String(), unitPrice.String(), amount.String(), staffID, staffName, duration); err != nil {
		return v, err
	}
	return s.OrderByPublic(ctx, tx, shopID, orderPub)
}

// RemoveOrderLine deletes an unsettled line and renumbers the rest densely.
// ADR-0032: a line whose service is in progress cannot be removed — the
// executor is still attached to it, so the session has to end first. A
// pending_payment order keeps its frozen total consistent by subtracting the
// removed line's amount in the same transaction.
func (s *Store) RemoveOrderLine(ctx context.Context, tx pgx.Tx, shopID, operatorID int64, orderPub string, lineNo int) (Order, error) {
	v, err := s.OrderByPublic(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	switch v.Status {
	case domorder.StatusDraft, domorder.StatusOpen:
	case domorder.StatusPendingPayment:
	default:
		return v, errInvalidState
	}
	inService, itemName, amount, err := s.lineInService(ctx, tx, shopID, v.ID, lineNo)
	if err != nil {
		return v, err
	}
	if inService {
		return v, errServiceActive
	}
	tag, err := tx.Exec(ctx, `DELETE FROM order_lines WHERE shop_id=$1 AND order_id=$2 AND line_no=$3`, shopID, v.ID, lineNo)
	if err != nil {
		return v, err
	}
	if tag.RowsAffected() == 0 {
		return v, apierrors.NotFound
	}
	if _, err := tx.Exec(ctx, `
		UPDATE order_lines SET line_no=line_no-1
		WHERE shop_id=$1 AND order_id=$2 AND line_no>$3`, shopID, v.ID, lineNo); err != nil {
		return v, err
	}
	// A frozen total must shrink with the removed line, never go negative.
	settledTotal := ""
	if v.Status == domorder.StatusPendingPayment {
		total, err := money.FromString(v.TotalAmount)
		if err != nil {
			return v, err
		}
		lineAmt, err := money.FromString(amount)
		if err != nil {
			return v, err
		}
		next := total.Sub(lineAmt)
		if next.IsNegative() {
			return v, errUnprocessable
		}
		settledTotal = next.String()
		if _, err := tx.Exec(ctx, `
			UPDATE orders SET total_amount=$3, version=version+1, updated_at=now()
			WHERE shop_id=$1 AND id=$2`, shopID, v.ID, settledTotal); err != nil {
			return v, err
		}
	} else if _, err := tx.Exec(ctx, `
		UPDATE orders SET version=version+1, updated_at=now() WHERE shop_id=$1 AND id=$2`,
		shopID, v.ID); err != nil {
		return v, err
	}
	if err := appendOrderAudit(ctx, tx, shopID, operatorID, "order_line_removed", v.PublicID, map[string]any{
		"line_no": lineNo, "item_name": itemName,
		"amount": amount, "total_after": settledTotal,
	}); err != nil {
		return v, err
	}
	return s.OrderByPublic(ctx, tx, shopID, orderPub)
}

// Adjustment is a whole-order discount entry in the structured form defined
// by ADR-0020: type (coupon/promotion/rounding/manual/other), a bill title,
// an optional long description and a coupon source_id (coupon only). It is
// persisted in order_price_adjustments (ADR-0021) and allocated to lines by
// the Quote pure function (ADR-0019).
type Adjustment struct {
	Seq         int    `json:"seq"`
	Type        string `json:"type"`
	Amount      string `json:"amount"`
	SourceID    *int64 `json:"source_id,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

// ValidateAdjustment enforces the ADR-0020 shape: type is one of five values,
// amount is non-negative, title is non-empty, and source_id is present only
// for coupon (and then must be a positive internal id). Coupon existence is
// NOT checked here — the coupon domain does not exist yet.
func ValidateAdjustment(a Adjustment) error {
	switch a.Type {
	case "coupon", "promotion", "rounding", "manual", "other":
	default:
		return apierrors.InvalidArgument
	}
	if strings.TrimSpace(a.Title) == "" {
		return apierrors.InvalidArgument
	}
	if a.SourceID != nil && *a.SourceID <= 0 {
		return apierrors.InvalidArgument
	}
	if a.Type == "coupon" && a.SourceID == nil {
		return apierrors.InvalidArgument
	}
	if a.Type != "coupon" && a.SourceID != nil {
		return apierrors.InvalidArgument
	}
	return nil
}

// SubmitOrder re-prices the order: recomputes the line total, validates the
// client-supplied expected amount, allocates discounts by line amount and
// moves open → pending_payment in one transaction.
func (s *Store) SubmitOrder(ctx context.Context, tx pgx.Tx, shopID, operatorID int64, orderPub string, version int, adjustments []Adjustment, expectedTotal string) (Order, error) {
	v, err := s.OrderByPublic(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	if err := domorder.CanOrderTransition(v.Status, domorder.StatusPendingPayment); err != nil {
		return v, errInvalidState
	}
	if version != v.Version {
		return v, errVersion
	}
	// ADR-0022: submit requires an active card binding and a bound room.
	if err := submitContextCheck(ctx, tx, shopID, v.ID); err != nil {
		return v, err
	}
	// ADR-0023: every service line still needs an active, qualified executor.
	if err := s.ValidateOrderLineStaff(ctx, tx, shopID, v.ID); err != nil {
		return v, err
	}
	// Read line snapshots for pricing (source of truth, never client totals).
	rows, err := tx.Query(ctx, `
		SELECT line_no, amount::text FROM order_lines
		WHERE shop_id=$1 AND order_id=$2 ORDER BY line_no`, shopID, v.ID)
	if err != nil {
		return v, err
	}
	type lineAmount struct {
		no  int
		amt money.Money
	}
	var lines []lineAmount
	lineTotal := money.Zero()
	for rows.Next() {
		var no int
		var amt string
		if err := rows.Scan(&no, &amt); err != nil {
			rows.Close()
			return v, err
		}
		m, err := money.FromString(amt)
		if err != nil {
			rows.Close()
			return v, err
		}
		lines = append(lines, lineAmount{no: no, amt: m})
		lineTotal = lineTotal.Add(m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return v, err
	}
	rows.Close()
	if len(lines) == 0 {
		return v, errUnprocessable
	}

	discount := money.Zero()
	for _, a := range adjustments {
		if a.Seq <= 0 || a.Amount == "" {
			return v, apierrors.InvalidArgument
		}
		m, err := money.FromString(a.Amount)
		if err != nil || m.IsNegative() {
			return v, apierrors.InvalidArgument
		}
		discount = discount.Add(m)
	}
	total := lineTotal.Sub(discount)
	if total.IsNegative() {
		return v, errUnprocessable
	}
	clientTotal, err := money.FromString(expectedTotal)
	if err != nil || clientTotal.String() != total.String() {
		return v, errUnprocessable
	}

	// Persist adjustments at order level (ADR-0020/0021): reason is structured
	// as type + title + description, with source_id reserved for coupons.
	for _, a := range adjustments {
		if a.Seq <= 0 {
			return v, apierrors.InvalidArgument
		}
		if err := ValidateAdjustment(a); err != nil {
			return v, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO order_price_adjustments
			  (shop_id,order_id,seq,type,amount,source_id,title,description)
			VALUES ($1,$2,$3,$4,$5::numeric,$6,$7,$8)`,
			shopID, v.ID, a.Seq, a.Type, a.Amount, a.SourceID, a.Title, a.Description); err != nil {
			return v, err
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE orders SET status='pending_payment', total_amount=$4::numeric,
		  discount_amount=$5::numeric, version=version+1, updated_at=now()
		WHERE shop_id=$1 AND id=$2 AND version=$3 AND status='open'`, shopID, v.ID, v.Version, total.String(), discount.String())
	if err != nil {
		return v, err
	}
	if tag.RowsAffected() == 0 {
		return v, errVersion
	}
	if err := appendOrderAudit(ctx, tx, shopID, operatorID, "order_submitted", v.PublicID, nil); err != nil {
		return v, err
	}
	return s.OrderByPublic(ctx, tx, shopID, orderPub)
}

// CancelOrder moves an unpaid order to cancelled (whichever state it is in).
func (s *Store) CancelOrder(ctx context.Context, tx pgx.Tx, shopID, operatorID int64, orderPub string, version int) (Order, error) {
	v, err := s.OrderByPublic(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	if err := domorder.CanOrderTransition(v.Status, domorder.StatusCancelled); err != nil {
		return v, errInvalidState
	}
	if version != v.Version {
		return v, errVersion
	}
	tag, err := tx.Exec(ctx, `
		UPDATE orders SET status='cancelled', version=version+1, updated_at=now()
		WHERE shop_id=$1 AND id=$2 AND version=$3`, shopID, v.ID, version)
	if err != nil {
		return v, err
	}
	if tag.RowsAffected() == 0 {
		return v, errVersion
	}
	// Cancelling an unpaid order must not leave the card locked (ADR-0022).
	if err := releaseOrderCard(ctx, tx, shopID, operatorID, v.ID, v.PublicID, "cancelled"); err != nil {
		return v, err
	}
	if err := appendOrderAudit(ctx, tx, shopID, operatorID, "order_cancelled", v.PublicID, nil); err != nil {
		return v, err
	}
	if err := appendOutbox(ctx, tx, shopID, "order", v.PublicID, "order.cancelled", nil); err != nil {
		return v, err
	}
	// Re-read inside the transaction so the response carries status=cancelled.
	return s.OrderByPublic(ctx, tx, shopID, orderPub)
}

// SetOrderRefundStatus updates the coarse refund marker inside the refund
// transaction; amounts always come from the records (ADR-0014).
func (s *Store) SetOrderRefundStatus(ctx context.Context, tx pgx.Tx, shopID, orderID int64, status string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE orders SET status=$3, version=version+1, updated_at=now()
		WHERE shop_id=$1 AND id=$2 AND status IN ('paid','completed','partially_refunded')`,
		shopID, orderID, status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errInvalidState
	}
	return nil
}

// appendOrderAudit writes one operator action. actor_id is the logged-in user.
func appendOrderAudit(ctx context.Context, tx pgx.Tx, shopID, actorID int64, action, targetPub string, payload map[string]any) error {
	b, err := jsonBytes(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO audit_logs (shop_id,actor_id,action,target_type,target_id,payload,created_at)
		VALUES ($1,$2,$3,'order',$4,$5,now())`, shopID, actorID, action, targetPub, b)
	return err
}

// appendOutbox records an event in the same transaction as the business write.
func appendOutbox(ctx context.Context, tx pgx.Tx, shopID int64, aggType, aggID, eventType string, payload map[string]any) error {
	b, err := jsonBytes(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO outbox_events (shop_id,aggregate_type,aggregate_id,event_type,payload,created_at)
		VALUES ($1,$2,$3,$4,$5,now())`, shopID, aggType, aggID, eventType, b)
	return err
}

// jsonBytes is shared by order/payment/refund stores in this package.
func jsonBytes(v map[string]any) ([]byte, error) {
	if v == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(v)
}
