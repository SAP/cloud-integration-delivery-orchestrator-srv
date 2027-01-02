package service

// dr_topology.go — DR resolved topology generation, refresh, and member loading
// (RFC 032 P2 Decisions 4, 5, 6, 8).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

var (
	// ErrDrNotFound is returned when a delivery request ID does not exist.
	ErrDrNotFound = errcode.NewNotFound("DR_NOT_FOUND", "delivery request not found")

	// ErrRuleNoTopology is returned when creating a DR or running version
	// compare on a DeliveryRule that has not been bound to a topology yet.
	ErrRuleNoTopology = errcode.NewInvalid("RULE_NO_TOPOLOGY", "delivery rule is not bound to a topology")

	// ErrBoundTopologyDeleted is returned when a rule or DR references a
	// topology that has been soft-deleted.
	ErrBoundTopologyDeleted = errcode.NewInvalid("TOPOLOGY_DELETED", "bound topology has been deleted; please recreate the delivery request")

	// ErrSnapshotSourceMismatch is returned by CreateDRFromMismatch when the
	// source tenant ID in the newly resolved topology no longer matches the
	// version compare snapshot's source tenant ID (P2 Decision 4).
	ErrSnapshotSourceMismatch = errcode.NewInvalid("SNAPSHOT_EXPIRED", "snapshot is stale (source tenant changed), please re-run version compare")

	// ErrDrFrozen is returned when attempting to mutate artifacts, refresh the
	// resolved topology, or generate TRs on an already-approved DR (P2 Decision 6).
	ErrDrFrozen = errcode.NewConflict("DR_FROZEN", "delivery request is already approved and frozen")

	// ErrDrNotMutable is returned when attempting to mutate artifacts, refresh
	// the resolved topology, or generate TRs on a DR not in PENDING / WAITING_APPROVAL
	// (e.g. a CANCELED delivery request).
	ErrDrNotMutable = errcode.NewInvalid("DR_NOT_MUTABLE", "delivery request cannot be modified in its current status")

	// ErrContentChanged is returned when Approve receives a contentSeq that no
	// longer matches the DR's current content_seq (P2 Decision 6, 409 CONTENT_CHANGED).
	ErrContentChanged = errcode.NewConflict("CONTENT_CHANGED", "delivery request content has been updated; please review again")

	// ErrRefreshTopologyRecreateRequired is returned when refreshing a DR's
	// resolved topology would change the source tenant ID or transport mode (P2 Decision 5).
	ErrRefreshTopologyRecreateRequired = errcode.NewInvalid("REFRESH_TOPOLOGY_RECREATE_REQUIRED", "source tenant or transport mode changed; please recreate the delivery request")

	// ErrRefreshTopologyNotAllowed is returned when the DR has no resolved
	// topology to refresh (historical DR).
	ErrRefreshTopologyNotAllowed = errcode.NewInvalid("REFRESH_TOPOLOGY_NOT_ALLOWED", "resolved topology cannot be refreshed for this delivery request")
)

// TopologyResolutionBlockedError reports the structural violations (including
// I4 left by concurrent writes) and DR-creation rejection conditions that
// blocked resolving a topology for a DR.
type TopologyResolutionBlockedError struct {
	Issues []db.Issue
}

func (e *TopologyResolutionBlockedError) Error() string {
	if len(e.Issues) == 0 {
		return "topology resolution blocked"
	}
	parts := make([]string, 0, len(e.Issues))
	for _, iss := range e.Issues {
		if iss.Stage != "" {
			parts = append(parts, fmt.Sprintf("[%s] %s: %s", iss.Code, iss.Stage, iss.Message))
		} else {
			parts = append(parts, fmt.Sprintf("[%s] %s", iss.Code, iss.Message))
		}
	}
	return "topology resolution blocked: " + strings.Join(parts, "; ")
}

func (e *TopologyResolutionBlockedError) APIStatus() errcode.Status {
	return errcode.Status{Kind: errcode.KindInvalid, Code: "TOPOLOGY_RESOLUTION_BLOCKED", Details: e.Issues}
}

// ApprovalVerificationError reports readiness or TMS reachability failures
// found while verifying a stored ResolvedTopology at approval time (P2 Decision 6).
type ApprovalVerificationError struct {
	Issues []db.Issue
}

func (e *ApprovalVerificationError) Error() string {
	if len(e.Issues) == 0 {
		return "approval verification failed"
	}
	parts := make([]string, 0, len(e.Issues))
	for _, iss := range e.Issues {
		if iss.Stage != "" {
			parts = append(parts, fmt.Sprintf("[%s] %s: %s", iss.Code, iss.Stage, iss.Message))
		} else {
			parts = append(parts, fmt.Sprintf("[%s] %s", iss.Code, iss.Message))
		}
	}
	return "approval verification failed (fix issues and refresh the topology, or recreate the DR): " + strings.Join(parts, "; ")
}

func (e *ApprovalVerificationError) APIStatus() errcode.Status {
	return errcode.Status{Kind: errcode.KindInvalid, Code: "APPROVAL_VERIFICATION_FAILED", Details: e.Issues}
}

// checkDrMutable enforces that a DR is still in draft (unapproved and in
// PENDING or WAITING_APPROVAL) before allowing artifact edits, TR generation,
// or resolved topology refresh (RFC 032 P2 Decision 6).
func checkDrMutable(dr *db.DeliveryRequest) error {
	if dr.ApprovedAt != nil {
		return ErrDrFrozen
	}
	if dr.AggregateStatus != lifecycle.AggPending && dr.AggregateStatus != lifecycle.AggWaitingApprove {
		return fmt.Errorf("%w: status is %s", ErrDrNotMutable, dr.AggregateStatus)
	}
	return nil
}

// ResolveTopologyForRule resolves the topology bound to rule against the
// current environment and returns the draft ResolvedTopology together with the
// source tenant ID. Both structural Violations (including I4) and Rejections
// block DR creation (RFC 032 P2 Decision 4, P1 Decision 6).
func (s *Service) ResolveTopologyForRule(ctx context.Context, rule *db.DeliveryRule) (*db.ResolvedTopology, uint, error) {
	if rule == nil || rule.TopologyID == nil || *rule.TopologyID == 0 {
		return nil, 0, ErrRuleNoTopology
	}
	return s.resolveTopology(ctx, *rule.TopologyID)
}

func (s *Service) resolveTopology(ctx context.Context, topologyID uint) (*db.ResolvedTopology, uint, error) {
	cur, err := s.loadCurrentTopology(ctx, "id = ?", topologyID)
	if err != nil {
		if errors.Is(err, ErrTopologyNotFound) {
			return nil, 0, fmt.Errorf("%w: %w", ErrBoundTopologyDeleted, err)
		}
		return nil, 0, err
	}
	def := cur.Revision.Definition
	env, err := s.TopologyEnv(ctx, def.TransportMode == db.TransportModeTMS)
	if err != nil {
		return nil, 0, err
	}
	res := topology.Resolve(def, env, originOf(cur.Topology.ID, cur.Topology.CurrentRevision, def))
	if len(res.Violations) > 0 || len(res.Rejections) > 0 {
		issues := make([]db.Issue, 0, len(res.Violations)+len(res.Rejections))
		issues = append(issues, res.Violations...)
		issues = append(issues, res.Rejections...)
		return nil, 0, &TopologyResolutionBlockedError{Issues: issues}
	}
	for _, st := range res.Resolved.Stages {
		if st.Role == db.RoleSource && len(st.Members) > 0 {
			return res.Resolved, st.Members[0].TenantID, nil
		}
	}
	return nil, 0, fmt.Errorf("internal error: topology %d resolved without errors but has no source stage member", topologyID)
}

// ResolvedTopologyTenants loads the current CpiTenant rows for members of
// resolved. When includeSource is false, the SOURCE stage tenant is omitted.
func (s *Service) ResolvedTopologyTenants(ctx context.Context, resolved *db.ResolvedTopology, includeSource bool) ([]db.CpiTenant, error) {
	if resolved == nil {
		return nil, nil
	}
	seen := make(map[uint]bool)
	var ids []uint
	for _, st := range resolved.Stages {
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

// RefreshDrTopology re-resolves the topology originally bound to the DR
// (origin.topologyId) while the DR is still unapproved (PENDING or
// WAITING_APPROVAL), verifies immutability of source tenant ID and transport
// mode, replaces the draft ResolvedTopology, increments content_seq, records
// a Condition, and triggers Git sync for newly added members (RFC 032 P2
// Decision 5). Version downgrade checks remain enforced before delivery in
// BatchImportTenantOps, keeping topology refresh decoupled from DeliveryRule.
func (s *Service) RefreshDrTopology(ctx context.Context, drID uint, user string) (*db.DeliveryRequest, error) {
	dr, err := s.QueryDrWithAssociations(drID)
	if err != nil {
		return nil, err
	}
	if err := checkDrMutable(dr); err != nil {
		return nil, err
	}
	if dr.ResolvedTopology == nil {
		return nil, fmt.Errorf("%w: delivery request has no resolved topology", ErrRefreshTopologyNotAllowed)
	}

	oldResolved := dr.ResolvedTopology
	newResolved, newSourceTenantID, err := s.resolveTopology(ctx, oldResolved.Origin.TopologyID)
	if err != nil {
		return nil, err
	}

	// Compare source tenant ID (not name: catches delete + recreate with same name)
	// and transport mode directly without using Diff (P2 Decision 5).
	if newSourceTenantID != dr.SourceTenantID {
		return nil, fmt.Errorf("%w: source tenant changed from #%d to #%d", ErrRefreshTopologyRecreateRequired, dr.SourceTenantID, newSourceTenantID)
	}
	if newResolved.TransportMode != oldResolved.TransportMode {
		return nil, fmt.Errorf("%w: transport mode changed from %s to %s", ErrRefreshTopologyRecreateRequired, oldResolved.TransportMode, newResolved.TransportMode)
	}

	// Build condition summary before entering the transaction.
	changes := topology.Diff(oldResolved, newResolved)
	condMsg := formatTopologyRefreshCondition(oldResolved, newResolved, changes)

	var newSeq int
	if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked db.DeliveryRequest
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, drID).Error; err != nil {
			return err
		}
		if err := checkDrMutable(&locked); err != nil {
			return err
		}
		if locked.ContentSeq != dr.ContentSeq {
			return ErrContentChanged
		}
		newSeq = locked.ContentSeq + 1
		if err := tx.Model(&locked).
			Select("ResolvedTopology", "ContentSeq", "UpdatedBy").
			Updates(db.DeliveryRequest{
				ResolvedTopology: newResolved,
				ContentSeq:       newSeq,
				UpdatedBy:        user,
			}).Error; err != nil {
			return err
		}
		return tx.Create(&db.Condition{
			DeliveryRequestID: drID,
			State:             lifecycle.CondSuccess,
			Message:           condMsg,
		}).Error
	}); err != nil {
		return nil, err
	}

	// Trigger Git sync for newly added non-source members (by tenant ID).
	oldMemberIDs := make(map[uint]bool)
	for _, st := range oldResolved.Stages {
		for _, m := range st.Members {
			oldMemberIDs[m.TenantID] = true
		}
	}
	for _, st := range newResolved.Stages {
		if st.Role == db.RoleSource {
			continue
		}
		for _, m := range st.Members {
			if oldMemberIDs[m.TenantID] {
				continue
			}
			member := m
			for _, op := range dr.ArtifactTenantOperations {
				if op.TenantID != dr.SourceTenantID {
					continue
				}
				opCopy := op
				go func() {
					if err := s.TriggerGitSync(context.WithoutCancel(ctx), opCopy.ArtifactTechID, opCopy.PackageID, opCopy.ArtifactType, member.TenantID, &drID); err != nil {
						s.Logger.Warnw("git sync failed after topology refresh",
							"artifact", opCopy.ArtifactTechID,
							"tenant", member.Tenant,
							"error", err)
					}
				}()
			}
		}
	}

	dr.ResolvedTopology = newResolved
	dr.ContentSeq = newSeq
	dr.UpdatedBy = user
	s.NotifyDrUpdated(drID)
	return dr, nil
}

func formatTopologyRefreshCondition(oldResolved, newResolved *db.ResolvedTopology, changes []topology.TopologyChange) string {
	header := fmt.Sprintf("Resolved topology refreshed (revision %d -> %d)", oldResolved.Origin.Revision, newResolved.Origin.Revision)
	if len(changes) == 0 {
		return header + ": no semantic topology changes"
	}
	parts := make([]string, 0, len(changes))
	for _, c := range changes {
		switch c.Kind {
		case topology.ChangeMembersAdded:
			parts = append(parts, fmt.Sprintf("+[%s: %s]", c.Stage, strings.Join(c.Tenants, ", ")))
		case topology.ChangeMembersLeft:
			parts = append(parts, fmt.Sprintf("-[%s: %s]", c.Stage, strings.Join(c.Tenants, ", ")))
		default:
			if c.Stage != "" {
				parts = append(parts, fmt.Sprintf("%s(%s)", c.Kind, c.Stage))
			} else {
				parts = append(parts, string(c.Kind))
			}
		}
	}
	return header + ": " + strings.Join(parts, "; ")
}

const (
	DriftUnavailableTopologyDeleted = "TOPOLOGY_DELETED"
	DriftUnavailableTmsUnreadable   = "TMS_UNREADABLE"
)

// DrDriftChange pairs one semantic TopologyChange from Diff(P_snap, P_now)
// with matching exclusion reasons from P_now.Report.Excluded for members that
// left a stage (RFC 032 03 §8.8, P2 Decision 7). Does not extend the semantic
// Diff model itself.
type DrDriftChange struct {
	topology.TopologyChange
	Excluded []topology.Exclusion `json:"excluded,omitempty"`
}

// DrDriftReport is the informational drift comparison between a DR's stored
// ResolvedTopology (P_snap) and the live resolution (P_now) of its bound
// topology (origin.topologyId).
type DrDriftReport struct {
	Computed         bool            `json:"computed"`
	TopologyID       uint            `json:"topologyId,omitempty"`
	TopologyName     string          `json:"topologyName,omitempty"`
	SnapRevision     int             `json:"snapRevision,omitempty"`
	NowRevision      int             `json:"nowRevision,omitempty"`
	GeneratedAt      *time.Time      `json:"generatedAt,omitempty"`
	Changes          []DrDriftChange `json:"changes"`
	Unavailable      string          `json:"unavailable,omitempty"`
	RuleTopologyNote string          `json:"ruleTopologyNote,omitempty"`
}

func isTerminalDrStatus(status lifecycle.AggregateStatus) bool {
	return status == lifecycle.AggDeployed || status == lifecycle.AggCanceled
}

// GetDrDrift compares a non-terminal DR's stored ResolvedTopology against the
// current revision and live environment of its bound topology (origin.topologyId)
// without attributing cause or modifying the DR (RFC 032 03 §8.8, P2 Decision 7).
func (s *Service) GetDrDrift(ctx context.Context, drID uint) (DrDriftReport, error) {
	var dr db.DeliveryRequest
	if err := s.DB.WithContext(ctx).
		Preload("DeliveryRule").
		Preload("DeliveryRule.Topology").
		First(&dr, drID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return DrDriftReport{}, fmt.Errorf("%w: id %d", ErrDrNotFound, drID)
		}
		return DrDriftReport{}, err
	}

	// Historical DRs (no resolved topology) and terminal DRs (DEPLOYED / CANCELED)
	// skip drift computation entirely.
	if dr.ResolvedTopology == nil || isTerminalDrStatus(dr.AggregateStatus) {
		return DrDriftReport{
			Computed: false,
			Changes:  []DrDriftChange{},
		}, nil
	}

	pSnap := dr.ResolvedTopology
	origin := pSnap.Origin
	genAt := origin.GeneratedAt
	report := DrDriftReport{
		Computed:     true,
		TopologyID:   origin.TopologyID,
		TopologyName: origin.TopologyName,
		SnapRevision: origin.Revision,
		GeneratedAt:  &genAt,
		Changes:      []DrDriftChange{},
	}

	// Informational note when the DR's DeliveryRule has since been rebound to a
	// different topology; drift itself still compares only origin.topologyId.
	if dr.DeliveryRule.TopologyID != nil && *dr.DeliveryRule.TopologyID != origin.TopologyID {
		currentName := fmt.Sprintf("#%d", *dr.DeliveryRule.TopologyID)
		if dr.DeliveryRule.Topology != nil {
			currentName = fmt.Sprintf("%q", dr.DeliveryRule.Topology.Name)
		}
		report.RuleTopologyNote = fmt.Sprintf(
			"Delivery rule %q currently references topology %s; this delivery request remains bound to topology %q.",
			dr.DeliveryRule.Name, currentName, origin.TopologyName,
		)
	}

	cur, err := s.loadCurrentTopology(ctx, "id = ?", origin.TopologyID)
	if err != nil {
		if errors.Is(err, ErrTopologyNotFound) {
			report.Unavailable = DriftUnavailableTopologyDeleted
			return report, nil
		}
		return DrDriftReport{}, err
	}

	report.TopologyName = cur.Topology.Name
	report.NowRevision = cur.Topology.CurrentRevision

	def := cur.Revision.Definition
	needTms := def.TransportMode == db.TransportModeTMS
	env, err := s.TopologyEnv(ctx, needTms)
	if err != nil {
		return DrDriftReport{}, err
	}
	if needTms && env.Tms == nil {
		report.Unavailable = DriftUnavailableTmsUnreadable
		return report, nil
	}

	res := topology.Resolve(def, env, originOf(cur.Topology.ID, cur.Topology.CurrentRevision, def))
	rawChanges := topology.Diff(pSnap, res.Resolved)
	report.Changes = make([]DrDriftChange, 0, len(rawChanges))
	for _, c := range rawChanges {
		dc := DrDriftChange{TopologyChange: c}
		if c.Kind == topology.ChangeMembersLeft && res.Resolved != nil {
			for _, ex := range res.Resolved.Report.Excluded {
				if ex.Stage == c.Stage && slices.Contains(c.Tenants, ex.Tenant) {
					dc.Excluded = append(dc.Excluded, ex)
				}
			}
		}
		report.Changes = append(report.Changes, dc)
	}
	return report, nil
}
