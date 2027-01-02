package resource

// IssueCode identifies a declarative resource validation error, warning,
// or execution-time rejection.
type IssueCode string

// Issue is the shared structured diagnostic across all declarative resources
// (CpiTenant, DeliveryTopology, DeliveryRule) and stored execution-plan reports.
type Issue struct {
	Code    IssueCode `json:"code"`
	Path    string    `json:"path,omitempty"`
	Stage   string    `json:"stage,omitempty"`
	Tenants []string  `json:"tenants,omitempty"`
	Message string    `json:"message"`
}

// NonNilIssues returns an empty slice when s is nil so JSON marshals as [] rather than null.
func NonNilIssues(s []Issue) []Issue {
	if s == nil {
		return []Issue{}
	}
	return s
}

// WriteOptions carries the shared query parameters for declarative PUT /<res>/:name
// endpoints (RFC 032 P7 Decision 2).
type WriteOptions struct {
	DryRun       bool
	AllowMissing bool
	HasBaseRev   bool
	BaseRevision int
}

// WriteResult is the single unified flat write envelope shared across all
// declarative resources (RFC 032 P7 Decision 2):
// { dryRun, changed, resource, violations, warnings, ... }.
type WriteResult[R any] struct {
	DryRun     bool    `json:"dryRun"`
	Changed    bool    `json:"changed"`
	Resource   *R      `json:"resource,omitempty"`
	Violations []Issue `json:"violations"`
	Warnings   []Issue `json:"warnings"`
}
