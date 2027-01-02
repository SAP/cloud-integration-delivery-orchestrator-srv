package service

// delivery_rule.go — DeliveryRule declarative resource model, admission, and
// persistence (RFC 032 P7 Decisions 1, 2, 5).
//
// Two-layer model: db.DeliveryRule stays internal to service; DeliveryRule is
// the sole canonical resource representation shared across GET/List/POST/PUT.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
)

const (
	RuleIssueInvalidName           resource.IssueCode = "INVALID_NAME"
	RuleIssueNameImmutable         resource.IssueCode = "RULE_NAME_IMMUTABLE"
	RuleIssueLabelsInvalid         resource.IssueCode = "LABELS_INVALID"
	RuleIssueInvalidVersionPattern resource.IssueCode = "INVALID_VERSION_PATTERN"
	RuleIssueTopologyRequired      resource.IssueCode = "TOPOLOGY_REQUIRED"
	RuleIssueTopologyNotFound      resource.IssueCode = "TOPOLOGY_NOT_FOUND"
)

var (
	ErrRuleInvalid             = errcode.NewInvalid("RULE_INVALID", "delivery rule definition is invalid")
	ErrRuleNameExists          = errcode.NewConflict("RULE_NAME_EXISTS", "delivery rule name already exists")
	ErrRuleRevisionConflict    = errcode.NewConflict("RULE_REVISION_CONFLICT", "delivery rule has been modified by someone else")
	ErrRuleBaseRevisionInvalid = errcode.NewInvalid("INVALID_BASE_REVISION", "baseRevision cannot be specified when creating a new resource with allowMissing=true")
)

// DeliveryRule is the sole canonical resource representation of a DeliveryRule
// (shared by List, Get, and WriteResult.resource; zero DB table leakage).
type DeliveryRule struct {
	ID             uint              `json:"id"`
	Name           string            `json:"name"`
	Revision       int               `json:"revision"`
	Labels         map[string]string `json:"labels"`
	Topology       string            `json:"topology"`
	TopologyID     *uint             `json:"topologyId,omitempty"`
	VersionPattern string            `json:"versionPattern"`
	Active         bool              `json:"active"`
	SkipApprove    bool              `json:"skipApprove"`
	RequireJira    bool              `json:"requireJira"`
	CreatedBy      string            `json:"createdBy"`
	UpdatedBy      string            `json:"updatedBy"`
	CreatedAt      time.Time         `json:"createdAt"`
	UpdatedAt      time.Time         `json:"updatedAt"`
}

func toDeliveryRule(r db.DeliveryRule) DeliveryRule {
	topoName := ""
	if r.Topology != nil {
		topoName = r.Topology.Name
	}
	return DeliveryRule{
		ID:             r.ID,
		Name:           r.Name,
		Revision:       r.Revision,
		Labels:         nonNilLabels(r.Labels),
		Topology:       topoName,
		TopologyID:     r.TopologyID,
		VersionPattern: r.VersionPattern,
		Active:         r.Active,
		SkipApprove:    r.SkipApprove,
		RequireJira:    r.RequireJira,
		CreatedBy:      r.CreatedBy,
		UpdatedBy:      r.UpdatedBy,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
	}
}

// DeliveryRuleDefinition is the D27 declarative definition of a DeliveryRule
// (references DeliveryTopology by name; shared metadata includes optional Labels).
type DeliveryRuleDefinition struct {
	Name           string            `json:"name" yaml:"name"`
	Labels         map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Topology       string            `json:"topology" yaml:"topology"`
	VersionPattern string            `json:"versionPattern" yaml:"versionPattern"`
	Active         bool              `json:"active" yaml:"active"`
	SkipApprove    bool              `json:"skipApprove" yaml:"skipApprove"`
	RequireJira    bool              `json:"requireJira" yaml:"requireJira"`
}

// DeliveryRuleDefinitionOf extracts the D27 declarative definition from a DeliveryRule resource.
func DeliveryRuleDefinitionOf(r DeliveryRule) DeliveryRuleDefinition {
	var labels map[string]string
	if len(r.Labels) > 0 {
		labels = maps.Clone(r.Labels)
	}
	return DeliveryRuleDefinition{
		Name:           r.Name,
		Labels:         labels,
		Topology:       r.Topology,
		VersionPattern: r.VersionPattern,
		Active:         r.Active,
		SkipApprove:    r.SkipApprove,
		RequireJira:    r.RequireJira,
	}
}

// ValidateDeliveryRuleDefinition performs pure structural validation (zero DB / network).
// Labels receive generic syntax validation only (RFC 032 P7 Decision 2).
func ValidateDeliveryRuleDefinition(def DeliveryRuleDefinition) []resource.Issue {
	var issues []resource.Issue
	if err := resource.ValidateName(def.Name); err != nil {
		issues = append(issues, resource.Issue{
			Code:    RuleIssueInvalidName,
			Path:    "name",
			Message: err.Error(),
		})
	}
	if len(def.Labels) > 0 {
		if err := resource.ValidateLabels(def.Labels); err != nil {
			issues = append(issues, resource.Issue{
				Code:    RuleIssueLabelsInvalid,
				Path:    "labels",
				Message: err.Error(),
			})
		}
	}
	if def.VersionPattern == "" {
		issues = append(issues, resource.Issue{
			Code:    RuleIssueInvalidVersionPattern,
			Path:    "versionPattern",
			Message: "versionPattern is required",
		})
	} else if err := CompileVersionPattern(def.VersionPattern); err != nil {
		issues = append(issues, resource.Issue{
			Code:    RuleIssueInvalidVersionPattern,
			Path:    "versionPattern",
			Message: err.Error(),
		})
	}
	if def.Topology == "" {
		issues = append(issues, resource.Issue{
			Code:    RuleIssueTopologyRequired,
			Path:    "topology",
			Message: "topology is required",
		})
	}
	return issues
}

// ── Read operations ──────────────────────────────────────────────────────────

func (s *Service) ListDeliveryRules(ctx context.Context) ([]DeliveryRule, error) {
	var rows []db.DeliveryRule
	if err := s.DB.WithContext(ctx).Preload("Topology").Order("name ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DeliveryRule, 0, len(rows))
	for _, r := range rows {
		out = append(out, toDeliveryRule(r))
	}
	return out, nil
}

func (s *Service) GetDeliveryRule(ctx context.Context, name string) (DeliveryRule, error) {
	var row db.DeliveryRule
	if err := s.DB.WithContext(ctx).Preload("Topology").Where("name = ?", name).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return DeliveryRule{}, fmt.Errorf("%w: %q", ErrDeliveryRuleNotFound, name)
		}
		return DeliveryRule{}, err
	}
	return toDeliveryRule(row), nil
}

func (s *Service) resolveDeliveryRuleID(ctx context.Context, name string) (uint, error) {
	var rule db.DeliveryRule
	if err := s.DB.WithContext(ctx).Select("id").Where("name = ?", name).First(&rule).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, fmt.Errorf("%w: %q", ErrDeliveryRuleNotFound, name)
		}
		return 0, err
	}
	return rule.ID, nil
}

func (s *Service) CountDeliveryRules(ctx context.Context) (int64, error) {
	var total int64
	if err := s.DB.WithContext(ctx).Model(&db.DeliveryRule{}).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// ── External write entrypoints (POST / PUT) ──────────────────────────────────

func (s *Service) CreateDeliveryRule(ctx context.Context, def DeliveryRuleDefinition, user string, dryRun bool) (resource.WriteResult[DeliveryRule], error) {
	res, topo, err := s.previewDeliveryRule(ctx, "", def, nil)
	res.DryRun = dryRun
	if err != nil {
		return res, err
	}
	if dryRun {
		if len(res.Violations) == 0 && def.Name != "" {
			var count int64
			if err := s.DB.WithContext(ctx).Model(&db.DeliveryRule{}).Where("name = ?", def.Name).Count(&count).Error; err != nil {
				return res, err
			}
			if count > 0 {
				return res, fmt.Errorf("%w: %q", ErrRuleNameExists, def.Name)
			}
		}
		return res, nil
	}
	if len(res.Violations) > 0 {
		return res, ErrRuleInvalid
	}

	// Real create relies directly on PostgreSQL ux_delivery_rules_name.
	saved, err := s.applyCreateDeliveryRule(ctx, def, topo.Name, user, &res)
	if err != nil {
		return res, err
	}
	r := toDeliveryRule(saved)
	res.Resource = &r
	return res, nil
}

func (s *Service) UpdateDeliveryRule(
	ctx context.Context,
	pathName string,
	opts resource.WriteOptions,
	def DeliveryRuleDefinition,
	user string,
) (resource.WriteResult[DeliveryRule], error) {
	var existing db.DeliveryRule
	err := s.DB.WithContext(ctx).Preload("Topology").Where("name = ?", pathName).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if !opts.AllowMissing {
			return resource.WriteResult[DeliveryRule]{}, fmt.Errorf("%w: %q", ErrDeliveryRuleNotFound, pathName)
		}
		if opts.HasBaseRev {
			return resource.WriteResult[DeliveryRule]{}, ErrRuleBaseRevisionInvalid
		}
		if def.Name != pathName {
			res := resource.WriteResult[DeliveryRule]{
				DryRun:   opts.DryRun,
				Changed:  true,
				Warnings: []resource.Issue{},
				Violations: []resource.Issue{{
					Code:    RuleIssueNameImmutable,
					Path:    "name",
					Message: fmt.Sprintf("document name %q must match path name %q", def.Name, pathName),
				}},
			}
			if opts.DryRun {
				return res, nil
			}
			return res, ErrRuleInvalid
		}
		return s.CreateDeliveryRule(ctx, def, user, opts.DryRun)
	}
	if err != nil {
		return resource.WriteResult[DeliveryRule]{}, err
	}

	if opts.HasBaseRev && opts.BaseRevision != existing.Revision {
		return resource.WriteResult[DeliveryRule]{
			DryRun:     opts.DryRun,
			Violations: []resource.Issue{},
			Warnings:   []resource.Issue{},
		}, ErrRuleRevisionConflict
	}

	res, topo, err := s.previewDeliveryRule(ctx, pathName, def, &existing)
	res.DryRun = opts.DryRun
	if err != nil {
		return res, err
	}
	if opts.DryRun {
		return res, nil
	}
	if len(res.Violations) > 0 {
		return res, ErrRuleInvalid
	}
	if !res.Changed {
		cur := toDeliveryRule(existing)
		res.Resource = &cur
		return res, nil
	}

	expectedRev := existing.Revision
	if opts.HasBaseRev {
		expectedRev = opts.BaseRevision
	}
	saved, err := s.applyUpdateDeliveryRule(ctx, existing, expectedRev, def, topo.Name, user, &res)
	if err != nil {
		return res, err
	}
	r := toDeliveryRule(saved)
	res.Resource = &r
	return res, nil
}

// ── Internal preview (pure read-only) vs apply (atomic persistence) ──────────

func (s *Service) previewDeliveryRule(
	ctx context.Context,
	pathName string,
	def DeliveryRuleDefinition,
	existing *db.DeliveryRule,
) (resource.WriteResult[DeliveryRule], *db.DeliveryTopology, error) {
	res := resource.WriteResult[DeliveryRule]{
		Violations: []resource.Issue{},
		Warnings:   []resource.Issue{},
	}

	// Step 1: Pure structural admission & immutable name check.
	if existing != nil && def.Name != pathName {
		res.Violations = append(res.Violations, resource.Issue{
			Code:    RuleIssueNameImmutable,
			Path:    "name",
			Message: fmt.Sprintf("delivery rule name %q is immutable and cannot be changed to %q", pathName, def.Name),
		})
	}
	res.Violations = append(res.Violations, ValidateDeliveryRuleDefinition(def)...)

	// Step 2: Reference & uniqueness checks.
	var topo *db.DeliveryTopology
	if def.Topology != "" {
		var t db.DeliveryTopology
		err := s.DB.WithContext(ctx).Where("name = ?", def.Topology).First(&t).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			res.Violations = append(res.Violations, resource.Issue{
				Code:    RuleIssueTopologyNotFound,
				Path:    "topology",
				Message: fmt.Sprintf("topology %q not found or has been deleted", def.Topology),
			})
		} else if err != nil {
			return res, nil, err
		} else {
			topo = &t
		}
	}
	// Step 3: Predicted state (changed + target revision).
	// Name uniqueness (409 Conflict) is checked in CreateDeliveryRule so
	// res.Violations stays strictly 400-class admission issues (AIP-133 / K8s).
	var topoID *uint
	if topo != nil {
		id := topo.ID
		topoID = &id
	}
	if existing == nil {
		res.Changed = true
		predicted := toDeliveryRule(db.DeliveryRule{
			Name:           def.Name,
			Revision:       1,
			Labels:         cloneNonEmptyLabels(def.Labels),
			VersionPattern: def.VersionPattern,
			TopologyID:     topoID,
			Topology:       topo,
			Active:         def.Active,
			SkipApprove:    def.SkipApprove,
			RequireJira:    def.RequireJira,
		})
		res.Resource = &predicted
	} else {
		curTopo := ""
		if existing.Topology != nil {
			curTopo = existing.Topology.Name
		}
		res.Changed = curTopo != def.Topology ||
			!maps.Equal(nonNilLabels(existing.Labels), nonNilLabels(def.Labels)) ||
			existing.VersionPattern != def.VersionPattern ||
			existing.Active != def.Active ||
			existing.SkipApprove != def.SkipApprove ||
			existing.RequireJira != def.RequireJira
		predictedRow := *existing
		predictedRow.Labels = cloneNonEmptyLabels(def.Labels)
		predictedRow.VersionPattern = def.VersionPattern
		predictedRow.Active = def.Active
		predictedRow.SkipApprove = def.SkipApprove
		predictedRow.RequireJira = def.RequireJira
		if topo != nil {
			predictedRow.TopologyID = topoID
			predictedRow.Topology = topo
		}
		if res.Changed {
			predictedRow.Revision = existing.Revision + 1
		}
		predicted := toDeliveryRule(predictedRow)
		res.Resource = &predicted
	}

	return res, topo, nil
}

func (s *Service) applyCreateDeliveryRule(ctx context.Context, def DeliveryRuleDefinition, topoName, user string, res *resource.WriteResult[DeliveryRule]) (db.DeliveryRule, error) {
	var saved db.DeliveryRule
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lockedTopo db.DeliveryTopology
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("name = ?", topoName).First(&lockedTopo).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				res.Violations = append(res.Violations, resource.Issue{
					Code:    RuleIssueTopologyNotFound,
					Path:    "topology",
					Message: fmt.Sprintf("topology %q not found or has been deleted", topoName),
				})
				return ErrRuleInvalid
			}
			return err
		}
		topoID := lockedTopo.ID
		saved = db.DeliveryRule{
			Name:           def.Name,
			Revision:       1,
			Labels:         cloneNonEmptyLabels(def.Labels),
			VersionPattern: def.VersionPattern,
			TopologyID:     &topoID,
			Active:         def.Active,
			SkipApprove:    def.SkipApprove,
			RequireJira:    def.RequireJira,
			CreatedBy:      user,
			UpdatedBy:      user,
		}
		if err := tx.Create(&saved).Error; err != nil {
			if db.IsUniqueViolation(err) {
				return fmt.Errorf("%w: %q", ErrRuleNameExists, def.Name)
			}
			return err
		}
		saved.Topology = &lockedTopo
		return nil
	})
	return saved, err
}

func (s *Service) applyUpdateDeliveryRule(
	ctx context.Context,
	existing db.DeliveryRule,
	expectedRev int,
	def DeliveryRuleDefinition,
	topoName, user string,
	res *resource.WriteResult[DeliveryRule],
) (db.DeliveryRule, error) {
	var saved db.DeliveryRule
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var lockedTopo db.DeliveryTopology
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("name = ?", topoName).First(&lockedTopo).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				res.Violations = append(res.Violations, resource.Issue{
					Code:    RuleIssueTopologyNotFound,
					Path:    "topology",
					Message: fmt.Sprintf("topology %q not found or has been deleted", topoName),
				})
				return ErrRuleInvalid
			}
			return err
		}
		var locked db.DeliveryRule
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, existing.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrDeliveryRuleNotFound
			}
			return err
		}
		if locked.Revision != expectedRev {
			return ErrRuleRevisionConflict
		}
		topoID := lockedTopo.ID
		if err := tx.Model(&locked).
			Select("revision", "labels", "topology_id", "version_pattern", "active", "skip_approve", "require_jira", "updated_by").
			Updates(db.DeliveryRule{
				Revision:       expectedRev + 1,
				Labels:         cloneNonEmptyLabels(def.Labels),
				TopologyID:     &topoID,
				VersionPattern: def.VersionPattern,
				Active:         def.Active,
				SkipApprove:    def.SkipApprove,
				RequireJira:    def.RequireJira,
				UpdatedBy:      user,
			}).Error; err != nil {
			return err
		}
		if err := tx.First(&saved, existing.ID).Error; err != nil {
			return err
		}
		saved.Topology = &lockedTopo
		return nil
	})
	return saved, err
}

func (s *Service) DeleteDeliveryRule(ctx context.Context, name, user string) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var rule db.DeliveryRule
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id").Where("name = ?", name).First(&rule).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: %q", ErrDeliveryRuleNotFound, name)
			}
			return err
		}
		if err := tx.Model(&db.DeliveryRule{}).Where("id = ?", rule.ID).Update("updated_by", user).Error; err != nil {
			return err
		}
		return tx.Delete(&db.DeliveryRule{}, rule.ID).Error
	})
}

func cloneNonEmptyLabels(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	return maps.Clone(in)
}
