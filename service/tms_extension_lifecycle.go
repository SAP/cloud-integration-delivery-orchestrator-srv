package service

// tms_extension_lifecycle.go — TMS extension state machine (RFC 032 P0).
//
// The TMS extension tracks whether a tenant has completed the TMS-specific
// bootstrap steps (CAS instances, subscriber destinations, TMS node binding)
// needed to participate in TMS-mode delivery.
//
// Design mirror: follows the same pattern as tenant_lifecycle.go
// (event-driven transitions, SELECT FOR UPDATE, single write entry point).
// Side effects (resetting fields, writing node info) are handled by callers,
// not by the transition function itself.

import (
	"context"
	"errors"
	"fmt"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TmsExtensionOverview represents the status card payload for a tenant's TMS extension.
type TmsExtensionOverview struct {
	TmsExtensionState             lifecycle.TmsExtensionState  `json:"tmsExtensionState"`
	TmsBlockingReason             string                       `json:"tmsBlockingReason"`
	Available                     bool                         `json:"available"`
	AvailabilityReason            string                       `json:"availabilityReason"`
	NodeName                      string                       `json:"nodeName"`
	NodeID                        uint                         `json:"nodeId"`
	CasApplicationStatus          lifecycle.PrerequisiteStatus `json:"casApplicationStatus"`
	CasStandardStatus             lifecycle.PrerequisiteStatus `json:"casStandardStatus"`
	CloudIntegrationDestStatus    lifecycle.PrerequisiteStatus `json:"cloudIntegrationDestStatus"`
	ContentAssemblyDestStatus     lifecycle.PrerequisiteStatus `json:"contentAssemblyDestStatus"`
	TransportManagementDestStatus lifecycle.PrerequisiteStatus `json:"transportManagementDestStatus"`
	LatestJob                     *db.TenantBootstrapJob       `json:"latestJob"`
}

// GetTmsExtensionOverview builds the TMS extension status overview for a tenant
// addressed by its immutable name.
func (s *Service) GetTmsExtensionOverview(ctx context.Context, name string) (TmsExtensionOverview, error) {
	var tenant db.CpiTenant
	if err := s.DB.WithContext(ctx).Where("name = ?", name).First(&tenant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return TmsExtensionOverview{}, fmt.Errorf("%w: %q", ErrTenantNotFound, name)
		}
		return TmsExtensionOverview{}, err
	}

	available := true
	var availabilityReason string
	if !tenant.IsOnboarded() {
		available = false
		availabilityReason = lifecycle.TmsReasonBaseNotReady
	} else if s.TMS == nil {
		available = false
		availabilityReason = s.CentralTmsUnavailableReason(ctx)
	} else if _, err := s.TMS.RuntimeInfo(ctx); err != nil {
		available = false
		availabilityReason = s.CentralTmsUnavailableReason(ctx)
	}

	var latestJob *db.TenantBootstrapJob
	var job db.TenantBootstrapJob
	if err := s.DB.WithContext(ctx).Where("cpi_tenant_id = ? AND layer = ?", tenant.ID, lifecycle.LayerTMS).
		Order("created_at DESC").First(&job).Error; err == nil {
		latestJob = &job
	}

	return TmsExtensionOverview{
		TmsExtensionState:             tenant.TmsExtensionState,
		TmsBlockingReason:             tenant.TmsBlockingReason,
		Available:                     available,
		AvailabilityReason:            availabilityReason,
		NodeName:                      tenant.TmsSourceNodeName,
		NodeID:                        tenant.TmsSourceNodeID,
		CasApplicationStatus:          tenant.CasApplicationStatus,
		CasStandardStatus:             tenant.CasStandardStatus,
		CloudIntegrationDestStatus:    tenant.CloudIntegrationDestStatus,
		ContentAssemblyDestStatus:     tenant.ContentAssemblyDestStatus,
		TransportManagementDestStatus: tenant.TransportManagementDestStatus,
		LatestJob:                     latestJob,
	}, nil
}

// ErrTmsTransitionNotAllowed is returned when the requested TMS event
// is not a valid transition from the tenant's current TmsState.
var ErrTmsTransitionNotAllowed = errcode.NewConflict("TMS_TRANSITION_NOT_ALLOWED", "TMS transition not allowed")

// ErrTmsDependencyUnavailable indicates the TMS system cannot be reached — the
// manager is nil, cold-load failed, or GetNodes returned a network/auth error.
// Handler maps this to 502, not 409.
var ErrTmsDependencyUnavailable = errcode.NewUpstreamUnavailable(errcode.UpstreamUnavailable, "TMS dependency unavailable")

// ErrTmsNodeAlreadyBound is returned when SelectTmsNode attempts to bind a cTMS
// node that is already bound to another active CpiTenant. Each cTMS node targets
// one CPI tenant destination (URL + credentials), so binding must be 1:1.
var ErrTmsNodeAlreadyBound = errcode.NewConflict("TMS_NODE_ALREADY_BOUND", "TMS node is already bound to another tenant")

// ErrTmsNodeNotFound is returned when the requested node does not exist in the
// current Central TMS system (e.g. stale UI node list after reconfigure).
var ErrTmsNodeNotFound = errcode.NewConflict("TMS_NODE_NOT_FOUND", "TMS node not found in current TMS system")

// ErrTenantInDraft is returned when an operation requires CF identity to be
// configured first (LifecycleState != draft).
var ErrTenantInDraft = errcode.NewConflict("TENANT_IN_DRAFT", "tenant is in draft state")

// ErrTenantNotOnboarded is returned when a TMS extension operation requires
// completed BASE bootstrap (LifecycleState == ready).
var ErrTenantNotOnboarded = errcode.NewConflict("TENANT_NOT_ONBOARDED", "tenant is not onboarded")

// ErrBootstrapConflict is returned when a bootstrap operation cannot start
// because another bootstrap job (BASE or TMS) is already running.
var ErrBootstrapConflict = errcode.NewConflict("BOOTSTRAP_CONFLICT", "another bootstrap job is already running")

// ErrBootstrapPreconditionFailed is returned when synchronous bootstrap
// inspection finds missing permissions, user-action items, or invalid input.
var ErrBootstrapPreconditionFailed = errcode.NewInvalid("BOOTSTRAP_PRECONDITION_FAILED", "bootstrap precondition not met")

// ErrBootstrapJobNotFound is returned when no bootstrap job exists for a tenant.
var ErrBootstrapJobNotFound = errcode.NewNotFound("BOOTSTRAP_JOB_NOT_FOUND", "no bootstrap job found for tenant")

// TmsEvent represents a trigger that causes a TmsExtensionState transition.
type TmsEvent string

const (
	// TmsEventNodeSelected — operator picks a TMS source node.
	// Valid from: not_started, node_confirmed, bootstrapped.
	TmsEventNodeSelected TmsEvent = "node_selected"

	// TmsEventApplyStarted — TMS extension bootstrap job begins.
	// Valid from: node_confirmed, bootstrapped.
	TmsEventApplyStarted TmsEvent = "tms_apply_started"

	// TmsEventApplyFinished — TMS extension bootstrap job completed successfully.
	// Valid from: bootstrapping.
	TmsEventApplyFinished TmsEvent = "tms_apply_finished"

	// TmsEventApplyFailed — TMS extension bootstrap job failed.
	// Valid from: bootstrapping.
	TmsEventApplyFailed TmsEvent = "tms_apply_failed"

	// TmsEventInvalidated — TMS extension was invalidated by rule 3 (PIR key
	// changed during BASE bootstrap re-apply).
	// Valid from: bootstrapped.
	// Note: rule 4 (Central TMS changed) performs a bulk UPDATE directly and does
	// not use this event — see service.UpsertCentralTmsContext.
	TmsEventInvalidated TmsEvent = "tms_invalidated"

	// TmsEventReset — TMS extension reset to not_started (rule 1: CF identity
	// re-saved). Clears all TMS extension fields.
	// Valid from: all states except bootstrapping.
	TmsEventReset TmsEvent = "tms_reset"
)

// allowedTmsTransitions defines the valid (currentState, event) → nextState edges.
var allowedTmsTransitions = map[lifecycle.TmsExtensionState]map[TmsEvent]lifecycle.TmsExtensionState{
	lifecycle.TmsNotStarted: {
		TmsEventNodeSelected: lifecycle.TmsNodeConfirmed,
		TmsEventReset:        lifecycle.TmsNotStarted, // idempotent
	},
	lifecycle.TmsNodeConfirmed: {
		TmsEventNodeSelected: lifecycle.TmsNodeConfirmed, // re-select node
		TmsEventApplyStarted: lifecycle.TmsBootstrapping,
		TmsEventReset:        lifecycle.TmsNotStarted,
	},
	lifecycle.TmsBootstrapping: {
		TmsEventApplyFinished: lifecycle.TmsBootstrapped,
		TmsEventApplyFailed:   lifecycle.TmsNodeConfirmed,
	},
	lifecycle.TmsBootstrapped: {
		TmsEventNodeSelected: lifecycle.TmsNodeConfirmed, // re-select node
		TmsEventApplyStarted: lifecycle.TmsBootstrapping, // re-apply
		TmsEventInvalidated:  lifecycle.TmsNodeConfirmed,
		TmsEventReset:        lifecycle.TmsNotStarted,
	},
}

// tmsConfigChanged reports whether the Central TMS configuration version
// observed before node validation differs from the version seen under the
// commit lock. A difference means a Reconfigure committed in between, so the
// validated node belongs to a superseded TMS system and the write must be
// rejected (RFC 032 L20). Extracted as a pure function so the decision has a
// deterministic unit test independent of DB/concurrency.
func tmsConfigChanged(genBefore, genUnderLock uint64) bool {
	return genUnderLock != genBefore
}

// SelectTmsNode atomically transitions to node_confirmed and writes node fields.
// Also unconditionally marks TransportManagement destination as stale (R2 fix).
// Rejects draft tenants (CF identity not yet configured).
//
// Validates that the node exists in the current TMS system before writing,
// preventing stale UI node lists from writing an invalid node after Central TMS
// has been changed (R4-B). Requires TMS manager (Central TMS must be configured).
func (s *Service) SelectTmsNode(ctx context.Context, tenantName string, nodeID uint, nodeName string) error {
	tenantID, err := s.resolveTenantID(ctx, tenantName)
	if err != nil {
		return err
	}
	// Obtain the active TMS client AND the generation it was built from as one
	// atomic snapshot from the manager (the runtime source of truth). We do NOT
	// read db.CentralTmsContext here: per the core decision, no path other than
	// Reconfigure reads the config row for the active version — SelectTmsNode asks
	// the manager. Because client and genBefore come from the same snapshot, they
	// cannot drift apart due to call ordering.
	//
	// Invariant (L2): the only window of concern is here, OUTSIDE the transaction
	// below — a Reconfigure could advance the generation (and swap the client)
	// between this snapshot and the commit. That is caught by re-reading
	// Generation under FOR UPDATE inside the transaction and rejecting on change
	// (L20). Safety rests on that optimistic lock plus "genBefore and the client
	// are the same snapshot"; a concurrent Reconfigure can at worst cause a
	// conservative rejection ("reconfigured during node selection; re-select")
	// that the caller retries — never a node validated against a superseded TMS.
	if s.TMS == nil {
		return fmt.Errorf("SelectTmsNode: %w: TMS not configured", ErrTmsDependencyUnavailable)
	}
	tmsClient, genBefore, err := s.TMS.Get(ctx)
	if err != nil {
		return fmt.Errorf("SelectTmsNode: %w: %s", ErrTmsDependencyUnavailable, err)
	}
	nodes, err := tmsClient.GetNodes(ctx)
	if err != nil {
		return fmt.Errorf("SelectTmsNode: %w: %s", ErrTmsDependencyUnavailable, err)
	}
	found := false
	for _, n := range nodes {
		if n.ID == nodeID && n.Name == nodeName {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("SelectTmsNode: %w: node %d (%q)", ErrTmsNodeNotFound, nodeID, nodeName)
	}

	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock the config row first (shared lock order with UpsertCentralTmsContext:
		// config row → tenant rows) and re-check the version under the lock. A
		// Reconfigure that raced node validation either advanced Generation already
		// (we reject here) or is blocked on this row lock until we commit (L20).
		var cfgNow db.CentralTmsContext
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&cfgNow).Error; err != nil {
			return fmt.Errorf("SelectTmsNode: lock central TMS version: %w", err)
		}
		if tmsConfigChanged(genBefore, cfgNow.Generation) {
			return fmt.Errorf("SelectTmsNode: %w: Central TMS was reconfigured during node selection; re-select the node", ErrTmsConfigConflict)
		}
		// Draft check under lock — transitionTmsWithTx reads lifecycle_state
		// but does not enforce the LifecycleState ≠ draft precondition.
		var tenant db.CpiTenant
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "lifecycle_state").
			First(&tenant, tenantID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("SelectTmsNode: %w (%d): %w", ErrTenantNotFound, tenantID, err)
			}
			return fmt.Errorf("SelectTmsNode: fetch tenant %d: %w", tenantID, err)
		}
		// Reject draft: CF identity not yet configured. We intentionally check
		// != draft rather than IsOnboarded() — node selection only needs CF identity
		// to exist, not completed BASE bootstrap. This allows operators to pre-configure
		// TMS node while BASE bootstrap is pending. The IsOnboarded() gate is at
		// ApplyTmsExtension, not here.
		if tenant.LifecycleState == lifecycle.TenantDraft {
			return fmt.Errorf("SelectTmsNode: %w: tenant %d — complete CF Connection first", ErrTenantInDraft, tenantID)
		}
		// Enforce 1:1 cTMS node <-> active CpiTenant binding. Because cfgNow is
		// already locked FOR UPDATE above, concurrent SelectTmsNode calls are
		// serialized here; ux_cpi_tenants_tms_node also enforces this at the DB layer.
		var occupant db.CpiTenant
		if err := tx.Select("id", "name").
			Where("tms_source_node_id = ? AND id <> ?", nodeID, tenantID).
			First(&occupant).Error; err == nil {
			return fmt.Errorf("%w: node %q (#%d) is already bound to tenant %q (#%d)",
				ErrTmsNodeAlreadyBound, nodeName, nodeID, occupant.Name, occupant.ID)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("SelectTmsNode: check node binding: %w", err)
		}
		// transitionTmsWithTx re-locks the same row (no-op, already held).
		if err := s.transitionTmsWithTx(tx, tenantID, TmsEventNodeSelected); err != nil {
			return err
		}
		updates := map[string]any{
			"tms_source_node_name":             nodeName,
			"tms_source_node_id":               nodeID,
			"transport_management_dest_status": lifecycle.PrereqMissing,
			"tms_blocking_reason":              lifecycle.TmsReasonNodeChanged,
		}
		if err := tx.Model(&db.CpiTenant{}).Where("id = ?", tenantID).Updates(updates).Error; err != nil {
			if db.IsUniqueViolation(err) {
				return fmt.Errorf("%w: node %q (#%d)", ErrTmsNodeAlreadyBound, nodeName, nodeID)
			}
			return err
		}
		return nil
	})
}

// ── Route queries ───────────────────────────────────────────────────────────

// TransitionTms applies a TMS event within its own transaction.
// Convenience wrapper around transitionTmsWithTx.
func (s *Service) TransitionTms(tenantID uint, event TmsEvent) error {
	return s.DB.Transaction(func(tx *gorm.DB) error {
		return s.transitionTmsWithTx(tx, tenantID, event)
	})
}

// transitionTmsWithTx validates and writes a TmsExtensionState transition.
//
// It locks the tenant row (SELECT FOR UPDATE), reads both lifecycle_state
// and tms_extension_state, verifies the event is valid from the current state,
// and writes the new tms_extension_state.
//
// Side effects (field resets, node writes, job creation) are the caller's
// responsibility — this function only guards and writes the state.
//
// Bypass exceptions: Rule 1 (SaveCfIdentity) and Rule 4 (UpsertCentralTmsContext)
// write tms_extension_state directly without calling this function.
// Rule 1 needs to atomically reset all TMS fields in one UPDATE within its own tx.
// Rule 4 performs a bulk UPDATE across all bootstrapped tenants.
// Both paths validate state constraints (Rule 1: != bootstrapping; Rule 4: WHERE bootstrapped)
// before writing.
func (s *Service) transitionTmsWithTx(tx *gorm.DB, tenantID uint, event TmsEvent) error {
	var tenant db.CpiTenant
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("id", "lifecycle_state", "tms_extension_state").
		First(&tenant, tenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("transitionTmsWithTx: %w (%d): %w", ErrTenantNotFound, tenantID, err)
		}
		return fmt.Errorf("transitionTmsWithTx: fetch tenant %d: %w", tenantID, err)
	}

	events, ok := allowedTmsTransitions[tenant.TmsExtensionState]
	if !ok {
		return fmt.Errorf("transitionTmsWithTx: no transitions defined for TmsExtensionState %q: %w",
			tenant.TmsExtensionState, ErrTmsTransitionNotAllowed)
	}

	nextState, ok := events[event]
	if !ok {
		return fmt.Errorf("transitionTmsWithTx: event %q is not valid from TmsExtensionState %q (tenant %d): %w",
			event, tenant.TmsExtensionState, tenantID, ErrTmsTransitionNotAllowed)
	}

	if err := tx.Model(&db.CpiTenant{}).Where("id = ?", tenantID).
		Update("tms_extension_state", nextState).Error; err != nil {
		return fmt.Errorf("transitionTmsWithTx: write TmsExtensionState %q for tenant %d: %w",
			nextState, tenantID, err)
	}
	return nil
}

// ── Route queries ───────────────────────────────────────────────────────────

// ErrNodeNotRegistered is returned by GetCurrentNodeRoutes when no TMS node
// has been registered for the tenant yet (TmsSourceNodeID == 0).
var ErrNodeNotRegistered = errcode.NewInvalid("TMS_NODE_NOT_REGISTERED", "routes can only be queried after a TMS node has been registered")

// ErrRoutesNotConfigured is returned when the Route list fetched from TMS is empty.
var ErrRoutesNotConfigured = fmt.Errorf("routes not configured: no routes found for this source node")

// GetCurrentNodeRoutesResult holds the result of a successful GetCurrentNodeRoutes call.
type GetCurrentNodeRoutesResult struct {
	NodeName string
	Routes   []db.TransportRoute
}

// GetCurrentNodeRoutes fetches all Routes where the tenant's registered
// TmsSourceNodeID appears as either source or target.
//
// Returns ErrNodeNotRegistered if no TMS node has been registered yet.
func (s *Service) GetCurrentNodeRoutes(ctx context.Context, tenantName string) (*GetCurrentNodeRoutesResult, error) {
	var tenant db.CpiTenant
	if err := s.DB.WithContext(ctx).Select("id", "tms_source_node_id", "tms_source_node_name").
		Where("name = ?", tenantName).First(&tenant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("GetCurrentNodeRoutes: %w (%q): %w", ErrTenantNotFound, tenantName, err)
		}
		return nil, err
	}
	if tenant.TmsSourceNodeID == 0 {
		return nil, ErrNodeNotRegistered
	}
	if s.TMS == nil {
		return nil, fmt.Errorf("GetCurrentNodeRoutes: %w: TMS not configured", ErrTmsDependencyUnavailable)
	}

	tmsClient, _, err := s.TMS.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetCurrentNodeRoutes: %w: get TMS client: %s", ErrTmsDependencyUnavailable, err)
	}

	all, err := tmsClient.GetRoutes(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetCurrentNodeRoutes: %w: get routes: %s", ErrTmsDependencyUnavailable, err)
	}
	var routes []db.TransportRoute
	for _, r := range all {
		if r.SourceNodeID == tenant.TmsSourceNodeID || r.TargetNodeID == tenant.TmsSourceNodeID {
			routes = append(routes, r)
		}
	}
	return &GetCurrentNodeRoutesResult{NodeName: tenant.TmsSourceNodeName, Routes: routes}, nil
}
