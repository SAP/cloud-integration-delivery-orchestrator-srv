package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// PreviewBootstrap runs a read-only inspection of the tenant's local
// prerequisites and returns a BootstrapPreview describing what is present,
// what is missing, and what ApplyBootstrap would create.
//
// Requires: { "cfToken": "<bearer-token>" } in the request body.
//
// POST /api/v1/cpiTenant/:name/bootstrap/preview
func (h *Handler) PreviewBootstrap(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	var body struct {
		CfToken string `json:"cfToken" binding:"required"`
	}
	if err := ctx.ShouldBindJSON(&body); err != nil {
		Fail(ctx, http.StatusBadRequest, "cfToken is required")
		return
	}

	preview, err := h.svc.PreviewBootstrap(ctx.Request.Context(), name, body.CfToken)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, preview)
}

// ApplyBootstrap creates an "apply" bootstrap job and launches it
// asynchronously.  Returns the job ID immediately; use GetBootstrapStatus
// to poll progress.
//
// Requires: { "cfToken": "<bearer-token>" } in the request body.
//
// POST /api/v1/cpiTenant/:name/bootstrap/apply
func (h *Handler) ApplyBootstrap(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	var body struct {
		CfToken string `json:"cfToken" binding:"required"`
	}
	if err := ctx.ShouldBindJSON(&body); err != nil {
		Fail(ctx, http.StatusBadRequest, "cfToken is required")
		return
	}

	jobID, err := h.svc.ApplyBootstrap(ctx.Request.Context(), name, body.CfToken)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{"jobId": jobID})
}

// GetBootstrapStatus returns the most recent TenantBootstrapJob for the tenant.
//
// GET /api/v1/cpiTenant/:name/bootstrap/status
func (h *Handler) GetBootstrapStatus(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	job, err := h.svc.GetBootstrapStatus(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, job)
}

// RetryBootstrap creates a "retry" bootstrap job that continues from the step
// where the previous job failed.  Runs asynchronously; returns the new job ID.
//
// Requires: { "cfToken": "<bearer-token>" } in the request body.
//
// POST /api/v1/cpiTenant/:name/bootstrap/retry
func (h *Handler) RetryBootstrap(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	var body struct {
		CfToken string `json:"cfToken" binding:"required"`
	}
	if err := ctx.ShouldBindJSON(&body); err != nil {
		Fail(ctx, http.StatusBadRequest, "cfToken is required")
		return
	}

	jobID, err := h.svc.ApplyBootstrap(ctx.Request.Context(), name, body.CfToken)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{"jobId": jobID})
}

// ResetBootstrap rolls the tenant back to configured state, clearing all
// bootstrap prerequisite and product fields.
//
// No request body required.
//
// POST /api/v1/cpiTenant/:name/bootstrap/reset
func (h *Handler) ResetBootstrap(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	if err := h.svc.ResetBootstrap(ctx.Request.Context(), name); err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{"tenant": name})
}
