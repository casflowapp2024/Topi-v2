package http

import (
	"cash-flow/internal/core/domain"
	"cash-flow/internal/core/port"
	"strconv"

	"github.com/gin-gonic/gin"
)

// EmailReviewHandler: Usuarios → "Leer correos" (migration 000057). Admin only and audited; one person per request.
type EmailReviewHandler struct {
	svc port.EmailReviewService
}

// NewEmailReviewHandler creates a new EmailReviewHandler instance
func NewEmailReviewHandler(svc port.EmailReviewService) *EmailReviewHandler {
	return &EmailReviewHandler{svc: svc}
}

func reviewID(ctx *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(ctx.Param("review"), 10, 64)
	if err != nil || id <= 0 {
		handleError(ctx, domain.ErrDataNotFound)
		return 0, false
	}
	return id, true
}

// Overview is GET /admin/users/:id/email-reviews: accounts read from email, today in the person's zone, reviews
func (h *EmailReviewHandler) Overview(ctx *gin.Context) {
	overview, err := h.svc.Overview(ctx, ctx.Param("id"))
	respond(ctx, overview, err)
}

// Create is POST /admin/users/:id/email-reviews: read a range of days for review (nothing is created yet)
func (h *EmailReviewHandler) Create(ctx *gin.Context) {
	var req domain.EmailReviewRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		validationError(ctx, err)
		return
	}
	review, err := h.svc.Create(ctx, adminID(ctx), ctx.Param("id"), req)
	respond(ctx, review, err)
}

// Detail is GET /admin/users/:id/email-reviews/:review: the counts and, while open, the candidates
func (h *EmailReviewHandler) Detail(ctx *gin.Context) {
	id, ok := reviewID(ctx)
	if !ok {
		return
	}
	detail, err := h.svc.Detail(ctx, ctx.Param("id"), id)
	respond(ctx, detail, err)
}

// Apply is POST /admin/users/:id/email-reviews/:review/apply: the chosen candidates become transactions
func (h *EmailReviewHandler) Apply(ctx *gin.Context) {
	id, ok := reviewID(ctx)
	if !ok {
		return
	}
	var req domain.EmailReviewApply
	if err := ctx.ShouldBindJSON(&req); err != nil {
		validationError(ctx, err)
		return
	}
	result, err := h.svc.Apply(ctx, adminID(ctx), ctx.Param("id"), id, req)
	respond(ctx, result, err)
}

// Discard is POST /admin/users/:id/email-reviews/:review/discard: nothing is created and the candidates are deleted
func (h *EmailReviewHandler) Discard(ctx *gin.Context) {
	id, ok := reviewID(ctx)
	if !ok {
		return
	}
	respond(ctx, nil, h.svc.Discard(ctx, adminID(ctx), ctx.Param("id"), id))
}
