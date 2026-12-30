package topology

import (
	"fmt"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"strings"
)

// Validate checks the structural invariants of a definition (02 §2.2 I1–I3 and
// the remaining structural rules). It needs no environment; any error means the
// definition has no well-defined meaning and blocks both plan and apply. I4
// depends on resolved membership and is checked by Plan; whether referenced
// tenants exist is checked by UnknownTenants.
func Validate(def Definition) []Issue {
	var errs []Issue
	add := func(code IssueCode, path, stage, msg string) {
		errs = append(errs, Issue{Code: code, Path: path, Stage: stage, Message: msg})
	}

	if strings.TrimSpace(def.Name) == "" {
		add(ErrNameRequired, "name", "", "name is required")
	} else if err := resource.ValidateName(def.Name); err != nil {
		add(ErrNameInvalid, "name", "", err.Error())
	}
	if len(def.Labels) > 0 {
		if err := resource.ValidateLabels(def.Labels); err != nil {
			add(ErrLabelsInvalid, "labels", "", err.Error())
		}
	}
	if def.TransportMode != db.TransportModeTMS && def.TransportMode != db.TransportModeDirect {
		add(ErrTransportMode, "transportMode", "", fmt.Sprintf("transportMode must be %s or %s", db.TransportModeTMS, db.TransportModeDirect))
	}
	if len(def.Stages) == 0 {
		add(ErrNoStages, "stages", "", "at least one stage is required")
		return errs
	}

	byName := make(map[string]int, len(def.Stages))
	var sources []int
	for i, s := range def.Stages {
		p := fmt.Sprintf("stages[%d]", i)
		if strings.TrimSpace(s.Name) == "" {
			add(ErrStageNameRequired, p+".name", "", "stage name is required")
		} else if _, dup := byName[s.Name]; dup {
			add(ErrStageNameDuplicate, p+".name", s.Name, fmt.Sprintf("stage name %q is used more than once", s.Name))
		} else {
			byName[s.Name] = i
		}
		if s.Upstream == "" {
			sources = append(sources, i)
		}
	}

	if len(sources) != 1 {
		add(ErrSourceCount, "stages", "", fmt.Sprintf("exactly one source stage (without upstream) is required, found %d", len(sources)))
	}

	for i, s := range def.Stages {
		p := fmt.Sprintf("stages[%d]", i)
		m := s.Members

		if s.Upstream == "" {
			if len(dedupe(m.Tenants)) != 1 || m.Selector != nil || m.Exclude != nil {
				add(ErrSourceMembers, p+".members", s.Name, "the source stage must list exactly one tenant in tenants and must not use selector or exclude")
			}
			if s.Entry != nil || s.Exit != nil {
				add(ErrSourceGate, p, s.Name, "the source stage must not define entry or exit")
			}
		} else {
			if s.Upstream == s.Name {
				add(ErrUpstreamCycle, p+".upstream", s.Name, "a stage cannot be its own upstream")
			} else if _, ok := byName[s.Upstream]; !ok {
				add(ErrUpstreamNotFound, p+".upstream", s.Name, fmt.Sprintf("upstream stage %q does not exist", s.Upstream))
			}
		}

		if len(m.Tenants) == 0 && m.Selector == nil {
			add(ErrMembersEmpty, p+".members", s.Name, "members must contain tenants or selector")
		}
		if m.Selector != nil {
			if len(m.Selector) == 0 {
				add(ErrSelectorEmpty, p+".members.selector", s.Name, "selector must not be empty (an empty selector would match every tenant)")
			} else if err := resource.ValidateLabels(m.Selector); err != nil {
				add(ErrSelectorInvalid, p+".members.selector", s.Name, err.Error())
			}
		}
		excluded := make(map[string]bool, len(m.Exclude))
		for _, n := range m.Exclude {
			excluded[n] = true
		}
		for _, n := range dedupe(m.Tenants) {
			if excluded[n] {
				errs = append(errs, Issue{Code: ErrTenantInExclude, Path: p + ".members", Stage: s.Name, Tenants: []string{n},
					Message: fmt.Sprintf("tenant %q appears in both tenants and exclude", n)})
			}
		}

		if s.Exit != nil {
			switch s.Exit.Threshold {
			case "", db.ThresholdAll, db.ThresholdAny: // "" defaults to ALL
				if s.Exit.N != 0 {
					add(ErrNInvalid, p+".exit.n", s.Name, "n is only allowed with threshold AT_LEAST_N")
				}
			case db.ThresholdAtLeastN:
				if s.Exit.N < 1 {
					add(ErrNInvalid, p+".exit.n", s.Name, "n must be an integer >= 1 when threshold is AT_LEAST_N")
				}
			default:
				add(ErrThresholdInvalid, p+".exit.threshold", s.Name, fmt.Sprintf("threshold must be %s, %s or %s", db.ThresholdAll, db.ThresholdAtLeastN, db.ThresholdAny))
			}
		}
	}

	// I1 / I3: following upstream from any stage must reach the source without a cycle.
	for i, s := range def.Stages {
		seen := map[string]bool{s.Name: true}
		cur := s
		for cur.Upstream != "" && cur.Upstream != cur.Name {
			j, ok := byName[cur.Upstream]
			if !ok {
				break // reported as UPSTREAM_NOT_FOUND
			}
			if seen[cur.Upstream] {
				add(ErrUpstreamCycle, fmt.Sprintf("stages[%d].upstream", i), s.Name, fmt.Sprintf("the upstream chain of stage %q contains a cycle and is not reachable from the source stage", s.Name))
				break
			}
			seen[cur.Upstream] = true
			cur = def.Stages[j]
		}
	}
	return errs
}

func dedupe(names []string) []string {
	if len(names) == 0 {
		return names
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// UnknownTenants reports tenant names in tenants / exclude that do not exist.
// It applies to a submitted definition (02 §2.2: unknown names are structural
// errors); a stored revision whose tenant was deleted later is planned with
// NOT_FOUND instead (03 §8.1).
func UnknownTenants(def Definition, exists func(name string) bool) []Issue {
	var errs []Issue
	check := func(names []string, path, stage string) {
		seen := make(map[string]bool, len(names))
		for i, n := range names {
			if seen[n] {
				continue
			}
			seen[n] = true
			if !exists(n) {
				errs = append(errs, Issue{Code: ErrTenantNotFound, Path: fmt.Sprintf("%s[%d]", path, i), Stage: stage, Tenants: []string{n},
					Message: fmt.Sprintf("tenant %q does not exist", n)})
			}
		}
	}
	for i, s := range def.Stages {
		check(s.Members.Tenants, fmt.Sprintf("stages[%d].members.tenants", i), s.Name)
		check(s.Members.Exclude, fmt.Sprintf("stages[%d].members.exclude", i), s.Name)
	}
	return errs
}
