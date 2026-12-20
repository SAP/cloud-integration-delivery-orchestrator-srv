package handler

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

func (h *Handler) RuleCheck(c *gin.Context) {
	var req OpsRequest
	if err := c.ShouldBindBodyWithJSON(&req); err != nil {
		Fail(c, 400, err.Error())
		return
	}
	if req.DeliveryRequestID == 0 {
		Fail(c, 400, "missing deliveryRequestID")
		return
	}
	dr, err := h.svc.QueryDrWithAssociations(req.DeliveryRequestID)
	if err != nil {
		Fail(c, 500, err.Error())
		return
	}
	rule, err := h.svc.GetDeliveryRuleWithAcc(dr.DeliveryRuleID)
	if err != nil {
		Fail(c, 500, err.Error())
		return
	}
	targetTenants, err := h.svc.ResolvedTopologyTenants(c.Request.Context(), dr.ResolvedTopology, false)
	if err != nil {
		Fail(c, 500, err.Error())
		return
	}
	for i := range req.Ops {
		op := &req.Ops[i]
		if err := h.svc.DeliveryRuleCheck(c.Request.Context(), op, &rule, targetTenants); err != nil {
			Fail(c, 400, err.Error())
			return
		}
	}
	OK(c, "delivery rule check passed")
}

// Create or update (upsert)
func (h *Handler) UpsertDeliveryRule(ctx *gin.Context) {
	var input db.DeliveryRule
	if err := ctx.ShouldBindJSON(&input); err != nil {
		Fail(ctx, 400, err.Error())
		return
	}
	if input.Name == "" {
		Fail(ctx, 400, "rule name cannot be empty")
		return
	}
	if input.VersionPattern == "" {
		Fail(ctx, 400, "VersionPattern cannot be empty")
		return
	}
	// Compile VersionPattern via the service layer (glob syntax check).
	if err := service.CompileVersionPattern(input.VersionPattern); err != nil {
		Fail(ctx, 400, err.Error())
		return
	}
	if input.TopologyID == nil || *input.TopologyID == 0 {
		FailCode(ctx, 400, "TOPOLOGY_REQUIRED", "topology is required")
		return
	}

	user := service.UserID(ctx)
	var saved db.DeliveryRule

	errNotFound := errors.New("delivery rule not found")
	errTopologyNotFound := errors.New("topology not found")

	if err := h.db.Transaction(func(tx *gorm.DB) error {
		var topo db.DeliveryTopology
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&topo, *input.TopologyID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errTopologyNotFound
			}
			return err
		}

		if input.ID == 0 {
			saved = db.DeliveryRule{
				Name:           input.Name,
				VersionPattern: input.VersionPattern,
				TopologyID:     input.TopologyID,
				SkipApprove:    input.SkipApprove,
				RequireJira:    input.RequireJira,
				Active:         input.Active,
				CreatedBy:      user,
				UpdatedBy:      user,
			}
			if err := tx.Create(&saved).Error; err != nil {
				return err
			}
		} else {
			if err := tx.First(&saved, input.ID).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errNotFound
				}
				return err
			}
			if err := tx.Model(&saved).Updates(map[string]any{
				"name":            input.Name,
				"version_pattern": input.VersionPattern,
				"topology_id":     *input.TopologyID,
				"skip_approve":    input.SkipApprove,
				"require_jira":    input.RequireJira,
				"active":          input.Active,
				"updated_by":      user,
			}).Error; err != nil {
				return err
			}
			if err := tx.First(&saved, saved.ID).Error; err != nil {
				return err
			}
		}
		saved.Topology = &topo
		return nil
	}); err != nil {
		switch {
		case errors.Is(err, errTopologyNotFound):
			FailCode(ctx, 400, "TOPOLOGY_NOT_FOUND", fmt.Sprintf("topology %d not found or has been deleted", *input.TopologyID))
		case errors.Is(err, errNotFound):
			Fail(ctx, 404, fmt.Sprintf("delivery rule %d not found", input.ID))
		case db.IsUniqueViolation(err):
			// Unique constraint violation on Name (Postgres 23505) → 409 conflict.
			// Guards against duplicate rules created by rapid double-submit.
			FailCode(ctx, 409, "RULE_NAME_EXISTS", fmt.Sprintf("delivery rule name %q already exists", input.Name))
		default:
			Fail(ctx, 500, err.Error())
		}
		return
	}

	OK(ctx, saved)
}

// List all
func (h *Handler) GetDeliveryRules(ctx *gin.Context) {
	var rules []db.DeliveryRule
	if err := h.db.
		Preload("Topology").
		Find(&rules).Error; err != nil {
		Fail(ctx, 500, err.Error())
		return
	}
	OK(ctx, rules)
}

// Get by id
func (h *Handler) GetDeliveryRule(ctx *gin.Context) {
	idStr := ctx.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		Fail(ctx, 400, "invalid id")
		return
	}
	rule, err := h.svc.GetDeliveryRuleWithAcc(uint(id))
	if err != nil {
		Fail(ctx, 500, err.Error())
		return
	}
	OK(ctx, rule)
}

// Delete by id
func (h *Handler) DeleteDeliveryRule(ctx *gin.Context) {
	idStr := ctx.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		Fail(ctx, 400, "invalid id")
		return
	}
	if err := h.db.Delete(&db.DeliveryRule{}, id).Error; err != nil {
		Fail(ctx, 500, err.Error())
		return
	}
	OK(ctx, id)
}

func (h *Handler) DeliveryRuleCounts(ctx *gin.Context) {
	var res StatusCount
	if err := h.db.Model(&db.DeliveryRule{}).Count(&res.Total).Error; err != nil {
		Fail(ctx, 500, err.Error())
		return
	}
	OK(ctx, res)
}
