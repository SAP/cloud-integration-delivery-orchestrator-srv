package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tenant"
)

// TestP7_ImmutableCfIdentityAndSpaceOrgMismatch verifies RFC 032 P7 Decisions 3 & 4
// end-to-end against real PostgreSQL + httptest CF v3:
//  1. PreviewBootstrap surfaces CF_SPACE_ORG_MISMATCH when space.Organization != tenant.CfOrg.
//  2. ApplyBootstrap rejects CF_SPACE_ORG_MISMATCH in Phase 2 and rolls back to configured.
//  3. Target fix is expressed via DELETE + POST (immutable identity from creation).
//  4. ApplyBootstrap succeeds once cfOrg matches space.Organization, and UpdateTenantLabels
//     updates labels with revision CAS while never mutating Name or CF identity.
func TestP7_ImmutableCfIdentityAndSpaceOrgMismatch(t *testing.T) {
	database := newTestDB(t)
	if err := database.AutoMigrate(&db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}); err != nil {
		t.Fatalf("automigrate topologies: %v", err)
	}
	ctx := context.Background()

	const (
		orgA   = "11111111-1111-1111-1111-111111111111"
		orgB   = "22222222-2222-2222-2222-222222222222"
		spaceA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	)

	cfSrv := newFakeCFServer(t, orgA, spaceA)
	cfSrv.keyCreds["pir-key-1"] = map[string]any{
		"oauth": map[string]any{
			"url":          "https://cpi.example.com",
			"tokenurl":     "https://auth.example.com/oauth/token",
			"clientid":     "cid-1",
			"clientsecret": "csec-1",
		},
	}
	providerDestSrv := newFakeDestService(t)
	providerDest := providerDestSrv.clientWithTTL(t)
	l, _ := zap.NewDevelopment()
	svc := &Service{
		DB:           database,
		ProviderDest: providerDest,
		CPI:          &mockCpiProvider{},
		CAS:          &mockCasProvider{},
		Logger:       l.Sugar(),
	}

	// 1. Create tenant with mismatched cfOrg (orgB) + spaceA.
	created, err := svc.CreateCpiTenant(ctx, tenant.Definition{
		Name:          "p7-bind-tenant",
		CfApiEndpoint: cfSrv.srv.URL,
		CfOrg:         orgB,
		CfSpace:       spaceA,
	}, "alice", false)
	if err != nil || created.Resource == nil || created.Resource.ID == 0 {
		t.Fatalf("CreateCpiTenant failed: %v %+v", err, created)
	}
	tok := fakeJWT("user-1")

	prev, err := svc.PreviewBootstrap(ctx, created.Resource.Name, tok)
	if err != nil {
		t.Fatalf("PreviewBootstrap failed: %v", err)
	}
	foundMismatch := false
	for _, w := range prev.InspectionResult.WaitingUserAction {
		if w == "CF_SPACE_ORG_MISMATCH" {
			foundMismatch = true
		}
	}
	if !foundMismatch {
		t.Fatalf("expected CF_SPACE_ORG_MISMATCH in preview waitingUserAction, got %+v", prev.InspectionResult)
	}

	// 2. ApplyBootstrap fails Phase 2 with CF_SPACE_ORG_MISMATCH and rolls back to configured.
	if _, err := svc.ApplyBootstrap(ctx, created.Resource.Name, tok); err == nil || !strings.Contains(err.Error(), "CF_SPACE_ORG_MISMATCH") {
		t.Fatalf("ApplyBootstrap with org/space mismatch: want CF_SPACE_ORG_MISMATCH, got %v", err)
	}
	var got db.CpiTenant
	database.First(&got, created.Resource.ID)
	if got.LifecycleState != lifecycle.TenantConfigured {
		t.Fatalf("Phase 2 mismatch must roll back to configured, got %s", got.LifecycleState)
	}

	// 3. Fix by deleting and recreating with same name (D31) and matching orgA.
	if err := svc.DeleteCpiTenant(ctx, "p7-bind-tenant", "alice"); err != nil {
		t.Fatalf("DeleteCpiTenant failed: %v", err)
	}
	recreated, err := svc.CreateCpiTenant(ctx, tenant.Definition{
		Name:          "p7-bind-tenant",
		CfApiEndpoint: cfSrv.srv.URL,
		CfOrg:         orgA,
		CfSpace:       spaceA,
	}, "alice", false)
	if err != nil || recreated.Resource == nil {
		t.Fatalf("recreate failed: %v", err)
	}
	tenantID := recreated.Resource.ID

	// 4. ApplyBootstrap succeeds and reaches ready.
	jobID, err := svc.ApplyBootstrap(ctx, recreated.Resource.Name, tok)
	if err != nil {
		t.Fatalf("ApplyBootstrap failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var job db.TenantBootstrapJob
	for time.Now().Before(deadline) {
		if err := database.First(&job, jobID).Error; err == nil && job.State != lifecycle.JobRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	var gotReady db.CpiTenant
	if err := database.First(&gotReady, tenantID).Error; err != nil {
		t.Fatalf("reload tenant %d: %v", tenantID, err)
	}
	if gotReady.LifecycleState != lifecycle.TenantReady {
		t.Fatalf("expected LifecycleState=ready, got %s (job=%s err=%q)", gotReady.LifecycleState, job.State, job.ErrorDetail)
	}

	// 5. UpdateCpiTenant updates labels with revision CAS without touching CF identity,
	//    and rejects any attempt to mutate CF identity with CF_IDENTITY_IMMUTABLE.
	baseDef := tenant.Definition{
		Name:          "p7-bind-tenant",
		CfApiEndpoint: cfSrv.srv.URL,
		CfOrg:         orgA,
		CfSpace:       spaceA,
		Labels:        map[string]string{"env": "prod"},
	}
	upd, err := svc.UpdateCpiTenant(ctx, "p7-bind-tenant", resource.WriteOptions{HasBaseRev: true, BaseRevision: 1}, baseDef, "bob")
	if err != nil || upd.Resource == nil || upd.Resource.Revision != 2 || upd.Resource.Labels["env"] != "prod" {
		t.Fatalf("UpdateCpiTenant failed: %v %+v", err, upd)
	}
	if _, err := svc.UpdateCpiTenant(ctx, "p7-bind-tenant", resource.WriteOptions{HasBaseRev: true, BaseRevision: 1}, baseDef, "bob"); !errors.Is(err, ErrTenantRevisionConflict) {
		t.Fatalf("stale baseRevision must return ErrTenantRevisionConflict, got %v", err)
	}
	badCF := baseDef
	badCF.CfOrg = orgB
	if immRes, err := svc.UpdateCpiTenant(ctx, "p7-bind-tenant", resource.WriteOptions{HasBaseRev: true, BaseRevision: 2}, badCF, "bob"); !errors.Is(err, ErrTenantInvalid) || !hasIssueCode(immRes.Violations, tenant.IssueCfIdentityImmutable) {
		t.Fatalf("changing cfSpace must fail with CF_IDENTITY_IMMUTABLE, got err=%v violations=%+v", err, immRes.Violations)
	}
	var gotFinal db.CpiTenant
	if err := database.First(&gotFinal, tenantID).Error; err != nil {
		t.Fatal(err)
	}
	if gotFinal.CfApiEndpoint != cfSrv.srv.URL || gotFinal.CfOrg != orgA || gotFinal.CfSpace != spaceA || gotFinal.LifecycleState != lifecycle.TenantReady {
		t.Fatalf("label update must never mutate CF identity or lifecycle state: %+v", gotFinal)
	}
}

// TestP7_CreateTenantDuplicateNameWithLabels_Deterministic verifies P7-R2-M1:
// posting a duplicate tenant name with labels never flips randomly between 400
// and 409 due to Go map iteration order in pkg/topology.newResolver:
//   - duplicate name + labels that violate I4 → deterministically Stage 2 (400 / dryRun violations)
//   - duplicate name + valid non-conflicting labels → deterministically Stage 3 (409 ErrTenantNameExists)
func TestP7_CreateTenantDuplicateNameWithLabels_Deterministic(t *testing.T) {
	database := newTestDB(t)
	if err := database.AutoMigrate(&db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}, &db.DeliveryRule{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	ctx := context.Background()
	l, _ := zap.NewDevelopment()
	svc := &Service{DB: database, Logger: l.Sugar()}

	const (
		orgA   = "11111111-1111-1111-1111-111111111111"
		orgB   = "22222222-2222-2222-2222-222222222222"
		spaceA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	)
	if _, err := svc.CreateCpiTenant(ctx, tenant.Definition{
		Name:          "dev-a",
		CfApiEndpoint: "https://api.cf.example.com",
		CfOrg:         orgA,
		CfSpace:       spaceA,
	}, "alice", false); err != nil {
		t.Fatalf("create dev-a: %v", err)
	}
	if _, err := svc.CreateTopology(ctx, db.TopologyDefinition{
		Name:          "main-topo",
		TransportMode: db.TransportModeDirect,
		Stages: []db.TopologyStage{
			{Name: "dev", Members: db.TopologyMembers{Tenants: []string{"dev-a"}}},
			{Name: "prod", Upstream: "dev", Members: db.TopologyMembers{Selector: map[string]string{"env": "prod"}}},
		},
	}, "alice", false); err != nil {
		t.Fatalf("create topology: %v", err)
	}

	// Case 1: duplicate name + labels violating I4 (explicitly in "dev" AND selector matches "prod").
	// Stage 2 (400 I4) must deterministically precede Stage 3 (409) in both dryRun and apply.
	dupViolatingI4 := tenant.Definition{
		Name:          "dev-a",
		Labels:        map[string]string{"env": "prod"},
		CfApiEndpoint: "https://api.cf.example.com",
		CfOrg:         orgB,
		CfSpace:       spaceA,
	}
	// Case 2: duplicate name + non-conflicting labels → Stage 2 clean, Stage 3 deterministically returns 409.
	dupValidLabels := tenant.Definition{
		Name:          "dev-a",
		Labels:        map[string]string{"env": "staging"},
		CfApiEndpoint: "https://api.cf.example.com",
		CfOrg:         orgB,
		CfSpace:       spaceA,
	}
	for i := 0; i < 20; i++ {
		if res, err := svc.CreateCpiTenant(ctx, dupViolatingI4, "bob", true); err != nil || len(res.Violations) == 0 {
			t.Fatalf("iter %d dry=true I4: want 0 err with I4 violation, got err=%v violations=%+v", i, err, res.Violations)
		}
		if res, err := svc.CreateCpiTenant(ctx, dupViolatingI4, "bob", false); !errors.Is(err, ErrTenantInvalid) || len(res.Violations) == 0 {
			t.Fatalf("iter %d dry=false I4: want ErrTenantInvalid with I4 violation, got err=%v violations=%+v", i, err, res.Violations)
		}
		for _, dry := range []bool{true, false} {
			if res, err := svc.CreateCpiTenant(ctx, dupValidLabels, "bob", dry); !errors.Is(err, ErrTenantNameExists) {
				t.Fatalf("iter %d dry=%v valid labels: want ErrTenantNameExists (409), got err=%v violations=%+v", i, dry, err, res.Violations)
			}
		}
	}
}
