package handler

// topology.go — delivery topology endpoints (RFC 032 P1 Decision 9, aligned by P7 Decisions 1, 2, 5, 6).
// Zero handler DTOs; shares bindResourceDocument & writeYAMLDownload with CpiTenant and DeliveryRule.
//
//	GET    /api/v1/deliveryTopology                                         — list
//	GET    /api/v1/deliveryTopology/:name                                   — authoritative definition + live resolution
//	GET    /api/v1/deliveryTopology/:name/tmsView                           — read-only cTMS view
//	GET    /api/v1/deliveryTopology/:name/revisions                         — version history
//	GET    /api/v1/deliveryTopology/:name/revisions/:rev                    — document of a revision
//	GET    /api/v1/deliveryTopology/:name/export?revision=                  — YAML export
//	POST   /api/v1/deliveryTopology?dryRun=                                 — create (JSON or YAML)
//	PUT    /api/v1/deliveryTopology/:name?baseRevision=&allowMissing=&dryRun= — new revision / upsert (JSON or YAML)
//	DELETE /api/v1/deliveryTopology/:name                                   — soft delete (204)

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

var topologyDecodeCodes = resourceDecodeCodes{
	TooLarge:      "TOPOLOGY_BODY_TOO_LARGE",
	ParseError:    "TOPOLOGY_PARSE_ERROR",
	DocumentCount: "TOPOLOGY_DOCUMENT_COUNT_INVALID",
	Invalid:       "TOPOLOGY_INVALID",
}

func bindTopologyDoc(ctx *gin.Context, dryRun bool) (topology.Definition, []resource.Issue, bool) {
	doc, warnings, ok := bindResourceDocument(
		ctx,
		topologyDecodeCodes,
		topology.KindTopology,
		topology.SchemaVersion,
		func(d topology.Document) bool {
			return d.SchemaVersion == 0 && d.Kind == "" && d.Name == "" && len(d.Labels) == 0 &&
				d.Description == "" && d.TransportMode == "" && len(d.Stages) == 0
		},
		func(d topology.Document) (string, int) { return d.Kind, d.SchemaVersion },
		dryRun,
		func(dry bool, violations, warnings []resource.Issue) any {
			return service.TopologyWriteResult{
				WriteResult: resource.WriteResult[service.DeliveryTopology]{
					DryRun:     dry,
					Changed:    false,
					Violations: violations,
					Warnings:   warnings,
				},
				Rejections: []topology.Issue{},
				Changes:    []topology.TopologyChange{},
			}
		},
	)
	return doc.TopologyDefinition, warnings, ok
}

func (h *Handler) ListTopologies(ctx *gin.Context) {
	items, err := h.svc.ListTopologies(ctx.Request.Context())
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, items)
}

func (h *Handler) GetTopology(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	t, err := h.svc.GetTopology(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, t)
}

func (h *Handler) GetTopologyTmsView(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	view, err := h.svc.GetTopologyTmsView(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, view)
}

func (h *Handler) ListTopologyRevisions(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	revs, err := h.svc.ListTopologyRevisions(ctx.Request.Context(), name)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	type revisionItem struct {
		Revision  int       `json:"revision"`
		CreatedBy string    `json:"createdBy"`
		CreatedAt time.Time `json:"createdAt"`
	}
	out := make([]revisionItem, 0, len(revs))
	for _, r := range revs {
		out = append(out, revisionItem{Revision: r.Revision, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt})
	}
	OK(ctx, out)
}

func (h *Handler) GetTopologyRevision(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	rev, err := strconv.Atoi(ctx.Param("rev"))
	if err != nil || rev <= 0 {
		Fail(ctx, http.StatusBadRequest, "invalid revision")
		return
	}
	doc, _, err := h.svc.GetTopologyRevisionDocument(ctx.Request.Context(), name, rev)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, gin.H{"revision": rev, "document": doc})
}

func (h *Handler) ExportTopology(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	rev := 0
	if s := ctx.Query("revision"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			Fail(ctx, http.StatusBadRequest, "invalid revision")
			return
		}
		rev = n
	}
	doc, _, err := h.svc.GetTopologyRevisionDocument(ctx.Request.Context(), name, rev)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	writeYAMLDownload(ctx, doc, doc.Name)
}

func (h *Handler) CreateTopology(ctx *gin.Context) {
	dryRun := ctx.Query("dryRun") == "true"
	def, decodeWarnings, ok := bindTopologyDoc(ctx, dryRun)
	if !ok {
		return
	}
	res, err := h.svc.CreateTopology(ctx.Request.Context(), def, service.UserID(ctx), dryRun)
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

func (h *Handler) UpdateTopology(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	opts, ok := parseResourceWriteOpts(ctx)
	if !ok {
		return
	}
	def, decodeWarnings, ok := bindTopologyDoc(ctx, opts.DryRun)
	if !ok {
		return
	}
	res, err := h.svc.UpdateTopology(ctx.Request.Context(), name, opts, def, service.UserID(ctx))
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

func (h *Handler) DeleteTopology(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "topology name is required")
		return
	}
	if err := h.svc.DeleteTopology(ctx.Request.Context(), name, service.UserID(ctx)); err != nil {
		FailErr(ctx, err)
		return
	}
	NoContent(ctx)
}
