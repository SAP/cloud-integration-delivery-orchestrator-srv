package topology

import (
	"sort"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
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
func BuildTmsView(def Definition, env Env) TmsView {
	empty := TmsView{
		Nodes:         []TmsViewNode{},
		Routes:        []TmsViewRoute{},
		MissingRoutes: []TmsViewMissingRoute{},
		Warnings:      []Issue{},
	}
	if def.TransportMode != db.TransportModeTMS || len(Validate(def)) > 0 {
		return empty
	}
	if env.Tms == nil {
		empty.UnavailableReason = env.TmsUnavailable
		empty.UnavailableDetail = env.TmsUnavailableDetail
		return empty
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

	// Nodes belonging to matched candidates (identical to routeWarnings).
	nodeStage := make(map[uint]int)
	for _, i := range p.ord {
		for _, id := range p.candidates[i] {
			if n := env.Tenants[id].TmsNodeID; n != 0 {
				nodeStage[n] = i
			}
		}
	}

	// Nodes belonging to remaining (ready + reachable) members per stage.
	remainingStageNodes := make(map[int]map[uint]bool, len(p.ord))
	readyNode := make(map[uint]bool)
	for _, i := range p.ord {
		set := make(map[uint]bool, len(p.remaining[i]))
		for _, id := range p.remaining[i] {
			if n := env.Tenants[id].TmsNodeID; n != 0 {
				set[n] = true
				readyNode[n] = true
			}
		}
		remainingStageNodes[i] = set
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
			Ready:    readyNode[id],
		}
		if stIdx, ok := nodeStage[id]; ok {
			vn.InTopology = true
			vn.Stage = def.Stages[stIdx].Name
		}
		nodes = append(nodes, vn)
	}

	// 2. Routes (classified and sorted by sourceNodeId, targetNodeId).
	routes := make([]TmsViewRoute, 0, len(env.Tms.Routes))
	for _, r := range env.Tms.Routes {
		srcStage, srcInside := nodeStage[r.Source]
		dstStage, dstInside := nodeStage[r.Target]

		vr := TmsViewRoute{
			SourceNodeID:   r.Source,
			SourceNodeName: nodeName(env.Tms, r.Source),
			TargetNodeID:   r.Target,
			TargetNodeName: nodeName(env.Tms, r.Target),
			Kind:           TmsRouteOther,
		}
		if srcInside {
			vr.FromStage = def.Stages[srcStage].Name
		}
		if dstInside {
			vr.ToStage = def.Stages[dstStage].Name
		}

		switch {
		case srcInside && dstInside &&
			def.Stages[dstStage].Upstream == def.Stages[srcStage].Name &&
			remainingStageNodes[srcStage][r.Source] &&
			remainingStageNodes[dstStage][r.Target]:
			vr.Kind = TmsRouteSupport
		case srcInside && !dstInside && remainingStageNodes[srcStage][r.Source]:
			vr.Kind = TmsRouteW1
		case srcInside && dstInside &&
			def.Stages[dstStage].Upstream != "" &&
			srcStage != p.stageByName[def.Stages[dstStage].Upstream] &&
			p.isAncestor(srcStage, dstStage) &&
			remainingStageNodes[dstStage][r.Target]:
			vr.Kind = TmsRouteW2
		}
		routes = append(routes, vr)
	}
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].SourceNodeID != routes[j].SourceNodeID {
			return routes[i].SourceNodeID < routes[j].SourceNodeID
		}
		return routes[i].TargetNodeID < routes[j].TargetNodeID
	})

	// 3. Missing R2 routes derived directly from evaluateEnv's UNREACHABLE exclusions.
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

	warnings := p.out.Resolved.Report.Warnings
	if warnings == nil {
		warnings = []Issue{}
	}

	return TmsView{
		Available:     true,
		Nodes:         nodes,
		Routes:        routes,
		MissingRoutes: missing,
		Warnings:      warnings,
	}
}
