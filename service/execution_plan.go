package service

// execution_plan.go — DR execution plan generation and member helpers
// (RFC 032 P2 Decisions 4, 8).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

var (
	// ErrRuleNoTopology is returned when creating a DR or running version
	// compare on a DeliveryRule that has not been bound to a topology yet.
	ErrRuleNoTopology = errors.New("delivery rule is not bound to a topology")

	// ErrSnapshotSourceMismatch is returned by CreateDRFromMismatch when the
	// source tenant ID in the newly planned topology no longer matches the
	// version compare snapshot's source tenant ID (P2 Decision 4).
	ErrSnapshotSourceMismatch = errors.New("snapshot is stale (source tenant changed), please re-run version compare")
)

// ExecutionPlanBlockedError reports the structural violations (including I4
// left by concurrent writes) and DR-creation rejection conditions that blocked
// creating or refreshing an execution plan.
type ExecutionPlanBlockedError struct {
	Issues []db.Issue
}

func (e *ExecutionPlanBlockedError) Error() string {
	if len(e.Issues) == 0 {
		return "execution plan generation blocked"
	}
	parts := make([]string, 0, len(e.Issues))
	for _, iss := range e.Issues {
		if iss.Stage != "" {
			parts = append(parts, fmt.Sprintf("[%s] %s: %s", iss.Code, iss.Stage, iss.Message))
		} else {
			parts = append(parts, fmt.Sprintf("[%s] %s", iss.Code, iss.Message))
		}
	}
	return "execution plan blocked: " + strings.Join(parts, "; ")
}

// PlanExecutionForRule resolves the topology bound to rule against the current
// environment and returns the draft ExecutionPlan together with the source
// tenant ID. Both structural Violations (including I4) and Rejections block
// DR creation (RFC 032 P2 Decision 4, P1 Decision 6).
func (s *Service) PlanExecutionForRule(ctx context.Context, rule *db.DeliveryRule) (*db.ExecutionPlan, uint, error) {
	if rule == nil || rule.TopologyID == nil || *rule.TopologyID == 0 {
		return nil, 0, ErrRuleNoTopology
	}
	return s.planExecutionForTopology(ctx, *rule.TopologyID)
}

func (s *Service) planExecutionForTopology(ctx context.Context, topologyID uint) (*db.ExecutionPlan, uint, error) {
	cur, err := s.loadTopology(ctx, topologyID)
	if err != nil {
		return nil, 0, err
	}
	def := cur.Revision.Definition
	env, err := s.TopologyEnv(ctx, def.TransportMode == db.TransportModeTMS)
	if err != nil {
		return nil, 0, err
	}
	res := topology.Plan(def, env, originOf(cur.Topology.ID, cur.Topology.CurrentRevision, def))
	if len(res.Violations) > 0 || len(res.Rejections) > 0 {
		issues := make([]db.Issue, 0, len(res.Violations)+len(res.Rejections))
		issues = append(issues, res.Violations...)
		issues = append(issues, res.Rejections...)
		return nil, 0, &ExecutionPlanBlockedError{Issues: issues}
	}
	if res.Plan == nil {
		return nil, 0, &ExecutionPlanBlockedError{}
	}
	var sourceTenantID uint
	for _, st := range res.Plan.Stages {
		if st.Role == db.RoleSource && len(st.Members) > 0 {
			sourceTenantID = st.Members[0].TenantID
			break
		}
	}
	if sourceTenantID == 0 {
		return nil, 0, &ExecutionPlanBlockedError{Issues: []db.Issue{{
			Code:    topology.RejectSourceUnavailable,
			Message: "the source stage has no usable tenant",
		}}}
	}
	return res.Plan, sourceTenantID, nil
}

// ExecutionPlanTenants loads the current CpiTenant rows for members of plan.
// When includeSource is false, the SOURCE stage tenant is omitted.
func (s *Service) ExecutionPlanTenants(ctx context.Context, plan *db.ExecutionPlan, includeSource bool) ([]db.CpiTenant, error) {
	if plan == nil {
		return nil, nil
	}
	seen := make(map[uint]bool)
	var ids []uint
	for _, st := range plan.Stages {
		if !includeSource && st.Role == db.RoleSource {
			continue
		}
		for _, m := range st.Members {
			if m.TenantID != 0 && !seen[m.TenantID] {
				seen[m.TenantID] = true
				ids = append(ids, m.TenantID)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var tenants []db.CpiTenant
	if err := s.DB.WithContext(ctx).Where("id IN ?", ids).Find(&tenants).Error; err != nil {
		return nil, err
	}
	return tenants, nil
}
