package migration

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/internal/testpg"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"

	"gorm.io/gorm"
)

var pgServer *testpg.Server

func TestMain(m *testing.M) {
	var err error
	pgServer, err = testpg.Start()
	if err != nil {
		fmt.Printf("FATAL: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	pgServer.Stop()
	os.Exit(code)
}

func setupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.TenantBootstrapJob{}, &db.DataMigration{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	database.Exec("ALTER TABLE cpi_tenants ADD COLUMN tms_node_registration_status TEXT DEFAULT 'missing'")
	database.Exec("ALTER TABLE cpi_tenants ADD COLUMN central_tms_context_id INTEGER")
	return database
}

func TestP0TmsStateBackfill(t *testing.T) {
	database := setupTestDB(t)

	tenants := []db.CpiTenant{
		{Name: "ready-tms", CfApiEndpoint: "https://a", CfOrg: "org1", LifecycleState: lifecycle.TenantReady},
		{Name: "configured-tms", CfApiEndpoint: "https://a", CfOrg: "org2", LifecycleState: lifecycle.TenantConfigured},
		{Name: "registering", CfApiEndpoint: "https://a", CfOrg: "org3", LifecycleState: lifecycle.TenantConfigured},
		{Name: "no-tms", CfApiEndpoint: "https://a", CfOrg: "org4", LifecycleState: lifecycle.TenantReady},
		{Name: "draft-no-tms", CfApiEndpoint: "https://a", CfOrg: "org5", LifecycleState: lifecycle.TenantDraft},
		{Name: "not-ready", CfApiEndpoint: "https://a", CfOrg: "org6", LifecycleState: "not_ready"},
		{Name: "bootstrap-failed", CfApiEndpoint: "https://a", CfOrg: "org7", LifecycleState: lifecycle.TenantConfigured},
		{Name: "node-pending", CfApiEndpoint: "https://a", CfOrg: "org8", LifecycleState: lifecycle.TenantConfigured},
	}
	for i := range tenants {
		if err := database.Create(&tenants[i]).Error; err != nil {
			t.Fatalf("create tenant %q: %v", tenants[i].Name, err)
		}
	}
	database.Exec("UPDATE cpi_tenants SET tms_node_registration_status = 'ready' WHERE name IN ('ready-tms', 'configured-tms')")
	database.Exec("UPDATE cpi_tenants SET tms_node_registration_status = 'registering' WHERE name = 'registering'")
	database.Exec("UPDATE cpi_tenants SET tms_extension_state = 'bootstrap_failed' WHERE name = 'bootstrap-failed'")
	database.Exec("UPDATE cpi_tenants SET tms_extension_state = 'node_pending' WHERE name = 'node-pending'")

	if err := p0TmsStateBackfill(database); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	expect := map[string]lifecycle.TmsExtensionState{
		"ready-tms":        lifecycle.TmsBootstrapped,
		"configured-tms":   lifecycle.TmsNodeConfirmed,
		"registering":      lifecycle.TmsNodeConfirmed,
		"no-tms":           lifecycle.TmsNotStarted,
		"draft-no-tms":     lifecycle.TmsNotStarted,
		"not-ready":        lifecycle.TmsNotStarted,
		"bootstrap-failed": lifecycle.TmsNodeConfirmed,
		"node-pending":     lifecycle.TmsNodeConfirmed,
	}
	for name, want := range expect {
		var tenant db.CpiTenant
		if err := database.Where("name = ?", name).First(&tenant).Error; err != nil {
			t.Fatalf("load %q: %v", name, err)
		}
		if tenant.TmsExtensionState != want {
			t.Errorf("tenant %q: TmsExtensionState = %q, want %q", name, tenant.TmsExtensionState, want)
		}
	}

	var notReady db.CpiTenant
	if err := database.Where("name = 'not-ready'").First(&notReady).Error; err != nil {
		t.Fatalf("load not-ready: %v", err)
	}
	if notReady.LifecycleState != lifecycle.TenantConfigured {
		t.Errorf("not-ready LifecycleState = %q, want %q", notReady.LifecycleState, lifecycle.TenantConfigured)
	}
}

func TestP0TmsStateBackfill_Idempotent(t *testing.T) {
	database := setupTestDB(t)

	tenant := db.CpiTenant{Name: "idempotent", LifecycleState: lifecycle.TenantReady}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	database.Exec("UPDATE cpi_tenants SET tms_node_registration_status = 'ready' WHERE id = ?", tenant.ID)

	for i := 0; i < 2; i++ {
		if err := p0TmsStateBackfill(database); err != nil {
			t.Fatalf("backfill run %d: %v", i+1, err)
		}
	}

	var got db.CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.TmsExtensionState != lifecycle.TmsBootstrapped {
		t.Errorf("TmsExtensionState = %q after double run, want %q", got.TmsExtensionState, lifecycle.TmsBootstrapped)
	}
}

func TestRun_SkipsAlreadyApplied(t *testing.T) {
	database := setupTestDB(t)

	if err := Run(database); err != nil {
		t.Fatalf("first run: %v", err)
	}

	var count int64
	database.Model(&db.DataMigration{}).Count(&count)
	if count == 0 {
		t.Fatal("expected at least one migration record")
	}

	if err := Run(database); err != nil {
		t.Fatalf("second run: %v", err)
	}

	var count2 int64
	database.Model(&db.DataMigration{}).Count(&count2)
	if count2 != count {
		t.Errorf("migration count changed: %d → %d", count, count2)
	}
}

func TestRun_FreshDB(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.TenantBootstrapJob{}, &db.DataMigration{}, &db.CentralTmsContext{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := Run(database); err != nil {
		t.Fatalf("Run on fresh DB: %v", err)
	}
}

func TestP2DropLegacyTopologyColumns(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(
		&db.CpiTenant{}, &db.DeliveryRule{}, &db.DeliveryRequest{}, &db.ArtifactTenantOperation{},
		&db.TenantBootstrapJob{}, &db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}, &db.DataMigration{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	for _, stmt := range []string{
		`ALTER TABLE delivery_rules ADD COLUMN source_tenant_id INTEGER`,
		`ALTER TABLE delivery_rules ADD COLUMN target_nodes TEXT`,
		`ALTER TABLE delivery_rules ADD COLUMN target_routes TEXT`,
		`ALTER TABLE cpi_tenants ADD COLUMN "group" TEXT DEFAULT ''`,
		`CREATE TABLE included_tenants (delivery_rule_id INTEGER, cpi_tenant_id INTEGER)`,
		`CREATE TABLE excluded_tenants (delivery_rule_id INTEGER, cpi_tenant_id INTEGER)`,
	} {
		if err := database.Exec(stmt).Error; err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	tenant := db.CpiTenant{Name: "hist-src", CfApiEndpoint: "https://a", CfOrg: "org-hist", LifecycleState: lifecycle.TenantReady}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	rule := db.DeliveryRule{Name: "hist-rule", VersionPattern: "1.*.*", Active: true}
	if err := database.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	dr := db.DeliveryRequest{
		Name:            "historical-dr",
		SourceTenantID:  tenant.ID,
		DeliveryRuleID:  rule.ID,
		AggregateStatus: lifecycle.AggDeployed,
	}
	if err := database.Create(&dr).Error; err != nil {
		t.Fatal(err)
	}
	op := db.ArtifactTenantOperation{
		DeliveryRequestID:      dr.ID,
		TenantID:               tenant.ID,
		ArtifactTechID:         "iflow-hist",
		ArtifactVersion:        "1.0.0",
		TransportRequestNumber: "TR-HIST-1",
	}
	if err := database.Create(&op).Error; err != nil {
		t.Fatal(err)
	}

	m := database.Migrator()
	for _, col := range []string{"source_tenant_id", "target_nodes", "target_routes"} {
		if !m.HasColumn("delivery_rules", col) {
			t.Fatalf("precondition failed: delivery_rules.%s should exist before migration", col)
		}
	}
	if !m.HasColumn("cpi_tenants", "group") {
		t.Fatalf("precondition failed: cpi_tenants.group should exist before migration")
	}

	for i := 0; i < 2; i++ {
		if err := p2DropLegacyTopologyColumns(database); err != nil {
			t.Fatalf("p2DropLegacyTopologyColumns run %d: %v", i+1, err)
		}
	}

	for _, col := range []string{"source_tenant_id", "target_nodes", "target_routes"} {
		if m.HasColumn("delivery_rules", col) {
			t.Errorf("delivery_rules.%s should be dropped", col)
		}
	}
	for _, tbl := range []string{"included_tenants", "excluded_tenants"} {
		if m.HasTable(tbl) {
			t.Errorf("table %s should be dropped", tbl)
		}
	}
	if m.HasColumn("cpi_tenants", "group") {
		t.Errorf("cpi_tenants.group should be dropped")
	}

	var gotDR db.DeliveryRequest
	if err := database.First(&gotDR, dr.ID).Error; err != nil {
		t.Fatalf("historical DR lost: %v", err)
	}
	if gotDR.DeliveryRuleID != rule.ID || gotDR.SourceTenantID != tenant.ID || gotDR.ResolvedTopology != nil {
		t.Fatalf("historical DR altered: %+v", gotDR)
	}
	var gotOp db.ArtifactTenantOperation
	if err := database.First(&gotOp, op.ID).Error; err != nil {
		t.Fatalf("historical op lost: %v", err)
	}
	if gotOp.TenantID != tenant.ID || gotOp.TransportRequestNumber != "TR-HIST-1" {
		t.Fatalf("historical op altered: %+v", gotOp)
	}
}

func TestP5DropLegacyBootstrapColumns(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.TenantBootstrapJob{}, &db.DataMigration{}, &db.DeliveryRule{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	for _, stmt := range []string{
		`ALTER TABLE cpi_tenants ADD COLUMN central_tms_context_id INTEGER`,
		`ALTER TABLE cpi_tenants ADD COLUMN tms_node_registration_status TEXT DEFAULT 'missing'`,
		`ALTER TABLE tenant_bootstrap_jobs ADD COLUMN permission_findings TEXT`,
		`ALTER TABLE tenant_bootstrap_jobs ADD COLUMN central_registration TEXT`,
	} {
		if err := database.Exec(stmt).Error; err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	tenant := db.CpiTenant{
		Name:           "p5-legacy",
		CfApiEndpoint:  "https://cf.example",
		CfOrg:          "org-p5",
		LifecycleState: lifecycle.TenantReady,
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`UPDATE cpi_tenants SET tms_node_registration_status = 'ready' WHERE id = ?`, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if err := Run(database); err != nil {
			t.Fatalf("Run run %d: %v", i+1, err)
		}
	}

	var got db.CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.TmsExtensionState != lifecycle.TmsBootstrapped {
		t.Errorf("TmsExtensionState = %q, want %q", got.TmsExtensionState, lifecycle.TmsBootstrapped)
	}
	m := database.Migrator()
	for _, col := range []string{"central_tms_context_id", "tms_node_registration_status"} {
		if m.HasColumn(&db.CpiTenant{}, col) {
			t.Errorf("cpi_tenants.%s should be dropped", col)
		}
	}
	for _, col := range []string{"permission_findings", "central_registration"} {
		if m.HasColumn(&db.TenantBootstrapJob{}, col) {
			t.Errorf("tenant_bootstrap_jobs.%s should be dropped", col)
		}
	}
}

func TestRun_ConcurrentMultiInstance(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.TenantBootstrapJob{}, &db.DataMigration{}, &db.DeliveryRule{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	for _, stmt := range []string{
		`ALTER TABLE cpi_tenants ADD COLUMN tms_node_registration_status TEXT DEFAULT 'missing'`,
		`ALTER TABLE tenant_bootstrap_jobs ADD COLUMN permission_findings TEXT`,
	} {
		if err := database.Exec(stmt).Error; err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}

	const instances = 6
	errs := make([]error, instances)
	var wg sync.WaitGroup
	wg.Add(instances)
	for i := 0; i < instances; i++ {
		go func(idx int) {
			defer wg.Done()
			errs[idx] = Run(database)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("instance %d failed Run: %v", i, err)
		}
	}
	var count int64
	if err := database.Model(&db.DataMigration{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if int(count) != len(registry) {
		t.Fatalf("DataMigration count = %d, want %d", count, len(registry))
	}
}

func TestP7ResourceNormalization(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(
		&db.CpiTenant{}, &db.TenantBootstrapJob{}, &db.DeliveryRule{},
		&db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}, &db.DataMigration{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	t1 := db.CpiTenant{
		Name:                  "CPI Dev EU10",
		CfApiEndpoint:         "HTTPS://API.CF.EU10.HANA.ONDEMAND.COM/",
		CfOrg:                 "11111111-2222-3333-4444-AAAAAAAAAAAA",
		CfSpace:               "55555555-6666-7777-8888-BBBBBBBBBBBB",
		LifecycleState:        lifecycle.TenantReady,
		PirApiDestinationName: "CPIDELIVERY_PIR_1",
	}
	t2 := db.CpiTenant{
		Name:           "cpi_qa",
		CfApiEndpoint:  "https://api.cf.eu10.hana.ondemand.com",
		CfOrg:          "22222222-2222-3333-4444-aaaaaaaaaaaa",
		CfSpace:        "66666666-6666-7777-8888-bbbbbbbbbbbb",
		LifecycleState: lifecycle.TenantDraft,
	}
	for _, ten := range []*db.CpiTenant{&t1, &t2} {
		if err := database.Create(ten).Error; err != nil {
			t.Fatalf("create tenant %q: %v", ten.Name, err)
		}
	}

	topo := db.DeliveryTopology{Name: "Prod Topology", CurrentRevision: 1}
	if err := database.Create(&topo).Error; err != nil {
		t.Fatal(err)
	}
	rev := db.DeliveryTopologyRevision{
		TopologyID:     topo.ID,
		Revision:       1,
		DefinitionHash: "hash1",
		Definition: db.TopologyDefinition{
			Name:          "Prod Topology",
			TransportMode: db.TransportModeTMS,
			Stages: []db.TopologyStage{
				{Name: "dev", Members: db.TopologyMembers{Tenants: []string{"CPI Dev EU10"}}},
				{Name: "qa", Upstream: "dev", Members: db.TopologyMembers{Tenants: []string{"cpi_qa"}, Exclude: []string{"CPI Dev EU10"}}},
			},
		},
	}
	if err := database.Create(&rev).Error; err != nil {
		t.Fatal(err)
	}

	rule := db.DeliveryRule{Name: "Main Rule", VersionPattern: "1.*", TopologyID: &topo.ID}
	if err := database.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if err := Run(database); err != nil {
			t.Fatalf("Run run %d: %v", i+1, err)
		}
	}

	var got1, got2 db.CpiTenant
	database.First(&got1, t1.ID)
	database.First(&got2, t2.ID)
	if got1.Name != "cpi-dev-eu10" || got1.CfApiEndpoint != "https://api.cf.eu10.hana.ondemand.com" || got1.CfOrg != "11111111-2222-3333-4444-aaaaaaaaaaaa" || got1.Revision != 1 {
		t.Fatalf("got1 unexpected: %+v", got1)
	}
	if got2.Name != "cpi-qa" || got2.LifecycleState != lifecycle.TenantConfigured {
		t.Fatalf("got2 unexpected: %+v", got2)
	}

	var gotRule db.DeliveryRule
	database.First(&gotRule, rule.ID)
	if gotRule.Name != "main-rule" || gotRule.Revision != 1 {
		t.Fatalf("gotRule unexpected: %+v", gotRule)
	}

	var gotTopo db.DeliveryTopology
	database.First(&gotTopo, topo.ID)
	if gotTopo.Name != "prod-topology" {
		t.Fatalf("gotTopo.Name = %q, want prod-topology", gotTopo.Name)
	}
	var gotRev db.DeliveryTopologyRevision
	database.First(&gotRev, rev.ID)
	if gotRev.Definition.Name != "prod-topology" ||
		gotRev.Definition.Stages[0].Members.Tenants[0] != "cpi-dev-eu10" ||
		gotRev.Definition.Stages[1].Members.Tenants[0] != "cpi-qa" ||
		gotRev.Definition.Stages[1].Members.Exclude[0] != "cpi-dev-eu10" {
		t.Fatalf("topology revision not synced: %+v", gotRev.Definition)
	}
	if wantHash := topology.Hash(gotRev.Definition); gotRev.DefinitionHash != wantHash {
		t.Fatalf("DefinitionHash = %q, want recomputed hash %q (P7-H1)", gotRev.DefinitionHash, wantHash)
	}
}
