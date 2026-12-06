package topology

import (
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"sort"
	"strconv"
)

// ChangeKind is the kind of a semantic difference between two plans.
type ChangeKind string

const (
	ChangeTransportMode ChangeKind = "TRANSPORT_MODE_CHANGED"
	ChangeSourceTenant  ChangeKind = "SOURCE_TENANT_CHANGED"
	ChangeStageAdded    ChangeKind = "STAGE_ADDED"
	ChangeStageRemoved  ChangeKind = "STAGE_REMOVED"
	ChangeUpstream      ChangeKind = "UPSTREAM_CHANGED"
	ChangeEntry         ChangeKind = "ENTRY_CHANGED"
	ChangeExit          ChangeKind = "EXIT_CHANGED"
	ChangeMembersAdded  ChangeKind = "MEMBERS_ADDED"
	ChangeMembersLeft   ChangeKind = "MEMBERS_REMOVED"
)

type PlanChange struct {
	Kind    ChangeKind `json:"kind"`
	Stage   string     `json:"stage,omitempty"`
	From    string     `json:"from,omitempty"`
	To      string     `json:"to,omitempty"`
	Tenants []string   `json:"tenants,omitempty"`
}

// Diff compares two execution plans semantically: transport mode, source
// tenant, stage set, upstream, effective entry/exit and member sets. Revision
// and generation time are ignored. A stage is identified by its name (runtime
// state refers to stages by name, 02 §2.4), so a renamed stage is a removed
// plus an added stage. before may be nil (a topology being created), in which
// case every stage is added. Members are compared by immutable tenant name
// (D31); recreating a tenant with the same name is not a semantic difference.
// This comparison does not change the runtime tenant IDs stored in either plan.
func Diff(before, after *ExecutionPlan) []PlanChange {
	var out []PlanChange
	if after == nil {
		return nil
	}
	if before == nil {
		for _, st := range after.Stages {
			out = append(out, PlanChange{Kind: ChangeStageAdded, Stage: st.Name, Tenants: memberNames(st.Members)})
		}
		return out
	}
	if before.TransportMode != after.TransportMode {
		out = append(out, PlanChange{Kind: ChangeTransportMode, From: string(before.TransportMode), To: string(after.TransportMode)})
	}
	out = append(out, sourceChanges(before, after)...)

	stagesBefore := stagesByName(before)
	stagesAfter := stagesByName(after)
	for _, prev := range before.Stages {
		if _, ok := stagesAfter[prev.Name]; !ok {
			out = append(out, PlanChange{Kind: ChangeStageRemoved, Stage: prev.Name, Tenants: memberNames(prev.Members)})
		}
	}
	for _, cur := range after.Stages {
		prev, ok := stagesBefore[cur.Name]
		if !ok {
			out = append(out, PlanChange{Kind: ChangeStageAdded, Stage: cur.Name, Tenants: memberNames(cur.Members)})
			continue
		}
		if prev.Upstream != cur.Upstream {
			out = append(out, PlanChange{Kind: ChangeUpstream, Stage: cur.Name, From: prev.Upstream, To: cur.Upstream})
		}
		if from, to := entryString(prev.Entry), entryString(cur.Entry); from != to {
			out = append(out, PlanChange{Kind: ChangeEntry, Stage: cur.Name, From: from, To: to})
		}
		if from, to := exitString(prev.Exit), exitString(cur.Exit); from != to {
			out = append(out, PlanChange{Kind: ChangeExit, Stage: cur.Name, From: from, To: to})
		}
		if prev.Role == RoleSource && cur.Role == RoleSource {
			continue // members compared by sourceChanges
		}
		added, removed := memberDelta(prev.Members, cur.Members)
		if len(added) > 0 {
			out = append(out, PlanChange{Kind: ChangeMembersAdded, Stage: cur.Name, Tenants: added})
		}
		if len(removed) > 0 {
			out = append(out, PlanChange{Kind: ChangeMembersLeft, Stage: cur.Name, Tenants: removed})
		}
	}
	return out
}

// sourceChanges compares the source stages' members by role, not by stage
// name, so renaming the source stage cannot hide a source tenant name change.
// A source stage holds at most one member: a
// swap is a source tenant change; a member that only appears or disappears
// (the source tenant became ready / unavailable) is reported as such.
func sourceChanges(before, after *ExecutionPlan) []PlanChange {
	srcBefore, okBefore := sourceOf(before)
	srcAfter, okAfter := sourceOf(after)
	if !okBefore || !okAfter {
		return nil
	}
	added, removed := memberDelta(srcBefore.Members, srcAfter.Members)
	switch {
	case len(added) > 0 && len(removed) > 0:
		return []PlanChange{{Kind: ChangeSourceTenant, Stage: srcAfter.Name, From: removed[0], To: added[0]}}
	case len(added) > 0:
		return []PlanChange{{Kind: ChangeMembersAdded, Stage: srcAfter.Name, Tenants: added}}
	case len(removed) > 0:
		return []PlanChange{{Kind: ChangeMembersLeft, Stage: srcAfter.Name, Tenants: removed}}
	}
	return nil
}

func sourceOf(p *ExecutionPlan) (PlanStage, bool) {
	for _, s := range p.Stages {
		if s.Role == RoleSource {
			return s, true
		}
	}
	return PlanStage{}, false
}

func stagesByName(p *ExecutionPlan) map[string]PlanStage {
	m := make(map[string]PlanStage, len(p.Stages))
	for _, s := range p.Stages {
		m[s.Name] = s
	}
	return m
}

func memberNames(members []PlanMember) []string {
	out := make([]string, 0, len(members))
	for _, m := range members {
		out = append(out, m.Tenant)
	}
	sort.Strings(out)
	return out
}

func memberDelta(before, after []PlanMember) (added, removed []string) {
	byName := func(members []PlanMember) map[string]bool {
		names := make(map[string]bool, len(members))
		for _, m := range members {
			names[m.Tenant] = true
		}
		return names
	}
	namesBefore, namesAfter := byName(before), byName(after)
	for name := range namesAfter {
		if !namesBefore[name] {
			added = append(added, name)
		}
	}
	for name := range namesBefore {
		if !namesAfter[name] {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func entryString(entry *db.StageEntry) string {
	if entry == nil {
		return ""
	}
	if entry.RequireApproval {
		return "requireApproval=true"
	}
	return "requireApproval=false"
}

func exitString(exit *db.StageExit) string {
	if exit == nil {
		return ""
	}
	if exit.Threshold == db.ThresholdAtLeastN {
		return string(exit.Threshold) + "(" + strconv.Itoa(exit.N) + ")"
	}
	return string(exit.Threshold)
}
