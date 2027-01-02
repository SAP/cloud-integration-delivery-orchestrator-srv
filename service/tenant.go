package service

// tenant.go — CpiTenant declarative resource model, admission, and persistence
// (RFC 032 P7 Decisions 1–5). Pure static structural admission lives in pkg/tenant.
//
// Two-layer model: db.CpiTenant stays internal to service; CpiTenant is the sole
// canonical resource representation shared across GET/List/POST/PUT.
//
// Identity & CF target (Name, CfApiEndpoint, CfOrg, CfSpace) are immutable after
// creation — enforced by admission (TENANT_NAME_IMMUTABLE / CF_IDENTITY_IMMUTABLE)
// and persistence whitelist (only labels, revision, updated_by are ever written
// on PUT /api/v1/cpiTenant/:name).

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
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tenant"
)

var (
	// ErrTenantNotFound is returned when a requested tenant does not exist.
	ErrTenantNotFound            = errcode.NewNotFound("TENANT_NOT_FOUND", "tenant not found")
	ErrTenantInvalid             = errcode.NewInvalid("TENANT_INVALID", "tenant definition is invalid")
	ErrTenantNameExists          = errcode.NewConflict("TENANT_NAME_EXISTS", "tenant name already exists")
	ErrTenantCfIdentityExists    = errcode.NewConflict("CF_IDENTITY_EXISTS", "CF endpoint and org are already registered by another tenant")
	ErrTenantRevisionConflict    = errcode.NewConflict("TENANT_REVISION_CONFLICT", "tenant has been modified by someone else")
	ErrTenantLabelsChanged       = errcode.NewConflict("LABELS_CHANGED", "the tenant's labels were changed concurrently; preview again")
	ErrTenantBaseRevisionInvalid = errcode.NewInvalid("INVALID_BASE_REVISION", "baseRevision cannot be specified when creating a new resource with allowMissing=true")
)

// CpiTenant is the sole canonical resource representation of a CpiTenant
// (shared by List, Get, and WriteResult.resource; zero DB table leakage).
type CpiTenant struct {
	ID       uint              `json:"id"`
	Name     string            `json:"name"`
	Revision int               `json:"revision"`
	Labels   map[string]string `json:"labels"`

	// CF identity (immutable after creation, RFC 032 D32 / P7)
	CfApiEndpoint string `json:"cfApiEndpoint"`
	CfOrg         string `json:"cfOrg"`
	CfSpace       string `json:"cfSpace"`

	// Base bootstrap lifecycle
	LifecycleState        lifecycle.TenantLifecycleState `json:"lifecycleState"`
	BlockingReason        string                         `json:"blockingReason"`
	PirApiStatus          lifecycle.PrerequisiteStatus   `json:"pirApiStatus"`
	PirApiDestinationName string                         `json:"pirApiDestinationName"`
	PirApiUrl             string                         `json:"pirApiUrl"`

	// TMS extension (RFC 032 P0)
	TmsExtensionState             lifecycle.TmsExtensionState  `json:"tmsExtensionState"`
	TmsBlockingReason             string                       `json:"tmsBlockingReason"`
	CasApplicationStatus          lifecycle.PrerequisiteStatus `json:"casApplicationStatus"`
	CasStandardStatus             lifecycle.PrerequisiteStatus `json:"casStandardStatus"`
	CloudIntegrationDestStatus    lifecycle.PrerequisiteStatus `json:"cloudIntegrationDestStatus"`
	ContentAssemblyDestStatus     lifecycle.PrerequisiteStatus `json:"contentAssemblyDestStatus"`
	TransportManagementDestStatus lifecycle.PrerequisiteStatus `json:"transportManagementDestStatus"`
	TmsSourceNodeID               uint                         `json:"tmsSourceNodeId"`
	TmsSourceNodeName             string                       `json:"tmsSourceNodeName"`
	CasEngineDestinationName      string                       `json:"casEngineDestinationName"`

	// Audit
	CreatedBy                string     `json:"createdBy"`
	UpdatedBy                string     `json:"updatedBy"`
	CreatedAt                time.Time  `json:"createdAt"`
	UpdatedAt                time.Time  `json:"updatedAt"`
	LastCredentialRotationAt *time.Time `json:"lastCredentialRotationAt,omitempty"`
	LastBootstrapAt          *time.Time `json:"lastBootstrapAt,omitempty"`
	LastValidationAt         *time.Time `json:"lastValidationAt,omitempty"`
}

func toCpiTenant(t db.CpiTenant) CpiTenant {
	return CpiTenant{
		ID:                            t.ID,
		Name:                          t.Name,
		Revision:                      t.Revision,
		Labels:                        nonNilLabels(t.Labels),
		CfApiEndpoint:                 t.CfApiEndpoint,
		CfOrg:                         t.CfOrg,
		CfSpace:                       t.CfSpace,
		LifecycleState:                t.LifecycleState,
		BlockingReason:                t.BlockingReason,
		PirApiStatus:                  t.PirApiStatus,
		PirApiDestinationName:         t.PirApiDestinationName,
		PirApiUrl:                     t.PirApiUrl,
		TmsExtensionState:             t.TmsExtensionState,
		TmsBlockingReason:             t.TmsBlockingReason,
		CasApplicationStatus:          t.CasApplicationStatus,
		CasStandardStatus:             t.CasStandardStatus,
		CloudIntegrationDestStatus:    t.CloudIntegrationDestStatus,
		ContentAssemblyDestStatus:     t.ContentAssemblyDestStatus,
		TransportManagementDestStatus: t.TransportManagementDestStatus,
		TmsSourceNodeID:               t.TmsSourceNodeID,
		TmsSourceNodeName:             t.TmsSourceNodeName,
		CasEngineDestinationName:      t.CasEngineDestinationName,
		CreatedBy:                     t.CreatedBy,
		UpdatedBy:                     t.UpdatedBy,
		CreatedAt:                     t.CreatedAt,
		UpdatedAt:                     t.UpdatedAt,
		LastCredentialRotationAt:      t.LastCredentialRotationAt,
		LastBootstrapAt:               t.LastBootstrapAt,
		LastValidationAt:              t.LastValidationAt,
	}
}

// TenantDefinitionOf extracts the D27 declarative definition from a CpiTenant resource.
func TenantDefinitionOf(t CpiTenant) tenant.Definition {
	return tenant.Definition{
		Name:          t.Name,
		Labels:        cloneNonEmptyLabels(t.Labels),
		CfApiEndpoint: t.CfApiEndpoint,
		CfOrg:         t.CfOrg,
		CfSpace:       t.CfSpace,
	}
}

func tenantDefinitionFromRow(t db.CpiTenant) tenant.Definition {
	return tenant.Definition{
		Name:          t.Name,
		Labels:        cloneNonEmptyLabels(t.Labels),
		CfApiEndpoint: t.CfApiEndpoint,
		CfOrg:         t.CfOrg,
		CfSpace:       t.CfSpace,
	}
}

// TenantWriteResult extends the shared flat write envelope with topology
// membership and execution impact analysis for CpiTenant POST / PUT.
type TenantWriteResult struct {
	resource.WriteResult[CpiTenant]
	Changes          []LabelMembershipChange `json:"changes"`
	ExecutionChanges []LabelExecutionChange  `json:"executionChanges"`

	def         tenant.Definition
	basisLabels map[string]string
}

// ── Read operations ──────────────────────────────────────────────────────────

func (s *Service) ListCpiTenants(ctx context.Context) ([]CpiTenant, error) {
	var rows []db.CpiTenant
	if err := s.DB.WithContext(ctx).Order("name ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]CpiTenant, 0, len(rows))
	for _, t := range rows {
		out = append(out, toCpiTenant(t))
	}
	return out, nil
}

func (s *Service) GetCpiTenant(ctx context.Context, name string) (CpiTenant, error) {
	row, err := s.loadCpiTenantRowByName(ctx, name)
	if err != nil {
		return CpiTenant{}, err
	}
	return toCpiTenant(row), nil
}

func (s *Service) loadCpiTenantRowByName(ctx context.Context, name string) (db.CpiTenant, error) {
	var t db.CpiTenant
	if err := s.DB.WithContext(ctx).Where("name = ?", name).First(&t).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return db.CpiTenant{}, fmt.Errorf("%w: %q", ErrTenantNotFound, name)
		}
		return db.CpiTenant{}, err
	}
	return t, nil
}

func (s *Service) resolveTenantID(ctx context.Context, name string) (uint, error) {
	var t db.CpiTenant
	if err := s.DB.WithContext(ctx).Select("id").Where("name = ?", name).First(&t).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, fmt.Errorf("%w: %q", ErrTenantNotFound, name)
		}
		return 0, err
	}
	return t.ID, nil
}

func (s *Service) CountCpiTenants(ctx context.Context) (int64, error) {
	var total int64
	if err := s.DB.WithContext(ctx).Model(&db.CpiTenant{}).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// ── External write entrypoints (POST / PUT) ──────────────────────────────────

// CreateCpiTenant previews and, when !dryRun, registers a new immutable
// CpiTenant (revision 1, initial LifecycleState=configured).
func (s *Service) CreateCpiTenant(
	ctx context.Context,
	def tenant.Definition,
	user string,
	dryRun bool,
) (TenantWriteResult, error) {
	res, err := s.previewTenant(ctx, "", def, nil)
	res.DryRun = dryRun
	if err != nil {
		return res, err
	}
	if dryRun {
		if len(res.Violations) == 0 {
			if err := s.checkTenantUnique(ctx, res.def); err != nil {
				return res, err
			}
		}
		return res, nil
	}
	if len(res.Violations) > 0 {
		return res, ErrTenantInvalid
	}

	// Real create relies directly on PostgreSQL partial unique indexes
	// (ux_cpi_tenants_name, ux_cf_identity) without an extra pre-flight COUNT.
	saved, err := s.applyCreateTenant(ctx, res.def, user)
	if err != nil {
		return res, err
	}
	r := toCpiTenant(saved)
	res.Resource = &r
	return res, nil
}

// UpdateCpiTenant previews (dryRun) or updates a CpiTenant addressed by its
// immutable :name, mirroring UpdateDeliveryRule and UpdateTopology
// (RFC 032 P7 Decisions 2, 3, 4).
//
// Name and CF identity (cfApiEndpoint, cfOrg, cfSpace) are immutable after
// creation: modifying them produces TENANT_NAME_IMMUTABLE / CF_IDENTITY_IMMUTABLE
// violations. Supports ?allowMissing=true for declarative YAML upsert.
func (s *Service) UpdateCpiTenant(
	ctx context.Context,
	pathName string,
	opts resource.WriteOptions,
	def tenant.Definition,
	user string,
) (TenantWriteResult, error) {
	existing, err := s.loadCpiTenantRowByName(ctx, pathName)
	if errors.Is(err, ErrTenantNotFound) {
		if !opts.AllowMissing {
			return TenantWriteResult{}, err
		}
		if opts.HasBaseRev {
			return TenantWriteResult{}, ErrTenantBaseRevisionInvalid
		}
		if def.Name != pathName {
			res := TenantWriteResult{
				WriteResult: resource.WriteResult[CpiTenant]{
					DryRun:   opts.DryRun,
					Changed:  true,
					Warnings: []resource.Issue{},
					Violations: []resource.Issue{{
						Code:    tenant.IssueNameImmutable,
						Path:    "name",
						Message: fmt.Sprintf("document name %q must match path name %q", def.Name, pathName),
					}},
				},
				Changes:          []LabelMembershipChange{},
				ExecutionChanges: []LabelExecutionChange{},
			}
			if opts.DryRun {
				return res, nil
			}
			return res, ErrTenantInvalid
		}
		return s.CreateCpiTenant(ctx, def, user, opts.DryRun)
	}
	if err != nil {
		return TenantWriteResult{}, err
	}

	if opts.HasBaseRev && opts.BaseRevision != existing.Revision {
		return TenantWriteResult{
			WriteResult: resource.WriteResult[CpiTenant]{
				DryRun:     opts.DryRun,
				Violations: []resource.Issue{},
				Warnings:   []resource.Issue{},
			},
			Changes:          []LabelMembershipChange{},
			ExecutionChanges: []LabelExecutionChange{},
		}, ErrTenantRevisionConflict
	}

	res, err := s.previewTenant(ctx, pathName, def, &existing)
	res.DryRun = opts.DryRun
	if err != nil {
		return res, err
	}
	if opts.DryRun {
		return res, nil
	}
	if len(res.Violations) > 0 {
		return res, ErrTenantInvalid
	}
	if !res.Changed {
		cur := toCpiTenant(existing)
		res.Resource = &cur
		return res, nil
	}

	expectedRev := existing.Revision
	if opts.HasBaseRev {
		expectedRev = opts.BaseRevision
	}
	saved, err := s.applyUpdateTenantLabels(ctx, existing.ID, expectedRev, res.basisLabels, res.def.Labels, user)
	if err != nil {
		return res, err
	}
	r := toCpiTenant(saved)
	res.Resource = &r
	return res, nil
}

// ── Internal preview (pure read-only) vs apply (atomic persistence) ──────────

func (s *Service) previewTenant(
	ctx context.Context,
	pathName string,
	def tenant.Definition,
	existing *db.CpiTenant,
) (TenantWriteResult, error) {
	res := TenantWriteResult{
		WriteResult: resource.WriteResult[CpiTenant]{
			Violations: []resource.Issue{},
			Warnings:   []resource.Issue{},
		},
		Changes:          []LabelMembershipChange{},
		ExecutionChanges: []LabelExecutionChange{},
	}

	// Step 1: Pure static structural admission (pkg/tenant, zero I/O).
	normDef, structuralIssues := tenant.ValidateDefinition(def)
	res.def = normDef
	res.Violations = append(res.Violations, structuralIssues...)

	if existing == nil {
		// Step 2 (Create): Topology I4 & membership impact when creating with valid labels.
		// Uniqueness conflicts (409) are checked separately in CreateCpiTenant so
		// res.Violations stays strictly 400-class admission issues (AIP-133 / K8s).
		if !hasIssueCode(structuralIssues, tenant.IssueLabelsInvalid) && len(normDef.Labels) > 0 {
			lp, err := s.previewLabelsForNewTenant(ctx, normDef.Name, normDef.Labels)
			if err != nil {
				return res, err
			}
			res.Changes = lp.Changes
			res.ExecutionChanges = lp.ExecutionChanges
			res.Violations = append(res.Violations, lp.Violations...)
			res.Warnings = append(res.Warnings, lp.Warnings...)
		}

		res.Changed = true
		predicted := toCpiTenant(db.CpiTenant{
			Name:              normDef.Name,
			Revision:          1,
			CfApiEndpoint:     normDef.CfApiEndpoint,
			CfOrg:             normDef.CfOrg,
			CfSpace:           normDef.CfSpace,
			Labels:            cloneNonEmptyLabels(normDef.Labels),
			LifecycleState:    lifecycle.TenantConfigured,
			PirApiStatus:      lifecycle.PrereqMissing,
			TmsExtensionState: lifecycle.TmsNotStarted,
		})
		res.Resource = &predicted
		return res, nil
	}

	// Step 2 (Update): Immutable identity & CF target checks (D31, D32).
	existingDef := tenantDefinitionFromRow(*existing)
	if pathName != "" && existingDef.Name == "" {
		existingDef.Name = pathName
	}
	res.Violations = append(res.Violations, tenant.ValidateImmutableUpdate(existingDef, normDef)...)

	// Step 3 (Update): Resource-specific topology I4 & membership impact analysis.
	if !hasIssueCode(structuralIssues, tenant.IssueLabelsInvalid) {
		lp, basis, err := s.planTenantLabels(ctx, existing.ID, normDef.Labels)
		if err != nil {
			return res, err
		}
		res.basisLabels = basis
		res.Changes = lp.Changes
		res.ExecutionChanges = lp.ExecutionChanges
		res.Violations = append(res.Violations, lp.Violations...)
		res.Warnings = append(res.Warnings, lp.Warnings...)
	}

	res.Changed = !maps.Equal(nonNilLabels(existing.Labels), normDef.Labels)
	predictedRow := *existing
	predictedRow.Labels = cloneNonEmptyLabels(normDef.Labels)
	if res.Changed {
		predictedRow.Revision = existing.Revision + 1
	}
	predicted := toCpiTenant(predictedRow)
	res.Resource = &predicted
	return res, nil
}

func (s *Service) applyCreateTenant(ctx context.Context, def tenant.Definition, user string) (db.CpiTenant, error) {
	saved := db.CpiTenant{
		Name:           def.Name,
		Revision:       1,
		CfApiEndpoint:  def.CfApiEndpoint,
		CfOrg:          def.CfOrg,
		CfSpace:        def.CfSpace,
		Labels:         cloneNonEmptyLabels(def.Labels),
		LifecycleState: lifecycle.TenantConfigured,
		CreatedBy:      user,
		UpdatedBy:      user,
	}
	if err := s.DB.WithContext(ctx).Create(&saved).Error; err != nil {
		if db.IsUniqueViolation(err) {
			return db.CpiTenant{}, s.classifyTenantUniqueViolation(ctx, def)
		}
		return db.CpiTenant{}, err
	}
	return saved, nil
}

func (s *Service) classifyTenantUniqueViolation(ctx context.Context, def tenant.Definition) error {
	var n int64
	if err := s.DB.WithContext(ctx).Model(&db.CpiTenant{}).Where("name = ?", def.Name).Count(&n).Error; err == nil && n > 0 {
		return fmt.Errorf("%w: %q", ErrTenantNameExists, def.Name)
	}
	return fmt.Errorf("%w: (%s, %s)", ErrTenantCfIdentityExists, def.CfApiEndpoint, def.CfOrg)
}

func (s *Service) applyUpdateTenantLabels(
	ctx context.Context,
	tenantID uint,
	baseRevision int,
	basisLabels, labels map[string]string,
	user string,
) (db.CpiTenant, error) {
	var saved db.CpiTenant
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked db.CpiTenant
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&locked, tenantID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTenantNotFound
			}
			return err
		}
		if locked.Revision != baseRevision {
			return ErrTenantRevisionConflict
		}
		if !maps.Equal(nonNilLabels(locked.Labels), nonNilLabels(basisLabels)) {
			return ErrTenantLabelsChanged
		}
		if err := tx.Model(&locked).
			Select("revision", "labels", "updated_by").
			Updates(db.CpiTenant{
				Revision:  baseRevision + 1,
				Labels:    cloneNonEmptyLabels(labels),
				UpdatedBy: user,
			}).Error; err != nil {
			return err
		}
		return tx.First(&saved, tenantID).Error
	})
	return saved, err
}

// ── Delete (DELETE /cpiTenant/:name) ─────────────────────────────────────────

func (s *Service) DeleteCpiTenant(ctx context.Context, name, user string) error {
	var deletedID uint
	if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var t db.CpiTenant
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "lifecycle_state", "tms_extension_state").
			Where("name = ?", name).First(&t).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: %q", ErrTenantNotFound, name)
			}
			return err
		}
		if t.LifecycleState == lifecycle.TenantReadying {
			return fmt.Errorf("%w: cannot delete tenant while bootstrap is running", ErrBootstrapConflict)
		}
		if t.TmsExtensionState == lifecycle.TmsBootstrapping {
			return fmt.Errorf("%w: cannot delete tenant while TMS extension bootstrap is running", ErrBootstrapConflict)
		}
		if err := tx.Model(&db.CpiTenant{}).Where("id = ?", t.ID).Update("updated_by", user).Error; err != nil {
			return err
		}
		deletedID = t.ID
		return tx.Delete(&db.CpiTenant{}, t.ID).Error
	}); err != nil {
		return err
	}

	if s.CPI != nil {
		s.CPI.Invalidate(deletedID)
	}
	if s.CAS != nil {
		s.CAS.Invalidate(deletedID)
	}
	return nil
}

func (s *Service) checkTenantUnique(ctx context.Context, def tenant.Definition) error {
	if def.Name != "" {
		var n int64
		if err := s.DB.WithContext(ctx).Model(&db.CpiTenant{}).Where("name = ?", def.Name).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: %q", ErrTenantNameExists, def.Name)
		}
	}
	if def.CfApiEndpoint != "" && def.CfOrg != "" {
		var n int64
		if err := s.DB.WithContext(ctx).Model(&db.CpiTenant{}).
			Where("cf_api_endpoint = ? AND cf_org = ?", def.CfApiEndpoint, def.CfOrg).
			Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: (%s, %s)", ErrTenantCfIdentityExists, def.CfApiEndpoint, def.CfOrg)
		}
	}
	return nil
}

func hasIssueCode(issues []resource.Issue, code resource.IssueCode) bool {
	for _, iss := range issues {
		if iss.Code == code {
			return true
		}
	}
	return false
}

func nonNilLabels(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
