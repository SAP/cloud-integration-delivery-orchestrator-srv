package handler

// tms_extension.go — TMS extension HTTP endpoints (RFC 032 P0, aligned to :name in P7).
// Zero direct h.db access; passes immutable :name directly to service.
//
// Routes (registered in handler.go under CpiTenant.Manage scope):
//
//	GET   /api/v1/cpiTenant/:name/tmsExtension          — status overview
//	POST  /api/v1/cpiTenant/:name/tmsExtension/node     — select TMS node
//	GET   /api/v1/cpiTenant/:name/tmsExtension/routes   — live route list
//	POST  /api/v1/cpiTenant/:name/tmsExtension/preview  — read-only inspect
//	POST  /api/v1/cpiTenant/:name/tmsExtension/apply    — bootstrap apply
//	POST  /api/v1/cpiTenant/:name/tmsExtension/reset    — rolls TMS extension back to not_started

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
)

// GetTmsExtension returns the TMS extension status overview for a tenant.
//
// GET /api/v1/cpiTenant/:name/tmsExtension
func (h *Handler) GetTmsExtension(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}
	overview, err := h.svc.GetTmsExtensionOverview(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, overview)
}

// SelectTmsNode sets the TMS source node for the tenant.
//
// POST /api/v1/cpiTenant/:name/tmsExtension/node
func (h *Handler) SelectTmsNode(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	var body struct {
		NodeId   uint   `json:"nodeId"   binding:"required"`
		NodeName string `json:"nodeName" binding:"required"`
	}
	if err := ctx.ShouldBindJSON(&body); err != nil {
		Fail(ctx, http.StatusBadRequest, "nodeId and nodeName are required")
		return
	}

	if err := h.svc.SelectTmsNode(ctx.Request.Context(), name, body.NodeId, body.NodeName); err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{
		"tmsExtensionState": lifecycle.TmsNodeConfirmed,
		"nodeName":          body.NodeName,
		"nodeId":            body.NodeId,
	})
}

// GetTmsExtensionRoutes fetches the live Route list from TMS for the tenant's node.
//
// GET /api/v1/cpiTenant/:name/tmsExtension/routes
func (h *Handler) GetTmsExtensionRoutes(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	result, err := h.svc.GetCurrentNodeRoutes(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{
		"nodeName": result.NodeName,
		"routes":   result.Routes,
	})
}

// PreviewTmsExtension runs a read-only inspection of TMS extension prerequisites.
//
// POST /api/v1/cpiTenant/:name/tmsExtension/preview
func (h *Handler) PreviewTmsExtension(ctx *gin.Context) {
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

	preview, err := h.svc.PreviewTmsExtension(ctx.Request.Context(), name, body.CfToken)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, preview)
}

// ApplyTmsExtension creates a TMS extension bootstrap job.
//
// POST /api/v1/cpiTenant/:name/tmsExtension/apply
func (h *Handler) ApplyTmsExtension(ctx *gin.Context) {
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

	jobID, err := h.svc.ApplyTmsExtension(ctx.Request.Context(), name, body.CfToken)
	if err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{"jobId": jobID})
}

// ResetTmsExtension rolls the TMS extension back to not_started, clearing all
// TMS prerequisite and product fields.
//
// POST /api/v1/cpiTenant/:name/tmsExtension/reset
func (h *Handler) ResetTmsExtension(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	if err := h.svc.ResetTmsExtension(ctx.Request.Context(), name); err != nil {
		FailErr(ctx, err)
		return
	}

	OK(ctx, gin.H{"tenant": name})
}
