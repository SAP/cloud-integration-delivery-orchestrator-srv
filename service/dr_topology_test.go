package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/consts"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

func TestResolveTopologyForRule_UnboundRuleRejected(t *testing.T) {
	svc := newTestService(nil)
	rule := db.DeliveryRule{Name: "unbound-rule", VersionPattern: "*"}
	_, _, err := svc.ResolveTopologyForRule(context.Background(), &rule)
	if !errors.Is(err, ErrRuleNoTopology) {
		t.Fatalf("expected ErrRuleNoTopology, got %v", err)
	}
}

func TestResolveTopologyForRule_FourRejectionsAndI4Violation(t *testing.T) {
	ctx := context.Background()

	t.Run("SOURCE_UNAVAILABLE when source tenant is not onboarded", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		srcID := f.tenant("p2-src-unready", 0, nil)
		f.tenant("p2-prod-ok", 0, map[string]string{"tier": "p2prod"})
		testDB.Model(&db.CpiTenant{}).Where("id = ?", srcID).Update("lifecycle_state", lifecycle.TenantConfigured)

		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p2-src-unavail
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p2-src-unready]}
  - name: prod
    upstream: src
    members: {selector: {tier: p2prod}}
`).TopologyID

		_, _, err := f.svc.ResolveTopologyForRule(ctx, &db.DeliveryRule{TopologyID: &topoID})
		var blocked *TopologyResolutionBlockedError
		if !errors.As(err, &blocked) || !hasWarning(blocked.Issues, topology.RejectSourceUnavailable) {
			t.Fatalf("expected SOURCE_UNAVAILABLE rejection, got %v", err)
		}
	})

	t.Run("TMS_UNREADABLE (R3) when Central TMS is unavailable", func(t *testing.T) {
		f := newTopoFixture(t, nil) // no TMS configured
		f.tenant("p2-tms-src", 1, nil)
		f.tenant("p2-tms-prod", 2, nil)
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p2-tms-r3
transportMode: TMS
stages:
  - name: src
    members: {tenants: [p2-tms-src]}
  - name: prod
    upstream: src
    members: {tenants: [p2-tms-prod]}
`).TopologyID

		_, _, err := f.svc.ResolveTopologyForRule(ctx, &db.DeliveryRule{TopologyID: &topoID})
		var blocked *TopologyResolutionBlockedError
		if !errors.As(err, &blocked) || !hasWarning(blocked.Issues, topology.RejectTmsUnreadable) {
			t.Fatalf("expected TMS_UNREADABLE rejection, got %v", err)
		}
	})

	t.Run("STAGE_EMPTY when selector matches no ready tenant", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		f.tenant("p2-empty-src", 0, nil)
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p2-stage-empty
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p2-empty-src]}
  - name: prod
    upstream: src
    members: {selector: {tier: missing}}
`).TopologyID

		_, _, err := f.svc.ResolveTopologyForRule(ctx, &db.DeliveryRule{TopologyID: &topoID})
		var blocked *TopologyResolutionBlockedError
		if !errors.As(err, &blocked) || !hasWarning(blocked.Issues, topology.RejectStageEmpty) {
			t.Fatalf("expected STAGE_EMPTY rejection, got %v", err)
		}
	})

	t.Run("STAGE_BELOW_N when non-terminal stage has fewer than n members", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		f.tenant("p2-n-src", 0, nil)
		f.tenant("p2-n-test1", 0, nil)
		f.tenant("p2-n-prod", 0, nil)
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p2-below-n
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p2-n-src]}
  - name: test
    upstream: src
    members: {tenants: [p2-n-test1]}
    exit: {threshold: AT_LEAST_N, n: 2}
  - name: prod
    upstream: test
    members: {tenants: [p2-n-prod]}
`).TopologyID

		_, _, err := f.svc.ResolveTopologyForRule(ctx, &db.DeliveryRule{TopologyID: &topoID})
		var blocked *TopologyResolutionBlockedError
		if !errors.As(err, &blocked) || !hasWarning(blocked.Issues, topology.RejectStageBelowN) {
			t.Fatalf("expected STAGE_BELOW_N rejection, got %v", err)
		}
	})

	t.Run("I4 violation (concurrent window) blocks DR creation", func(t *testing.T) {
		f := newTopoFixture(t, nil)
		f.tenant("p2-i4-src", 0, nil)
		overlapID := f.tenant("p2-i4-overlap", 0, map[string]string{"tier": "p2a"})
		f.tenant("p2-i4-b", 0, map[string]string{"tier": "p2b"})
		topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: p2-i4-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p2-i4-src]}
  - name: stage-a
    upstream: src
    members: {selector: {tier: p2a}}
  - name: stage-b
    upstream: stage-a
    members: {selector: {zone: p2z}}
`).TopologyID
		// Simulate R3 concurrent write leaving labels matching both stage-a and stage-b.
		if err := testDB.Model(&db.CpiTenant{}).Where("id = ?", overlapID).
			Updates(db.CpiTenant{Labels: map[string]string{"tier": "p2a", "zone": "p2z"}}).Error; err != nil {
			t.Fatal(err)
		}

		_, _, err := f.svc.ResolveTopologyForRule(ctx, &db.DeliveryRule{TopologyID: &topoID})
		var blocked *TopologyResolutionBlockedError
		if !errors.As(err, &blocked) || !hasWarning(blocked.Issues, topology.ErrTenantInManyStages) {
			t.Fatalf("expected I4 TENANT_IN_MULTIPLE_STAGES to block DR creation, got %v", err)
		}
	})
}

func TestVersionCompareScope_IncludesOnboardedNotTmsReadyExcludesUnonboarded(t *testing.T) {
	f := newTopoFixture(t, nil) // TMS unreadable; Version Compare must not require TMS
	srcID := f.tenant("vc-src", 1, nil)
	// Onboarded, but TMS extension NOT ready and no route.
	onboardedOnlyID := f.tenant("vc-onboarded-only", 0, map[string]string{"env": "vcstage"})
	testDB.Model(&db.CpiTenant{}).Where("id = ?", onboardedOnlyID).
		Update("tms_extension_state", lifecycle.TmsNotStarted)
	// Not onboarded (CONFIGURED) — must be excluded from Version Compare.
	unonboardedID := f.tenant("vc-unonboarded", 0, map[string]string{"env": "vcstage"})
	testDB.Model(&db.CpiTenant{}).Where("id = ?", unonboardedID).
		Update("lifecycle_state", lifecycle.TenantConfigured)

	topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: vc-scope-topo
transportMode: TMS
stages:
  - name: dev
    members: {tenants: [vc-src]}
  - name: prod
    upstream: dev
    members: {selector: {env: vcstage}}
`).TopologyID

	rule := db.DeliveryRule{Name: "vc-scope-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
	if err := testDB.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

	scope, err := f.svc.resolveVersionCompareScope(context.Background(), &rule)
	if err != nil {
		t.Fatalf("resolveVersionCompareScope failed: %v", err)
	}
	if scope.source.ID != srcID {
		t.Fatalf("source = %d, want %d", scope.source.ID, srcID)
	}
	if len(scope.allTenants) != 2 {
		t.Fatalf("allTenants = %+v, want [vc-src, vc-onboarded-only]", scope.allTenants)
	}
	if scope.allTenants[1].ID != onboardedOnlyID {
		t.Fatalf("expected onboarded-only tenant %d, got %d", onboardedOnlyID, scope.allTenants[1].ID)
	}
	if scope.tenantStages[srcID] != "dev" || scope.tenantStages[onboardedOnlyID] != "prod" {
		t.Fatalf("unexpected stage grouping: %+v", scope.tenantStages)
	}
}

func TestCreateDRFromMismatch_RejectsRecreatedSourceTenantID(t *testing.T) {
	f := newTopoFixture(t, nil)
	oldSrcID := f.tenant("vc-recreate-src", 0, nil)
	tgtID := f.tenant("vc-recreate-tgt", 0, nil)
	topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: vc-recreate-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [vc-recreate-src]}
  - name: prod
    upstream: src
    members: {tenants: [vc-recreate-tgt]}
`).TopologyID

	rule := db.DeliveryRule{Name: "vc-recreate-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
	if err := testDB.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testDB.Unscoped().Delete(&db.DeliveryRule{}, rule.ID) })

	completedAt := time.Now().UTC().Truncate(time.Second)
	snap := db.VersionCompareSnapshot{
		DeliveryRuleID: rule.ID,
		Status:         consts.SnapshotStatusCompleted,
		TriggeredAt:    completedAt.Add(-time.Minute),
		CompletedAt:    &completedAt,
		Data: db.SnapshotData{
			SourceTenantID:  oldSrcID,
			ComparedTenants: []uint{tgtID},
			Packages: []db.PackageSnapshot{{
				PackageID: "pkg-1",
				Artifacts: []db.ArtifactSnapshot{{
					ID: "art-1", Name: "Art1", Type: string(consts.Artifact_Type_Iflow),
					Versions: map[uint]db.ArtifactVersionInfo{
						oldSrcID: {DesignTimeVersion: "1.0.0"},
						tgtID:    {DesignTimeVersion: "0.9.0"},
					},
				}},
			}},
		},
	}
	if err := testDB.Create(&snap).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testDB.Unscoped().Delete(&db.VersionCompareSnapshot{}, snap.ID) })

	// Delete source tenant and recreate with the SAME name (new tenant ID).
	if err := testDB.Delete(&db.CpiTenant{}, oldSrcID).Error; err != nil {
		t.Fatal(err)
	}
	newSrcID := f.tenant("vc-recreate-src", 0, nil)
	if newSrcID == oldSrcID {
		t.Fatal("expected recreated tenant to have a new ID")
	}

	_, err := f.svc.CreateDRFromMismatch(context.Background(), rule.ID, CreateDRFromMismatchRequest{
		SnapshotID:          snap.ID,
		SnapshotCompletedAt: completedAt,
		ArtifactKeys:        []ArtifactKey{{ArtifactID: "art-1", PackageID: "pkg-1"}},
	}, "alice")
	if !errors.Is(err, ErrSnapshotSourceMismatch) {
		t.Fatalf("expected ErrSnapshotSourceMismatch for recreated source tenant ID, got %v", err)
	}
}

func TestBatchImportTenantOps_MatchesByTenantID(t *testing.T) {
	tc := newTestCleanup(t)
	source := seedTenant(t, tc, "imp-id-src")
	targetA := seedTenant(t, tc, "imp-id-tgt-a")
	targetB := seedTenant(t, tc, "imp-id-tgt-b")
	// Assign valid distinct TMS node IDs; BatchImportTenantOps must match ops
	// by op.TenantID == targetTenantID, not TmsSourceNodeID.
	targetA.TmsSourceNodeID = 777
	targetB.TmsSourceNodeID = 778
	if err := testDB.Save(&targetA).Error; err != nil {
		t.Fatal(err)
	}
	if err := testDB.Save(&targetB).Error; err != nil {
		t.Fatal(err)
	}

	rule := seedRule(t, tc, "imp-id-rule", source, []db.CpiTenant{source, targetA, targetB}, true)
	now := time.Now()
	dr := seedDeliveryRequest(t, tc, db.DeliveryRequest{
		Name:            "Import TenantID Check DR",
		SourceTenantID:  source.ID,
		DeliveryRuleID:  rule.ID,
		AggregateStatus: lifecycle.AggAwaitingImport,
		ApprovedBy:      "approver",
		ApprovedAt:      &now,
	})
	opForA := seedOp(t, db.ArtifactTenantOperation{
		DeliveryRequestID:      dr.ID,
		TenantID:               targetA.ID,
		ArtifactTechID:         "iflow-1",
		ArtifactVersion:        "1.0.0",
		ArtifactType:           consts.Artifact_Type_Iflow,
		TransportRequestNumber: "1001",
		ImportState:            lifecycle.ImportQueued,
	})

	svc := newTestService(nil, testServiceOpts{tms: &mockTMSClient{}})
	ok, err := svc.BatchImportTenantOps(context.Background(), dr.ID, []uint{opForA.ID}, targetB.ID, "operator")
	if ok || err == nil || !strings.Contains(err.Error(), "all operations failed pre-check") {
		t.Fatalf("expected op for tenantA to be rejected for tenantB even with same TMS node ID; got ok=%v err=%v", ok, err)
	}
}
