package topology

import (
	"errors"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
)

func TestBuildTmsView_ClassifiesRoutesAndMatchesResolveReachability(t *testing.T) {
	// 3-stage TMS topology: hotfix -> ctest (2 members, ANY exit -> W3) -> prod (2 members, one missing R2)
	// Plus an external node (W1), a cross-stage bypass route hotfix->prod (W2),
	// and a reverse/intra-stage route (OTHER).
	def := Definition{
		Name:          "tms-view-test",
		TransportMode: db.TransportModeTMS,
		Stages: []Stage{
			{Name: "hotfix", Members: db.TopologyMembers{Tenants: []string{"hf"}}},
			{
				Name:     "ctest",
				Upstream: "hotfix",
				Members:  db.TopologyMembers{Tenants: []string{"ct1", "ct2"}},
				Exit:     &db.StageExit{Threshold: db.ThresholdAny},
			},
			{
				Name:     "prod",
				Upstream: "ctest",
				Members:  db.TopologyMembers{Tenants: []string{"p1", "p2", "p3-not-ready"}},
			},
		},
	}

	env := Env{
		Tenants: map[uint]TenantInfo{
			1: {ID: 1, Name: "hf", Onboarded: true, TmsReady: true, TmsNodeID: 10},
			2: {ID: 2, Name: "ct1", Onboarded: true, TmsReady: true, TmsNodeID: 20},
			3: {ID: 3, Name: "ct2", Onboarded: true, TmsReady: true, TmsNodeID: 21},
			4: {ID: 4, Name: "p1", Onboarded: true, TmsReady: true, TmsNodeID: 30},
			5: {ID: 5, Name: "p2", Onboarded: true, TmsReady: true, TmsNodeID: 31},
			6: {ID: 6, Name: "p3-not-ready", Onboarded: true, TmsReady: false, TmsExtensionState: "not_started", TmsNodeID: 32},
			7: {ID: 7, Name: "ext-tenant", Onboarded: true, TmsReady: true, TmsNodeID: 99},
		},
		Tms: &TmsGraph{
			Nodes: map[uint]string{
				10: "N-HF",
				20: "N-CT1",
				21: "N-CT2",
				30: "N-P1",
				31: "N-P2",
				32: "N-P3",
				99: "N-EXT",
			},
			Routes: []Route{
				{Source: 10, Target: 20}, // SUPPORT (hotfix -> ctest)
				{Source: 10, Target: 21}, // SUPPORT (hotfix -> ctest)
				{Source: 20, Target: 30}, // SUPPORT (ctest -> prod; only ct1->p1 so W3 triggers)
				{Source: 10, Target: 30}, // W2 (ancestor hotfix -> prod bypassing ctest)
				{Source: 20, Target: 99}, // W1 (ctest -> outside topology)
				{Source: 20, Target: 21}, // OTHER (intra-stage)
				{Source: 30, Target: 10}, // OTHER (reverse)
				{Source: 20, Target: 32}, // OTHER (target p3-not-ready is not a remaining member)
			},
		},
	}

	res := Resolve(def, env, Origin{TopologyID: 1, TopologyName: def.Name, Revision: 1})
	view, err := BuildTmsView(def, env)
	if err != nil {
		t.Fatalf("BuildTmsView: %v", err)
	}
	assertViewMatchesWarnings(t, res, view)

	if !view.Available {
		t.Fatalf("expected Available=true, got %+v", view)
	}
	if len(view.Nodes) != 7 {
		t.Fatalf("expected 7 nodes, got %d", len(view.Nodes))
	}

	// Verify node annotations.
	nodeByID := make(map[uint]TmsViewNode, len(view.Nodes))
	for _, n := range view.Nodes {
		nodeByID[n.NodeID] = n
	}
	if !nodeByID[10].InTopology || nodeByID[10].Stage != "hotfix" || !nodeByID[10].Ready || len(nodeByID[10].Tenants) != 1 || nodeByID[10].Tenants[0] != "hf" {
		t.Fatalf("unexpected hf node: %+v", nodeByID[10])
	}
	if nodeByID[99].InTopology || len(nodeByID[99].Tenants) != 1 || nodeByID[99].Tenants[0] != "ext-tenant" {
		t.Fatalf("unexpected external node: %+v", nodeByID[99])
	}
	if !nodeByID[32].InTopology || nodeByID[32].Ready {
		t.Fatalf("not-ready candidate node should be inTopology=true, ready=false: %+v", nodeByID[32])
	}

	// Verify route classifications.
	kindOf := make(map[[2]uint]TmsRouteKind, len(view.Routes))
	for _, r := range view.Routes {
		kindOf[[2]uint{r.SourceNodeID, r.TargetNodeID}] = r.Kind
	}
	wantKinds := map[[2]uint]TmsRouteKind{
		{10, 20}: TmsRouteSupport,
		{10, 21}: TmsRouteSupport,
		{20, 30}: TmsRouteSupport,
		{10, 30}: TmsRouteW2,
		{20, 99}: TmsRouteW1,
		{20, 21}: TmsRouteOther,
		{30, 10}: TmsRouteOther,
		{20, 32}: TmsRouteOther,
	}
	for pair, want := range wantKinds {
		if got := kindOf[pair]; got != want {
			t.Errorf("route %v: got kind %s, want %s", pair, got, want)
		}
	}

	// Verify missing R2 route matches Resolve's UNREACHABLE exclusion for p2.
	if len(view.MissingRoutes) != 1 {
		t.Fatalf("expected 1 missing R2 route (p2), got %+v", view.MissingRoutes)
	}
	m := view.MissingRoutes[0]
	if m.FromStage != "ctest" || m.ToStage != "prod" || m.TargetTenant != "p2" || m.TargetNodeID != 31 {
		t.Fatalf("unexpected missing R2 entry: %+v", m)
	}
	if len(m.UpstreamTenants) != 2 || len(m.UpstreamNodeIDs) != 2 {
		t.Fatalf("expected 2 remaining upstream members on ctest, got %+v", m)
	}

	// Verify warnings match Resolve's W1, W2, W3 warnings.
	if len(view.Warnings) != len(res.Resolved.Report.Warnings) {
		t.Fatalf("warnings mismatch: view=%+v resolve=%+v", view.Warnings, res.Resolved.Report.Warnings)
	}
	for _, code := range []IssueCode{WarnW1, WarnW2, WarnW3} {
		found := false
		for _, w := range view.Warnings {
			if w.Code == code {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected warning %s in view.Warnings, got %+v", code, view.Warnings)
		}
	}
}

// routeWarningStages returns, per warning code, the stages the resolution warns
// about, so view classifications can be checked against the warnings.
func routeWarningStages(res Resolution) map[IssueCode]map[string]bool {
	out := map[IssueCode]map[string]bool{}
	for _, w := range res.Resolved.Report.Warnings {
		if out[w.Code] == nil {
			out[w.Code] = map[string]bool{}
		}
		out[w.Code][w.Stage] = true
	}
	return out
}

// assertViewMatchesWarnings checks that every W1 / W2 route in the view has a
// matching warning on the same stage and vice versa (P2 Decision 9: one
// classification behind both).
func assertViewMatchesWarnings(t *testing.T, res Resolution, view TmsView) {
	t.Helper()
	warned := routeWarningStages(res)
	viewed := map[IssueCode]map[string]bool{WarnW1: {}, WarnW2: {}}
	for _, r := range view.Routes {
		switch r.Kind {
		case TmsRouteW1:
			viewed[WarnW1][r.FromStage] = true
		case TmsRouteW2:
			viewed[WarnW2][r.ToStage] = true
		}
	}
	for _, code := range []IssueCode{WarnW1, WarnW2} {
		for stage := range viewed[code] {
			if !warned[code][stage] {
				t.Errorf("view shows a %s route for stage %q without a matching warning", code, stage)
			}
		}
		for stage := range warned[code] {
			if !viewed[code][stage] {
				t.Errorf("%s warning on stage %q has no matching route in the view", code, stage)
			}
		}
	}
}

func TestBuildTmsView_SharedNodeMatchesResolveWarnings(t *testing.T) {
	// The source tenant s and a not-ready prod candidate q are bound to the same
	// node 10. A one-to-one node → stage map attributed node 10 to prod and turned
	// the supporting route 10→30 and the W1 route 10→99 into OTHER.
	def := Definition{
		Name:          "shared-node",
		TransportMode: db.TransportModeTMS,
		Stages: []Stage{
			{Name: "src", Members: db.TopologyMembers{Tenants: []string{"s"}}},
			{Name: "prod", Upstream: "src", Members: db.TopologyMembers{Tenants: []string{"p", "q"}}},
		},
	}
	q := tenant(3, "q", 10, nil)
	q.TmsReady, q.TmsExtensionState = false, "not_started"
	e := env(tenant(1, "s", 10, nil), tenant(2, "p", 30, nil), q)
	e.Tms = &TmsGraph{
		Nodes:  map[uint]string{10: "N-S", 30: "N-P", 99: "N-EXT"},
		Routes: []Route{{Source: 10, Target: 30}, {Source: 10, Target: 99}},
	}

	res := Resolve(def, e, Origin{})
	view, err := BuildTmsView(def, e)
	if err != nil {
		t.Fatalf("BuildTmsView: %v", err)
	}

	kinds := map[[2]uint]TmsViewRoute{}
	for _, r := range view.Routes {
		kinds[[2]uint{r.SourceNodeID, r.TargetNodeID}] = r
	}
	if r := kinds[[2]uint{10, 30}]; r.Kind != TmsRouteSupport || r.FromStage != "src" || r.ToStage != "prod" {
		t.Errorf("route 10→30 = %+v, want SUPPORT src→prod", r)
	}
	if r := kinds[[2]uint{10, 99}]; r.Kind != TmsRouteW1 || r.FromStage != "src" {
		t.Errorf("route 10→99 = %+v, want W1 from src", r)
	}
	for _, n := range view.Nodes {
		if n.NodeID == 10 && n.Stage != "src, prod" {
			t.Errorf("node 10 stage = %q, want both stages", n.Stage)
		}
	}
	assertViewMatchesWarnings(t, res, view)
}

func TestBuildTmsView_SharedNodeW2(t *testing.T) {
	// hotfix's node 10 is shared with a not-ready ctest candidate; the route
	// 10→30 into prod bypasses ctest and must be W2 in both the warning and the view.
	def := Definition{
		Name:          "shared-node-w2",
		TransportMode: db.TransportModeTMS,
		Stages: []Stage{
			{Name: "hotfix", Members: db.TopologyMembers{Tenants: []string{"hf"}}},
			{Name: "ctest", Upstream: "hotfix", Members: db.TopologyMembers{Tenants: []string{"ct", "ct-pending"}}},
			{Name: "prod", Upstream: "ctest", Members: db.TopologyMembers{Tenants: []string{"p"}}},
		},
	}
	pending := tenant(4, "ct-pending", 10, nil)
	pending.TmsReady, pending.TmsExtensionState = false, "not_started"
	e := env(tenant(1, "hf", 10, nil), tenant(2, "ct", 20, nil), tenant(3, "p", 30, nil), pending)
	e.Tms = &TmsGraph{
		Nodes:  map[uint]string{10: "N-HF", 20: "N-CT", 30: "N-P"},
		Routes: []Route{{Source: 10, Target: 20}, {Source: 20, Target: 30}, {Source: 10, Target: 30}},
	}

	res := Resolve(def, e, Origin{})
	view, err := BuildTmsView(def, e)
	if err != nil {
		t.Fatalf("BuildTmsView: %v", err)
	}

	for _, r := range view.Routes {
		if r.SourceNodeID == 10 && r.TargetNodeID == 30 && (r.Kind != TmsRouteW2 || r.FromStage != "hotfix" || r.ToStage != "prod") {
			t.Errorf("route 10→30 = %+v, want W2 hotfix→prod", r)
		}
	}
	if !routeWarningStages(res)[WarnW2]["prod"] {
		t.Errorf("expected a W2 warning on prod, got %+v", res.Resolved.Report.Warnings)
	}
	assertViewMatchesWarnings(t, res, view)
}

func TestResolve_SharedNodeW2NotSwallowedBySupportOrSiblingStage(t *testing.T) {
	t.Run("route that is both SUPPORT (ctest->prod) and W2 (hotfix->prod) still warns W2", func(t *testing.T) {
		def := Definition{
			Name:          "shared-support-w2",
			TransportMode: db.TransportModeTMS,
			Stages: []Stage{
				{Name: "hotfix", Members: db.TopologyMembers{Tenants: []string{"hf"}}},
				{Name: "ctest", Upstream: "hotfix", Members: db.TopologyMembers{Tenants: []string{"ct"}}},
				{Name: "prod", Upstream: "ctest", Members: db.TopologyMembers{Tenants: []string{"p"}}},
			},
		}
		// hf and ct share node 10; route 10->10 supports hotfix->ctest and 10->30
		// simultaneously supports ctest->prod and bypasses from hotfix->prod.
		e := env(tenant(1, "hf", 10, nil), tenant(2, "ct", 10, nil), tenant(3, "p", 30, nil))
		e.Tms = &TmsGraph{
			Nodes:  map[uint]string{10: "N-SHARED", 30: "N-P"},
			Routes: []Route{{Source: 10, Target: 10}, {Source: 10, Target: 30}},
		}
		res := Resolve(def, e, Origin{})
		if !routeWarningStages(res)[WarnW2]["prod"] {
			t.Fatalf("expected W2 warning on prod even when 10->30 also supports ctest->prod; warnings=%+v", res.Resolved.Report.Warnings)
		}
		view, err := BuildTmsView(def, e)
		if err != nil {
			t.Fatalf("BuildTmsView: %v", err)
		}
		for _, r := range view.Routes {
			if r.SourceNodeID == 10 && r.TargetNodeID == 30 && r.Kind != TmsRouteSupport {
				t.Errorf("view primary kind for 10->30 = %s, want SUPPORT", r.Kind)
			}
		}
	})

	t.Run("sibling stages sharing a target node both receive W2 warning", func(t *testing.T) {
		def := Definition{
			Name:          "shared-sibling-w2",
			TransportMode: db.TransportModeTMS,
			Stages: []Stage{
				{Name: "hotfix", Members: db.TopologyMembers{Tenants: []string{"hf"}}},
				{Name: "ctest", Upstream: "hotfix", Members: db.TopologyMembers{Tenants: []string{"ct"}}},
				{Name: "prod-eu", Upstream: "ctest", Members: db.TopologyMembers{Tenants: []string{"p-eu"}}},
				{Name: "prod-us", Upstream: "ctest", Members: db.TopologyMembers{Tenants: []string{"p-us"}}},
			},
		}
		e := env(tenant(1, "hf", 10, nil), tenant(2, "ct", 20, nil), tenant(3, "p-eu", 30, nil), tenant(4, "p-us", 30, nil))
		e.Tms = &TmsGraph{
			Nodes:  map[uint]string{10: "N-HF", 20: "N-CT", 30: "N-PROD"},
			Routes: []Route{{Source: 10, Target: 20}, {Source: 20, Target: 30}, {Source: 10, Target: 30}},
		}
		res := Resolve(def, e, Origin{})
		w2Stages := routeWarningStages(res)[WarnW2]
		if !w2Stages["prod-eu"] || !w2Stages["prod-us"] {
			t.Fatalf("expected W2 warning on both prod-eu and prod-us, got %+v", w2Stages)
		}
	})
}

func TestBuildTmsView_UnavailableWhenTmsNil(t *testing.T) {
	def := Definition{
		Name:          "tms-unavail",
		TransportMode: db.TransportModeTMS,
		Stages:        []Stage{{Name: "src", Members: db.TopologyMembers{Tenants: []string{"s"}}}},
	}
	view, err := BuildTmsView(def, Env{
		TmsUnavailable:       "CENTRAL_TMS_NOT_CONFIGURED",
		TmsUnavailableDetail: "no context",
	})
	if err != nil || view.Available || view.UnavailableReason != "CENTRAL_TMS_NOT_CONFIGURED" {
		t.Fatalf("expected unavailable view without error, got %+v err=%v", view, err)
	}
}

func TestBuildTmsView_FiltersNonRouteWarnings_InvalidDef_AndFanout(t *testing.T) {
	t.Run("non-TMS and invalid definitions return errors", func(t *testing.T) {
		if _, err := BuildTmsView(Definition{Name: "d", TransportMode: db.TransportModeDirect}, Env{}); !errors.Is(err, ErrNotTMSTopology) {
			t.Fatalf("expected ErrNotTMSTopology, got %v", err)
		}
		if _, err := BuildTmsView(Definition{Name: "", TransportMode: db.TransportModeTMS}, Env{}); !errors.Is(err, ErrInvalidTopology) {
			t.Fatalf("expected ErrInvalidTopology, got %v", err)
		}
	})

	t.Run("omits SELECTOR_NO_MATCH from warnings, classifies sibling route as OTHER, and fan-out W2", func(t *testing.T) {
		def := Definition{
			Name:          "fanout-filter",
			TransportMode: db.TransportModeTMS,
			Stages: []Stage{
				{Name: "src", Members: db.TopologyMembers{Tenants: []string{"s"}}},
				{Name: "mid", Upstream: "src", Members: db.TopologyMembers{Tenants: []string{"m"}}},
				{
					Name:     "eu",
					Upstream: "mid",
					Members:  db.TopologyMembers{Tenants: []string{"p-eu"}, Selector: map[string]string{"unused": "nope"}},
				},
				{Name: "us", Upstream: "mid", Members: db.TopologyMembers{Tenants: []string{"p-us"}}},
			},
		}
		e := env(tenant(1, "s", 10, nil), tenant(2, "m", 20, nil), tenant(3, "p-eu", 30, nil), tenant(4, "p-us", 31, nil))
		e.Tms = &TmsGraph{
			Nodes: map[uint]string{10: "N-S", 20: "N-M", 30: "N-EU", 31: "N-US"},
			Routes: []Route{
				{Source: 10, Target: 20}, // SUPPORT
				{Source: 20, Target: 30}, // SUPPORT
				{Source: 20, Target: 31}, // SUPPORT
				{Source: 30, Target: 31}, // OTHER (sibling eu -> us)
				{Source: 10, Target: 31}, // W2 (fan-out ancestor src -> us)
			},
		}
		view, err := BuildTmsView(def, e)
		if err != nil {
			t.Fatalf("BuildTmsView: %v", err)
		}
		kinds := map[[2]uint]TmsRouteKind{}
		for _, r := range view.Routes {
			kinds[[2]uint{r.SourceNodeID, r.TargetNodeID}] = r.Kind
		}
		if kinds[[2]uint{30, 31}] != TmsRouteOther {
			t.Errorf("sibling route 30->31 = %s, want OTHER", kinds[[2]uint{30, 31}])
		}
		if kinds[[2]uint{10, 31}] != TmsRouteW2 {
			t.Errorf("fan-out bypass 10->31 = %s, want W2", kinds[[2]uint{10, 31}])
		}
		for _, w := range view.Warnings {
			if w.Code == WarnSelectorNoMatch {
				t.Errorf("SELECTOR_NO_MATCH must not appear in TmsView.Warnings: %+v", view.Warnings)
			}
		}
		if !hasCode(view.Warnings, WarnW2) {
			t.Errorf("expected WarnW2 in TmsView.Warnings, got %+v", view.Warnings)
		}
	})
}
