package service

// tenant_labels.go — tenant labels: usage for autocomplete, label plan / apply
// against all topologies, and a tenant's current topology membership
// (RFC 032 P1 Decision 8, 03 §8.3 / §8.5).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

var (
	ErrLabelsInvalid         = errors.New("invalid labels")
	ErrLabelsI4Violation     = errors.New("label change would put the tenant into more than one stage of a topology")
	ErrLabelsConfirmRequired = errors.New("label change moves the tenant across stages and requires confirm=true")
	ErrLabelsChanged         = errors.New("the tenant's labels were changed concurrently; preview again")
)

// LabelChangeKind is how a label change moves the tenant within one topology.
type LabelChangeKind string

const (
	LabelChangeJoin  LabelChangeKind = "JOIN"
	LabelChangeLeave LabelChangeKind = "LEAVE"
	LabelChangeMove  LabelChangeKind = "MOVE"
)

// Label plan warning codes.
const (
	LabelWarnNewValue            topology.IssueCode = "NEW_VALUE"
	LabelWarnNotReady            topology.IssueCode = "NOT_READY"
	LabelWarnUnreachable         topology.IssueCode = "UNREACHABLE"
	LabelWarnReachabilityUnknown topology.IssueCode = "REACHABILITY_UNKNOWN"
	LabelWarnLeavesAll           topology.IssueCode = "LEAVES_ALL_TOPOLOGIES"
)

type LabelValueCount struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

type LabelUsage struct {
	Key    string            `json:"key"`
	Values []LabelValueCount `json:"values"`
}

type LabelMembershipChange struct {
	Kind       LabelChangeKind `json:"kind"`
	TopologyID uint            `json:"topologyId"`
	Topology   string          `json:"topology"`
	FromStage  string          `json:"fromStage,omitempty"`
	ToStage    string          `json:"toStage,omitempty"`
}

// LabelExecutionChange is a member-set change caused by this label edit,
// including changes to other tenants. Excluded contains only matching removal
// reasons from the new plan, not the topology's full exclusion report.
type LabelExecutionChange struct {
	TopologyID uint   `json:"topologyId"`
	Topology   string `json:"topology"`
	topology.TopologyChange
	Excluded []topology.Exclusion `json:"excluded,omitempty"`
}

type LabelPlanResult struct {
	Labels           map[string]string       `json:"labels"`
	Changes          []LabelMembershipChange `json:"changes"`
	ExecutionChanges []LabelExecutionChange  `json:"executionChanges"`
	Violations       []topology.Issue        `json:"violations"`
	Warnings         []topology.Issue        `json:"warnings"`
	RequiresConfirm  bool                    `json:"requiresConfirm"`
}

type TenantTopologyMembership struct {
	TopologyID    uint             `json:"topologyId"`
	Topology      string           `json:"topology"`
	TransportMode db.TransportMode `json:"transportMode"`
	Stage         string           `json:"stage"`
	// Status is MEMBER when the tenant would be delivered to, otherwise the
	// exclusion cause (NOT_READY / UNREACHABLE).
	Status MembershipStatus `json:"status"`
	Detail string           `json:"detail,omitempty"`
}

// MembershipStatus is MembershipMember or a topology.Cause.
type MembershipStatus string

const MembershipMember MembershipStatus = "MEMBER"

// LabelUsage lists every label key in use with its values and usage counts.
func (s *Service) LabelUsage(ctx context.Context) ([]LabelUsage, error) {
	var tenants []db.CpiTenant
	if err := s.DB.WithContext(ctx).Select("id", "labels").Find(&tenants).Error; err != nil {
		return nil, err
	}
	counts := map[string]map[string]int{}
	for _, t := range tenants {
		for k, v := range t.Labels {
			if counts[k] == nil {
				counts[k] = map[string]int{}
			}
			counts[k][v]++
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]LabelUsage, 0, len(keys))
	for _, k := range keys {
		u := LabelUsage{Key: k}
		for v, n := range counts[k] {
			u.Values = append(u.Values, LabelValueCount{Value: v, Count: n})
		}
		sort.Slice(u.Values, func(i, j int) bool { return u.Values[i].Value < u.Values[j].Value })
		out = append(out, u)
	}
	return out, nil
}

// PlanTenantLabels computes the effect of replacing a tenant's labels on every
// topology (P1 Decision 8): membership changes, I4 violations and warnings.
func (s *Service) PlanTenantLabels(ctx context.Context, tenantID uint, labels map[string]string) (LabelPlanResult, error) {
	res, _, err := s.planTenantLabels(ctx, tenantID, labels)
	return res, err
}

// planTenantLabels is PlanTenantLabels that also returns the tenant's labels
// the plan was computed from, so apply can check they are still current.
func (s *Service) planTenantLabels(ctx context.Context, tenantID uint, labels map[string]string) (LabelPlanResult, map[string]string, error) {
	if labels == nil {
		labels = map[string]string{}
	}
	if err := resource.ValidateLabels(labels); err != nil {
		return LabelPlanResult{}, nil, fmt.Errorf("%w: %s", ErrLabelsInvalid, err.Error())
	}
	if err := s.ensureTenantExists(ctx, tenantID); err != nil {
		return LabelPlanResult{}, nil, err
	}
	tops, envBefore, err := s.topologiesWithEnv(ctx)
	if err != nil {
		return LabelPlanResult{}, nil, err
	}
	envAfter, ok := withLabels(envBefore, tenantID, labels)
	if !ok {
		return LabelPlanResult{}, nil, ErrTenantNotFound
	}
	tenantName := envBefore.Tenants[tenantID].Name

	res := LabelPlanResult{Labels: labels, Changes: []LabelMembershipChange{}, ExecutionChanges: []LabelExecutionChange{}, Violations: []topology.Issue{}, Warnings: []topology.Issue{}}
	wasMember, isMember := false, false
	for _, t := range tops {
		e := labelEffectOn(t, envBefore, envAfter, tenantID, tenantName)
		wasMember = wasMember || len(e.stagesBefore) > 0
		isMember = isMember || len(e.stagesAfter) > 0
		res.Violations = append(res.Violations, e.violations...)
		if e.change != nil {
			res.Changes = append(res.Changes, *e.change)
			res.RequiresConfirm = res.RequiresConfirm || e.change.Kind == LabelChangeMove
		}
		res.Warnings = append(res.Warnings, e.warnings...)
		res.ExecutionChanges = append(res.ExecutionChanges, e.executionChanges...)
	}

	res.Warnings = append(res.Warnings, newValueWarnings(envBefore, tenantID, labels)...)
	if wasMember && !isMember {
		res.Warnings = append(res.Warnings, topology.Issue{Code: LabelWarnLeavesAll, Tenants: []string{tenantName},
			Message: "the tenant will leave all topologies"})
	}
	return res, envBefore.Tenants[tenantID].Labels, nil
}

// labelEffect is the label-specific projection of the before / after plans for
// one topology. planTenantLabels aggregates these projections across topologies;
// the complete plans are not returned to the client.
type labelEffect struct {
	// The edited tenant's membership after spec exclude, before readiness and
	// reachability filtering. Used to classify change and, by the caller, to
	// detect leaving all topologies. Normally each has at most one stage; more
	// than one means I4 is violated, including the known R3 concurrency window.
	stagesBefore, stagesAfter []string
	// Violations in the new plan naming the edited tenant (I4). Block apply;
	// other tenants' existing violations are outside this label edit's scope.
	violations []topology.Issue
	// JOIN / LEAVE / MOVE summary for the edited tenant, or nil when no summary
	// is produced (unchanged membership or an I4-invalid new membership).
	change *LabelMembershipChange
	// Newly introduced DR-creation rejections and the edited tenant's readiness
	// / reachability hints when entering a stage. These do not block apply;
	// global NEW_VALUE / LEAVES_ALL_TOPOLOGIES hints are added by the caller.
	warnings []topology.Issue
	// Member deltas after readiness / reachability filtering, including other
	// tenants. Removal reasons are limited to the matching new-plan exclusions.
	// Independent of change and never adds a confirmation or apply restriction.
	executionChanges []LabelExecutionChange
}

// labelEffectOn plans topology t with the old and the new labels and compares
// where the tenant lands. Membership is taken before readiness filtering, so a
// not-ready tenant still joins / leaves stages; entering a stage while not
// ready or not reachable is reported as a warning.
func labelEffectOn(t CurrentTopology, envBefore, envAfter topology.Env, tenantID uint, tenantName string) labelEffect {
	origin := originOf(t.Topology.ID, t.Topology.CurrentRevision, t.Revision.Definition)
	resBefore := topology.Resolve(t.Revision.Definition, envBefore, origin)
	resAfter := topology.Resolve(t.Revision.Definition, envAfter, origin)
	e := labelEffect{
		stagesBefore:     resBefore.Membership[tenantID],
		stagesAfter:      resAfter.Membership[tenantID],
		executionChanges: labelExecutionChanges(t, resBefore.Resolved, resAfter.Resolved),
	}
	// Every violation naming the edited tenant blocks its label change; callers
	// must not assume a single code (on a stored revision it is I4 today).
	// Violations naming other tenants predate the change: a label change
	// cannot move other tenants.
	for _, v := range resAfter.Violations {
		if slices.Contains(v.Tenants, tenantName) {
			v.Message = fmt.Sprintf("topology %q: %s", t.Topology.Name, v.Message)
			e.violations = append(e.violations, v)
		}
	}
	// DR-creation rejections do not block label apply, so the ones this change
	// introduces are warnings; those that existed before belong to the topology.
	for _, r := range newRejections(resBefore.Rejections, resAfter.Rejections) {
		r.Message = fmt.Sprintf("topology %q: DR creation would be rejected: %s", t.Topology.Name, r.Message)
		e.warnings = append(e.warnings, r)
	}

	e.change = labelMembershipChange(t, e.stagesBefore, e.stagesAfter)
	e.warnings = append(e.warnings, labelEntryWarnings(resAfter, tenantID, tenantName, e.change)...)
	return e
}

// labelMembershipChange classifies the edited tenant's pre-readiness membership.
// An I4-invalid new membership has no JOIN / LEAVE / MOVE summary; its violation
// is collected independently by labelEffectOn.
func labelMembershipChange(t CurrentTopology, before, after []string) *LabelMembershipChange {
	c := LabelMembershipChange{TopologyID: t.Topology.ID, Topology: t.Topology.Name}
	switch {
	case len(before) == 0 && len(after) == 1:
		c.Kind, c.ToStage = LabelChangeJoin, after[0]
	case len(before) >= 1 && len(after) == 0:
		c.Kind, c.FromStage = LabelChangeLeave, before[0]
	case len(before) >= 1 && len(after) == 1 && before[0] != after[0]:
		c.Kind, c.FromStage, c.ToStage = LabelChangeMove, before[0], after[0]
	default:
		return nil
	}
	return &c
}

// labelEntryWarnings adds readiness / reachability hints only for the edited
// tenant entering a stage. It cannot suppress topology-wide member deltas or
// newly introduced rejections, which labelEffectOn collects separately.
func labelEntryWarnings(res topology.Resolution, tenantID uint, tenantName string, change *LabelMembershipChange) []topology.Issue {
	if change == nil || change.ToStage == "" || res.Resolved == nil {
		return nil
	}
	var warnings []topology.Issue
	if reason, unknown := reachabilityUnknown(res); unknown {
		warnings = append(warnings, topology.Issue{Code: LabelWarnReachabilityUnknown, Stage: change.ToStage, Tenants: []string{tenantName},
			Message: fmt.Sprintf("enters stage %q of topology %q but its reachability cannot be verified: %s", change.ToStage, change.Topology, reason)})
	}
	for _, x := range res.Resolved.Report.Excluded {
		if x.TenantID != tenantID {
			continue
		}
		switch x.Cause {
		case topology.CauseUnreachable:
			warnings = append(warnings, topology.Issue{Code: LabelWarnUnreachable, Stage: x.Stage, Tenants: []string{tenantName},
				Message: fmt.Sprintf("enters stage %q of topology %q but is not reachable: %s", x.Stage, change.Topology, x.Detail)})
		case topology.CauseNotReady:
			warnings = append(warnings, topology.Issue{Code: LabelWarnNotReady, Stage: x.Stage, Tenants: []string{tenantName},
				Message: fmt.Sprintf("enters stage %q of topology %q but is not ready: %s", x.Stage, change.Topology, x.Detail)})
		}
	}
	return warnings
}

// labelExecutionChanges projects only member deltas from the shared resolver.
// It is independent of the edited tenant's JOIN / LEAVE / MOVE classification:
// leaving an upstream stage can exclude downstream tenants without emptying it.
func labelExecutionChanges(t CurrentTopology, before, after *topology.ResolvedTopology) []LabelExecutionChange {
	var out []LabelExecutionChange
	for _, change := range topology.Diff(before, after) {
		if change.Kind != topology.ChangeMembersAdded && change.Kind != topology.ChangeMembersLeft {
			continue
		}
		e := LabelExecutionChange{TopologyID: t.Topology.ID, Topology: t.Topology.Name, TopologyChange: change}
		if change.Kind == topology.ChangeMembersLeft {
			for _, x := range after.Report.Excluded {
				if x.Stage == change.Stage && slices.Contains(change.Tenants, x.Tenant) {
					e.Excluded = append(e.Excluded, x)
				}
			}
		}
		out = append(out, e)
	}
	return out
}

// reachabilityUnknown reports whether resolution could not check R1/R2 because
// the cTMS graph was unreadable (R3), with the reason. A tenant entering a stage
// then shows no UNREACHABLE exclusion, which must not read as "reachable"; and
// R3 holds before and after a label change, so newRejections never reports it.
func reachabilityUnknown(res topology.Resolution) (string, bool) {
	for _, r := range res.Rejections {
		if r.Code == topology.RejectTmsUnreadable {
			return r.Message, true
		}
	}
	return "", false
}

// newRejections returns the rejections in after that before does not have,
// matched by code and stage.
func newRejections(before, after []topology.Issue) []topology.Issue {
	seen := make(map[[2]string]bool, len(before))
	for _, r := range before {
		seen[[2]string{string(r.Code), r.Stage}] = true
	}
	var out []topology.Issue
	for _, r := range after {
		if !seen[[2]string{string(r.Code), r.Stage}] {
			out = append(out, r)
		}
	}
	return out
}

// newValueWarnings flags only added / changed key-value pairs that no other
// tenant uses (03 §8.5); unchanged unique values are not new input for this edit.
func newValueWarnings(env topology.Env, tenantID uint, labels map[string]string) []topology.Issue {
	var out []topology.Issue
	for _, k := range sortedLabelKeys(labels) {
		if old, exists := env.Tenants[tenantID].Labels[k]; exists && old == labels[k] {
			continue
		}
		used := false
		for id, t := range env.Tenants {
			if v, ok := t.Labels[k]; ok && id != tenantID && v == labels[k] {
				used = true
				break
			}
		}
		if !used {
			out = append(out, topology.Issue{Code: LabelWarnNewValue, Path: k,
				Message: fmt.Sprintf("%s=%s is not used by any other tenant", k, labels[k])})
		}
	}
	return out
}

// withLabels returns a copy of env in which tenantID carries labels.
// It returns false if tenantID is absent from env.Tenants so callers never
// plan against a fabricated zero-value tenant.
func withLabels(env topology.Env, tenantID uint, labels map[string]string) (topology.Env, bool) {
	t, ok := env.Tenants[tenantID]
	if !ok {
		return topology.Env{}, false
	}
	out := env
	out.Tenants = maps.Clone(env.Tenants)
	t.Labels = labels
	out.Tenants[tenantID] = t
	return out, true
}

// topologiesWithEnv loads every topology's current revision and the
// environment to plan them; the cTMS graph is read only if a TMS topology exists.
func (s *Service) topologiesWithEnv(ctx context.Context) ([]CurrentTopology, topology.Env, error) {
	tops, err := s.currentTopologies(ctx)
	if err != nil {
		return nil, topology.Env{}, err
	}
	needTms := false
	for _, t := range tops {
		needTms = needTms || t.Revision.Definition.TransportMode == db.TransportModeTMS
	}
	env, err := s.TopologyEnv(ctx, needTms)
	return tops, env, err
}

func (s *Service) ensureTenantExists(ctx context.Context, tenantID uint) error {
	var tenant db.CpiTenant
	if err := s.DB.WithContext(ctx).Select("id").First(&tenant, tenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrTenantNotFound
		}
		return err
	}
	return nil
}

// ApplyTenantLabels re-plans and writes the labels. I4 violations are rejected;
// moving across stages requires confirm. The plan reads the cTMS graph, so it
// runs outside the transaction; the transaction only re-checks its input.
func (s *Service) ApplyTenantLabels(ctx context.Context, tenantID uint, labels map[string]string, confirm bool, user string) (LabelPlanResult, error) {
	res, basis, err := s.planTenantLabels(ctx, tenantID, labels)
	if err != nil {
		return res, err
	}
	if len(res.Violations) > 0 {
		return res, ErrLabelsI4Violation
	}
	if res.RequiresConfirm && !confirm {
		return res, ErrLabelsConfirmRequired
	}
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return writeLabelsWithTx(tx, tenantID, basis, res.Labels, user)
	})
	return res, err
}

// writeLabelsWithTx replaces the tenant's labels if, under the row lock, they
// still equal basis, the labels the I4 / confirm decision was made on. A
// concurrent apply that committed first fails this check instead of being
// overwritten by a decision taken on stale labels.
func writeLabelsWithTx(tx *gorm.DB, tenantID uint, basis, labels map[string]string, user string) error {
	var t db.CpiTenant
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "labels").First(&t, tenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrTenantNotFound
		}
		return err
	}
	if !maps.Equal(t.Labels, basis) {
		return ErrLabelsChanged
	}
	return tx.Model(&t).Select("labels", "updated_by").
		Updates(db.CpiTenant{Labels: labels, UpdatedBy: user}).Error
}

// TenantTopologies lists the topologies whose current revision matches the tenant.
func (s *Service) TenantTopologies(ctx context.Context, tenantID uint) ([]TenantTopologyMembership, error) {
	if err := s.ensureTenantExists(ctx, tenantID); err != nil {
		return nil, err
	}
	tops, env, err := s.topologiesWithEnv(ctx)
	if err != nil {
		return nil, err
	}
	out := []TenantTopologyMembership{}
	for _, t := range tops {
		def := t.Revision.Definition
		res := topology.Resolve(def, env, originOf(t.Topology.ID, t.Topology.CurrentRevision, def))
		for _, stage := range res.Membership[tenantID] {
			m := TenantTopologyMembership{TopologyID: t.Topology.ID, Topology: t.Topology.Name, TransportMode: def.TransportMode,
				Stage: stage, Status: MembershipMember}
			if res.Resolved != nil {
				for _, x := range res.Resolved.Report.Excluded {
					if x.TenantID == tenantID && x.Stage == stage {
						m.Status, m.Detail = MembershipStatus(x.Cause), x.Detail
					}
				}
			}
			out = append(out, m)
		}
	}
	return out, nil
}

func sortedLabelKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
