package service

// delivery request related services

import (
	"context"
	"errors"
	"fmt"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/consts"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"time"

	"gorm.io/gorm"
)

func (s *Service) CreateDeliveryRequest(dr *db.DeliveryRequest) error {
	if err := s.DB.Create(dr).Error; err != nil {
		return fmt.Errorf("failed to create delivery request: %s", err)
	}
	return nil
}

func (s *Service) DeleteDeliveryRequest(id uint) error {
	if err := s.DB.Delete(&db.DeliveryRequest{}, id).Error; err != nil {
		return fmt.Errorf("failed to delete delivery request %d: %s", id, err)
	}
	return nil
}

// queryTenantByNodeID queries a CPI tenant by its TMS source node ID
func (s *Service) queryTenantByNodeID(nodeID uint) (*db.CpiTenant, error) {
	var tenant db.CpiTenant
	if err := s.DB.Where(&db.CpiTenant{TmsSourceNodeID: nodeID}).First(&tenant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("no cpi tenant found for tms node %d", nodeID)
		}
		return nil, fmt.Errorf("failed to query tenant by node ID %d: %s", nodeID, err)
	}
	return &tenant, nil
}

// query delivery request with all associations
func (s *Service) QueryDrWithAssociations(drID uint) (dr *db.DeliveryRequest, err error) {
	if err := s.DB.
		Preload("SourceTenant").
		Preload("DeliveryRule").
		Preload("DeliveryRule.Topology").
		Preload("ArtifactTenantOperations.Tenant").
		Preload("Conditions", func(db *gorm.DB) *gorm.DB {
			return db.Order("created_at asc")
		}).
		First(&dr, drID).Error; err != nil {
		return nil, fmt.Errorf("failed to query delivery request %d: %w", drID, err)
	}
	return
}

// with preloaded Tenant and Artifact
func (s *Service) queryOpsInDrWithAcc(drID uint) (ops []db.ArtifactTenantOperation, err error) {
	if err = s.DB.Where(&db.ArtifactTenantOperation{DeliveryRequestID: drID}).
		Preload("Tenant").
		Find(&ops).Error; err != nil {
		err = fmt.Errorf("db query failed: %w", err)
		return
	}
	if len(ops) == 0 {
		err = fmt.Errorf("no artifact tenant operation found for delivery request %d", drID)
		return
	}
	return
}

func (s *Service) GetDeliveryRuleWithAcc(drRuleID uint) (db.DeliveryRule, error) {
	var rule db.DeliveryRule
	if err := s.DB.
		Preload("Topology").
		First(&rule, drRuleID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return rule, fmt.Errorf("delivery rule %d not found", drRuleID)
		}
		return rule, fmt.Errorf("failed to get delivery rule %d: %s", drRuleID, err)
	}
	return rule, nil
}

func (s *Service) DeleteTenantOps(drID uint, opIDs []uint) error {
	if len(opIDs) == 0 {
		return nil
	}
	errOps := make(map[uint]error)
	for _, id := range opIDs {
		if id == 0 {
			return fmt.Errorf("invalid operation id: 0")
		}
		var op db.ArtifactTenantOperation
		if err := s.DB.First(&op, id).Error; err != nil {
			errOps[id] = fmt.Errorf("failed to find artifact tenant operation %d. Op may not exists: %s", id, err)
		}
		// check state before delete: allow PENDING and TR_FAILED (no TR created yet)
		if op.RequestState != lifecycle.RequestPending && op.RequestState != lifecycle.RequestTrFailed {
			errOps[id] = fmt.Errorf("cannot delete artifact tenant operation %d in state %s. Can disable delivery", id, op.RequestState)
			continue
		}
		if err := s.DB.Delete(&db.ArtifactTenantOperation{}, id).Error; err != nil {
			errOps[id] = fmt.Errorf("failed to delete artifact operation %d: %s", id, err)
		}
	}
	if len(errOps) > 0 {
		errMsg := "errors occurred during delete artifact tenant operations:\n"
		for id, e := range errOps {
			errMsg += fmt.Sprintf("\t operation %d: %s\n", id, e)
		}
		return errors.New(errMsg)
	}
	if drID != 0 {
		s.NotifyDrUpdated(drID)
	}
	return nil
}

func (s *Service) InsertTenantOps(ctx context.Context, drID uint, ops []db.ArtifactTenantOperation, user string) ([]db.ArtifactTenantOperation, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	dr, err := s.QueryDrWithAssociations(drID)
	if err != nil {
		return nil, fmt.Errorf("failed to query delivery request %d: %s", drID, err)
	}
	sourceTenant := dr.SourceTenant
	rule, err := s.GetDeliveryRuleWithAcc(dr.DeliveryRuleID)
	if err != nil {
		return nil, fmt.Errorf("failed to get delivery rule %d: %s", dr.DeliveryRuleID, err)
	}

	planTenants, err := s.ExecutionPlanTenants(ctx, dr.ExecutionPlan, true)
	if err != nil {
		return nil, fmt.Errorf("failed to load execution plan tenants for delivery request %d: %s", drID, err)
	}

	errOps := make(map[int]error) // keyed by slice index; op.ID is 0 before DB insert
	for i := range ops {
		op := &ops[i]

		if err := s.DeliveryRuleCheck(ctx, op, &rule, planTenants); err != nil {
			errOps[i] = err
			continue
		}

		// check TR — skip when TR is empty (allows auto-created ops from version compare to be saved without TR)
		if op.TransportRequestNumber != "" {
			if _, err := s.TrExist(ctx, op, &sourceTenant); err != nil {
				errOps[i] = fmt.Errorf("transport request check failed for artifact %s: %s", op.ArtifactTechID, err)
				continue
			}
		}
		op.CreatedAt, op.CreatedBy = time.Now(), user
		op.DeliveryRequestID = drID
		op.ImportState = lifecycle.ImportNotStarted
		op.RequestState = lifecycle.RequestPending
		// Non-deployable artifact types always skip deploy
		if !consts.IsDeployable(op.ArtifactType) {
			op.SkipDeploy = true
		}
		if op.SkipDeploy {
			op.DeployState = lifecycle.DeployDisabled
		} else {
			op.DeployState = lifecycle.DeployNotStarted
		}
	}
	if len(errOps) > 0 {
		errMsg := "errors occurred during insert artifact tenant operations:\n"
		for i, e := range errOps {
			errMsg += fmt.Sprintf("\t op[%d] %s@%s: %s\n", i, ops[i].ArtifactName, ops[i].ArtifactVersion, e)
		}
		return nil, errors.New(errMsg)
	}
	if err := s.DB.Create(&ops).Error; err != nil {
		return nil, fmt.Errorf("failed to insert artifact tenant operations: %s", err)
	}

	// Fire-and-forget TR generation for source-tenant ops without a pre-populated TR.
	// Ops with a pre-populated TR were already validated by TrExist above — skip CAS.
	// GenerateTransportRequest writes TR state and notifies via WebSocket when done.
	newOpIDs := make([]uint, 0, len(ops))
	for i := range ops {
		if ops[i].TenantID == sourceTenant.ID && ops[i].TransportRequestNumber == "" {
			newOpIDs = append(newOpIDs, ops[i].ID)
		}
	}
	if len(newOpIDs) > 0 {
		go func() {
			s.GenerateTransportRequest(context.WithoutCancel(ctx), sourceTenant.ID, drID, newOpIDs)
		}()
	}

	// Git sync all execution plan members (source + targets) for Code Compare readiness
	for i := range ops {
		if ops[i].TenantID != sourceTenant.ID {
			continue // only source ops have the artifact info we need
		}
		op := ops[i]
		for _, t := range planTenants {
			tenant := t
			go func() {
				if err := s.TriggerGitSync(context.WithoutCancel(ctx), op.ArtifactTechID, op.PackageID, op.ArtifactType, tenant.ID, &drID); err != nil {
					s.Logger.Warnw("git sync failed",
						"artifact", op.ArtifactTechID,
						"tenant", tenant.Name,
						"error", err)
				}
			}()
		}
	}

	s.NotifyDrUpdated(drID)
	return ops, nil
}

// OpUpdateItem carries the only mutable fields for an existing op.
// Artifact identity fields are intentionally absent — they are read from DB.
type OpUpdateItem struct {
	ID                     uint   `json:"ID"`
	TransportRequestNumber string `json:"TransportRequestNumber"`
	SkipDeploy             bool   `json:"SkipDeploy"`
}

func (s *Service) UpdateTenantOps(drID uint, updateItems []OpUpdateItem, user string) ([]db.ArtifactTenantOperation, error) {
	if len(updateItems) == 0 {
		return nil, nil
	}
	dr, err := s.QueryDrWithAssociations(drID)
	if err != nil {
		return nil, fmt.Errorf("failed to query delivery request %d: %s", drID, err)
	}
	sourceTenant := dr.SourceTenant
	errOps := make(map[uint]error)
	var result []db.ArtifactTenantOperation
	for _, item := range updateItems {
		var existingOp db.ArtifactTenantOperation
		if err := s.DB.First(&existingOp, item.ID).Error; err != nil {
			errOps[item.ID] = fmt.Errorf("failed to find artifact tenant operation %d: %s", item.ID, err)
			continue
		}
		if existingOp.RequestState != lifecycle.RequestPending {
			errOps[item.ID] = fmt.Errorf("cannot update artifact tenant operation %d in state %s. Can only update pending operations", item.ID, existingOp.RequestState)
			continue
		}
		if existingOp.TransportRequestNumber != item.TransportRequestNumber {
			// Only validate TR when the new value is non-empty (empty→non-empty or non-empty→different non-empty).
			// Skip when new TR is empty (allows clearing TR or keeping it empty for auto-created ops).
			if item.TransportRequestNumber != "" {
				// Use existingOp's artifact identity for TrExist validation; only the TR number comes from item.
				checkOp := existingOp
				checkOp.TransportRequestNumber = item.TransportRequestNumber
				if _, err := s.TrExist(context.Background(), &checkOp, &sourceTenant); err != nil {
					errOps[item.ID] = fmt.Errorf("transport request check failed for artifact %s, new %s, old: %s: %s",
						existingOp.ArtifactTechID, item.TransportRequestNumber, existingOp.TransportRequestNumber, err)
					continue
				}
			}
		}
		existingOp.UpdatedBy = user
		existingOp.TransportRequestNumber = item.TransportRequestNumber
		existingOp.SkipDeploy = item.SkipDeploy
		if item.SkipDeploy {
			existingOp.DeployState = lifecycle.DeployDisabled
		} else {
			existingOp.DeployState = lifecycle.DeployNotStarted
		}
		if err := s.DB.Save(&existingOp).Error; err != nil {
			errOps[item.ID] = fmt.Errorf("failed to update artifact tenant operation %d: %s", item.ID, err)
			continue
		}
		result = append(result, existingOp)
	}
	if len(errOps) > 0 {
		errMsg := "errors occurred during update artifact tenant operations:\n"
		for id, e := range errOps {
			errMsg += fmt.Sprintf("\t operation %d: %s\n", id, e)
		}
		return nil, errors.New(errMsg)
	}
	s.NotifyDrUpdated(drID)
	return result, nil
}

func (s *Service) BatchInsertConditions(conditions []db.Condition) error {
	if len(conditions) == 0 {
		return nil
	}
	if err := s.DB.Create(&conditions).Error; err != nil {
		return fmt.Errorf("error when inserting conditions: %w", err)
	}
	// Dual-write: output conditions as structured log for CLS analysis.
	// DB remains the UI data source; this enables cross-DR trend analysis and alerting in CLS.
	for _, c := range conditions {
		s.Logger.Infow("condition",
			"dr_id", c.DeliveryRequestID,
			"state", c.State,
			"message", c.Message,
		)
	}
	return nil
}
