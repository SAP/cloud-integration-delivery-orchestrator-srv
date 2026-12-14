package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

func TestGetDrDrift(t *testing.T) {
	ctx := context.Background()

	t.Run("description-only edit produces no changes despite revision bump", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		f.tenant("p4-desc-src", 0, nil)
		f.tenant("p4-desc-prod", 0, map[string]string{"env": "p4desc"})

		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p4-desc-topo
description: initial
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p4-desc-src]}
  - name: prod
    upstream: src
    members: {selector: {env: p4desc}}
`).TopologyID

		rule := db.DeliveryRule{Name: "p4-desc-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
		testDB.Create(&rule)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		resolved, srcID, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil {
			t.Fatal(err)
		}
		dr := db.DeliveryRequest{
			Name: "p4-desc-dr", DeliveryRuleID: rule.ID, SourceTenantID: srcID,
			ResolvedTopology: resolved, AggregateStatus: lifecycle.AggPending, CreatedBy: "alice",
		}
		testDB.Create(&dr)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID) })

		// Bump revision with description-only edit (revision 1 -> 2).
		if _, err := f.svc.UpdateTopology(ctx, topoID, 1, yamlInput(t, `schemaVersion: 1
kind: DeliveryTopology
name: p4-desc-topo
description: updated description only
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p4-desc-src]}
  - name: prod
    upstream: src
    members: {selector: {env: p4desc}}
`), "bob", false); err != nil {
			t.Fatalf("UpdateTopology: %v", err)
		}

		report, err := f.svc.GetDrDrift(ctx, dr.ID)
		if err != nil {
			t.Fatalf("GetDrDrift: %v", err)
		}
		if !report.Computed {
			t.Fatalf("expected computed=true")
		}
		if report.SnapRevision != 1 || report.NowRevision != 2 {
			t.Fatalf("revisions = (%d, %d), want (1, 2)", report.SnapRevision, report.NowRevision)
		}
		if report.GeneratedAt == nil || report.GeneratedAt.IsZero() {
			t.Fatalf("expected non-zero generatedAt")
		}
		if len(report.Changes) != 0 {
			t.Fatalf("expected 0 changes for description-only edit, got %+v", report.Changes)
		}
		if report.Unavailable != "" || report.RuleTopologyNote != "" {
			t.Fatalf("unexpected unavailable/note: %+v", report)
		}
	})

	t.Run("member additions, removals with exclusion causes, and removal without exclusion", func(t *testing.T) {
		tmsMock := &mockTMSClient{
			nodes: []db.TransportNode{
				{ID: 41, Name: "N-P4-SRC"},
				{ID: 42, Name: "N-P4-A"},
				{ID: 43, Name: "N-P4-B"},
				{ID: 44, Name: "N-P4-C"},
				{ID: 45, Name: "N-P4-D"},
			},
			routes: []db.TransportRoute{
				{SourceNodeID: 41, TargetNodeID: 42},
				{SourceNodeID: 41, TargetNodeID: 43},
				{SourceNodeID: 41, TargetNodeID: 44},
				{SourceNodeID: 41, TargetNodeID: 45},
			},
		}
		f := newTopoFixture(t, tmsMock)
		f.tenant("p4-m-src", 41, nil)
		idA := f.tenant("p4-m-a", 42, map[string]string{"env": "p4m"})
		idB := f.tenant("p4-m-b", 43, map[string]string{"env": "p4m"})
		idC := f.tenant("p4-m-c", 44, map[string]string{"env": "p4m"})

		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p4-m-topo
transportMode: TMS
stages:
  - name: src
    members: {tenants: [p4-m-src]}
  - name: prod
    upstream: src
    members: {selector: {env: p4m}}
`).TopologyID

		rule := db.DeliveryRule{Name: "p4-m-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
		testDB.Create(&rule)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		resolved, srcID, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil {
			t.Fatal(err)
		}
		dr := db.DeliveryRequest{
			Name: "p4-m-dr", DeliveryRuleID: rule.ID, SourceTenantID: srcID,
			ResolvedTopology: resolved, AggregateStatus: lifecycle.AggWaitingApprove, CreatedBy: "alice",
		}
		testDB.Create(&dr)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID) })

		// 1. Add tenant D matching selector -> MEMBERS_ADDED.
		f.tenant("p4-m-d", 45, map[string]string{"env": "p4m"})
		// 2. Remove cTMS route to A -> MEMBERS_REMOVED with UNREACHABLE exclusion.
		tmsMock.routes = []db.TransportRoute{
			{SourceNodeID: 41, TargetNodeID: 43},
			{SourceNodeID: 41, TargetNodeID: 44},
			{SourceNodeID: 41, TargetNodeID: 45},
		}
		// 3. Make B not onboarded -> MEMBERS_REMOVED with NOT_READY exclusion.
		testDB.Model(&db.CpiTenant{}).Where("id = ?", idB).Update("lifecycle_state", lifecycle.TenantConfigured)
		// 4. Clear C's label -> MEMBERS_REMOVED with NO exclusion record (no guessing).
		testDB.Model(&db.CpiTenant{}).Where("id = ?", idC).Update("labels", "{}")
		_ = idA

		report, err := f.svc.GetDrDrift(ctx, dr.ID)
		if err != nil {
			t.Fatalf("GetDrDrift: %v", err)
		}
		if !report.Computed || report.Unavailable != "" {
			t.Fatalf("expected computed available report, got %+v", report)
		}

		var added, removed *DrDriftChange
		for i := range report.Changes {
			switch report.Changes[i].Kind {
			case topology.ChangeMembersAdded:
				added = &report.Changes[i]
			case topology.ChangeMembersLeft:
				removed = &report.Changes[i]
			}
		}
		if added == nil || added.Stage != "prod" || len(added.Tenants) != 1 || added.Tenants[0] != "p4-m-d" {
			t.Fatalf("expected MEMBERS_ADDED [p4-m-d] in prod, got %+v", added)
		}
		if removed == nil || removed.Stage != "prod" || len(removed.Tenants) != 3 {
			t.Fatalf("expected 3 MEMBERS_REMOVED in prod, got %+v", removed)
		}
		// Exclusion causes must be attached for A (UNREACHABLE) and B (NOT_READY),
		// and absent for C (label removed — no exclusion record).
		causesByTenant := make(map[string]topology.Cause)
		for _, ex := range removed.Excluded {
			causesByTenant[ex.Tenant] = ex.Cause
		}
		if causesByTenant["p4-m-a"] != topology.CauseUnreachable {
			t.Fatalf("expected p4-m-a UNREACHABLE, got %+v", removed.Excluded)
		}
		if causesByTenant["p4-m-b"] != topology.CauseNotReady {
			t.Fatalf("expected p4-m-b NOT_READY, got %+v", removed.Excluded)
		}
		if _, hasC := causesByTenant["p4-m-c"]; hasC {
			t.Fatalf("p4-m-c should not have a guessed exclusion reason, got %+v", removed.Excluded)
		}
	})

	t.Run("terminal and historical DRs do not compute drift", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		srcID := f.tenant("p4-term-src", 0, nil)
		tgtID := f.tenant("p4-term-tgt", 0, nil)
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p4-term-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p4-term-src]}
  - name: prod
    upstream: src
    members: {tenants: [p4-term-tgt]}
`).TopologyID

		rule := db.DeliveryRule{Name: "p4-term-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
		testDB.Create(&rule)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		resolved, _, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil {
			t.Fatal(err)
		}
		_ = tgtID

		cases := []struct {
			name     string
			status   lifecycle.AggregateStatus
			resolved *db.ResolvedTopology
		}{
			{"DEPLOYED", lifecycle.AggDeployed, resolved},
			{"CANCELED", lifecycle.AggCanceled, resolved},
			{"historical_nil", lifecycle.AggPending, nil},
		}
		for _, tc := range cases {
			dr := db.DeliveryRequest{
				Name: "p4-term-" + tc.name, DeliveryRuleID: rule.ID, SourceTenantID: srcID,
				ResolvedTopology: tc.resolved, AggregateStatus: tc.status, CreatedBy: "alice",
			}
			testDB.Create(&dr)
			t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID) })

			report, err := f.svc.GetDrDrift(ctx, dr.ID)
			if err != nil {
				t.Fatalf("%s: GetDrDrift: %v", tc.name, err)
			}
			if report.Computed || len(report.Changes) != 0 || report.Unavailable != "" {
				t.Fatalf("%s: expected computed=false empty report, got %+v", tc.name, report)
			}
		}
	})

	t.Run("unavailable states: TMS_UNREADABLE, TOPOLOGY_DELETED, and ruleTopologyNote", func(t *testing.T) {
		tmsMock := &mockTMSClient{
			nodes:  []db.TransportNode{{ID: 51, Name: "N-51"}, {ID: 52, Name: "N-52"}},
			routes: []db.TransportRoute{{SourceNodeID: 51, TargetNodeID: 52}},
		}
		f := newTopoFixture(t, tmsMock)
		f.tenant("p4-u-src", 51, nil)
		f.tenant("p4-u-tgt", 52, nil)

		topoB := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p4-topo-b
transportMode: TMS
stages:
  - name: src
    members: {tenants: [p4-u-src]}
  - name: prod
    upstream: src
    members: {tenants: [p4-u-tgt]}
`).TopologyID

		topoC := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p4-topo-c
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p4-u-src]}
  - name: other
    upstream: src
    members: {tenants: [p4-u-tgt]}
`).TopologyID

		rule := db.DeliveryRule{Name: "p4-rebind-rule", VersionPattern: "*", TopologyID: &topoB, Active: true}
		testDB.Create(&rule)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		resolved, srcID, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil {
			t.Fatal(err)
		}
		dr := db.DeliveryRequest{
			Name: "p4-u-dr", DeliveryRuleID: rule.ID, SourceTenantID: srcID,
			ResolvedTopology: resolved, AggregateStatus: lifecycle.AggAwaitingImport, CreatedBy: "alice",
		}
		testDB.Create(&dr)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID) })

		// 1. Rebind rule from topoB to topoC -> ruleTopologyNote populated,
		//    drift still compares against topoB (0 changes).
		testDB.Model(&db.DeliveryRule{}).Where("id = ?", rule.ID).Update("topology_id", topoC)
		report, err := f.svc.GetDrDrift(ctx, dr.ID)
		if err != nil {
			t.Fatalf("GetDrDrift after rebind: %v", err)
		}
		if !strings.Contains(report.RuleTopologyNote, "p4-topo-c") || !strings.Contains(report.RuleTopologyNote, "p4-topo-b") {
			t.Fatalf("expected ruleTopologyNote mentioning p4-topo-c and p4-topo-b, got %q", report.RuleTopologyNote)
		}
		if len(report.Changes) != 0 {
			t.Fatalf("rebind must not compare against topoC; expected 0 changes, got %+v", report.Changes)
		}

		// 2. cTMS unreadable -> unavailable = TMS_UNREADABLE.
		noTmsSvc := newTestService(nil)
		report, err = noTmsSvc.GetDrDrift(ctx, dr.ID)
		if err != nil {
			t.Fatalf("GetDrDrift with unreadable TMS: %v", err)
		}
		if report.Unavailable != DriftUnavailableTmsUnreadable {
			t.Fatalf("expected unavailable=%s, got %+v", DriftUnavailableTmsUnreadable, report)
		}

		// 3. Delete topoB (now unreferenced by rule) -> unavailable = TOPOLOGY_DELETED
		//    and ruleTopologyNote still preserved.
		if err := f.svc.DeleteTopology(ctx, topoB, "admin"); err != nil {
			t.Fatalf("DeleteTopology: %v", err)
		}
		report, err = f.svc.GetDrDrift(ctx, dr.ID)
		if err != nil {
			t.Fatalf("GetDrDrift after topology delete: %v", err)
		}
		if report.Unavailable != DriftUnavailableTopologyDeleted {
			t.Fatalf("expected unavailable=%s, got %+v", DriftUnavailableTopologyDeleted, report)
		}
		if !strings.Contains(report.RuleTopologyNote, "p4-topo-c") {
			t.Fatalf("expected ruleTopologyNote preserved after topo delete, got %q", report.RuleTopologyNote)
		}
	})

	t.Run("non-existent DR returns ErrDrNotFound", func(t *testing.T) {
		svc := newTestService(nil)
		if _, err := svc.GetDrDrift(ctx, 999999); !errors.Is(err, ErrDrNotFound) {
			t.Fatalf("expected ErrDrNotFound, got %v", err)
		}
	})
}
