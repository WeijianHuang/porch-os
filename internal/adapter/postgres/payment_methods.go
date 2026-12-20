package postgres

import (
	"context"
	"strings"

	apierrors "github.com/WeijianHuang/porch-os/internal/platform/errors"
	"github.com/jackc/pgx/v5"
)

// PaymentMethod is the shop-scoped payment-channel dictionary row (ADR-0033).
// It is a bookkeeping label only — no third-party SDK or account is bound to
// it (ADR-0007 R1). Built-in rows (cash/card/balance) cannot be deleted or
// have their code changed; balance keeps its member-balance deduction meaning.
type PaymentMethod struct {
	PublicID  string `json:"public_id"`
	Code      string `json:"code"`
	Name      string `json:"name"`
	SortOrder int    `json:"sort_order"`
	Status    string `json:"status"`
	Builtin   bool   `json:"builtin"`
	Version   int    `json:"version"`
}

func scanPaymentMethod(row pgx.Row) (PaymentMethod, error) {
	var v PaymentMethod
	err := row.Scan(&v.PublicID, &v.Code, &v.Name, &v.SortOrder, &v.Status, &v.Builtin, &v.Version)
	return v, err
}

const paymentMethodCols = `public_id::text, code, name, sort_order, status, builtin, version`

// ListPaymentMethods returns every method of the shop, including disabled
// ones, in stable display order.
func (s *Store) ListPaymentMethods(ctx context.Context, q DBTX, shopID int64) ([]PaymentMethod, error) {
	if q == nil {
		q = s.Pool
	}
	rows, err := q.Query(ctx, `
		SELECT `+paymentMethodCols+` FROM payment_methods WHERE shop_id=$1
		ORDER BY sort_order, code`, shopID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PaymentMethod, 0)
	for rows.Next() {
		v, err := scanPaymentMethod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// PaymentMethod resolves one shop-scoped method by public id.
func (s *Store) PaymentMethod(ctx context.Context, q DBTX, shopID int64, publicID string) (PaymentMethod, error) {
	if q == nil {
		q = s.Pool
	}
	v, err := scanPaymentMethod(q.QueryRow(ctx, `
		SELECT `+paymentMethodCols+` FROM payment_methods
		WHERE shop_id=$1 AND public_id::text=$2`, shopID, publicID))
	if IsNoRows(err) {
		return PaymentMethod{}, apierrors.PaymentMethodNotFound
	}
	return v, err
}

// ActivePayMethodCodes returns the codes a shop may use for new payments.
// Used by PayOrder to validate every entry.method against the live dictionary.
func (s *Store) ActivePayMethodCodes(ctx context.Context, q DBTX, shopID int64) (map[string]bool, error) {
	if q == nil {
		q = s.Pool
	}
	rows, err := q.Query(ctx, `
		SELECT code FROM payment_methods WHERE shop_id=$1 AND status='active'`, shopID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		out[code] = true
	}
	return out, rows.Err()
}

// CreatePaymentMethod inserts a shop-defined method. Built-in codes are
// reserved: a custom row may not reuse cash/card/balance.
func (s *Store) CreatePaymentMethod(
	ctx context.Context, tx pgx.Tx, shopID int64, code, name string, sortOrder int, actorID int64,
) (PaymentMethod, error) {
	code = strings.TrimSpace(code)
	name = strings.TrimSpace(name)
	if code == "" || name == "" {
		return PaymentMethod{}, apierrors.InvalidArgument
	}
	if builtinCodes[code] {
		return PaymentMethod{}, apierrors.PaymentMethodConflict
	}
	var publicID string
	err := tx.QueryRow(ctx, `
		INSERT INTO payment_methods (shop_id, code, name, sort_order, builtin)
		VALUES ($1,$2,$3,$4,false) RETURNING public_id::text`, shopID, code, name, sortOrder).
		Scan(&publicID)
	if err != nil {
		return PaymentMethod{}, err
	}
	if err := appendPaymentMethodAudit(ctx, tx, shopID, actorID,
		"payment_method_created", publicID, map[string]any{"code": code, "name": name}); err != nil {
		return PaymentMethod{}, err
	}
	return s.PaymentMethod(ctx, tx, shopID, publicID)
}

// UpdatePaymentMethod changes name / order / status under an optimistic lock.
// Code is deliberately not accepted: built-in codes are immutable and a custom
// code is the snapshot written into historical payments.
func (s *Store) UpdatePaymentMethod(
	ctx context.Context, tx pgx.Tx, shopID int64, publicID string,
	name *string, sortOrder *int, status *string, version int, actorID int64,
) (PaymentMethod, error) {
	existing, err := s.PaymentMethod(ctx, tx, shopID, publicID)
	if err != nil {
		return PaymentMethod{}, err
	}
	nextName, nextOrder, nextStatus := existing.Name, existing.SortOrder, existing.Status
	if name != nil {
		nextName = strings.TrimSpace(*name)
		if nextName == "" {
			return PaymentMethod{}, apierrors.InvalidArgument
		}
	}
	if sortOrder != nil {
		nextOrder = *sortOrder
	}
	if status != nil {
		if *status != "active" && *status != "disabled" {
			return PaymentMethod{}, apierrors.InvalidArgument
		}
		nextStatus = *status
	}
	tag, err := tx.Exec(ctx, `
		UPDATE payment_methods
		SET name=$3, sort_order=$4, status=$5, version=version+1, updated_at=now()
		WHERE shop_id=$1 AND public_id::text=$2 AND version=$6`,
		shopID, publicID, nextName, nextOrder, nextStatus, version)
	if err != nil {
		return PaymentMethod{}, err
	}
	if tag.RowsAffected() == 0 {
		return PaymentMethod{}, errVersion
	}
	if err := appendPaymentMethodAudit(ctx, tx, shopID, actorID, "payment_method_updated", publicID,
		map[string]any{"name": nextName, "sort_order": nextOrder, "status": nextStatus}); err != nil {
		return PaymentMethod{}, err
	}
	return s.PaymentMethod(ctx, tx, shopID, publicID)
}

// DeletePaymentMethod removes a custom method with no payment/refund history.
// Built-in rows and referenced codes are rejected — use status='disabled' to
// retire a channel without rewriting history.
func (s *Store) DeletePaymentMethod(
	ctx context.Context, tx pgx.Tx, shopID int64, publicID string, actorID int64,
) error {
	v, err := s.PaymentMethod(ctx, tx, shopID, publicID)
	if err != nil {
		return err
	}
	if v.Builtin {
		return apierrors.PaymentMethodConflict
	}
	var used int
	if err := tx.QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM payment_entries WHERE shop_id=$1 AND method=$2) +
		  (SELECT count(*) FROM refund_entries  WHERE shop_id=$1 AND method=$2)`,
		shopID, v.Code).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return apierrors.PaymentMethodConflict
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM payment_methods WHERE shop_id=$1 AND public_id::text=$2`, shopID, publicID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apierrors.PaymentMethodNotFound
	}
	return appendPaymentMethodAudit(ctx, tx, shopID, actorID, "payment_method_deleted", publicID,
		map[string]any{"code": v.Code})
}

// builtinCodes are reserved and seeded by migration 00019. Kept here so the
// store can reject a custom row that would collide with a protected code.
var builtinCodes = map[string]bool{"cash": true, "card": true, "balance": true}

func appendPaymentMethodAudit(
	ctx context.Context, tx pgx.Tx, shopID, actorID int64,
	action, publicID string, payload map[string]any,
) error {
	return appendCategoryAudit(ctx, tx, shopID, actorID, action, publicID, payload, nowUTC())
}
