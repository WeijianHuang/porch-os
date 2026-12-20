package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/WeijianHuang/porch-os/internal/domain/money"
	domorder "github.com/WeijianHuang/porch-os/internal/domain/order"
	apierrors "github.com/WeijianHuang/porch-os/internal/platform/errors"
	"github.com/jackc/pgx/v5"
)

// ADR-0032: per-line service session. A service line has two timestamps and no
// state column, so "not started / in service / ended" is always derived from
// the same two values the UI shows. The three writes below share one shape:
// lock the order's line, enforce the session rule, then bump the order version
// and record audit + outbox in the same transaction.

var (
	errNotServiceLine   = apierrors.New("ORDER_LINE_NOT_SERVICE", "该明细不是服务项，不能执行服务动作")
	errServiceStarted   = apierrors.New("ORDER_LINE_SERVICE_STARTED", "该明细已开始服务，不能重复开始")
	errServiceNotActive = apierrors.New("ORDER_LINE_SERVICE_NOT_ACTIVE", "该明细当前不在服务中")
	errServiceActive    = apierrors.New("ORDER_LINE_SERVICE_ACTIVE", "该明细正在服务中，请先结束服务再删除")
	errNoDuration       = apierrors.New("ORDER_LINE_NO_DURATION", "该服务明细没有标称时长，无法加时")
	// Reused for both "not on duty" and "already serving": the operator action is
	// the same (pick someone else / finish the other task first).
	errExecutorBusy = apierrors.New("EXECUTOR_BUSY", "服务人员不在岗或已有在途服务")
)

// serviceLineFacts is the flat snapshot needed by start / end / extend. It is
// read with one query so the three actions share the same validation source.
type serviceLineFacts struct {
	LineNo     int
	ItemName   string
	ItemType   string
	UnitPrice  string
	Duration   *int
	StartedAt  *time.Time
	EndedAt    *time.Time
	StaffID    *int64
	StaffPubID *string
}

func (s *Store) serviceLineFacts(ctx context.Context, tx pgx.Tx, shopID, orderID int64, lineNo int) (serviceLineFacts, error) {
	var f serviceLineFacts
	var duration sql.NullInt64
	var started, ended sql.NullTime
	var staffID sql.NullInt64
	var staffPub sql.NullString
	err := tx.QueryRow(ctx, `
		SELECT l.line_no, l.item_name_snapshot, c.type, l.unit_price::text,
		       l.duration_minutes, l.service_started_at, l.service_ended_at,
		       l.staff_id, (SELECT public_id::text FROM staff WHERE id=l.staff_id)
		FROM order_lines l JOIN catalog_items c ON c.id=l.catalog_item_id
		WHERE l.shop_id=$1 AND l.order_id=$2 AND l.line_no=$3`,
		shopID, orderID, lineNo).
		Scan(&f.LineNo, &f.ItemName, &f.ItemType, &f.UnitPrice, &duration, &started, &ended, &staffID, &staffPub)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return f, apierrors.NotFound
		}
		return f, err
	}
	if duration.Valid {
		d := int(duration.Int64)
		f.Duration = &d
	}
	if started.Valid {
		t := utc(started.Time)
		f.StartedAt = &t
	}
	if ended.Valid {
		t := utc(ended.Time)
		f.EndedAt = &t
	}
	if staffID.Valid {
		f.StaffID = &staffID.Int64
	}
	if staffPub.Valid {
		f.StaffPubID = &staffPub.String
	}
	return f, nil
}

// serviceWritableOrder loads the order and rejects settled ones. draft / open /
// pending_payment share the "unsettled" vocabulary of ADR-0029 / 0031.
func (s *Store) serviceWritableOrder(ctx context.Context, tx pgx.Tx, shopID int64, orderPub string) (Order, error) {
	v, err := s.OrderByPublic(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	switch v.Status {
	case domorder.StatusDraft, domorder.StatusOpen, domorder.StatusPendingPayment:
		return v, nil
	default:
		return v, errOrderSettled
	}
}

// lockServingExecutor pins the line's executor row and checks it may start
// serving. The value set matches the engine's dispatchable states (ADR-0015):
// executing / designated_occupied / cross_group_support already imply another
// live task, and leave / off_duty / disabled mean the person is not there.
func (s *Store) lockServingStart(ctx context.Context, tx pgx.Tx, shopID, staffID int64) (from string, err error) {
	var status, duty, state string
	if err := tx.QueryRow(ctx, `
		SELECT status, duty_status, executor_state FROM staff
		WHERE shop_id=$1 AND id=$2 FOR UPDATE`, shopID, staffID).Scan(&status, &duty, &state); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", apierrors.StaffInactive
		}
		return "", err
	}
	if status != "active" {
		return "", apierrors.StaffInactive
	}
	if duty != "on" {
		return "", errExecutorBusy
	}
	switch state {
	case "available", "standby", "pinned", "cross_group_support", "overtime":
		return state, nil
	default:
		return "", errExecutorBusy
	}
}

// appendServiceAudit records both sides of the action: the order line and, when
// the executor really changed, the staff row (source=order_line_service).
func appendServiceAudit(ctx context.Context, tx pgx.Tx, shopID, actorID int64, action string, v Order,
	payload map[string]any, staffPub string, fromState, toState string, at time.Time) error {
	if err := appendOrderAudit(ctx, tx, shopID, actorID, action, v.PublicID, payload); err != nil {
		return err
	}
	if staffPub == "" || fromState == toState {
		return nil
	}
	return appendStaffAudit(ctx, tx, shopID, actorID, "staff_state_changed", staffPub, map[string]any{
		"from": fromState, "to": toState, "source": "order_line_service",
		"order_id": v.PublicID, "line_no": payload["line_no"],
	}, at)
}

// StartOrderLineService records the service start and moves the executor to
// "executing". It deliberately writes no scheduling event (ADR-0032 §5).
func (s *Store) StartOrderLineService(ctx context.Context, tx pgx.Tx, shopID, actorID int64, orderPub string, lineNo int) (Order, error) {
	v, err := s.serviceWritableOrder(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	f, err := s.serviceLineFacts(ctx, tx, shopID, v.ID, lineNo)
	if err != nil {
		return v, err
	}
	if f.ItemType != "service" {
		return v, errNotServiceLine
	}
	if f.StartedAt != nil {
		return v, errServiceStarted
	}
	if f.StaffID == nil {
		return v, apierrors.OrderLineStaffMissing
	}
	from, err := s.lockServingStart(ctx, tx, shopID, *f.StaffID)
	if err != nil {
		return v, err
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE order_lines SET service_started_at=$4
		WHERE shop_id=$1 AND order_id=$2 AND line_no=$3`,
		shopID, v.ID, lineNo, now); err != nil {
		return v, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE staff SET executor_state='executing', updated_at=now(), version=version+1
		WHERE shop_id=$1 AND id=$2`, shopID, *f.StaffID); err != nil {
		return v, err
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET version=version+1, updated_at=now() WHERE shop_id=$1 AND id=$2`,
		shopID, v.ID); err != nil {
		return v, err
	}
	staffPub := ""
	if f.StaffPubID != nil {
		staffPub = *f.StaffPubID
	}
	payload := map[string]any{
		"line_no": lineNo, "item_name": f.ItemName, "staff_public_id": staffPub,
		"started_at": now,
	}
	if err := appendServiceAudit(ctx, tx, shopID, actorID, "order_line_service_started", v, payload,
		staffPub, from, "executing", now); err != nil {
		return v, err
	}
	if err := appendOutbox(ctx, tx, shopID, "order", v.PublicID, "order.line_service_changed", map[string]any{
		"action": "start", "line_no": lineNo, "staff_public_id": staffPub,
	}); err != nil {
		return v, err
	}
	return s.OrderDetail(ctx, tx, shopID, orderPub)
}

// EndOrderLineService records the end. The executor is released only while he
// is still 'executing': a manual leave / off-duty set in the meantime wins.
func (s *Store) EndOrderLineService(ctx context.Context, tx pgx.Tx, shopID, actorID int64, orderPub string, lineNo int) (Order, error) {
	v, err := s.serviceWritableOrder(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	f, err := s.serviceLineFacts(ctx, tx, shopID, v.ID, lineNo)
	if err != nil {
		return v, err
	}
	if f.ItemType != "service" {
		return v, errNotServiceLine
	}
	if f.StartedAt == nil || f.EndedAt != nil {
		return v, errServiceNotActive
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE order_lines SET service_ended_at=$4
		WHERE shop_id=$1 AND order_id=$2 AND line_no=$3`,
		shopID, v.ID, lineNo, now); err != nil {
		return v, err
	}
	released := ""
	staffPub := ""
	if f.StaffID != nil {
		if f.StaffPubID != nil {
			staffPub = *f.StaffPubID
		}
		var state string
		if err := tx.QueryRow(ctx, `
			SELECT executor_state FROM staff WHERE shop_id=$1 AND id=$2 FOR UPDATE`,
			shopID, *f.StaffID).Scan(&state); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return v, err
		}
		if state == "executing" {
			if _, err := tx.Exec(ctx, `
				UPDATE staff SET executor_state='available', updated_at=now(), version=version+1
				WHERE shop_id=$1 AND id=$2`, shopID, *f.StaffID); err != nil {
				return v, err
			}
			released = "available"
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET version=version+1, updated_at=now() WHERE shop_id=$1 AND id=$2`,
		shopID, v.ID); err != nil {
		return v, err
	}
	payload := map[string]any{
		"line_no": lineNo, "item_name": f.ItemName, "staff_public_id": staffPub,
		"ended_at": now, "executor_released": released == "available",
	}
	if err := appendServiceAudit(ctx, tx, shopID, actorID, "order_line_service_ended", v, payload,
		staffPub, "executing", released, now); err != nil {
		return v, err
	}
	if err := appendOutbox(ctx, tx, shopID, "order", v.PublicID, "order.line_service_changed", map[string]any{
		"action": "end", "line_no": lineNo, "staff_public_id": staffPub,
	}); err != nil {
		return v, err
	}
	return s.OrderDetail(ctx, tx, shopID, orderPub)
}

// ExtendOrderLineService adds one more run of the same service: amount grows by
// the line's snapshotted unit price, extra_count / extra_minutes grow by one and
// the snapshotted duration. When the order's total is already frozen
// (pending_payment) the order total grows by the same amount so checkout never
// undercharges; draft / open totals are recomputed by submit.
func (s *Store) ExtendOrderLineService(ctx context.Context, tx pgx.Tx, shopID, actorID int64, orderPub string, lineNo int) (Order, error) {
	v, err := s.serviceWritableOrder(ctx, tx, shopID, orderPub)
	if err != nil {
		return v, err
	}
	f, err := s.serviceLineFacts(ctx, tx, shopID, v.ID, lineNo)
	if err != nil {
		return v, err
	}
	if f.ItemType != "service" {
		return v, errNotServiceLine
	}
	if f.StartedAt == nil || f.EndedAt != nil {
		return v, errServiceNotActive
	}
	if f.Duration == nil {
		return v, errNoDuration
	}
	unit, err := money.FromString(f.UnitPrice)
	if err != nil {
		return v, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE order_lines
		SET amount = amount + unit_price,
		    extra_count = extra_count + 1,
		    extra_minutes = extra_minutes + $4
		WHERE shop_id=$1 AND order_id=$2 AND line_no=$3`,
		shopID, v.ID, lineNo, *f.Duration); err != nil {
		return v, err
	}
	// Only a frozen total needs the matching delta; a draft/open total is
	// recomputed from the line snapshots on submit (ADR-0032 §4).
	if v.Status == domorder.StatusPendingPayment {
		total, err := money.FromString(v.TotalAmount)
		if err != nil {
			return v, err
		}
		next := total.Add(unit)
		if _, err := tx.Exec(ctx, `
			UPDATE orders SET total_amount=$3, version=version+1, updated_at=now()
			WHERE shop_id=$1 AND id=$2`, shopID, v.ID, next.String()); err != nil {
			return v, err
		}
	} else if _, err := tx.Exec(ctx, `
		UPDATE orders SET version=version+1, updated_at=now() WHERE shop_id=$1 AND id=$2`,
		shopID, v.ID); err != nil {
		return v, err
	}
	staffPub := ""
	if f.StaffPubID != nil {
		staffPub = *f.StaffPubID
	}
	if err := appendOrderAudit(ctx, tx, shopID, actorID, "order_line_extended", v.PublicID, map[string]any{
		"line_no": lineNo, "item_name": f.ItemName, "staff_public_id": staffPub,
		"unit_price": unit.String(), "added_minutes": *f.Duration,
	}); err != nil {
		return v, err
	}
	if err := appendOutbox(ctx, tx, shopID, "order", v.PublicID, "order.line_service_changed", map[string]any{
		"action": "extend", "line_no": lineNo, "staff_public_id": staffPub,
	}); err != nil {
		return v, err
	}
	return s.OrderDetail(ctx, tx, shopID, orderPub)
}

// lineInService reports whether a line is between start and end; used by the
// delete path so an in-service line can never be removed underneath its
// executor.
func (s *Store) lineInService(ctx context.Context, tx pgx.Tx, shopID, orderID int64, lineNo int) (inService bool, itemName, amount string, err error) {
	var started, ended sql.NullTime
	if err := tx.QueryRow(ctx, `
		SELECT service_started_at, service_ended_at, item_name_snapshot, amount::text
		FROM order_lines WHERE shop_id=$1 AND order_id=$2 AND line_no=$3`,
		shopID, orderID, lineNo).Scan(&started, &ended, &itemName, &amount); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "", "", apierrors.NotFound
		}
		return false, "", "", err
	}
	return started.Valid && !ended.Valid, itemName, amount, nil
}
