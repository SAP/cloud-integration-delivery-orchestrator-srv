package topology

import (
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
	view := BuildTmsView(def, env)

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

func TestBuildTmsView_UnavailableWhenTmsNil(t *testing.T) {
	def := Definition{
		Name:          "tms-unavail",
		TransportMode: db.TransportModeTMS,
		Stages:        []Stage{{Name: "src", Members: db.TopologyMembers{Tenants: []string{"s"}}}},
	}
	view := BuildTmsView(def, Env{
		TmsUnavailable:       "CENTRAL_TMS_NOT_CONFIGURED",
		TmsUnavailableDetail: "no context",
	})
	if view.Available || view.UnavailableReason != "CENTRAL_TMS_NOT_CONFIGURED" {
		t.Fatalf("expected unavailable view, got %+v", view)
	}
}
