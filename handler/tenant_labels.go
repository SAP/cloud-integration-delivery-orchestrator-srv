package handler

// tenant_labels.go — tenant label endpoints (RFC 032 P1 Decisions 8 / 9).
//
//	GET  /api/v1/cpiTenant/labels            — keys, values and usage counts (CpiTenant.Read)
//	GET  /api/v1/cpiTenant/:id/topologies    — topologies / stages the tenant falls into (CpiTenant.Read)
//	POST /api/v1/cpiTenant/:id/labels/plan   — label plan (CpiTenant.Manage + DeliveryRule.Manage)
//	PUT  /api/v1/cpiTenant/:id/labels        — label apply (CpiTenant.Manage + DeliveryRule.Manage)

import (
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

// labelsRequest replaces all labels of a tenant. labels is required so that a
// malformed request cannot clear them; clearing needs an explicit {}.
type labelsRequest struct {
	Labels  map[string]string `json:"labels" binding:"required"`
	Confirm bool              `json:"confirm"`
}

func (h *Handler) GetLabelUsage(ctx *gin.Context) {
	usage, err := h.svc.LabelUsage(ctx.Request.Context())
	if err != nil {
		Fail(ctx, 500, err.Error())
		return
	}
	OK(ctx, usage)
}

func (h *Handler) GetTenantTopologies(ctx *gin.Context) {
	id, ok := parseTenantID(ctx)
	if !ok {
		return
	}
	ms, err := h.svc.TenantTopologies(ctx.Request.Context(), id)
	if err != nil {
		failLabels(ctx, err, nil)
		return
	}
	OK(ctx, ms)
}

func (h *Handler) PlanTenantLabels(ctx *gin.Context) {
	id, ok := parseTenantID(ctx)
	if !ok {
		return
	}
	var req labelsRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		Fail(ctx, 400, err.Error())
		return
	}
	res, err := h.svc.PlanTenantLabels(ctx.Request.Context(), id, req.Labels)
	if err != nil {
		failLabels(ctx, err, nil)
		return
	}
	OK(ctx, res)
}

func (h *Handler) ApplyTenantLabels(ctx *gin.Context) {
	id, ok := parseTenantID(ctx)
	if !ok {
		return
	}
	var req labelsRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		Fail(ctx, 400, err.Error())
		return
	}
	res, err := h.svc.ApplyTenantLabels(ctx.Request.Context(), id, req.Labels, req.Confirm, service.UserID(ctx))
	if err != nil {
		failLabels(ctx, err, res)
		return
	}
	OK(ctx, res)
}

func failLabels(ctx *gin.Context, err error, details any) {
	switch {
	case errors.Is(err, service.ErrTenantNotFound):
		FailCode(ctx, 404, "TENANT_NOT_FOUND", err.Error())
	case errors.Is(err, service.ErrLabelsInvalid):
		FailCode(ctx, 400, "LABELS_INVALID", err.Error())
	case errors.Is(err, service.ErrLabelsI4Violation):
		FailCodeErrors(ctx, 409, "LABELS_I4_VIOLATION", err.Error(), details)
	case errors.Is(err, service.ErrLabelsConfirmRequired):
		FailCodeErrors(ctx, 409, "LABELS_CONFIRM_REQUIRED", err.Error(), details)
	case errors.Is(err, service.ErrLabelsChanged):
		FailCode(ctx, 409, "LABELS_CHANGED", err.Error())
	default:
		Fail(ctx, 500, err.Error())
	}
}
