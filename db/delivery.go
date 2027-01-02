package db

import (
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/consts"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"time"

	"gorm.io/gorm"
)

type DeliveryRequest struct {
	gorm.Model
	Name        string
	Description string

	JiraLink        string                    // related Jira ticket URL
	AggregateStatus lifecycle.AggregateStatus // pending, in-progress, completed, failed

	ApprovedBy string // user who approved the import
	ApprovedAt *time.Time
	Approvers  []string `gorm:"serializer:json"` // sub, or user_id in JWT claim body

	// One-to-many: a delivery request has many artifacts
	ArtifactTenantOperations []ArtifactTenantOperation `gorm:"foreignKey:DeliveryRequestID"`

	SourceTenantID uint
	SourceTenant   CpiTenant `gorm:"foreignKey:SourceTenantID"`

	DeliveryRuleID uint
	DeliveryRule   DeliveryRule `gorm:"foreignKey:DeliveryRuleID"`

	// ResolvedTopology is the concrete topology resolved against the
	// environment (draft before approval, frozen on approval; RFC 032 D20,
	// P2 Decision 2). Nil only for historical DRs created before cutover.
	ResolvedTopology *ResolvedTopology `gorm:"serializer:json" json:"resolvedTopology,omitempty"`

	// ContentSeq tracks the version of user-decided DR content (artifact edits
	// and topology refreshes; RFC 032 D29, P2 Decision 6). Approval must carry
	// the sequence number the approver reviewed.
	ContentSeq int `gorm:"not null;default:0" json:"contentSeq"`

	Conditions []Condition `gorm:"foreignKey:DeliveryRequestID"`

	// Optional FK to VersionCompareSnapshot — set when DR is auto-created from version compare mismatch.
	// nil for manually created DRs.
	VersionCompareSnapshotID *uint                   `json:"versionCompareSnapshotID,omitempty"`
	VersionCompareSnapshot   *VersionCompareSnapshot `gorm:"foreignKey:VersionCompareSnapshotID" json:"-"`

	CreatedBy string
	UpdatedBy string
}

// ArtifactTenantOperation represents the lifecycle of a single artifact for a single CPI tenant.
// It captures per-phase states (transport/import/deploy), retry metadata, and conditions.
// One row per (artifact_id, tenant_id) pair.
type ArtifactTenantOperation struct {
	gorm.Model
	DeliveryRequestID uint `gorm:"index;not null"`

	// Artifact identity — flattened from the former db.Artifact table (RFC-015).
	// All fields are self-contained; no FK join required.
	ArtifactTechID  string
	ArtifactVersion string
	ArtifactName    string
	ArtifactType    consts.ArtifactType
	PackageID       string
	PackageName     string
	PackageVersion  string

	TenantID uint
	Tenant   CpiTenant `gorm:"foreignKey:TenantID"`

	TransportRequestNumber string // associated transport request number
	TrError                string // non-empty when RequestState = TR_FAILED; cleared on successful retry

	// CAS GUID cache — populated on first GenerateTransportRequest, reused on subsequent calls.
	// Per-tenant because CAS GUIDs differ across tenants.
	// Zero value = not yet populated; triggers a fallback CAS call in GenerateTransportRequest.
	CasArtifactGUID       string // CatalogComponent.ID — artifact GUID required for export body
	CasPackageResourceID  string // CatalogContentResource.ResourceID — package GUID for export body
	CasArtifactExportable bool   // CatalogComponent.Exportable — whether artifact can be exported

	// All 3 Phases
	RequestState lifecycle.RequestState
	ImportState  lifecycle.ImportState
	DeployState  lifecycle.DeployState

	SkipDeploy bool

	LastError        string
	RetryCountImport int
	RetryCountDeploy int
	NextRetryAt      *time.Time

	CreatedBy string
	UpdatedBy string
}

// BatchJob orchestrates a bulk set of operations (IMPORT or DEPLOY) across a collection
// of artifacts and/or tenants. It aggregates progress and exposes a summarized status.
// TODO: delete this table
type BatchJob struct {
	gorm.Model

	JobType   string // IMPORT | DEPLOY
	ScopeType string // BY_TENANT | BY_ARTIFACT

	TenantID   *uint // non-nil when scope is BY_TENANT
	ArtifactID *uint // non-nil when scope is BY_ARTIFACT

	AggregateStatus lifecycle.AggregateStatus // may have partial status

	SuccessCount int
	FailedCount  int
	TotalItems   int

	Conditions []byte // JSON encoded []status.Condition
	CreatedBy  string
}

type DeliveryRule struct {
	gorm.Model
	// Name is globally unique among active (non-soft-deleted) rules and immutable
	// after creation (RFC 032 P7 Decision 1).
	// The partial unique index excludes soft-deleted rows so a name can be reused after deletion.
	Name           string            `gorm:"uniqueIndex:ux_delivery_rules_name,where:deleted_at IS NULL"`
	Revision       int               `gorm:"not null;default:1"`
	Labels         map[string]string `gorm:"serializer:json"`
	VersionPattern string

	SkipApprove bool // enable skip approval, directly process delivery
	RequireJira bool // require jira link when creating delivery request

	Active     bool
	TopologyID *uint             `gorm:"index"`
	Topology   *DeliveryTopology `gorm:"foreignKey:TopologyID"`
	CreatedBy  string
	UpdatedBy  string
}

type UserInfo struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	UserName string `json:"userName"`
	Origin   string `json:"origin"`
}

// Condition models a discrete boolean fact about an artifact or operation, inspired by Kubernetes conditions.
type Condition struct {
	ID                        uint `gorm:"primarykey"`
	CreatedAt                 time.Time
	DeliveryRequestID         uint
	ArtifactTenantOperationID uint

	State   lifecycle.ConditionState
	Message string
}
