package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

func (h *Handler) CreateDr(c *gin.Context) {
	var req struct {
		Name           string `json:"Name"`
		Description    string `json:"Description"`
		JiraLink       string `json:"JiraLink"`
		DeliveryRuleID uint   `json:"DeliveryRuleID"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	if req.DeliveryRuleID == 0 {
		Fail(c, http.StatusBadRequest, "missing delivery rule")
		return
	}
	if req.Name == "" {
		Fail(c, http.StatusBadRequest, "missing name")
		return
	}

	rule, err := h.svc.GetDeliveryRuleWithAcc(req.DeliveryRuleID)
	if err != nil {
		FailErr(c, err)
		return
	}
	if err := checkJIRA(req.JiraLink, rule); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}

	resolved, sourceTenantID, err := h.svc.ResolveTopologyForRule(c.Request.Context(), &rule)
	if err != nil {
		FailErr(c, err)
		return
	}

	user := service.UserID(c)
	dr := db.DeliveryRequest{
		Name:             req.Name,
		Description:      req.Description,
		JiraLink:         req.JiraLink,
		SourceTenantID:   sourceTenantID,
		DeliveryRuleID:   rule.ID,
		ResolvedTopology: resolved,
		AggregateStatus:  lifecycle.AggPending,
		CreatedBy:        user,
		UpdatedBy:        user,
	}

	if err := h.svc.CreateDeliveryRequest(&dr); err != nil {
		Fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	dr.DeliveryRule = rule
	OK(c, dr)
}

// update DeliveryRequest, not including ops
func (h *Handler) UpdateDr(c *gin.Context) {
	var req struct {
		ID             uint   `json:"ID"`
		Name           string `json:"Name"`
		Description    string `json:"Description"`
		JiraLink       string `json:"JiraLink"`
		DeliveryRuleID uint   `json:"DeliveryRuleID"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	var existing db.DeliveryRequest
	if err := h.db.First(&existing, req.ID).Error; err != nil {
		Fail(c, http.StatusNotFound, fmt.Sprintf("delivery request id %d not found", req.ID))
		return
	}
	if existing.ApprovedAt != nil {
		FailErr(c, service.ErrDrFrozen)
		return
	}
	if existing.AggregateStatus != lifecycle.AggPending && existing.AggregateStatus != lifecycle.AggWaitingApprove {
		Fail(c, http.StatusBadRequest, "only pending or waiting approval delivery request can be updated")
		return
	}
	if req.DeliveryRuleID != 0 && req.DeliveryRuleID != existing.DeliveryRuleID {
		FailCode(c, http.StatusBadRequest, "DR_RULE_IMMUTABLE", "delivery rule cannot be changed after delivery request creation")
		return
	}
	if req.Name == "" {
		Fail(c, http.StatusBadRequest, "name cannot be empty")
		return
	}
	user := service.UserID(c)
	// check and update JIRA
	if existing.JiraLink != req.JiraLink {
		rule, err := h.svc.GetDeliveryRuleWithAcc(existing.DeliveryRuleID)
		if err != nil {
			Fail(c, http.StatusInternalServerError, err.Error())
			return
		}
		if err := checkJIRA(req.JiraLink, rule); err != nil {
			Fail(c, http.StatusBadRequest, err.Error())
			return
		}
		existing.JiraLink = req.JiraLink
	}
	if err := h.db.Model(&existing).Updates(map[string]any{
		"name":        req.Name,
		"description": req.Description,
		"jira_link":   existing.JiraLink,
		"updated_by":  user,
	}).Error; err != nil {
		Fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	existing.Name = req.Name
	existing.Description = req.Description
	existing.UpdatedBy = user
	h.svc.NotifyDrUpdated(existing.ID)
	OK(c, existing)
}

// HandleRefreshTopology refreshes a pending/waiting-approval DR's resolved
// topology draft against the current revision of its bound topology (P2 Decision 5).
func (h *Handler) HandleRefreshTopology(c *gin.Context) {
	drID, err := strconv.Atoi(c.Param("id"))
	if err != nil || drID <= 0 {
		Fail(c, http.StatusBadRequest, "invalid delivery request id")
		return
	}
	dr, err := h.svc.RefreshDrTopology(c.Request.Context(), uint(drID), service.UserID(c))
	if err != nil {
		FailErr(c, err)
		return
	}
	OK(c, dr)
}

// HandleGetDrDrift returns the informational drift report comparing a
// non-terminal DR's stored resolved topology against the current revision and
// live environment of its bound topology (RFC 032 P2 Decision 7).
func (h *Handler) HandleGetDrDrift(c *gin.Context) {
	drID, err := strconv.Atoi(c.Param("id"))
	if err != nil || drID <= 0 {
		Fail(c, http.StatusBadRequest, "invalid delivery request id")
		return
	}
	report, err := h.svc.GetDrDrift(c.Request.Context(), uint(drID))
	if err != nil {
		FailErr(c, err)
		return
	}
	OK(c, report)
}

// List all DeliveryRequests
func (h *Handler) GetAllDr(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	query := h.db.
		Preload("SourceTenant").
		Preload("DeliveryRule").
		Order("updated_at DESC")

	// Optional status filter: comma-separated aggregate_status values
	// (e.g. "PENDING,IMPORTING"). The frontend derives these from its status
	// filter groups, so the group definition stays the single source of truth.
	if statusParam := strings.TrimSpace(c.Query("status")); statusParam != "" {
		var statuses []string
		for _, s := range strings.Split(statusParam, ",") {
			if s = strings.TrimSpace(s); s != "" {
				statuses = append(statuses, s)
			}
		}
		if len(statuses) > 0 {
			query = query.Where("aggregate_status IN ?", statuses)
		}
	}

	var total int64
	query.Model(&db.DeliveryRequest{}).Count(&total)

	var drList []db.DeliveryRequest
	if err := query.
		Omit("resolved_topology").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&drList).Error; err != nil {
		Fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"data": gin.H{
			"items":    drList,
			"total":    total,
			"page":     page,
			"pageSize": pageSize,
		},
	})
}

func (h *Handler) DeliveryRequestCounts(ctx *gin.Context) {
	var res StatusCount
	if err := h.db.Model(&db.DeliveryRequest{}).Count(&res.Total).Error; err != nil {
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	var counts []struct {
		AggregateStatus lifecycle.AggregateStatus
		Count           uint
	}
	if err := h.db.Model(&db.DeliveryRequest{}).
		Select("aggregate_status, count(*) as count").
		Group("aggregate_status").
		Scan(&counts).Error; err != nil {
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	res.StatusCounts = make(map[string]uint, len(counts))
	for _, c := range counts {
		res.StatusCounts[string(c.AggregateStatus)] = c.Count
	}
	OK(ctx, res)
}

// Get a single DeliveryRequest by id
func (h *Handler) GetDeliveryRequest(c *gin.Context) {
	raw := c.Param("id")
	drID, err := strconv.Atoi(raw)
	if err != nil || drID <= 0 {
		Fail(c, http.StatusBadRequest, "invalid id")
		return
	}
	dr, err := h.svc.QueryDrWithAssociations(uint(drID))
	if err != nil {
		FailErr(c, err)
		return
	}
	OK(c, dr)
}

// DeleteDr soft-deletes a DeliveryRequest by id.
// Associated ArtifactTenantOperations and Conditions are not explicitly deleted,
// but are effectively inaccessible: all write paths validate the parent DR first
// (h.db.First(&dr, id)), which returns ErrRecordNotFound for soft-deleted records.
// Preload-based read paths also go through the DR and therefore never reach orphaned rows.
func (h *Handler) DeleteDr(c *gin.Context) {
	raw := c.Param("id")
	id, err := strconv.Atoi(raw)
	if err != nil || id <= 0 {
		Fail(c, http.StatusBadRequest, "invalid id")
		return
	}
	if err := h.svc.DeleteDeliveryRequest(uint(id)); err != nil {
		Fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	OK(c, id)
}

// CheckDeliveryRequestRules validates candidate ops against the delivery request's
// bound DeliveryRule and resolved topology targets (POST /api/v1/deliveryRequest/ruleCheck).
func (h *Handler) CheckDeliveryRequestRules(c *gin.Context) {
	var req OpsRequest
	if err := c.ShouldBindBodyWithJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	if req.DeliveryRequestID == 0 {
		Fail(c, http.StatusBadRequest, "missing deliveryRequestID")
		return
	}
	dr, err := h.svc.QueryDrWithAssociations(req.DeliveryRequestID)
	if err != nil {
		FailErr(c, err)
		return
	}
	rule, err := h.svc.GetDeliveryRuleWithAcc(dr.DeliveryRuleID)
	if err != nil {
		FailErr(c, err)
		return
	}
	targetTenants, err := h.svc.ResolvedTopologyTenants(c.Request.Context(), dr.ResolvedTopology, false)
	if err != nil {
		FailErr(c, err)
		return
	}
	for i := range req.Ops {
		op := &req.Ops[i]
		if err := h.svc.DeliveryRuleCheck(c.Request.Context(), op, &rule, targetTenants); err != nil {
			Fail(c, http.StatusBadRequest, err.Error())
			return
		}
	}
	OK(c, "delivery rule check passed")
}

// checkJIRA validates JIRA link format
// Expected format: https://jira.tools.sap/browse/<ISSUE-KEY>
func checkJIRA(jira string, rule db.DeliveryRule) error {
	// Check if JIRA is required but not provided
	if jira == "" && rule.RequireJira {
		return fmt.Errorf("jira link is required when delivery rule requires JIRA. Example: https://jira.tools.sap/browse/<ISSUE-KEY>")
	}

	// If JIRA is provided, validate its format
	if jira != "" {
		// Check if it's a valid URL
		if !strings.HasPrefix(jira, "http://") && !strings.HasPrefix(jira, "https://") {
			return fmt.Errorf("jira link must start with http:// or https://. Example: https://jira.tools.sap/browse/<ISSUE-KEY>")
		}

		// Validate JIRA URL format using regex
		// Pattern: https://<domain>/browse/<PROJECT-ID>
		// PROJECT-ID format: one or more uppercase letters, hyphen, one or more digits
		pattern := `^https?://[^/]+/browse/[A-Z]+-\d+$`
		matched, err := regexp.MatchString(pattern, jira)
		if err != nil {
			return fmt.Errorf("failed to validate jira link format")
		}

		if !matched {
			return fmt.Errorf("invalid jira link format. Expected format: https://jira.tools.sap/browse/<ISSUE-KEY>)")
		}
	}

	return nil
}

// used for both import and deploy
type DeliverOpRequest struct {
	OpIDs             []uint `json:"opIDs"`
	TargetTenant      uint   `json:"targetTenant"`
	DeliveryRequestID uint   `json:"deliveryRequestID"`
}

// General checks of dr before deliver(import/deploy) ops, like a hook
func (h *Handler) preDeliverCheck(req DeliverOpRequest) error {
	if len(req.OpIDs) == 0 || req.TargetTenant == 0 || req.DeliveryRequestID == 0 {
		return fmt.Errorf("missing opIDs, targetNode or deliveryRequestID")
	}
	var dr db.DeliveryRequest
	if err := h.db.First(&dr, req.DeliveryRequestID).Error; err != nil {
		return fmt.Errorf("delivery request id %d not found", req.DeliveryRequestID)
	}
	if dr.AggregateStatus == lifecycle.AggCanceled {
		return fmt.Errorf("delivery request #%d has been canceled, no operations allowed", req.DeliveryRequestID)
	}
	if dr.ApprovedBy == "" {
		return fmt.Errorf("delivery request not approved yet")
	}
	return nil
}

func (h *Handler) HandleImportOps(c *gin.Context) {
	var req DeliverOpRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.preDeliverCheck(req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	user := service.UserID(c)
	success, err := h.svc.BatchImportTenantOps(c.Request.Context(), req.DeliveryRequestID, req.OpIDs, req.TargetTenant, user)
	if !success {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	msg := "Import triggered"
	if err != nil {
		msg = err.Error()
	}
	OKMsg(c, success, msg)
}

func (h *Handler) HandleDeployOps(c *gin.Context) {
	var req DeliverOpRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.preDeliverCheck(req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	user := service.UserID(c)
	success, err := h.svc.BatchDeployTenantOps(c.Request.Context(), req.DeliveryRequestID, req.OpIDs, req.TargetTenant, user)
	if !success {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	msg := "Deploy triggered"
	if err != nil {
		msg = err.Error()
	}
	OKMsg(c, success, msg)
}

func (h *Handler) HandleSyncState(ctx *gin.Context) {
	drIDStr := ctx.Param("deliveryRequestId")
	if drIDStr == "" {
		Fail(ctx, http.StatusBadRequest, "missing query param: deliveryRequestId")
		return
	}
	user := service.UserID(ctx)
	drID, err := service.ToUint(drIDStr)
	if err != nil || drID <= 0 {
		Fail(ctx, http.StatusBadRequest, "invalid deliveryRequestId")
		return
	}
	if err := h.svc.SyncDeliveryStatus(ctx.Request.Context(), drID, user); err != nil {
		if errors.Is(err, service.ErrSyncAlreadyInProgress) {
			OKMsg(ctx, nil, "sync already in progress")
			return
		}
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	OKMsg(ctx, nil, "sync finished")
}

type DeleteOpsRequest struct {
	OpIds             []uint `json:"opIds"`
	DeliveryRequestID uint   `json:"deliveryRequestID"`
}

func (h *Handler) HandleDeleteOps(c *gin.Context) {
	var req DeleteOpsRequest
	if err := c.ShouldBindBodyWithJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.svc.DeleteTenantOps(req.DeliveryRequestID, req.OpIds); err != nil {
		FailErr(c, err)
		return
	}
	OK(c, req.OpIds)
}

// update or insert ops request
type OpsRequest struct {
	Ops               []db.ArtifactTenantOperation `json:"ops"`
	DeliveryRequestID uint                         `json:"deliveryRequestID"`
}

// OpUpdateItem carries only the mutable fields for an existing op.
// Using a dedicated type avoids accidentally accepting artifact identity
// fields from the client, which must come from the DB (existingOp).
type OpUpdateItem = service.OpUpdateItem

type UpdateOpsRequest struct {
	DeliveryRequestID uint           `json:"deliveryRequestID"`
	Ops               []OpUpdateItem `json:"ops"`
}

func (h *Handler) HandleInsertOps(c *gin.Context) {
	var req OpsRequest
	if err := c.ShouldBindBodyWithJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	user := service.UserID(c)
	if req.DeliveryRequestID == 0 {
		Fail(c, http.StatusBadRequest, "missing deliveryRequestID")
		return
	}
	var ops []db.ArtifactTenantOperation
	ops, err := h.svc.InsertTenantOps(c.Request.Context(), req.DeliveryRequestID, req.Ops, user)
	if err != nil {
		FailErr(c, err)
		return
	}
	OK(c, ops)
}

func (h *Handler) HandleUpdateOps(c *gin.Context) {
	var req UpdateOpsRequest
	if err := c.ShouldBindBodyWithJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	user := service.UserID(c)
	result, err := h.svc.UpdateTenantOps(req.DeliveryRequestID, req.Ops, user)
	if err != nil {
		FailErr(c, err)
		return
	}
	OK(c, result)
}

// CancelDrRequest is the request body for canceling a delivery request
type CancelDrRequest struct {
	DeliveryRequestID uint   `json:"deliveryRequestID"`
	Reason            string `json:"reason"`
}

// HandleCancelDr cancels a delivery request with a reason.
func (h *Handler) HandleCancelDr(c *gin.Context) {
	var req CancelDrRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}
	if req.DeliveryRequestID == 0 {
		Fail(c, http.StatusBadRequest, "missing deliveryRequestID")
		return
	}

	user := service.UserID(c)
	if err := h.svc.CancelDeliveryRequest(req.DeliveryRequestID, user, req.Reason); err != nil {
		Fail(c, http.StatusBadRequest, err.Error())
		return
	}

	OKMsg(c, nil, "Delivery request canceled successfully")
}

// HandleGenTR creates a TMS Transport Request for the given tenant via CAS.
//
// POST /api/v1/cpiTenant/:id/generateTR
//
// Request body:
//
//	{
//	  "deliveryRequestID": 42,
//	  "artifactOperationIDs": [1, 2, 3]
//	}
//
// Preconditions (hard-blocked, 400):
//   - tenant.IsTmsReady() == true (TmsExtensionState == bootstrapped)
//
// DB loading, CAS catalog resolution, ContentResource grouping, and TR write-back
// are all handled by the service layer.
func (h *Handler) HandleGenTR(ctx *gin.Context) {
	name := ctx.Param("name")
	if name == "" {
		Fail(ctx, http.StatusBadRequest, "tenant name is required")
		return
	}

	var body struct {
		DeliveryRequestID    uint   `json:"deliveryRequestID" binding:"required"`
		ArtifactOperationIDs []uint `json:"artifactOperationIDs" binding:"required"`
	}
	if err := ctx.ShouldBindJSON(&body); err != nil {
		Fail(ctx, 400, "deliveryRequestID and artifactOperationIDs are required")
		return
	}
	if len(body.ArtifactOperationIDs) == 0 {
		Fail(ctx, 400, "artifactOperationIDs must not be empty")
		return
	}

	// Reject TR generation on missing, approved (frozen), or non-draft (e.g. CANCELED)
	// DRs (P2 Decision 6). Per-DR op isolation is enforced inside GenerateTransportRequest.
	var dr db.DeliveryRequest
	if err := h.db.WithContext(ctx.Request.Context()).
		Select("id", "approved_at", "aggregate_status").
		First(&dr, body.DeliveryRequestID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			FailErr(ctx, fmt.Errorf("%w: id %d", service.ErrDrNotFound, body.DeliveryRequestID))
			return
		}
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	if dr.ApprovedAt != nil {
		FailErr(ctx, service.ErrDrFrozen)
		return
	}
	if dr.AggregateStatus != lifecycle.AggPending && dr.AggregateStatus != lifecycle.AggWaitingApprove {
		FailErr(ctx, fmt.Errorf("%w: status is %s", service.ErrDrNotMutable, dr.AggregateStatus))
		return
	}

	succeeded, failed, fatalErr := h.svc.GenerateTransportRequest(context.WithoutCancel(ctx.Request.Context()), name, body.DeliveryRequestID, body.ArtifactOperationIDs)
	if fatalErr != nil {
		FailErr(ctx, fatalErr)
		return
	}

	type trResult struct {
		TransportRequestID  string `json:"transportRequestID"`
		TransportRequestURL string `json:"transportRequestURL"`
	}
	succeededOut := make(map[string]trResult, len(succeeded))
	for opID, tr := range succeeded {
		decodedURL, _ := url.PathUnescape(tr.URL)
		succeededOut[fmt.Sprintf("%d", opID)] = trResult{
			TransportRequestID:  tr.ID,
			TransportRequestURL: decodedURL,
		}
	}
	failedOut := make(map[string]string, len(failed))
	for opID, err := range failed {
		failedOut[fmt.Sprintf("%d", opID)] = err.Error()
	}

	OK(ctx, gin.H{"succeeded": succeededOut, "failed": failedOut})
}
