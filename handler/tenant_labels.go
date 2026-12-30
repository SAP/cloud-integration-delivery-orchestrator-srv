package handler

// tenant_labels.go — tenant label directory and topology membership read endpoints
// (RFC 032 P1/P7: label writes are unified into POST /cpiTenant and PUT /cpiTenant/:name).
//
//	GET  /api/v1/tenantLabels                  — keys, values and usage counts (CpiTenant.Read)
//	GET  /api/v1/cpiTenant/:name/topologies    — topologies / stages the tenant falls into (CpiTenant.Read)

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

func (h *Handler) GetLabelUsage(ctx *gin.Context) {
	usage, err := h.svc.LabelUsage(ctx.Request.Context())
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, usage)
}

func (h *Handler) GetTenantTopologies(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}
	ms, err := h.svc.TenantTopologies(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, ms)
}
