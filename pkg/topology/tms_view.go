package topology

import (
	"errors"
	"sort"
	"strings"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
)

var (
	// ErrNotTMSTopology is returned by BuildTmsView when def is not a TMS-mode topology.
	ErrNotTMSTopology = errors.New("TMS view is only available for TMS-mode topologies")
	// ErrInvalidTopology is returned by BuildTmsView when def fails structural validation.
	ErrInvalidTopology = errors.New("topology definition is invalid")
)

// TmsRouteKind classifies each Central TMS route relative to a TMS-mode
// DeliveryTopology (RFC 032 03 §6.1, §6.3, P2 Decision 9).
type TmsRouteKind string

const (
	TmsRouteSupport TmsRouteKind = "SUPPORT" // direct route supporting a declared stage edge (R2)
	TmsRouteW1      TmsRouteKind = "W1"      // route from a remaining member to a node outside the topology
	TmsRouteW2      TmsRouteKind = "W2"      // cross-stage route from a non-direct ancestor stage to a remaining member
	TmsRouteOther   TmsRouteKind = "OTHER"   // intra-stage, sibling, reverse, external, or non-remaining route
)

// TmsViewNode represents one Central TMS node annotated with bound CPI tenants
// and its stage membership (if any) in the topology.
type TmsViewNode struct {
	NodeID     uint     `json:"nodeId"`
	NodeName   string   `json:"nodeName"`
	Tenants    []string `json:"tenants"`
	Stage      string   `json:"stage,omitempty"`
	InTopology bool     `json:"inTopology"`
	Ready      bool     `json:"ready"`
}

// TmsViewRoute is one Central TMS route annotated with its topology classification.
type TmsViewRoute struct {
	SourceNodeID   uint         `json:"sourceNodeId"`
	SourceNodeName string       `json:"sourceNodeName"`
	TargetNodeID   uint         `json:"targetNodeId"`
	TargetNodeName string       `json:"targetNodeName"`
	Kind           TmsRouteKind `json:"kind"`
	FromStage      string       `json:"fromStage,omitempty"`
	ToStage        string       `json:"toStage,omitempty"`
}

// TmsViewMissingRoute reports one R2 reachability gap on a declared stage edge
// where a ready downstream tenant with a valid cTMS node has no direct route
// from any remaining member of the upstream stage.
type TmsViewMissingRoute struct {
	FromStage       string   `json:"fromStage"`
	ToStage         string   `json:"toStage"`
	TargetTenant    string   `json:"targetTenant"`
	TargetNodeID    uint     `json:"targetNodeId"`
	TargetNodeName  string   `json:"targetNodeName"`
	UpstreamTenants []string `json:"upstreamTenants"`
	UpstreamNodeIDs []uint   `json:"upstreamNodeIds"`
	Detail          string   `json:"detail"`
}

// TmsView is the read-only cTMS node/route view for a TMS-mode topology
// (RFC 032 03 §6.3, P2 Decision 9).
type TmsView struct {
	Available         bool                  `json:"available"`
	UnavailableReason string                `json:"unavailableReason,omitempty"`
	UnavailableDetail string                `json:"unavailableDetail,omitempty"`
	Nodes             []TmsViewNode         `json:"nodes"`
	Routes            []TmsViewRoute        `json:"routes"`
	MissingRoutes     []TmsViewMissingRoute `json:"missingRoutes"`
	Warnings          []Issue               `json:"warnings"`
}

// BuildTmsView classifies Central TMS nodes and routes against def using the
// exact same candidate, readiness, R1/R2, and W1–W3 logic as Resolve.
//
// Invalid caller inputs (non-TMS mode or structurally invalid definition)
// return an error; runtime cTMS unavailability returns (TmsView{Available: false, ...}, nil).
func BuildTmsView(def Definition, env Env) (TmsView, error) {
	if def.TransportMode != db.TransportModeTMS {
		return TmsView{}, ErrNotTMSTopology
	}
	if len(Validate(def)) > 0 {
		return TmsView{}, ErrInvalidTopology
	}
	if env.Tms == nil {
		return TmsView{
			Available:         false,
			UnavailableReason: env.TmsUnavailable,
			UnavailableDetail: env.TmsUnavailableDetail,
			Nodes:             []TmsViewNode{},
			Routes:            []TmsViewRoute{},
			MissingRoutes:     []TmsViewMissingRoute{},
			Warnings:          []Issue{},
		}, nil
	}

	p := newResolver(def, env, Origin{})
	p.resolveCandidates()
	p.filterReadyAndReachable()
	p.routeWarnings()

	// Map every cTMS node to all CPI tenants bound to it (inside or outside topology).
	tenantsByNode := make(map[uint][]string)
	for _, t := range sortedTenants(env) {
		if t.TmsNodeID != 0 {
			tenantsByNode[t.TmsNodeID] = append(tenantsByNode[t.TmsNodeID], t.Name)
		}
	}

	idx := p.buildNodeIndex()
	stageName := func(i int) string {
		if i < 0 {
			return ""
		}
		return def.Stages[i].Name
	}

	// 1. Nodes (sorted by NodeID).
	nodeIDs := make([]uint, 0, len(env.Tms.Nodes))
	for id := range env.Tms.Nodes {
		nodeIDs = append(nodeIDs, id)
	}
	sort.Slice(nodeIDs, func(i, j int) bool { return nodeIDs[i] < nodeIDs[j] })

	nodes := make([]TmsViewNode, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		ts := tenantsByNode[id]
		if ts == nil {
			ts = []string{}
		}
		vn := TmsViewNode{
			NodeID:   id,
			NodeName: env.Tms.Nodes[id],
			Tenants:  ts,
		}
		for _, i := range p.ord {
			if idx.remaining[i][id] {
				vn.Ready = true
			}
		}
		if stages := idx.stages[id]; len(stages) > 0 {
			vn.InTopology = true
			names := make([]string, 0, len(stages))
			for _, i := range stages {
				names = append(names, def.Stages[i].Name)
			}
			vn.Stage = strings.Join(names, ", ")
		}
		nodes = append(nodes, vn)
	}

	// 2. Routes (classified using the resolver's shared per-rule predicates in
	// display precedence SUPPORT > W1 > W2 > OTHER, sorted by sourceNodeId, targetNodeId).
	routes := make([]TmsViewRoute, 0, len(env.Tms.Routes))
	for _, r := range env.Tms.Routes {
		kind, from, to := classifyRouteForView(p, idx, r)
		routes = append(routes, TmsViewRoute{
			SourceNodeID:   r.Source,
			SourceNodeName: nodeName(env.Tms, r.Source),
			TargetNodeID:   r.Target,
			TargetNodeName: nodeName(env.Tms, r.Target),
			Kind:           kind,
			FromStage:      stageName(from),
			ToStage:        stageName(to),
		})
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].SourceNodeID != routes[j].SourceNodeID {
			return routes[i].SourceNodeID < routes[j].SourceNodeID
		}
		return routes[i].TargetNodeID < routes[j].TargetNodeID
	})

	// 3. Missing R2 routes derived directly from checkMember's UNREACHABLE exclusions.
	missing := make([]TmsViewMissingRoute, 0)
	for _, ex := range p.out.Resolved.Report.Excluded {
		if ex.Cause != CauseUnreachable {
			continue
		}
		stIdx := p.stageByName[ex.Stage]
		st := def.Stages[stIdx]
		if st.Upstream == "" {
			continue // source stage has no upstream edge (R1 only)
		}
		t := env.Tenants[ex.TenantID]
		if t.TmsNodeID == 0 {
			continue // R1: no node bound
		}
		if _, ok := env.Tms.Nodes[t.TmsNodeID]; !ok {
			continue // R1: node missing from cTMS
		}
		upIdx := p.stageByName[st.Upstream]
		upTenants := make([]string, 0, len(p.remaining[upIdx]))
		upNodeIDs := make([]uint, 0, len(p.remaining[upIdx]))
		for _, uid := range p.remaining[upIdx] {
			ut := env.Tenants[uid]
			upTenants = append(upTenants, ut.Name)
			upNodeIDs = append(upNodeIDs, ut.TmsNodeID)
		}
		missing = append(missing, TmsViewMissingRoute{
			FromStage:       st.Upstream,
			ToStage:         st.Name,
			TargetTenant:    t.Name,
			TargetNodeID:    t.TmsNodeID,
			TargetNodeName:  nodeName(env.Tms, t.TmsNodeID),
			UpstreamTenants: upTenants,
			UpstreamNodeIDs: upNodeIDs,
			Detail:          ex.Detail,
		})
	}

	// Keep only cTMS route warnings (W1–W3); omit unrelated resolution warnings
	// such as SELECTOR_NO_MATCH.
	warnings := make([]Issue, 0)
	for _, w := range p.out.Resolved.Report.Warnings {
		if w.Code == WarnW1 || w.Code == WarnW2 || w.Code == WarnW3 {
			warnings = append(warnings, w)
		}
	}

	return TmsView{
		Available:     true,
		Nodes:         nodes,
		Routes:        routes,
		MissingRoutes: missing,
		Warnings:      warnings,
	}, nil
}

// classifyRouteForView picks one display category per cTMS route by composing
// the resolver's independent rule predicates in visual precedence:
// SUPPORT > W1 > W2 > OTHER.
func classifyRouteForView(p *resolver, idx *nodeIndex, r Route) (kind TmsRouteKind, from, to int) {
	from, to = -1, -1
	if s := idx.stages[r.Source]; len(s) > 0 {
		from = s[0]
	}
	if s := idx.stages[r.Target]; len(s) > 0 {
		to = s[0]
	}
	for _, d := range p.ord {
		if p.routeSupportsEdge(idx, r, d) {
			return TmsRouteSupport, p.stageByName[p.def.Stages[d].Upstream], d
		}
	}
	for _, s := range p.ord {
		if p.isW1Route(idx, r, s) {
			return TmsRouteW1, s, -1
		}
	}
	for _, d := range p.ord {
		if src, ok := p.w2AncestorStage(idx, r, d); ok {
			return TmsRouteW2, src, d
		}
	}
	return TmsRouteOther, from, to
}
