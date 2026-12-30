package db

import (
	"sync"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"

	"gorm.io/gorm"
)

func setupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&CpiTenant{}, &TenantBootstrapJob{}, &DataMigration{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Add legacy columns that are no longer in the struct but still read by migrations.
	// In production these columns already exist; AutoMigrate doesn't drop them.
	// Fresh databases do NOT have these columns — see TestRunDataMigrations_FreshDB.
	database.Exec("ALTER TABLE cpi_tenants ADD COLUMN tms_node_registration_status TEXT DEFAULT 'missing'")
	database.Exec("ALTER TABLE cpi_tenants ADD COLUMN central_tms_context_id INTEGER")
	return database
}

func TestP0TmsStateBackfill(t *testing.T) {
	database := setupTestDB(t)

	// Seed tenants covering every backfill branch.
	// TmsNodeRegistrationStatus is no longer on the struct (L19), so we set it via raw SQL.
	tenants := []CpiTenant{
		{Name: "ready-tms", CfApiEndpoint: "https://a", CfOrg: "org1", LifecycleState: lifecycle.TenantReady},
		{Name: "configured-tms", CfApiEndpoint: "https://a", CfOrg: "org2", LifecycleState: lifecycle.TenantConfigured},
		{Name: "registering", CfApiEndpoint: "https://a", CfOrg: "org3", LifecycleState: lifecycle.TenantConfigured},
		{Name: "no-tms", CfApiEndpoint: "https://a", CfOrg: "org4", LifecycleState: lifecycle.TenantReady},
		{Name: "draft-no-tms", CfApiEndpoint: "https://a", CfOrg: "org5", LifecycleState: lifecycle.TenantDraft},
		// L11: seed tenants with old states that the merge steps (5-7) should handle.
		{Name: "not-ready", CfApiEndpoint: "https://a", CfOrg: "org6", LifecycleState: "not_ready"},
		{Name: "bootstrap-failed", CfApiEndpoint: "https://a", CfOrg: "org7", LifecycleState: lifecycle.TenantConfigured},
		{Name: "node-pending", CfApiEndpoint: "https://a", CfOrg: "org8", LifecycleState: lifecycle.TenantConfigured},
	}
	for i := range tenants {
		if err := database.Create(&tenants[i]).Error; err != nil {
			t.Fatalf("create tenant %q: %v", tenants[i].Name, err)
		}
	}
	// Set TmsNodeRegistrationStatus via raw SQL (column exists in DB, not in struct).
	database.Exec("UPDATE cpi_tenants SET tms_node_registration_status = 'ready' WHERE name IN ('ready-tms', 'configured-tms')")
	database.Exec("UPDATE cpi_tenants SET tms_node_registration_status = 'registering' WHERE name = 'registering'")
	// Set old TMS states for merge step tests (L11).
	database.Exec("UPDATE cpi_tenants SET tms_extension_state = 'bootstrap_failed' WHERE name = 'bootstrap-failed'")
	database.Exec("UPDATE cpi_tenants SET tms_extension_state = 'node_pending' WHERE name = 'node-pending'")

	// Run backfill.
	if err := p0TmsStateBackfill(database); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	// Verify results.
	expect := map[string]lifecycle.TmsExtensionState{
		"ready-tms":        lifecycle.TmsBootstrapped,
		"configured-tms":   lifecycle.TmsNodeConfirmed,
		"registering":      lifecycle.TmsNodeConfirmed,
		"no-tms":           lifecycle.TmsNotStarted,
		"draft-no-tms":     lifecycle.TmsNotStarted,
		"not-ready":        lifecycle.TmsNotStarted,    // step 5: not_ready has no TMS node
		"bootstrap-failed": lifecycle.TmsNodeConfirmed, // step 6
		"node-pending":     lifecycle.TmsNodeConfirmed, // step 7
	}
	for name, want := range expect {
		var tenant CpiTenant
		if err := database.Where("name = ?", name).First(&tenant).Error; err != nil {
			t.Fatalf("load %q: %v", name, err)
		}
		if tenant.TmsExtensionState != want {
			t.Errorf("tenant %q: TmsExtensionState = %q, want %q", name, tenant.TmsExtensionState, want)
		}
	}

	// Verify lifecycle merge: not_ready → configured.
	var notReady CpiTenant
	if err := database.Where("name = 'not-ready'").First(&notReady).Error; err != nil {
		t.Fatalf("load not-ready: %v", err)
	}
	if notReady.LifecycleState != lifecycle.TenantConfigured {
		t.Errorf("not-ready LifecycleState = %q, want %q", notReady.LifecycleState, lifecycle.TenantConfigured)
	}
}

func TestP0TmsStateBackfill_Idempotent(t *testing.T) {
	database := setupTestDB(t)

	tenant := CpiTenant{
		Name:           "idempotent",
		LifecycleState: lifecycle.TenantReady,
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	// Set TmsNodeRegistrationStatus via raw SQL (column exists in DB, not in struct).
	database.Exec("UPDATE cpi_tenants SET tms_node_registration_status = 'ready' WHERE id = ?", tenant.ID)

	// Run twice.
	for i := 0; i < 2; i++ {
		if err := p0TmsStateBackfill(database); err != nil {
			t.Fatalf("backfill run %d: %v", i+1, err)
		}
	}

	var got CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.TmsExtensionState != lifecycle.TmsBootstrapped {
		t.Errorf("TmsExtensionState = %q after double run, want %q", got.TmsExtensionState, lifecycle.TmsBootstrapped)
	}
}

func TestRunDataMigrations_SkipsAlreadyApplied(t *testing.T) {
	database := setupTestDB(t)

	// First run should apply.
	if err := RunDataMigrations(database); err != nil {
		t.Fatalf("first run: %v", err)
	}

	var count int64
	database.Model(&DataMigration{}).Count(&count)
	if count == 0 {
		t.Fatal("expected at least one migration record")
	}

	// Second run should be a no-op.
	if err := RunDataMigrations(database); err != nil {
		t.Fatalf("second run: %v", err)
	}

	var count2 int64
	database.Model(&DataMigration{}).Count(&count2)
	if count2 != count {
		t.Errorf("migration count changed: %d → %d", count, count2)
	}
}

// TestRunDataMigrations_FreshDB verifies that a brand-new database (only
// AutoMigrate, no legacy columns) can start successfully. The R6 bug was that
// p0TmsStateBackfill steps 1–3 referenced the removed tms_node_registration_status
// column, panicking on fresh environments.
func TestRunDataMigrations_FreshDB(t *testing.T) {
	database := pgServer.NewDatabase(t)
	// Only AutoMigrate — do NOT add legacy columns. This is what a fresh
	// environment looks like.
	if err := database.AutoMigrate(&CpiTenant{}, &TenantBootstrapJob{}, &DataMigration{}, &CentralTmsContext{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := RunDataMigrations(database); err != nil {
		t.Fatalf("RunDataMigrations on fresh DB: %v", err)
	}
}

func TestP2DropLegacyTopologyColumns(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(
		&CpiTenant{}, &DeliveryRule{}, &DeliveryRequest{}, &ArtifactTenantOperation{},
		&TenantBootstrapJob{}, &DeliveryTopology{}, &DeliveryTopologyRevision{}, &DataMigration{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	// Simulate legacy pre-P2 columns and join tables.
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

	// Seed a tenant, rule, historical DR (no execution plan) and op.
	tenant := CpiTenant{Name: "hist-src", CfApiEndpoint: "https://a", CfOrg: "org-hist", LifecycleState: lifecycle.TenantReady}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	rule := DeliveryRule{Name: "hist-rule", VersionPattern: "1.*.*", Active: true}
	if err := database.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}
	dr := DeliveryRequest{
		Name:            "historical-dr",
		SourceTenantID:  tenant.ID,
		DeliveryRuleID:  rule.ID,
		AggregateStatus: lifecycle.AggDeployed,
	}
	if err := database.Create(&dr).Error; err != nil {
		t.Fatal(err)
	}
	op := ArtifactTenantOperation{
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

	// Run twice to verify idempotency.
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

	// Historical DR, rule, tenant, and op remain intact.
	var gotDR DeliveryRequest
	if err := database.First(&gotDR, dr.ID).Error; err != nil {
		t.Fatalf("historical DR lost: %v", err)
	}
	if gotDR.DeliveryRuleID != rule.ID || gotDR.SourceTenantID != tenant.ID || gotDR.ResolvedTopology != nil {
		t.Fatalf("historical DR altered: %+v", gotDR)
	}
	var gotOp ArtifactTenantOperation
	if err := database.First(&gotOp, op.ID).Error; err != nil {
		t.Fatalf("historical op lost: %v", err)
	}
	if gotOp.TenantID != tenant.ID || gotOp.TransportRequestNumber != "TR-HIST-1" {
		t.Fatalf("historical op altered: %+v", gotOp)
	}
}

func TestCpiTenant_IsOnboarded(t *testing.T) {
	tests := []struct {
		name   string
		tenant CpiTenant
		want   bool
	}{
		{"ready with dest", CpiTenant{LifecycleState: lifecycle.TenantReady, PirApiDestinationName: "CPIDELIVERY_PIR_1"}, true},
		{"ready no dest", CpiTenant{LifecycleState: lifecycle.TenantReady}, true},
		{"not ready with dest", CpiTenant{LifecycleState: lifecycle.TenantConfigured, PirApiDestinationName: "CPIDELIVERY_PIR_1"}, false},
		{"draft", CpiTenant{LifecycleState: lifecycle.TenantDraft}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.tenant.IsOnboarded(); got != tt.want {
				t.Errorf("IsOnboarded() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCpiTenant_IsTmsReady(t *testing.T) {
	tests := []struct {
		name   string
		tenant CpiTenant
		want   bool
	}{
		{"ready", CpiTenant{TmsExtensionState: lifecycle.TmsBootstrapped}, true},
		{"not started", CpiTenant{TmsExtensionState: lifecycle.TmsNotStarted}, false},
		{"confirmed", CpiTenant{TmsExtensionState: lifecycle.TmsNodeConfirmed}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.tenant.IsTmsReady(); got != tt.want {
				t.Errorf("IsTmsReady() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestP5DropLegacyBootstrapColumns verifies that p0_tms_state_backfill runs
// BEFORE p5_drop_legacy_bootstrap_columns drops tms_node_registration_status,
// all 4 orphan P0 columns are dropped cleanly, and repeat runs are idempotent.
func TestP5DropLegacyBootstrapColumns(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&CpiTenant{}, &TenantBootstrapJob{}, &DataMigration{}, &DeliveryRule{}); err != nil {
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

	tenant := CpiTenant{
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

	// Run full registry twice: p0 backfill must execute before p5 drops the columns.
	for i := 0; i < 2; i++ {
		if err := RunDataMigrations(database); err != nil {
			t.Fatalf("RunDataMigrations run %d: %v", i+1, err)
		}
	}

	var got CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.TmsExtensionState != lifecycle.TmsBootstrapped {
		t.Fatalf("TmsExtensionState = %q, want %q (p0 backfill must run before p5 drop)", got.TmsExtensionState, lifecycle.TmsBootstrapped)
	}

	m := database.Migrator()
	for _, col := range []string{"central_tms_context_id", "tms_node_registration_status"} {
		if m.HasColumn(&CpiTenant{}, col) {
			t.Errorf("cpi_tenants.%s should have been dropped", col)
		}
	}
	for _, col := range []string{"permission_findings", "central_registration"} {
		if m.HasColumn(&TenantBootstrapJob{}, col) {
			t.Errorf("tenant_bootstrap_jobs.%s should have been dropped", col)
		}
	}
}

// TestRunDataMigrations_ConcurrentMultiInstance verifies P0 L7: multiple app
// instances racing RunDataMigrations on startup serialize cleanly on real
// PostgreSQL without primary-key collisions or DDL errors.
func TestRunDataMigrations_ConcurrentMultiInstance(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&CpiTenant{}, &TenantBootstrapJob{}, &DataMigration{}, &DeliveryRule{}); err != nil {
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
			errs[idx] = RunDataMigrations(database)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("instance %d failed RunDataMigrations: %v", i, err)
		}
	}
	var count int64
	if err := database.Model(&DataMigration{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if int(count) != len(registry) {
		t.Fatalf("DataMigration count = %d, want %d", count, len(registry))
	}
}

func TestP7ResourceNormalization(t *testing.T) {
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(
		&CpiTenant{}, &TenantBootstrapJob{}, &DeliveryRule{},
		&DeliveryTopology{}, &DeliveryTopologyRevision{}, &DataMigration{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	t1 := CpiTenant{
		Name:                  "CPI Dev EU10",
		CfApiEndpoint:         "HTTPS://API.CF.EU10.HANA.ONDEMAND.COM/",
		CfOrg:                 "11111111-2222-3333-4444-AAAAAAAAAAAA",
		CfSpace:               "55555555-6666-7777-8888-BBBBBBBBBBBB",
		LifecycleState:        lifecycle.TenantReady,
		PirApiDestinationName: "CPIDELIVERY_PIR_1",
	}
	t2 := CpiTenant{
		Name:           "cpi_qa",
		CfApiEndpoint:  "https://api.cf.eu10.hana.ondemand.com",
		CfOrg:          "22222222-2222-3333-4444-aaaaaaaaaaaa",
		CfSpace:        "66666666-6666-7777-8888-bbbbbbbbbbbb",
		LifecycleState: lifecycle.TenantDraft,
	}
	for _, ten := range []*CpiTenant{&t1, &t2} {
		if err := database.Create(ten).Error; err != nil {
			t.Fatalf("create tenant %q: %v", ten.Name, err)
		}
	}

	topo := DeliveryTopology{Name: "Prod Topology", CurrentRevision: 1}
	if err := database.Create(&topo).Error; err != nil {
		t.Fatal(err)
	}
	rev := DeliveryTopologyRevision{
		TopologyID:     topo.ID,
		Revision:       1,
		DefinitionHash: "hash1",
		Definition: TopologyDefinition{
			Name:          "Prod Topology",
			TransportMode: TransportModeTMS,
			Stages: []TopologyStage{
				{Name: "dev", Members: TopologyMembers{Tenants: []string{"CPI Dev EU10"}}},
				{Name: "qa", Upstream: "dev", Members: TopologyMembers{Tenants: []string{"cpi_qa"}, Exclude: []string{"CPI Dev EU10"}}},
			},
		},
	}
	if err := database.Create(&rev).Error; err != nil {
		t.Fatal(err)
	}

	rule := DeliveryRule{Name: "Main Rule", VersionPattern: "1.*", TopologyID: &topo.ID}
	if err := database.Create(&rule).Error; err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if err := RunDataMigrations(database); err != nil {
			t.Fatalf("RunDataMigrations run %d: %v", i+1, err)
		}
	}

	var got1, got2 CpiTenant
	database.First(&got1, t1.ID)
	database.First(&got2, t2.ID)
	if got1.Name != "cpi-dev-eu10" || got1.CfApiEndpoint != "https://api.cf.eu10.hana.ondemand.com" || got1.CfOrg != "11111111-2222-3333-4444-aaaaaaaaaaaa" || got1.Revision != 1 {
		t.Fatalf("got1 unexpected: %+v", got1)
	}
	if got2.Name != "cpi-qa" || got2.LifecycleState != lifecycle.TenantConfigured {
		t.Fatalf("got2 unexpected: %+v", got2)
	}

	var gotRule DeliveryRule
	database.First(&gotRule, rule.ID)
	if gotRule.Name != "main-rule" || gotRule.Revision != 1 {
		t.Fatalf("gotRule unexpected: %+v", gotRule)
	}

	var gotTopo DeliveryTopology
	database.First(&gotTopo, topo.ID)
	if gotTopo.Name != "prod-topology" {
		t.Fatalf("gotTopo.Name = %q, want prod-topology", gotTopo.Name)
	}
	var gotRev DeliveryTopologyRevision
	database.First(&gotRev, rev.ID)
	if gotRev.Definition.Name != "prod-topology" ||
		gotRev.Definition.Stages[0].Members.Tenants[0] != "cpi-dev-eu10" ||
		gotRev.Definition.Stages[1].Members.Tenants[0] != "cpi-qa" ||
		gotRev.Definition.Stages[1].Members.Exclude[0] != "cpi-dev-eu10" {
		t.Fatalf("topology revision not synced: %+v", gotRev.Definition)
	}
}
