package http

import (
	"errors"
	"strings"

	apierrors "github.com/WeijianHuang/porch-os/internal/platform/errors"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

// ListPaymentMethods returns the shop-scoped payment-channel dictionary
// (ADR-0033) including disabled rows, in stable display order.
func (h *Handler) ListPaymentMethods(c *gin.Context) {
	if !hasPerm(Current(c), "shop.read") {
		fail(c, apierrors.PermissionDenied)
		return
	}
	p := Current(c)
	v, err := h.Store.ListPaymentMethods(c.Request.Context(), nil, p.ShopID)
	if err != nil {
		fail(c, pgErr(err))
		return
	}
	ok(c, 200, v, nil)
}

func (h *Handler) CreatePaymentMethod(c *gin.Context) {
	if !hasPerm(Current(c), "shop.write") {
		fail(c, apierrors.PermissionDenied)
		return
	}
	p := Current(c)
	var req struct {
		Code      string `json:"code"`
		Name      string `json:"name"`
		SortOrder int    `json:"sort_order"`
	}
	if err := decode(c, &req); err != nil {
		badRequest(c, err)
		return
	}
	req.Code, req.Name = strings.TrimSpace(req.Code), strings.TrimSpace(req.Name)
	if req.Code == "" || req.Name == "" {
		badRequest(c, errors.New("code and name are required"))
		return
	}
	h.runWrite(c, func(tx pgx.Tx) (int, any, error) {
		v, err := h.Store.CreatePaymentMethod(c.Request.Context(), tx, p.ShopID,
			req.Code, req.Name, req.SortOrder, p.UserID)
		if err != nil {
			return 0, nil, pgErr(err)
		}
		return 201, h.envelope(c, v, nil), nil
	})
}

func (h *Handler) UpdatePaymentMethod(c *gin.Context) {
	if !hasPerm(Current(c), "shop.write") {
		fail(c, apierrors.PermissionDenied)
		return
	}
	p := Current(c)
	var req struct {
		Name      *string `json:"name"`
		SortOrder *int    `json:"sort_order"`
		Status    *string `json:"status"`
		Version   int     `json:"version"`
	}
	if err := decode(c, &req); err != nil || req.Version < 0 {
		badRequest(c, errors.New("version is required"))
		return
	}
	if req.Name == nil && req.SortOrder == nil && req.Status == nil {
		badRequest(c, errors.New("at least one field is required"))
		return
	}
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			badRequest(c, errors.New("name must not be blank"))
			return
		}
		req.Name = &trimmed
	}
	h.runWrite(c, func(tx pgx.Tx) (int, any, error) {
		v, err := h.Store.UpdatePaymentMethod(c.Request.Context(), tx, p.ShopID,
			c.Param("methodId"), req.Name, req.SortOrder, req.Status, req.Version, p.UserID)
		if err != nil {
			return 0, nil, pgErr(err)
		}
		return 200, h.envelope(c, v, nil), nil
	})
}

func (h *Handler) DeletePaymentMethod(c *gin.Context) {
	if !hasPerm(Current(c), "shop.write") {
		fail(c, apierrors.PermissionDenied)
		return
	}
	p := Current(c)
	h.runWrite(c, func(tx pgx.Tx) (int, any, error) {
		if err := h.Store.DeletePaymentMethod(c.Request.Context(), tx, p.ShopID,
			c.Param("methodId"), p.UserID); err != nil {
			return 0, nil, pgErr(err)
		}
		return 200, h.envelope(c, gin.H{"deleted": true}, nil), nil
	})
}
