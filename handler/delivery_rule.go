package handler

// delivery_rule.go — declarative DeliveryRule HTTP endpoints (RFC 032 P7 Decisions 1, 2, 5, 6).
// Zero handler DTOs, zero direct h.db access; service returns canonical service.DeliveryRule
// and resource.WriteResult[service.DeliveryRule] directly.
//
//	GET    /api/v1/deliveryRule                                         — list
//	GET    /api/v1/deliveryRule/:name                                   — detail
//	GET    /api/v1/deliveryRule/:name/export                            — YAML export
//	POST   /api/v1/deliveryRule?dryRun=                                 — create (JSON or YAML)
//	PUT    /api/v1/deliveryRule/:name?baseRevision=&allowMissing=&dryRun= — update / upsert
//	DELETE /api/v1/deliveryRule/:name                                   — soft delete (204)
//	GET    /api/v1/counts/deliveryRule                                  — count

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

const (
	ruleSchemaVersion = 1
	kindDeliveryRule  = "DeliveryRule"
)

var ruleDecodeCodes = resourceDecodeCodes{
	TooLarge:      "RULE_BODY_TOO_LARGE",
	ParseError:    "RULE_PARSE_ERROR",
	DocumentCount: "RULE_DOCUMENT_COUNT_INVALID",
	Invalid:       "RULE_INVALID",
}

func bindRuleDoc(ctx *gin.Context, dryRun bool) (service.DeliveryRuleDefinition, []resource.Issue, bool) {
	doc, warnings, ok := bindResourceDocument(
		ctx,
		ruleDecodeCodes,
		kindDeliveryRule,
		ruleSchemaVersion,
		func(d resource.Document[service.DeliveryRuleDefinition]) bool {
			return d.SchemaVersion == 0 && d.Kind == "" && d.Spec.Name == "" &&
				len(d.Spec.Labels) == 0 && d.Spec.Topology == "" && d.Spec.VersionPattern == "" &&
				!d.Spec.Active && !d.Spec.SkipApprove && !d.Spec.RequireJira
		},
		func(d resource.Document[service.DeliveryRuleDefinition]) (string, int) { return d.Kind, d.SchemaVersion },
		dryRun,
		nil,
	)
	return doc.Spec, warnings, ok
}

func (h *Handler) GetDeliveryRules(ctx *gin.Context) {
	rules, err := h.svc.ListDeliveryRules(ctx.Request.Context())
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, rules)
}

func (h *Handler) GetDeliveryRule(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "rule name is required")
		return
	}
	rule, err := h.svc.GetDeliveryRule(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, rule)
}

func (h *Handler) ExportDeliveryRule(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "rule name is required")
		return
	}
	rule, err := h.svc.GetDeliveryRule(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	writeYAMLDownload(ctx, resource.NewDocument(ruleSchemaVersion, kindDeliveryRule, service.DeliveryRuleDefinitionOf(rule)), rule.Name)
}

func (h *Handler) CreateDeliveryRule(ctx *gin.Context) {
	dryRun := ctx.Query("dryRun") == "true"
	def, decodeWarnings, ok := bindRuleDoc(ctx, dryRun)
	if !ok {
		return
	}
	res, err := h.svc.CreateDeliveryRule(ctx.Request.Context(), def, service.UserID(ctx), dryRun)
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

func (h *Handler) UpdateDeliveryRule(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "rule name is required")
		return
	}
	opts, ok := parseResourceWriteOpts(ctx)
	if !ok {
		return
	}
	def, decodeWarnings, ok := bindRuleDoc(ctx, opts.DryRun)
	if !ok {
		return
	}
	res, err := h.svc.UpdateDeliveryRule(ctx.Request.Context(), name, opts, def, service.UserID(ctx))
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

func (h *Handler) DeleteDeliveryRule(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "rule name is required")
		return
	}
	if err := h.svc.DeleteDeliveryRule(ctx.Request.Context(), name, service.UserID(ctx)); err != nil {
		FailErr(ctx, err)
		return
	}
	NoContent(ctx)
}

func (h *Handler) DeliveryRuleCounts(ctx *gin.Context) {
	total, err := h.svc.CountDeliveryRules(ctx.Request.Context())
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, StatusCount{Total: total})
}
