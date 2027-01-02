package topology

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
)

// TenantInfo is the environment snapshot of one existing tenant.
type TenantInfo struct {
	ID                uint
	Name              string
	Labels            map[string]string
	LifecycleState    string
	Onboarded         bool
	TmsExtensionState string
	TmsBlockingReason string
	TmsReady          bool
	TmsNodeID         uint
}

// TmsGraph is the Central TMS node / route snapshot.
type TmsGraph struct {
	Nodes  map[uint]string // node ID → node name
	Routes []Route
}

type Route struct {
	Source uint
	Target uint
}

// Env is the environment a definition is resolved against.
type Env struct {
	Tenants map[uint]TenantInfo // existing (non-deleted) tenants
	// Tms is nil when the TMS graph was not collected or could not be read.
	Tms *TmsGraph
	// TmsUnavailable is the reason code when the TMS graph could not be read (R3),
	// e.g. CENTRAL_TMS_NOT_CONFIGURED, CENTRAL_TMS_NOT_LOADED, TMS_READ_FAILED.
	TmsUnavailable       string
	TmsUnavailableDetail string
}

// Resolved topology types live in db (P2 Decision 2) and are re-exported here as aliases.
type (
	Origin           = db.Origin
	ResolvedTopology = db.ResolvedTopology
	Role             = db.Role
	ResolvedStage    = db.ResolvedStage
	ResolvedMember   = db.ResolvedMember
	ResolutionReport = db.ResolutionReport
	Cause            = db.Cause
	Exclusion        = db.Exclusion
)

const (
	RoleSource = db.RoleSource
	RoleStage  = db.RoleStage

	CauseSpecExclude = db.CauseSpecExclude
	CauseNotReady    = db.CauseNotReady
	CauseUnreachable = db.CauseUnreachable
	CauseNotFound    = db.CauseNotFound
)

// Resolution separates what blocks what: Violations block topology apply (and
// label apply for I4), Rejections block DR creation, Resolved.Report informs.
// The slices are never nil, so they serialise as [] in API responses.
type Resolution struct {
	// Resolved is nil when the definition fails Validate.
	Resolved *ResolvedTopology `json:"resolvedTopology"`
	// Violations of the structural rules (02 §2.2): the Validate errors (Resolved
	// is nil) or the I4 violations found while resolving membership.
	Violations []Issue `json:"violations"`
	Rejections []Issue `json:"rejections"`
	// Membership maps each matched tenant (after exclude, before readiness
	// filtering) to the stage(s) it falls into; more than one stage violates I4.
	Membership map[uint][]string `json:"-"`
}

// checkMember validates one member against the current environment: existence,
// mode-specific readiness, and (when TMS mode has a readable cTMS graph) R1/R2
// reachability from upstream. Both Resolve (filtering candidates with cascading
// upstream survivors) and Verify (auditing a stored ResolvedTopology against
// its stored upstream members) share this single check (RFC 032 P2 Decision 9).
func checkMember(
	m ResolvedMember,
	stage string,
	mode db.TransportMode,
	needUpstream bool,
	upstream []TenantInfo,
	env Env,
) (TenantInfo, *Exclusion) {
	t, ok := env.Tenants[m.TenantID]
	if !ok {
		return TenantInfo{}, &Exclusion{
			Stage:    stage,
			TenantID: m.TenantID,
			Tenant:   m.Tenant,
			Cause:    CauseNotFound,
			Detail:   fmt.Sprintf("tenant %q (#%d) no longer exists", m.Tenant, m.TenantID),
		}
	}
	if detail, ok := readiness(t, mode); !ok {
		return TenantInfo{}, &Exclusion{
			Stage:    stage,
			TenantID: t.ID,
			Tenant:   t.Name,
			Cause:    CauseNotReady,
			Detail:   detail,
		}
	}
	if mode == db.TransportModeTMS && env.Tms != nil {
		if detail, ok := tmsReachable(t, needUpstream, upstream, env.Tms); !ok {
			return TenantInfo{}, &Exclusion{
				Stage:    stage,
				TenantID: t.ID,
				Tenant:   t.Name,
				Cause:    CauseUnreachable,
				Detail:   detail,
			}
		}
	}
	return t, nil
}

// Verify verifies a stored ResolvedTopology against the current environment
// without re-resolving selectors or membership (RFC 032 03 §8.7, P2 Decisions 6 & 9).
// R2 reachability is checked against the stage's stored upstream members (that
// currently exist in env) so an upstream readiness failure does not cascade
// misleading "missing route" errors onto downstream members.
func Verify(resolved *ResolvedTopology, env Env) []Issue {
	if resolved == nil {
		return nil
	}
	issues := make([]Issue, 0)
	if resolved.TransportMode == db.TransportModeTMS && env.Tms == nil {
		issues = append(issues, Issue{Code: RejectTmsUnreadable, Message: tmsUnreadableMessage(env)})
	}
	stageTenants := make(map[string][]TenantInfo, len(resolved.Stages))
	for _, st := range resolved.Stages {
		for _, m := range st.Members {
			if t, ok := env.Tenants[m.TenantID]; ok {
				stageTenants[st.Name] = append(stageTenants[st.Name], t)
			}
		}
	}
	for _, st := range resolved.Stages {
		var upstream []TenantInfo
		if st.Upstream != "" {
			for _, t := range stageTenants[st.Upstream] {
				if t.TmsNodeID != 0 {
					upstream = append(upstream, t)
				}
			}
		}
		// If no stored upstream member currently has a bound cTMS node (e.g. all
		// upstream members were deleted or TMS-reset), upstream already reports
		// NOT_FOUND/NOT_READY/R1; skip R2 on direct children to avoid noisy cascades.
		needUpstream := len(upstream) > 0
		for _, m := range st.Members {
			if _, ex := checkMember(m, st.Name, resolved.TransportMode, needUpstream, upstream, env); ex != nil {
				issues = append(issues, Issue{
					Code:    IssueCode(ex.Cause),
					Stage:   ex.Stage,
					Tenants: []string{ex.Tenant},
					Message: ex.Detail,
				})
			}
		}
	}
	return issues
}

// Resolve resolves def, as the revision identified by origin, against env and
// produces the ResolvedTopology, the I4 violations and the DR-creation rejection
// conditions. origin is required (02 §2.4) and written as given. A definition
// that fails Validate has no well-defined meaning, so Resolved is nil.
func Resolve(def Definition, env Env, origin Origin) Resolution {
	if errs := Validate(def); len(errs) > 0 {
		return Resolution{Violations: errs, Rejections: []Issue{}, Membership: map[uint][]string{}}
	}
	r := newResolver(def, env, origin)
	r.resolveCandidates()       // 1. (tenants ∪ selector) − exclude, then I4
	r.filterReadyAndReachable() // 2. readiness, then R1–R3
	r.routeWarnings()           // 3. W1–W3
	r.buildStages()             // 4. resolved stages, gate warnings, rejections
	return r.out
}

// resolver carries the intermediate state of one Resolve call and writes its
// findings straight into out. Stages are always visited in ord (parents
// first), so a stage's upstream is resolved before it.
type resolver struct {
	def Definition
	env Env
	// Indexes into def.Stages in parent-first BFS order; siblings retain definition order.
	ord          []int
	stageByName  map[string]int  // stage name → index in def.Stages
	tenantByName map[string]uint // tenant name → ID

	candidates map[int][]uint // stage index → matched tenants after exclude, before readiness
	remaining  map[int][]uint // stage index → resolved members

	out Resolution
}

func newResolver(def Definition, env Env, origin Origin) *resolver {
	p := &resolver{
		def: def, env: env, ord: order(def),
		stageByName:  make(map[string]int, len(def.Stages)),
		tenantByName: make(map[string]uint, len(env.Tenants)),
		candidates:   make(map[int][]uint, len(def.Stages)),
		remaining:    make(map[int][]uint, len(def.Stages)),
		out: Resolution{
			Resolved:   &ResolvedTopology{Version: ResolvedTopologyVersion, Origin: origin, TransportMode: def.TransportMode},
			Violations: []Issue{},
			Rejections: []Issue{},
			Membership: map[uint][]string{},
		},
	}
	for i, s := range def.Stages {
		p.stageByName[s.Name] = i
	}
	for id, t := range env.Tenants {
		p.tenantByName[t.Name] = id
	}
	return p
}

// order returns stage indexes parents-first: BFS from the source, siblings in
// definition order. def must have passed Validate, which guarantees a tree
// rooted at a single source.
func order(def Definition) []int {
	var out []int
	children := make(map[string][]int)
	for i, s := range def.Stages {
		if s.Upstream == "" {
			out = append(out, i)
		} else {
			children[s.Upstream] = append(children[s.Upstream], i)
		}
	}
	for q := 0; q < len(out); q++ {
		out = append(out, children[def.Stages[out[q]].Name]...)
	}
	return out
}

// checksRoutes reports whether R1/R2 and W1–W3 apply: a TMS topology whose
// cTMS graph could be read.
func (p *resolver) checksRoutes() bool {
	return p.def.TransportMode == db.TransportModeTMS && p.env.Tms != nil
}

func (p *resolver) warn(code IssueCode, stage string, tenants []string, msg string) {
	r := &p.out.Resolved.Report
	r.Warnings = append(r.Warnings, Issue{Code: code, Stage: stage, Tenants: tenants, Message: msg})
}

func (p *resolver) reject(code IssueCode, stage, msg string) {
	p.out.Rejections = append(p.out.Rejections, Issue{Code: code, Stage: stage, Message: msg})
}

func (p *resolver) violation(code IssueCode, tenants []string, msg string) {
	p.out.Violations = append(p.out.Violations, Issue{Code: code, Tenants: tenants, Message: msg})
}

// exclude records why a tenant is not a member of stage. id is 0 for NOT_FOUND.
func (p *resolver) exclude(stage string, id uint, name string, cause Cause, detail string) {
	r := &p.out.Resolved.Report
	r.Excluded = append(r.Excluded, Exclusion{Stage: stage, TenantID: id, Tenant: name, Cause: cause, Detail: detail})
}

func (p *resolver) name(id uint) string { return p.env.Tenants[id].Name }

// ── 1. candidates ────────────────────────────────────────────────────────────

func (p *resolver) resolveCandidates() {
	for _, i := range p.ord {
		s := p.def.Stages[i]
		p.candidates[i] = p.stageCandidates(s)
		for _, id := range p.candidates[i] {
			p.out.Membership[id] = append(p.out.Membership[id], s.Name)
		}
	}
	for _, id := range sortedKeys(p.out.Membership) {
		if stages := p.out.Membership[id]; len(stages) > 1 {
			p.violation(ErrTenantInManyStages, []string{p.name(id)},
				fmt.Sprintf("tenant %q falls into more than one stage: %s", p.name(id), strings.Join(stages, ", ")))
		}
	}
}

// stageCandidates returns (tenants ∪ selector matches) − exclude: explicit
// tenants first, then selector matches by name. Unknown names in tenants are
// NOT_FOUND; unknown names in exclude and excludes that match nothing are ignored.
func (p *resolver) stageCandidates(s Stage) []uint {
	var out []uint
	in := map[uint]bool{}
	add := func(id uint) {
		if !in[id] {
			in[id] = true
			out = append(out, id)
		}
	}
	for _, name := range dedupe(s.Members.Tenants) {
		if id, ok := p.tenantByName[name]; ok {
			add(id)
		} else {
			p.exclude(s.Name, 0, name, CauseNotFound, "tenant does not exist")
		}
	}
	if len(s.Members.Selector) > 0 {
		matched := 0
		for _, t := range sortedTenants(p.env) {
			if resource.MatchSelector(s.Members.Selector, t.Labels) {
				matched++
				add(t.ID)
			}
		}
		if matched == 0 {
			p.warn(WarnSelectorNoMatch, s.Name, nil, fmt.Sprintf("selector %s matches no tenant", formatSelector(s.Members.Selector)))
		}
	}
	excluded := map[uint]bool{}
	for _, name := range dedupe(s.Members.Exclude) {
		if id, ok := p.tenantByName[name]; ok && in[id] {
			excluded[id] = true
			p.exclude(s.Name, id, name, CauseSpecExclude, "listed in members.exclude")
		}
	}
	kept := make([]uint, 0, len(out))
	for _, id := range out {
		if !excluded[id] {
			kept = append(kept, id)
		}
	}
	return kept
}

// ── 2. readiness and reachability ────────────────────────────────────────────

func (p *resolver) filterReadyAndReachable() {
	if p.def.TransportMode == db.TransportModeTMS && p.env.Tms == nil {
		p.reject(RejectTmsUnreadable, "", tmsUnreadableMessage(p.env))
	}
	// Visit stages parents-first so only surviving upstream members (remaining)
	// serve as R2 route sources for downstream stages (P1 Decision 7).
	for _, i := range p.ord {
		s := p.def.Stages[i]
		var upstream []TenantInfo
		if s.Upstream != "" {
			upIdx := p.stageByName[s.Upstream]
			for _, uid := range p.remaining[upIdx] {
				upstream = append(upstream, p.env.Tenants[uid])
			}
		}
		for _, id := range p.candidates[i] {
			m := ResolvedMember{TenantID: id, Tenant: p.name(id)}
			t, ex := checkMember(m, s.Name, p.def.TransportMode, s.Upstream != "", upstream, p.env)
			if ex != nil {
				p.out.Resolved.Report.Excluded = append(p.out.Resolved.Report.Excluded, *ex)
				continue
			}
			p.remaining[i] = append(p.remaining[i], t.ID)
		}
	}
}

// tmsReachable checks R1 (the tenant's bound TMS node exists in cTMS) and R2
// (when needUpstreamRoute, at least one direct route from a member of upstream
// leads to the tenant's node). Shared by Resolve and Verify (Decision 9).
func tmsReachable(t TenantInfo, needUpstreamRoute bool, upstream []TenantInfo, g *TmsGraph) (string, bool) {
	if t.TmsNodeID == 0 {
		return "no TMS node is bound to the tenant", false
	}
	if _, ok := g.Nodes[t.TmsNodeID]; !ok {
		return fmt.Sprintf("TMS node %d does not exist in Central TMS", t.TmsNodeID), false
	}
	if !needUpstreamRoute || routeFromAnyTenant(upstream, t.TmsNodeID, g) {
		return "", true
	}
	from := "the upstream stage (no remaining members)"
	if len(upstream) > 0 {
		names := make([]string, 0, len(upstream))
		for _, u := range upstream {
			names = append(names, u.Name)
		}
		from = strings.Join(names, " / ")
	}
	return fmt.Sprintf("missing route from %s to TMS node %s", from, g.Nodes[t.TmsNodeID]), false
}

func readiness(t TenantInfo, mode db.TransportMode) (string, bool) {
	if !t.Onboarded {
		return fmt.Sprintf("tenant is not onboarded (lifecycleState=%s)", t.LifecycleState), false
	}
	if mode == db.TransportModeTMS && !t.TmsReady {
		d := fmt.Sprintf("TMS extension is not ready (tmsExtensionState=%s", t.TmsExtensionState)
		if t.TmsBlockingReason != "" {
			d += ", reason=" + t.TmsBlockingReason
		}
		return d + ")", false
	}
	return "", true
}

// routeFromAnyTenant reports whether a direct route leads from the node of any
// of the given tenants to target.
func routeFromAnyTenant(tenants []TenantInfo, target uint, g *TmsGraph) bool {
	sources := make(map[uint]bool, len(tenants))
	for _, t := range tenants {
		if t.TmsNodeID != 0 {
			sources[t.TmsNodeID] = true
		}
	}
	for _, r := range g.Routes {
		if r.Target == target && sources[r.Source] {
			return true
		}
	}
	return false
}

// routeFromAny reports whether a direct route leads from the node of any of
// the given tenants to target.
func (p *resolver) routeFromAny(tenants []uint, target uint) bool {
	ts := make([]TenantInfo, 0, len(tenants))
	for _, id := range tenants {
		ts = append(ts, p.env.Tenants[id])
	}
	return routeFromAnyTenant(ts, target, p.env.Tms)
}

// ── 3. route warnings W1–W3 (03 §6.1) ────────────────────────────────────────

// nodeIndex maps cTMS nodes to topology stages. Active CpiTenants bind cTMS
// nodes 1:1 (ux_cpi_tenants_tms_node), but during an I4-violating dryRun
// preview or concurrent write window a single tenant can match more than one
// stage, so a node can still map to multiple stages here.
type nodeIndex struct {
	// node → stages of the matched tenants bound to it, ready or not, parents
	// first. W1–W3 describe the cTMS route configuration: TMS imports and
	// forwards regardless of the orchestrator's readiness, and readiness is
	// transient, so "inside the topology" counts every matched tenant.
	stages map[uint][]int
	// stage → nodes of its remaining members.
	remaining map[int]map[uint]bool
}

func (p *resolver) buildNodeIndex() *nodeIndex {
	idx := &nodeIndex{stages: map[uint][]int{}, remaining: make(map[int]map[uint]bool, len(p.ord))}
	for _, i := range p.ord {
		for _, id := range p.candidates[i] {
			if n := p.env.Tenants[id].TmsNodeID; n != 0 && !slices.Contains(idx.stages[n], i) {
				idx.stages[n] = append(idx.stages[n], i)
			}
		}
		set := make(map[uint]bool, len(p.remaining[i]))
		for _, id := range p.remaining[i] {
			if n := p.env.Tenants[id].TmsNodeID; n != 0 {
				set[n] = true
			}
		}
		idx.remaining[i] = set
	}
	return idx
}

// routeSupportsEdge reports whether r directly supports stage's declared edge
// from its direct upstream (both endpoints on remaining members).
func (p *resolver) routeSupportsEdge(idx *nodeIndex, r Route, stage int) bool {
	up, ok := p.stageByName[p.def.Stages[stage].Upstream]
	if !ok {
		return false
	}
	return idx.remaining[stage][r.Target] && idx.remaining[up][r.Source]
}

// isW1Route reports whether r leaves a remaining member of stage to a node
// outside the topology (03 §6.1 W1).
func (p *resolver) isW1Route(idx *nodeIndex, r Route, stage int) bool {
	return idx.remaining[stage][r.Source] && len(idx.stages[r.Target]) == 0
}

// w2AncestorStage reports whether r enters a remaining member of stage from a
// proper ancestor stage other than stage's direct upstream (03 §6.1 W2),
// returning the first matching ancestor stage index.
func (p *resolver) w2AncestorStage(idx *nodeIndex, r Route, stage int) (int, bool) {
	up, ok := p.stageByName[p.def.Stages[stage].Upstream]
	if !ok {
		return -1, false
	}
	if !idx.remaining[stage][r.Target] {
		return -1, false
	}
	for _, src := range idx.stages[r.Source] {
		if src != up && p.isAncestor(src, stage) {
			return src, true
		}
	}
	return -1, false
}

func (p *resolver) routeWarnings() {
	if !p.checksRoutes() {
		return
	}
	idx := p.buildNodeIndex()
	for _, i := range p.ord {
		p.warnW1(i, idx)
		if p.def.Stages[i].Upstream != "" {
			p.warnW2(i, idx)
			p.warnW3(i)
		}
	}
}

// warnW1: a member's node has routes to nodes outside the topology, where TRs
// accumulate unseen.
func (p *resolver) warnW1(stageIndex int, idx *nodeIndex) {
	var tenants, targets []string
	for _, id := range p.remaining[stageIndex] {
		node := p.env.Tenants[id].TmsNodeID
		hit := false
		for _, r := range p.env.Tms.Routes {
			if r.Source == node && p.isW1Route(idx, r, stageIndex) {
				hit = true
				targets = append(targets, nodeName(p.env.Tms, r.Target))
			}
		}
		if hit {
			tenants = append(tenants, p.name(id))
		}
	}
	if len(tenants) > 0 {
		p.warn(WarnW1, p.def.Stages[stageIndex].Name, tenants, fmt.Sprintf("routes lead to TMS nodes outside the topology (%s); TRs will accumulate in those queues", strings.Join(uniqueSorted(targets), ", ")))
	}
}

// warnW2: routes into the stage come from an ancestor stage other than its direct
// upstream, so TRs arrive early and are held only by the orchestrator gate.
func (p *resolver) warnW2(stageIndex int, idx *nodeIndex) {
	var tenants, sources []string
	for _, id := range p.remaining[stageIndex] {
		node := p.env.Tenants[id].TmsNodeID
		if node == 0 {
			continue
		}
		hit := false
		for _, r := range p.env.Tms.Routes {
			if r.Target != node {
				continue
			}
			if _, ok := p.w2AncestorStage(idx, r, stageIndex); ok {
				hit = true
				sources = append(sources, p.tenantOnNode(r.Source))
			}
		}
		if hit {
			tenants = append(tenants, p.name(id))
		}
	}
	if len(tenants) > 0 {
		p.warn(WarnW2, p.def.Stages[stageIndex].Name, tenants, fmt.Sprintf("cross-stage routes from %s; TRs reach this stage early and are held by the orchestrator gate", strings.Join(uniqueSorted(sources), ", ")))
	}
}

// warnW3: the upstream stage may release before all its members complete
// (threshold permits early release), but a member of the stage has routes from
// only part of them, so its TR may not have arrived when the gate opens.
func (p *resolver) warnW3(stageIndex int) {
	upStage := p.def.Stages[p.stageByName[p.def.Stages[stageIndex].Upstream]]
	upMembers := p.remaining[p.stageByName[upStage.Name]]
	_, upExit := effectiveGates(upStage)
	if upStage.Upstream == "" || upExit.Threshold == db.ThresholdAll || len(upMembers) < 2 {
		return
	}
	// n == member count is effectively ALL; n > member count is already a
	// STAGE_BELOW_N rejection. Neither can release after only partial completion.
	if upExit.Threshold == db.ThresholdAtLeastN && upExit.N >= len(upMembers) {
		return
	}
	var tenants []string
	for _, id := range p.remaining[stageIndex] {
		covered := 0
		for _, uid := range upMembers {
			if p.routeFromAny([]uint{uid}, p.env.Tenants[id].TmsNodeID) {
				covered++
			}
		}
		if covered > 0 && covered < len(upMembers) {
			tenants = append(tenants, p.name(id))
		}
	}
	if len(tenants) > 0 {
		p.warn(WarnW3, p.def.Stages[stageIndex].Name, tenants, fmt.Sprintf("routes come from only part of stage %q while its exit threshold is %s; these members may wait for TMS forwarding after the gate opens", upStage.Name, upExit.Threshold))
	}
}

// isAncestor reports whether stage anc is a proper ancestor of stage desc.
func (p *resolver) isAncestor(anc, desc int) bool {
	for cur := p.def.Stages[desc]; cur.Upstream != ""; {
		up := p.stageByName[cur.Upstream]
		if up == anc {
			return true
		}
		cur = p.def.Stages[up]
	}
	return false
}

// tenantOnNode returns the name of the matched tenant bound to node.
func (p *resolver) tenantOnNode(node uint) string {
	for _, i := range p.ord {
		for _, id := range p.candidates[i] {
			if p.env.Tenants[id].TmsNodeID == node {
				return p.name(id)
			}
		}
	}
	return nodeName(p.env.Tms, node)
}

// ── 4. result ────────────────────────────────────────────────────────────────

func (p *resolver) buildStages() {
	hasChildren := map[string]bool{}
	for _, s := range p.def.Stages {
		if s.Upstream != "" {
			hasChildren[s.Upstream] = true
		}
	}
	for _, i := range p.ord {
		s := p.def.Stages[i]
		ps := ResolvedStage{Name: s.Name, Members: []ResolvedMember{}}
		for _, id := range p.remaining[i] {
			ps.Members = append(ps.Members, ResolvedMember{TenantID: id, Tenant: p.name(id)})
		}
		if s.Upstream == "" {
			ps.Role = RoleSource
			if len(ps.Members) == 0 {
				p.reject(RejectSourceUnavailable, s.Name, "the source stage has no usable tenant (see excluded)")
			}
		} else {
			ps.Role, ps.Upstream = RoleStage, s.Upstream
			ps.Entry, ps.Exit = effectiveGates(s)
			if s.Exit != nil && !hasChildren[s.Name] {
				p.warn(WarnExitOnTerminal, s.Name, nil, "exit has no effect on a terminal stage")
			}
			// An empty stage is rejected even when terminal: the DR would
			// silently deliver nothing there. Below-n only matters when the
			// exit releases a downstream stage.
			switch {
			case len(ps.Members) == 0:
				p.reject(RejectStageEmpty, s.Name, fmt.Sprintf("stage %q has no remaining members", s.Name))
			case hasChildren[s.Name] && ps.Exit.Threshold == db.ThresholdAtLeastN && len(ps.Members) < ps.Exit.N:
				p.reject(RejectStageBelowN, s.Name, fmt.Sprintf("stage %q has %d remaining members, fewer than n=%d", s.Name, len(ps.Members), ps.Exit.N))
			}
		}
		p.out.Resolved.Stages = append(p.out.Resolved.Stages, ps)
	}
}

func nodeName(g *TmsGraph, id uint) string {
	if n, ok := g.Nodes[id]; ok {
		return n
	}
	return fmt.Sprintf("#%d", id)
}

func sortedTenants(env Env) []TenantInfo {
	out := make([]TenantInfo, 0, len(env.Tenants))
	for _, t := range env.Tenants {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func sortedKeys(m map[uint][]string) []uint {
	out := make([]uint, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func uniqueSorted(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func formatSelector(sel map[string]string) string {
	keys := make([]string, 0, len(sel))
	for k := range sel {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+sel[k])
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func tmsUnreadableMessage(env Env) string {
	msg := "cannot verify TMS reachability: " + env.TmsUnavailable
	if env.TmsUnavailableDetail != "" {
		msg += " (" + env.TmsUnavailableDetail + ")"
	}
	return msg
}