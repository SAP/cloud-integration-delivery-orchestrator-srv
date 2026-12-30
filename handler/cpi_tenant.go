package handler

// cpi_tenant.go — declarative CpiTenant HTTP endpoints (RFC 032 P7 Decisions 1–5).
// Mirrors DeliveryRule & DeliveryTopology (zero handler DTOs, zero h.db access).
//
//	GET    /api/v1/cpiTenant                                            — list
//	GET    /api/v1/cpiTenant/:name                                      — detail
//	GET    /api/v1/cpiTenant/:name/export                               — YAML export
//	POST   /api/v1/cpiTenant?dryRun=                                    — create (JSON or YAML)
//	PUT    /api/v1/cpiTenant/:name?baseRevision=&allowMissing=&dryRun=  — update / upsert (JSON or YAML)
//	DELETE /api/v1/cpiTenant/:name                                      — soft delete (204)
//	GET    /api/v1/counts/cpiTenant                                     — count

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tenant"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

var tenantDecodeCodes = resourceDecodeCodes{
	TooLarge:      "TENANT_BODY_TOO_LARGE",
	ParseError:    "TENANT_PARSE_ERROR",
	DocumentCount: "TENANT_DOCUMENT_COUNT_INVALID",
	Invalid:       "TENANT_INVALID",
}

func bindTenantDoc(ctx *gin.Context, dryRun bool) (tenant.Definition, []resource.Issue, bool) {
	doc, warnings, ok := bindResourceDocument(
		ctx,
		tenantDecodeCodes,
		tenant.Kind,
		tenant.SchemaVersion,
		func(d resource.Document[tenant.Definition]) bool {
			return d.SchemaVersion == 0 && d.Kind == "" && d.Spec.Name == "" &&
				d.Spec.CfApiEndpoint == "" && d.Spec.CfOrg == "" && d.Spec.CfSpace == "" && len(d.Spec.Labels) == 0
		},
		func(d resource.Document[tenant.Definition]) (string, int) { return d.Kind, d.SchemaVersion },
		dryRun,
		func(dry bool, violations, warnings []resource.Issue) any {
			return service.TenantWriteResult{
				WriteResult: resource.WriteResult[service.CpiTenant]{
					DryRun:     dry,
					Changed:    false,
					Violations: violations,
					Warnings:   warnings,
				},
				Changes:          []service.LabelMembershipChange{},
				ExecutionChanges: []service.LabelExecutionChange{},
			}
		},
	)
	return doc.Spec, warnings, ok
}

func (h *Handler) GetCpiTenants(ctx *gin.Context) {
	tenants, err := h.svc.ListCpiTenants(ctx.Request.Context())
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, tenants)
}

func (h *Handler) GetCpiTenant(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}
	t, err := h.svc.GetCpiTenant(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, t)
}

func (h *Handler) ExportCpiTenant(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}
	t, err := h.svc.GetCpiTenant(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	writeYAMLDownload(ctx, resource.NewDocument(tenant.SchemaVersion, tenant.Kind, service.TenantDefinitionOf(t)), t.Name)
}

func (h *Handler) CreateCpiTenant(ctx *gin.Context) {
	dryRun := ctx.Query("dryRun") == "true"
	def, decodeWarnings, ok := bindTenantDoc(ctx, dryRun)
	if !ok {
		return
	}
	res, err := h.svc.CreateCpiTenant(ctx.Request.Context(), def, service.UserID(ctx), dryRun)
	res.Warnings = append(decodeWarnings, res.Warnings...)
	if err != nil {
		if len(res.Violations) > 0 {
			FailErr(ctx, errcode.WithDetails(err, res))
		} else {
			FailErr(ctx, err)
		}
		return
	}
	OK(ctx, res)
}

func (h *Handler) UpdateCpiTenant(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}
	opts, ok := parseResourceWriteOpts(ctx)
	if !ok {
		return
	}
	def, decodeWarnings, ok := bindTenantDoc(ctx, opts.DryRun)
	if !ok {
		return
	}
	res, err := h.svc.UpdateCpiTenant(ctx.Request.Context(), name, opts, def, service.UserID(ctx))
	res.Warnings = append(decodeWarnings, res.Warnings...)
	if err != nil {
		if len(res.Violations) > 0 || res.Resource != nil {
			FailErr(ctx, errcode.WithDetails(err, res))
		} else {
			FailErr(ctx, err)
		}
		return
	}
	OK(ctx, res)
}

func (h *Handler) DeleteCpiTenant(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}
	if err := h.svc.DeleteCpiTenant(ctx.Request.Context(), name, service.UserID(ctx)); err != nil {
		FailErr(ctx, err)
		return
	}
	NoContent(ctx)
}

func (h *Handler) CpiTenantCounts(ctx *gin.Context) {
	total, err := h.svc.CountCpiTenants(ctx.Request.Context())
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, StatusCount{Total: total})
}
