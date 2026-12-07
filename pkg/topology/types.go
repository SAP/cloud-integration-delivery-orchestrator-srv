// Package topology implements the delivery topology model of RFC 032:
// YAML/JSON codec, structural validation, plan (member resolution and
// execution plan generation) and execution plan diff.
//
// The model itself is db.TopologyDefinition. Everything in this package is a
// pure function: no database, no network. Callers collect an environment
// snapshot (Env) and pass it in.
package topology

import "github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"

const (
	SchemaVersion = 1
	KindTopology  = "DeliveryTopology"
	PlanVersion   = 1
)

// Aliases of the db model, not separate types.
type (
	Definition = db.TopologyDefinition
	Stage      = db.TopologyStage
)

// Document is the YAML / API form: the db model plus the YAML header fields (D27).
type Document struct {
	SchemaVersion         int    `json:"schemaVersion" yaml:"schemaVersion"`
	Kind                  string `json:"kind" yaml:"kind"`
	db.TopologyDefinition `yaml:",inline"`
}

// NewDocument wraps a definition with the YAML header.
func NewDocument(def Definition) Document {
	return Document{SchemaVersion: SchemaVersion, Kind: KindTopology, TopologyDefinition: def}
}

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

// Structural error codes.
const (
	ErrSchemaVersion      IssueCode = "SCHEMA_VERSION"
	ErrKind               IssueCode = "KIND"
	ErrParse              IssueCode = "PARSE"
	ErrNameRequired       IssueCode = "NAME_REQUIRED"
	ErrNameInvalid        IssueCode = "NAME_INVALID"
	ErrTransportMode      IssueCode = "TRANSPORT_MODE"
	ErrNoStages           IssueCode = "NO_STAGES"
	ErrStageNameRequired  IssueCode = "STAGE_NAME_REQUIRED"
	ErrStageNameDuplicate IssueCode = "STAGE_NAME_DUPLICATE"
	ErrSourceCount        IssueCode = "SOURCE_COUNT"       // I2
	ErrSourceMembers      IssueCode = "SOURCE_MEMBERS"     // I2
	ErrSourceGate         IssueCode = "SOURCE_GATE"        // I2
	ErrUpstreamNotFound   IssueCode = "UPSTREAM_NOT_FOUND" // I1
	ErrUpstreamCycle      IssueCode = "UPSTREAM_CYCLE"     // I1 / I3
	ErrMembersEmpty       IssueCode = "MEMBERS_EMPTY"
	ErrSelectorEmpty      IssueCode = "SELECTOR_EMPTY"
	ErrSelectorInvalid    IssueCode = "SELECTOR_INVALID"
	ErrTenantNotFound     IssueCode = "TENANT_NOT_FOUND"
	ErrTenantInExclude    IssueCode = "TENANT_IN_EXCLUDE"
	ErrThresholdInvalid   IssueCode = "THRESHOLD_INVALID"
	ErrNInvalid           IssueCode = "N_INVALID"
	ErrTenantInManyStages IssueCode = "TENANT_IN_MULTIPLE_STAGES" // I4 (02 §2.2)
)

// Warning codes.
const (
	WarnUnknownField    IssueCode = "UNKNOWN_FIELD"
	WarnExitOnTerminal  IssueCode = "EXIT_ON_TERMINAL"
	WarnSelectorNoMatch IssueCode = "SELECTOR_NO_MATCH"
	WarnW1              IssueCode = "W1" // 03 §6.1
	WarnW2              IssueCode = "W2"
	WarnW3              IssueCode = "W3"
)

// Rejection codes: conditions under which DR creation would be rejected (03 §8.4).
const (
	RejectSourceUnavailable IssueCode = "SOURCE_UNAVAILABLE"
	RejectTmsUnreadable     IssueCode = "TMS_UNREADABLE" // R3 at DR creation (03 §8.4)
	RejectStageEmpty        IssueCode = "STAGE_EMPTY"
	RejectStageBelowN       IssueCode = "STAGE_BELOW_N"
)
