// Package tenant defines the pure declarative CpiTenant resource definition
// and static structural admission rules (zero DB, zero HTTP; mirrors pkg/topology).
package tenant

import (
	"fmt"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
)

const (
	SchemaVersion = 1
	Kind          = "CpiTenant"
)

// Structural and immutability issue codes for CpiTenant admission (400-class).
// Resource uniqueness conflicts (TENANT_NAME_EXISTS, CF_IDENTITY_EXISTS) are
// returned directly as 409 Conflict errors rather than mixed into Violations.
const (
	IssueInvalidName         resource.IssueCode = "INVALID_NAME"
	IssueNameImmutable       resource.IssueCode = "TENANT_NAME_IMMUTABLE"
	IssueInvalidCfEndpoint   resource.IssueCode = "INVALID_CF_ENDPOINT"
	IssueInvalidCfOrg        resource.IssueCode = "INVALID_CF_ORG"
	IssueInvalidCfSpace      resource.IssueCode = "INVALID_CF_SPACE"
	IssueCfIdentityImmutable resource.IssueCode = "CF_IDENTITY_IMMUTABLE"
	IssueLabelsInvalid       resource.IssueCode = "LABELS_INVALID"
)

// Definition is the D27 secret-free declarative definition of a CpiTenant.
// Name and CF identity (CfApiEndpoint, CfOrg, CfSpace) are immutable after
// creation (RFC 032 D31, D32, P7); Labels are updated via standard PUT /:name.
type Definition struct {
	Name          string            `json:"name" yaml:"name"`
	Labels        map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	CfApiEndpoint string            `json:"cfApiEndpoint" yaml:"cfApiEndpoint"`
	CfOrg         string            `json:"cfOrg" yaml:"cfOrg"`
	CfSpace       string            `json:"cfSpace" yaml:"cfSpace"`
}

// ValidateDefinition performs pure static structural validation on a Definition
// (zero DB / network calls). CfApiEndpoint returns its canonical scheme+host
// without trailing slashes; Name, CfOrg, CfSpace, and Labels are validated
// strictly without silent mutation.
func ValidateDefinition(def Definition) (Definition, []resource.Issue) {
	var issues []resource.Issue
	out := def
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	if err := resource.ValidateName(out.Name); err != nil {
		issues = append(issues, resource.Issue{
			Code:    IssueInvalidName,
			Path:    "name",
			Message: err.Error(),
		})
	}
	if norm, err := resource.ValidateCfEndpoint(out.CfApiEndpoint); err != nil {
		issues = append(issues, resource.Issue{
			Code:    IssueInvalidCfEndpoint,
			Path:    "cfApiEndpoint",
			Message: err.Error(),
		})
	} else {
		out.CfApiEndpoint = norm
	}
	if err := resource.ValidateUUID("cfOrg", out.CfOrg); err != nil {
		issues = append(issues, resource.Issue{
			Code:    IssueInvalidCfOrg,
			Path:    "cfOrg",
			Message: err.Error(),
		})
	}
	if err := resource.ValidateUUID("cfSpace", out.CfSpace); err != nil {
		issues = append(issues, resource.Issue{
			Code:    IssueInvalidCfSpace,
			Path:    "cfSpace",
			Message: err.Error(),
		})
	}
	if err := resource.ValidateLabels(out.Labels); err != nil {
		issues = append(issues, resource.Issue{
			Code:    IssueLabelsInvalid,
			Path:    "labels",
			Message: err.Error(),
		})
	}
	return out, issues
}

// ValidateImmutableUpdate enforces CpiTenant field immutability on PUT /:name
// (RFC 032 D31, D32, P7 Decision 3). Both existing and incoming must have their
// CfApiEndpoint normalized when valid.
func ValidateImmutableUpdate(existing, incoming Definition) []resource.Issue {
	var issues []resource.Issue
	if incoming.Name != existing.Name {
		issues = append(issues, resource.Issue{
			Code:    IssueNameImmutable,
			Path:    "name",
			Message: fmt.Sprintf("tenant name %q is immutable and cannot be changed to %q", existing.Name, incoming.Name),
		})
	}
	if incoming.CfApiEndpoint != "" && incoming.CfApiEndpoint != existing.CfApiEndpoint {
		issues = append(issues, resource.Issue{
			Code:    IssueCfIdentityImmutable,
			Path:    "cfApiEndpoint",
			Message: fmt.Sprintf("cfApiEndpoint %q is immutable after creation; delete and recreate the tenant to change CF target", existing.CfApiEndpoint),
		})
	}
	if incoming.CfOrg != "" && incoming.CfOrg != existing.CfOrg {
		issues = append(issues, resource.Issue{
			Code:    IssueCfIdentityImmutable,
			Path:    "cfOrg",
			Message: fmt.Sprintf("cfOrg %q is immutable after creation; delete and recreate the tenant to change CF target", existing.CfOrg),
		})
	}
	if incoming.CfSpace != "" && incoming.CfSpace != existing.CfSpace {
		issues = append(issues, resource.Issue{
			Code:    IssueCfIdentityImmutable,
			Path:    "cfSpace",
			Message: fmt.Sprintf("cfSpace %q is immutable after creation; delete and recreate the tenant to change CF target", existing.CfSpace),
		})
	}
	return issues
}
