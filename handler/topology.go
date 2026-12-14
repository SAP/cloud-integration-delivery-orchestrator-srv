package handler

// topology.go — delivery topology endpoints (RFC 032 P1 Decision 9).
//
//	GET    /api/v1/deliveryTopology                       — list
//	GET    /api/v1/deliveryTopology/:id                   — current document + live plan
//	GET    /api/v1/deliveryTopology/:id/revisions         — version history
//	GET    /api/v1/deliveryTopology/:id/revisions/:rev    — document of a revision
//	GET    /api/v1/deliveryTopology/:id/export?revision=  — YAML export
//	POST   /api/v1/deliveryTopology?dryRun=               — create (one YAML or JSON document)
//	PUT    /api/v1/deliveryTopology/:id?baseRevision=&dryRun= — new revision
//	DELETE /api/v1/deliveryTopology/:id                   — soft delete

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

const maxTopologyBody = 1 << 20

// topologyResponse is the standard HTTP representation of an active topology
// (shared by list and detail endpoints, without duplicating derived fields
// from document such as description, transportMode or stageCount).
type topologyResponse struct {
	ID                uint              `json:"id"`
	Name              string            `json:"name"`
	CurrentRevision   int               `json:"currentRevision"`
	Document          topology.Document `json:"document"`
	ReferencedByRules []string          `json:"referencedByRules"`
	UpdatedBy         string            `json:"updatedBy"`
	UpdatedAt         time.Time         `json:"updatedAt"`
}

func toTopologyResponse(c service.CurrentTopology) topologyResponse {
	return topologyResponse{
		ID:                c.Topology.ID,
		Name:              c.Topology.Name,
		CurrentRevision:   c.Topology.CurrentRevision,
		Document:          topology.NewDocument(c.Revision.Definition),
		ReferencedByRules: c.ReferencedByRules,
		UpdatedBy:         c.Topology.UpdatedBy,
		UpdatedAt:         c.Topology.UpdatedAt,
	}
}

func (h *Handler) ListTopologies(ctx *gin.Context) {
	items, err := h.svc.ListTopologies(ctx.Request.Context())
	if err != nil {
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]topologyResponse, 0, len(items))
	for _, item := range items {
		out = append(out, toTopologyResponse(item))
	}
	OK(ctx, out)
}

func (h *Handler) GetTopology(ctx *gin.Context) {
	id, ok := parseTopologyID(ctx)
	if !ok {
		return
	}
	cur, res, err := h.svc.GetTopology(ctx.Request.Context(), id)
	if err != nil {
		failTopology(ctx, err, nil)
		return
	}
	OK(ctx, struct {
		topologyResponse
		topology.Resolution
	}{
		topologyResponse: toTopologyResponse(cur),
		Resolution:       res,
	})
}

func (h *Handler) GetTopologyTmsView(ctx *gin.Context) {
	id, ok := parseTopologyID(ctx)
	if !ok {
		return
	}
	view, err := h.svc.GetTopologyTmsView(ctx.Request.Context(), id)
	if err != nil {
		failTopology(ctx, err, nil)
		return
	}
	OK(ctx, view)
}

func (h *Handler) ListTopologyRevisions(ctx *gin.Context) {
	id, ok := parseTopologyID(ctx)
	if !ok {
		return
	}
	revs, err := h.svc.ListTopologyRevisions(ctx.Request.Context(), id)
	if err != nil {
		failTopology(ctx, err, nil)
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
	id, ok := parseTopologyID(ctx)
	if !ok {
		return
	}
	rev, err := strconv.Atoi(ctx.Param("rev"))
	if err != nil || rev <= 0 {
		Fail(ctx, http.StatusBadRequest, "invalid revision")
		return
	}
	doc, _, err := h.svc.GetTopologyRevisionDocument(ctx.Request.Context(), id, rev)
	if err != nil {
		failTopology(ctx, err, nil)
		return
	}
	OK(ctx, gin.H{"revision": rev, "document": doc})
}

func (h *Handler) ExportTopology(ctx *gin.Context) {
	id, ok := parseTopologyID(ctx)
	if !ok {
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
	doc, _, err := h.svc.GetTopologyRevisionDocument(ctx.Request.Context(), id, rev)
	if err != nil {
		failTopology(ctx, err, nil)
		return
	}
	out, err := topology.EncodeYAML(doc)
	if err != nil {
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	ctx.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": doc.Name + ".yaml"}))
	ctx.Data(http.StatusOK, "application/yaml; charset=utf-8", out)
}

func (h *Handler) CreateTopology(ctx *gin.Context) {
	in, ok := readTopologyInput(ctx)
	if !ok {
		return
	}
	dryRun := ctx.Query("dryRun") == "true"
	preview, err := h.svc.CreateTopology(ctx.Request.Context(), in, service.UserID(ctx), dryRun)
	if err != nil {
		failTopology(ctx, err, preview)
		return
	}
	OK(ctx, gin.H{"dryRun": dryRun, "result": preview})
}

func (h *Handler) UpdateTopology(ctx *gin.Context) {
	id, ok := parseTopologyID(ctx)
	if !ok {
		return
	}
	base, err := strconv.Atoi(ctx.Query("baseRevision"))
	if err != nil || base <= 0 {
		Fail(ctx, http.StatusBadRequest, "baseRevision query parameter is required")
		return
	}
	in, ok := readTopologyInput(ctx)
	if !ok {
		return
	}
	dryRun := ctx.Query("dryRun") == "true"
	preview, err := h.svc.UpdateTopology(ctx.Request.Context(), id, base, in, service.UserID(ctx), dryRun)
	if err != nil {
		failTopology(ctx, err, preview)
		return
	}
	OK(ctx, gin.H{"dryRun": dryRun, "result": preview})
}

func (h *Handler) DeleteTopology(ctx *gin.Context) {
	id, ok := parseTopologyID(ctx)
	if !ok {
		return
	}
	if err := h.svc.DeleteTopology(ctx.Request.Context(), id, service.UserID(ctx)); err != nil {
		failTopology(ctx, err, nil)
		return
	}
	OK(ctx, id)
}

func parseTopologyID(ctx *gin.Context) (uint, bool) {
	id, err := strconv.Atoi(ctx.Param("id"))
	if err != nil || id <= 0 {
		Fail(ctx, http.StatusBadRequest, "invalid topology id")
		return 0, false
	}
	return uint(id), true
}

// readTopologyInput decodes the request body: exactly one YAML document, or a
// JSON document (JSON is valid YAML).
func readTopologyInput(ctx *gin.Context) (service.TopologyInput, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(ctx.Writer, ctx.Request.Body, maxTopologyBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			FailCode(ctx, http.StatusRequestEntityTooLarge, "TOPOLOGY_BODY_TOO_LARGE", err.Error())
		} else {
			Fail(ctx, http.StatusBadRequest, "cannot read request body: "+err.Error())
		}
		return service.TopologyInput{}, false
	}
	docs, err := topology.Decode(body)
	if err != nil {
		FailCode(ctx, http.StatusBadRequest, "TOPOLOGY_PARSE_ERROR", err.Error())
		return service.TopologyInput{}, false
	}
	if len(docs) != 1 {
		FailCode(ctx, http.StatusBadRequest, "TOPOLOGY_DOCUMENT_COUNT_INVALID", fmt.Sprintf("exactly one document is required, got %d", len(docs)))
		return service.TopologyInput{}, false
	}
	d := docs[0]
	return service.TopologyInput{Doc: d.Doc, DecodeErrors: d.Errors, DecodeWarnings: d.Warnings}, true
}

func failTopology(ctx *gin.Context, err error, details any) {
	switch {
	case errors.Is(err, service.ErrTopologyNotFound):
		FailCode(ctx, http.StatusNotFound, "TOPOLOGY_NOT_FOUND", err.Error())
	case errors.Is(err, service.ErrTopologyRevisionNotFound):
		FailCode(ctx, http.StatusNotFound, "TOPOLOGY_REVISION_NOT_FOUND", err.Error())
	case errors.Is(err, service.ErrTopologyInvalid):
		FailCodeErrors(ctx, http.StatusBadRequest, "TOPOLOGY_INVALID", err.Error(), details)
	case errors.Is(err, service.ErrTopologyRevisionConflict):
		FailCodeErrors(ctx, http.StatusConflict, "TOPOLOGY_REVISION_CONFLICT", err.Error(), details)
	case errors.Is(err, service.ErrTopologyNameExists):
		FailCode(ctx, http.StatusConflict, "TOPOLOGY_NAME_EXISTS", err.Error())
	case errors.Is(err, service.ErrTopologyInUse):
		FailCode(ctx, http.StatusConflict, "TOPOLOGY_IN_USE", err.Error())
	case errors.Is(err, service.ErrTopologyNotTMS):
		FailCode(ctx, http.StatusBadRequest, "TOPOLOGY_NOT_TMS", err.Error())
	default:
		Fail(ctx, http.StatusInternalServerError, err.Error())
	}
}
