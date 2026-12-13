package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/consts"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cpi"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tms"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

func TestRefreshDrTopology_FlowAndRejections(t *testing.T) {
	ctx := context.Background()

	t.Run("adds new member, increments content_seq, writes Condition", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		srcID := f.tenant("p3-ref-src", 0, nil)
		f.tenant("p3-ref-prod1", 0, map[string]string{"env": "p3ref"})
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p3-ref-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p3-ref-src]}
  - name: prod
    upstream: src
    members: {selector: {env: p3ref}}
`).TopologyID

		rule := db.DeliveryRule{Name: "p3-ref-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
		if err := testDB.Create(&rule).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		plan, src, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil || src != srcID {
			t.Fatalf("plan failed: %v %d", err, src)
		}
		dr := db.DeliveryRequest{
			Name: "p3-ref-dr", DeliveryRuleID: rule.ID, SourceTenantID: src,
			ResolvedTopology: plan, AggregateStatus: lifecycle.AggPending, CreatedBy: "alice",
		}
		if err := testDB.Create(&dr).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			testDB.Unscoped().Where("delivery_request_id = ?", dr.ID).Delete(&db.Condition{})
			testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID)
		})

		// Add a second tenant matching selector.
		prod2ID := f.tenant("p3-ref-prod2", 0, map[string]string{"env": "p3ref"})
		refreshed, err := f.svc.RefreshDrTopology(ctx, dr.ID, "bob")
		if err != nil {
			t.Fatalf("RefreshDrTopology failed: %v", err)
		}
		if refreshed.ContentSeq != 1 {
			t.Fatalf("ContentSeq = %d, want 1", refreshed.ContentSeq)
		}
		if len(refreshed.ResolvedTopology.Stages[1].Members) != 2 {
			t.Fatalf("expected 2 prod members after refresh, got %+v", refreshed.ResolvedTopology.Stages[1].Members)
		}
		foundProd2 := false
		for _, m := range refreshed.ResolvedTopology.Stages[1].Members {
			if m.TenantID == prod2ID {
				foundProd2 = true
			}
		}
		if !foundProd2 {
			t.Fatalf("prod2 not in refreshed plan: %+v", refreshed.ResolvedTopology.Stages[1].Members)
		}
		var conds []db.Condition
		testDB.Where("delivery_request_id = ?", dr.ID).Find(&conds)
		if len(conds) == 0 || !strings.Contains(conds[0].Message, "p3-ref-prod2") {
			t.Fatalf("expected refresh Condition mentioning p3-ref-prod2, got %+v", conds)
		}
	})

	t.Run("rejects recreated source tenant with same name (new ID) and transportMode change", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		oldSrcID := f.tenant("p3-recreate-src", 1, nil)
		f.tenant("p3-recreate-prod", 2, nil)
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p3-recreate-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p3-recreate-src]}
  - name: prod
    upstream: src
    members: {tenants: [p3-recreate-prod]}
`).TopologyID

		rule := db.DeliveryRule{Name: "p3-recreate-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
		testDB.Create(&rule)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		plan, src, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil {
			t.Fatal(err)
		}
		dr := db.DeliveryRequest{
			Name: "p3-recreate-dr", DeliveryRuleID: rule.ID, SourceTenantID: src,
			ResolvedTopology: plan, AggregateStatus: lifecycle.AggPending, CreatedBy: "alice",
		}
		testDB.Create(&dr)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID) })

		// Delete source tenant and recreate with same name (new ID).
		testDB.Delete(&db.CpiTenant{}, oldSrcID)
		newSrcID := f.tenant("p3-recreate-src", 1, nil)
		if newSrcID == oldSrcID {
			t.Fatal("expected new ID")
		}
		if _, err := f.svc.RefreshDrTopology(ctx, dr.ID, "bob"); !errors.Is(err, ErrRefreshTopologyRecreateRequired) {
			t.Fatalf("expected ErrRefreshTopologyRecreateRequired for recreated source tenant ID, got %v", err)
		}

		// Now test transportMode change (restore dr.SourceTenantID to newSrcID, update topology to TMS).
		testDB.Model(&db.DeliveryRequest{}).Where("id = ?", dr.ID).Update("source_tenant_id", newSrcID)
		f2 := newTopoFixture(t, &mockTMSClient{
			nodes:  []db.TransportNode{{ID: 1, Name: "n1"}, {ID: 2, Name: "n2"}},
			routes: []db.TransportRoute{{SourceNodeID: 1, TargetNodeID: 2}},
		})
		if _, err := f2.svc.UpdateTopology(ctx, topoID, 1, yamlInput(t, `schemaVersion: 1
kind: DeliveryTopology
name: p3-recreate-topo
transportMode: TMS
stages:
  - name: src
    members: {tenants: [p3-recreate-src]}
  - name: prod
    upstream: src
    members: {tenants: [p3-recreate-prod]}
`), "alice", false); err != nil {
			t.Fatal(err)
		}
		if _, err := f2.svc.RefreshDrTopology(ctx, dr.ID, "bob"); !errors.Is(err, ErrRefreshTopologyRecreateRequired) {
			t.Fatalf("expected ErrRefreshTopologyRecreateRequired for transportMode change, got %v", err)
		}
	})

	t.Run("rejects deleted topology and preserves old draft on blocked resolution", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		f.tenant("p3-err-src", 0, nil)
		prodID := f.tenant("p3-err-prod", 0, map[string]string{"env": "p3err"})
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p3-err-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p3-err-src]}
  - name: prod
    upstream: src
    members: {selector: {env: p3err}}
`).TopologyID

		rule := db.DeliveryRule{Name: "p3-err-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
		testDB.Create(&rule)
		t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

		plan, src, err := f.svc.ResolveTopologyForRule(ctx, &rule)
		if err != nil {
			t.Fatal(err)
		}
		dr := db.DeliveryRequest{
			Name: "p3-err-dr", DeliveryRuleID: rule.ID, SourceTenantID: src,
			ResolvedTopology: plan, AggregateStatus: lifecycle.AggPending, CreatedBy: "alice",
		}
		testDB.Create(&dr)
		t.Cleanup(func() {
			testDB.Unscoped().Where("delivery_request_id = ?", dr.ID).Delete(&db.ArtifactTenantOperation{})
			testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID)
		})

		// 1. Stage becomes empty → TopologyResolutionBlockedError, old draft & contentSeq preserved.
		testDB.Model(&db.CpiTenant{}).Where("id = ?", prodID).Update("lifecycle_state", lifecycle.TenantConfigured)
		var blocked *TopologyResolutionBlockedError
		if _, err := f.svc.RefreshDrTopology(ctx, dr.ID, "bob"); !errors.As(err, &blocked) {
			t.Fatalf("expected TopologyResolutionBlockedError, got %v", err)
		}
		var unchanged db.DeliveryRequest
		testDB.First(&unchanged, dr.ID)
		if unchanged.ContentSeq != 0 || len(unchanged.ResolvedTopology.Stages[1].Members) != 1 {
			t.Fatalf("failed refresh mutated draft: seq=%d members=%+v", unchanged.ContentSeq, unchanged.ResolvedTopology.Stages[1].Members)
		}

		// 2. Topology deleted → ErrBoundTopologyDeleted (and wraps ErrTopologyNotFound).
		testDB.Delete(&db.DeliveryRule{}, rule.ID)
		if err := f.svc.DeleteTopology(ctx, topoID, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.RefreshDrTopology(ctx, dr.ID, "bob"); !errors.Is(err, ErrBoundTopologyDeleted) || !errors.Is(err, ErrTopologyNotFound) {
			t.Fatalf("expected ErrBoundTopologyDeleted wrapping ErrTopologyNotFound, got %v", err)
		}
	})
}

func TestContentSeq_ApprovalVerification_AndFreeze(t *testing.T) {
	ctx := context.Background()

	tmsMock := &mockTMSClient{
		nodes:  []db.TransportNode{{ID: 11, Name: "src-n"}, {ID: 12, Name: "tgt-n"}},
		routes: []db.TransportRoute{{SourceNodeID: 11, TargetNodeID: 12}},
		transportRequests: map[string]*tms.TransportRequestV1{
			"TR-P3-1": validTR("TR-P3-1", "src-n", "iflow-p3", "1.0.0", consts.Artifact_Type_Iflow),
		},
	}
	f := newTopoFixture(t, tmsMock)
	srcID := f.tenant("p3-app-src", 11, nil)
	tgtID := f.tenant("p3-app-tgt", 12, nil)
	testDB.Model(&db.CpiTenant{}).Where("id = ?", srcID).Update("tms_source_node_name", "src-n")
	testDB.Model(&db.CpiTenant{}).Where("id = ?", tgtID).Update("tms_source_node_name", "tgt-n")

	topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p3-app-topo
transportMode: TMS
stages:
  - name: src
    members: {tenants: [p3-app-src]}
  - name: prod
    upstream: src
    members: {tenants: [p3-app-tgt]}
`).TopologyID

	rule := db.DeliveryRule{Name: "p3-app-rule", VersionPattern: "*", TopologyID: &topoID, Active: true, SkipApprove: false}
	testDB.Create(&rule)
	t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

	plan, src, err := f.svc.ResolveTopologyForRule(ctx, &rule)
	if err != nil {
		t.Fatal(err)
	}
	dr := db.DeliveryRequest{
		Name: "p3-app-dr", DeliveryRuleID: rule.ID, SourceTenantID: src,
		ResolvedTopology: plan, AggregateStatus: lifecycle.AggPending, CreatedBy: "creator-user",
	}
	testDB.Create(&dr)
	t.Cleanup(func() {
		testDB.Unscoped().Where("delivery_request_id = ?", dr.ID).Delete(&db.Condition{})
		testDB.Unscoped().Where("delivery_request_id = ?", dr.ID).Delete(&db.ArtifactTenantOperation{})
		testDB.Unscoped().Delete(&db.DeliveryRequest{}, dr.ID)
	})

	svc := newTestService(func(_ context.Context, _ uint) (cpi.IntegrationService, error) {
		return &mockCPIClientWithDesignTime{
			artifactVersions: map[string]string{"iflow-p3": "0.9.0"},
		}, nil
	}, testServiceOpts{tms: tmsMock})

	// 1. Insert op → content_seq = 1
	inserted, err := svc.InsertTenantOps(ctx, dr.ID, []db.ArtifactTenantOperation{{
		TenantID: srcID, ArtifactTechID: "iflow-p3", ArtifactName: "iflow-p3",
		ArtifactVersion: "1.0.0", ArtifactType: consts.Artifact_Type_Iflow,
		PackageID: "pkg-p3", TransportRequestNumber: "TR-P3-1",
	}}, "creator-user")
	if err != nil || len(inserted) != 1 {
		t.Fatalf("InsertTenantOps: %v", err)
	}
	var cur db.DeliveryRequest
	testDB.First(&cur, dr.ID)
	if cur.ContentSeq != 1 {
		t.Fatalf("ContentSeq after insert = %d, want 1", cur.ContentSeq)
	}

	// 2. Update op → content_seq = 2
	if _, err := svc.UpdateTenantOps(dr.ID, []OpUpdateItem{{
		ID: inserted[0].ID, TransportRequestNumber: "TR-P3-1", SkipDeploy: true,
	}}, "creator-user"); err != nil {
		t.Fatalf("UpdateTenantOps: %v", err)
	}
	testDB.First(&cur, dr.ID)
	if cur.ContentSeq != 2 {
		t.Fatalf("ContentSeq after update = %d, want 2", cur.ContentSeq)
	}

	// 3. Insert second op then delete it → content_seq = 3, then 4
	inserted2, err := svc.InsertTenantOps(ctx, dr.ID, []db.ArtifactTenantOperation{{
		TenantID: srcID, ArtifactTechID: "iflow-p3", ArtifactName: "iflow-p3",
		ArtifactVersion: "1.0.0", ArtifactType: consts.Artifact_Type_Iflow,
		PackageID: "pkg-p3", TransportRequestNumber: "TR-P3-1",
	}}, "creator-user")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteTenantOps(dr.ID, []uint{inserted2[0].ID}); err != nil {
		t.Fatal(err)
	}
	testDB.First(&cur, dr.ID)
	if cur.ContentSeq != 4 {
		t.Fatalf("ContentSeq after insert+delete = %d, want 4", cur.ContentSeq)
	}

	// 4. Stale contentSeq at Approve → ErrContentChanged
	if _, err := svc.Approve(ctx, dr.ID, "approver-user", 3); !errors.Is(err, ErrContentChanged) {
		t.Fatalf("expected ErrContentChanged for stale seq, got %v", err)
	}

	// 5. Approval verification fails when R2 route is missing
	tmsMock.routes = nil
	var verifyErr *ApprovalVerificationError
	if _, err := svc.Approve(ctx, dr.ID, "approver-user", 4); !errors.As(err, &verifyErr) || !hasWarning(verifyErr.Issues, topology.IssueCode(topology.CauseUnreachable)) {
		t.Fatalf("expected ApprovalVerificationError(UNREACHABLE), got %v", err)
	}
	// Restore route.
	tmsMock.routes = []db.TransportRoute{{SourceNodeID: 11, TargetNodeID: 12}}

	// 6. Approval verification fails when R3 (cTMS unreadable)
	noTmsSvc := newTestService(nil)
	if _, err := noTmsSvc.Approve(ctx, dr.ID, "approver-user", 4); !errors.As(err, &verifyErr) || !hasWarning(verifyErr.Issues, topology.RejectTmsUnreadable) {
		t.Fatalf("expected ApprovalVerificationError(TMS_UNREADABLE), got %v", err)
	}

	// 7. SkipApprove=false rejects self-approval; true allows self-approval
	if _, err := svc.Approve(ctx, dr.ID, "creator-user", 4); err == nil || !strings.Contains(err.Error(), "own delivery request") {
		t.Fatalf("expected self-approval rejection, got %v", err)
	}

	// 8. Approve succeeds with matching seq=4 and freezes DR
	if _, err := svc.Approve(ctx, dr.ID, "approver-user", 4); err != nil {
		t.Fatalf("Approve failed: %v", err)
	}

	// 9. Post-approval freeze rejects refresh, insert, update, delete
	if _, err := svc.RefreshDrTopology(ctx, dr.ID, "approver-user"); !errors.Is(err, ErrDrFrozen) {
		t.Fatalf("refresh after approval should fail with ErrDrFrozen, got %v", err)
	}
	if _, err := svc.InsertTenantOps(ctx, dr.ID, []db.ArtifactTenantOperation{{
		TenantID: srcID, ArtifactTechID: "iflow-p3", ArtifactName: "iflow-p3",
		ArtifactVersion: "1.0.0", ArtifactType: consts.Artifact_Type_Iflow,
	}}, "approver-user"); !errors.Is(err, ErrDrFrozen) {
		t.Fatalf("insert after approval should fail with ErrDrFrozen, got %v", err)
	}
	if _, err := svc.UpdateTenantOps(dr.ID, []OpUpdateItem{{
		ID: inserted[0].ID, TransportRequestNumber: "TR-P3-1", SkipDeploy: true,
	}}, "approver-user"); !errors.Is(err, ErrDrFrozen) {
		t.Fatalf("update after approval should fail with ErrDrFrozen, got %v", err)
	}
	if err := svc.DeleteTenantOps(dr.ID, []uint{inserted[0].ID}); !errors.Is(err, ErrDrFrozen) {
		t.Fatalf("delete after approval should fail with ErrDrFrozen, got %v", err)
	}
}

func TestApprove_MissingResolvedTopologyReturnsInternalError(t *testing.T) {
	ctx := context.Background()
	tc := newTestCleanup(t)
	src := seedTenant(t, tc, "p3-notopo-src")
	tgt := seedTenant(t, tc, "p3-notopo-tgt")
	rule := seedRule(t, tc, "p3-notopo-rule", src, []db.CpiTenant{src, tgt}, true)

	dr := seedDeliveryRequest(t, tc, db.DeliveryRequest{
		Name:             "Corrupt DR without ResolvedTopology",
		SourceTenantID:   src.ID,
		DeliveryRuleID:   rule.ID,
		ResolvedTopology: nil,
		AggregateStatus:  lifecycle.AggWaitingApprove,
		CreatedBy:        "creator",
	})
	seedOp(t, db.ArtifactTenantOperation{
		DeliveryRequestID:      dr.ID,
		TenantID:               src.ID,
		ArtifactTechID:         "iflow-1",
		ArtifactVersion:        "1.0.0",
		TransportRequestNumber: "TR-1",
	})

	svc := newTestService(nil)
	_, err := svc.Approve(ctx, dr.ID, "approver", 0)
	if err == nil || !strings.Contains(err.Error(), "internal error") {
		t.Fatalf("expected internal error for missing ResolvedTopology, got %v", err)
	}
}

func TestCanceledDr_RejectsOpEditsAndRefresh(t *testing.T) {
	ctx := context.Background()
	tc := newTestCleanup(t)
	src := seedTenant(t, tc, "p3-cancel-src")
	tgt := seedTenant(t, tc, "p3-cancel-tgt")
	rule := seedRule(t, tc, "p3-cancel-rule", src, []db.CpiTenant{src, tgt}, true)

	dr := seedDeliveryRequest(t, tc, db.DeliveryRequest{
		Name:            "Canceled DR",
		SourceTenantID:  src.ID,
		DeliveryRuleID:  rule.ID,
		AggregateStatus: lifecycle.AggCanceled,
		CreatedBy:       "alice",
	})
	op := seedOp(t, db.ArtifactTenantOperation{
		DeliveryRequestID: dr.ID,
		TenantID:          src.ID,
		ArtifactTechID:    "iflow-cancel",
		ArtifactVersion:   "1.0.0",
		RequestState:      lifecycle.RequestPending,
	})

	svc := newTestService(nil)
	if _, err := svc.InsertTenantOps(ctx, dr.ID, []db.ArtifactTenantOperation{{
		TenantID: src.ID, ArtifactTechID: "iflow-new", ArtifactName: "New",
		ArtifactVersion: "1.0.0", ArtifactType: consts.Artifact_Type_Iflow,
	}}, "alice"); !errors.Is(err, ErrDrNotMutable) {
		t.Fatalf("insert on canceled DR: got %v, want ErrDrNotMutable", err)
	}
	if _, err := svc.UpdateTenantOps(dr.ID, []OpUpdateItem{{ID: op.ID, SkipDeploy: true}}, "alice"); !errors.Is(err, ErrDrNotMutable) {
		t.Fatalf("update on canceled DR: got %v, want ErrDrNotMutable", err)
	}
	if err := svc.DeleteTenantOps(dr.ID, []uint{op.ID}); !errors.Is(err, ErrDrNotMutable) {
		t.Fatalf("delete on canceled DR: got %v, want ErrDrNotMutable", err)
	}
	if _, err := svc.RefreshDrTopology(ctx, dr.ID, "alice"); !errors.Is(err, ErrDrNotMutable) {
		t.Fatalf("refresh on canceled DR: got %v, want ErrDrNotMutable", err)
	}
}
