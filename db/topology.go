package db

import (
	"time"

	"gorm.io/gorm"
)

// DeliveryTopology is the stable identity of a topology (RFC 032 P1 Decision 4):
// the target of references (DeliveryRule.TopologyID from P2, execution plan
// origin), the name uniqueness constraint, the current revision pointer and
// soft delete. The definition itself lives in DeliveryTopologyRevision.
type DeliveryTopology struct {
	gorm.Model
	// Name duplicates the current revision's name for uniqueness among active
	// topologies and for list queries.
	Name            string `gorm:"uniqueIndex:ux_delivery_topologies_name,where:deleted_at IS NULL"`
	CurrentRevision int    `gorm:"not null;default:0"`
	CreatedBy       string
	UpdatedBy       string
}

// DeliveryTopologyRevision is an immutable version of a topology definition.
// Rows are only ever inserted, never updated.
type DeliveryTopologyRevision struct {
	ID             uint               `gorm:"primarykey"`
	TopologyID     uint               `gorm:"not null;uniqueIndex:ux_topology_revision"`
	Revision       int                `gorm:"not null;uniqueIndex:ux_topology_revision"`
	Definition     TopologyDefinition `gorm:"serializer:json"`
	DefinitionHash string             `gorm:"not null"`
	CreatedBy      string
	CreatedAt      time.Time
}

// TopologyDefinition is the topology model (RFC 032 02 §2.2), stored as is and
// exchanged as YAML / JSON. Tenants are referenced by name; tenant names are
// immutable after creation (D31), so a name is a stable reference.
type TopologyDefinition struct {
	Name          string          `json:"name" yaml:"name"`
	Description   string          `json:"description,omitempty" yaml:"description,omitempty"`
	TransportMode TransportMode   `json:"transportMode" yaml:"transportMode"`
	Stages        []TopologyStage `json:"stages" yaml:"stages"`
}

// TopologyStage is a node of the topology tree. The stage without Upstream is
// the source stage.
type TopologyStage struct {
	Name     string          `json:"name" yaml:"name"`
	Upstream string          `json:"upstream,omitempty" yaml:"upstream,omitempty"`
	Members  TopologyMembers `json:"members" yaml:"members"`
	Entry    *StageEntry     `json:"entry,omitempty" yaml:"entry,omitempty"`
	Exit     *StageExit      `json:"exit,omitempty" yaml:"exit,omitempty"`
	// AutoPromote is internal (RFC 032 04 §2 F1): always false in v1, never part of YAML.
	AutoPromote bool `json:"autoPromote,omitempty" yaml:"-"`
}

// TopologyMembers resolve to (Tenants ∪ Selector matches) − Exclude.
type TopologyMembers struct {
	Tenants  []string          `json:"tenants,omitempty" yaml:"tenants,omitempty,flow"`
	Selector map[string]string `json:"selector,omitempty" yaml:"selector,omitempty,flow"`
	Exclude  []string          `json:"exclude,omitempty" yaml:"exclude,omitempty,flow"`
}

type StageEntry struct {
	RequireApproval bool `json:"requireApproval" yaml:"requireApproval"`
}

type StageExit struct {
	Threshold Threshold `json:"threshold" yaml:"threshold"`
	N         int       `json:"n,omitempty" yaml:"n,omitempty"`
}

// TransportMode applies to the whole topology (D13).
type TransportMode string

const (
	TransportModeTMS    TransportMode = "TMS"
	TransportModeDirect TransportMode = "DIRECT"
)

// Threshold is the exit criterion of a stage (D4, D28).
type Threshold string

const (
	ThresholdAll      Threshold = "ALL"
	ThresholdAtLeastN Threshold = "AT_LEAST_N"
	ThresholdAny      Threshold = "ANY"
)

// ── Resolved topology types (RFC 032 02 §2.4, P2 Decision 2) ────────────────
// Placed in db so DeliveryRequest can embed *ResolvedTopology without creating
// a db <-> pkg/topology import cycle; pkg/topology re-exports these via aliases.

// IssueCode identifies a structural error, a warning or a DR-creation rejection.
type IssueCode string

// Issue is a structural error, a warning or a rejection. Path points into the
// document (e.g. "stages[2].members.tenants[0]" or "line 7").
type Issue struct {
	Code    IssueCode `json:"code"`
	Path    string    `json:"path,omitempty"`
	Stage   string    `json:"stage,omitempty"`
	Tenants []string  `json:"tenants,omitempty"`
	Message string    `json:"message"`
}

// Origin identifies the topology revision and timestamp that produced a
// ResolvedTopology.
type Origin struct {
	TopologyID   uint      `json:"topologyId"`
	TopologyName string    `json:"topologyName"`
	Revision     int       `json:"revision"`
	GeneratedAt  time.Time `json:"generatedAt"`
}

// ResolvedTopology is the concrete topology resolved against a point-in-time
// environment (02 §2.4) and stored on a DeliveryRequest.
type ResolvedTopology struct {
	Version       int              `json:"version"`
	Origin        Origin           `json:"origin"`
	TransportMode TransportMode    `json:"transportMode"`
	Stages        []ResolvedStage  `json:"stages"`
	Report        ResolutionReport `json:"report"`
}

// Role distinguishes the source stage from the other stages in a resolved topology.
type Role string

const (
	RoleSource Role = "SOURCE"
	RoleStage  Role = "STAGE"
)

type ResolvedStage struct {
	Name     string           `json:"name"`
	Role     Role             `json:"role"`
	Upstream string           `json:"upstream,omitempty"`
	Entry    *StageEntry      `json:"entry,omitempty"`
	Exit     *StageExit       `json:"exit,omitempty"`
	Members  []ResolvedMember `json:"members"`
}

type ResolvedMember struct {
	TenantID uint   `json:"tenantId"`
	Tenant   string `json:"tenant"`
}

type ResolutionReport struct {
	Excluded []Exclusion `json:"excluded,omitempty"`
	Warnings []Issue     `json:"warnings,omitempty"`
}

// Cause is why a matched tenant is not a resolved member (02 §2.4).
type Cause string

const (
	CauseSpecExclude Cause = "SPEC_EXCLUDE"
	CauseNotReady    Cause = "NOT_READY"
	CauseUnreachable Cause = "UNREACHABLE"
	CauseNotFound    Cause = "NOT_FOUND"
)

type Exclusion struct {
	Stage    string `json:"stage"`
	TenantID uint   `json:"tenantId,omitempty"` // absent for NOT_FOUND
	Tenant   string `json:"tenant"`
	Cause    Cause  `json:"cause"`
	Detail   string `json:"detail,omitempty"`
}
