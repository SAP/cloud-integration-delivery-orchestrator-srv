package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/consts"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/internal/testpg"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cas"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cf"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cpi"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/env"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tms"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

var (
	pgServer *testpg.Server
	testDB   *gorm.DB
)

func TestMain(m *testing.M) {
	var err error
	pgServer, err = testpg.Start()
	if err != nil {
		fmt.Printf("FATAL: %v\n", err)
		os.Exit(1)
	}

	testDB, err = pgServer.OpenDefault()
	if err != nil {
		pgServer.Stop()
		fmt.Printf("FATAL: failed to initialize gorm: %v\n", err)
		os.Exit(1)
	}

	if err := testDB.AutoMigrate(
		&db.CpiTenant{},
		&db.CentralTmsContext{},
		&db.DeliveryRule{},
		&db.VersionCompareSnapshot{},
		&db.VersionCompareIncludedPackage{},
		&db.DeliveryRequest{},
		&db.ArtifactTenantOperation{},
		&db.Condition{},
		&db.GitArtifactSnapshot{},
		&db.TenantBootstrapJob{},
		&db.DataMigration{},
		&db.DeliveryTopology{},
		&db.DeliveryTopologyRevision{},
	); err != nil {
		pgServer.Stop()
		fmt.Printf("FATAL: failed to migrate: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()
	pgServer.Stop()
	os.Exit(code)
}

// testServiceOpts holds optional dependencies for building a test Service.
type testServiceOpts struct {
	tms          tms.TransportService
	cas          cas.CasService
	notifier     Notifier
	getUserEmail func(ctx context.Context, userID string) (string, error)
}

// --- Mock providers that satisfy TmsProvider / CpiProvider / CasProvider ---

type mockTmsProvider struct {
	client         tms.TransportService
	reconfigureErr error // when set, Reconfigure returns this without running commit

	// db, when set, lets Get report the live CentralTmsContext generation —
	// mirroring the real manager, whose cached generation equals the DB row it
	// cold-loaded from. Tests that exercise the L20 version check wire this to the
	// same DB the service uses; left nil, Get reports generation 0.
	db *gorm.DB
}

func (m *mockTmsProvider) Get(_ context.Context) (tms.TransportService, uint64, error) {
	if m.client == nil {
		return nil, 0, fmt.Errorf("TMS not configured in test")
	}
	var gen uint64
	if m.db != nil {
		var row db.CentralTmsContext
		if err := m.db.First(&row).Error; err == nil {
			gen = row.Generation
		}
	}
	return m.client, gen, nil
}
func (m *mockTmsProvider) Destination(_ context.Context) (cf.Destination, error) {
	return cf.Destination{}, fmt.Errorf("Destination not configured in test")
}
func (m *mockTmsProvider) RuntimeInfo(_ context.Context) (tms.RuntimeInfo, error) {
	if m.client == nil {
		return tms.RuntimeInfo{}, fmt.Errorf("TMS not configured in test")
	}
	return tms.RuntimeInfo{Loaded: true}, nil
}

func (m *mockTmsProvider) Reconfigure(_ context.Context, destName string, commit func(cf.Destination, time.Time) (uint64, error)) (tms.RuntimeInfo, error) {
	if m.reconfigureErr != nil {
		return tms.RuntimeInfo{}, m.reconfigureErr
	}
	if _, err := commit(cf.Destination{Name: destName}, time.Now()); err != nil {
		return tms.RuntimeInfo{}, err
	}
	return tms.RuntimeInfo{Loaded: true, DestinationName: destName}, nil
}

type mockCpiProvider struct {
	getFunc     func(ctx context.Context, tenantID uint) (cpi.IntegrationService, error)
	invalidated []uint // tenant IDs passed to Invalidate, in order
}

func (m *mockCpiProvider) Get(ctx context.Context, tenantID uint) (cpi.IntegrationService, error) {
	if m.getFunc == nil {
		return nil, fmt.Errorf("CPI not configured in test")
	}
	return m.getFunc(ctx, tenantID)
}

func (m *mockCpiProvider) Invalidate(tenantID uint) { m.invalidated = append(m.invalidated, tenantID) }

type mockCasProvider struct {
	client      cas.CasService
	invalidated []uint
}

func (m *mockCasProvider) Get(_ context.Context, _ uint) (cas.CasService, error) {
	if m.client == nil {
		return nil, fmt.Errorf("CAS not configured in test")
	}
	return m.client, nil
}

func (m *mockCasProvider) Invalidate(tenantID uint) { m.invalidated = append(m.invalidated, tenantID) }

// newTestService creates a Service wired to testDB with a given mock CPI factory function.
// It sets sensible defaults for TMS/Notifier/GetUserEmail (no-op mocks) so that
// existing tests that only care about CPI continue to work unchanged.
func newTestService(cpiGet func(ctx context.Context, tenantID uint) (cpi.IntegrationService, error), opts ...testServiceOpts) *Service {
	l, _ := zap.NewDevelopment()
	svc := &Service{
		DB:     testDB,
		Logger: l.Sugar(),
		CPI:    &mockCpiProvider{getFunc: cpiGet},
		TMS:    &mockTmsProvider{},
		CAS:    &mockCasProvider{},
	}
	if len(opts) > 0 {
		o := opts[0]
		if o.tms != nil {
			svc.TMS = &mockTmsProvider{client: o.tms}
		}
		if o.cas != nil {
			svc.CAS = &mockCasProvider{client: o.cas}
		}
		if o.notifier != nil {
			svc.Notifier = o.notifier
		}
		if o.getUserEmail != nil {
			svc.GetUserEmail = o.getUserEmail
		}
	}
	// Fallback defaults so callers that don't need these don't crash
	if svc.Notifier == nil {
		svc.Notifier = &mockNotifier{}
	}
	if svc.GetUserEmail == nil {
		svc.GetUserEmail = func(ctx context.Context, userID string) (string, error) {
			return userID + "@test.com", nil
		}
	}
	return svc
}

// --- testCleanup tracks IDs created during a test and deletes them on t.Cleanup ---

type testCleanup struct {
	t                 *testing.T
	tenantIDs         []uint
	topoIDs           []uint
	ruleIDs           []uint
	drIDs             []uint
	cleanIncludedPkgs bool // whether to clean VersionCompareIncludedPackage table
}

// newTestCleanup registers a t.Cleanup that deletes all tracked records
// in the correct order to respect FK constraints:
// conditions → ops → artifacts → DRs → snapshots → rules → topologies → tenants
// It uses Unscoped to also remove soft-deleted records.
func newTestCleanup(t *testing.T) *testCleanup {
	t.Helper()
	tc := &testCleanup{t: t}
	t.Cleanup(func() {
		// Delete included packages if flagged
		if tc.cleanIncludedPkgs {
			testDB.Unscoped().Where("1 = 1").Delete(&db.VersionCompareIncludedPackage{})
		}
		// Delete conditions, git snapshots, ops, DRs for tracked delivery requests
		if len(tc.drIDs) > 0 {
			testDB.Unscoped().Where("delivery_request_id IN ?", tc.drIDs).Delete(&db.Condition{})
			testDB.Unscoped().Where("delivery_request_id IN ?", tc.drIDs).Delete(&db.GitArtifactSnapshot{})
			testDB.Unscoped().Where("delivery_request_id IN ?", tc.drIDs).Delete(&db.ArtifactTenantOperation{})
			testDB.Unscoped().Where("id IN ?", tc.drIDs).Delete(&db.DeliveryRequest{})
		}
		// Delete snapshots for tracked rules
		if len(tc.ruleIDs) > 0 {
			testDB.Unscoped().Where("delivery_rule_id IN ?", tc.ruleIDs).Delete(&db.VersionCompareSnapshot{})
		}
		// Delete rules
		if len(tc.ruleIDs) > 0 {
			testDB.Unscoped().Where("id IN ?", tc.ruleIDs).Delete(&db.DeliveryRule{})
		}
		// Delete topologies & revisions (inside a tx so revisions are never
		// orphaned if a topology row still has an FK reference).
		if len(tc.topoIDs) > 0 {
			_ = testDB.Transaction(func(tx *gorm.DB) error {
				if err := tx.Unscoped().Where("topology_id IN ?", tc.topoIDs).Delete(&db.DeliveryTopologyRevision{}).Error; err != nil {
					return err
				}
				return tx.Unscoped().Where("id IN ?", tc.topoIDs).Delete(&db.DeliveryTopology{}).Error
			})
		}
		// Delete tenants
		if len(tc.tenantIDs) > 0 {
			testDB.Unscoped().Where("cpi_tenant_id IN ?", tc.tenantIDs).Delete(&db.GitArtifactSnapshot{})
			testDB.Unscoped().Where("id IN ?", tc.tenantIDs).Delete(&db.CpiTenant{})
		}
	})
	return tc
}

func (tc *testCleanup) trackTenant(id uint)   { tc.tenantIDs = append(tc.tenantIDs, id) }
func (tc *testCleanup) trackTopology(id uint) { tc.topoIDs = append(tc.topoIDs, id) }
func (tc *testCleanup) trackRule(id uint)     { tc.ruleIDs = append(tc.ruleIDs, id) }
func (tc *testCleanup) trackDR(id uint)       { tc.drIDs = append(tc.drIDs, id) }

// --- Mock CPI Client ---

// mockCPIClient implements cpi.IntegrationService for testing.
type mockCPIClient struct {
	packages       []cpi.CPIPackage
	packagesErr    error
	artifacts      map[string][]cpi.ArtifactCommonItem // key = packageID+artifactType or just packageID
	artifactsErr   map[string]error
	runtimeArts    []cpi.RuntimeArtifact
	runtimeArtsErr error
}

func (m *mockCPIClient) GetPackages(ctx context.Context) ([]cpi.CPIPackage, error) {
	return m.packages, m.packagesErr
}
func (m *mockCPIClient) GetPackageArtifactsByType(ctx context.Context, packageID string, artifactType consts.ArtifactType) ([]cpi.ArtifactCommonItem, error) {
	key := packageID + "/" + string(artifactType)
	if m.artifactsErr != nil {
		if e, ok := m.artifactsErr[key]; ok {
			return nil, e
		}
		// Fallback: check packageID-only key
		if e, ok := m.artifactsErr[packageID]; ok {
			return nil, e
		}
	}
	if items, ok := m.artifacts[key]; ok {
		return items, nil
	}
	// Fallback: return empty for types not explicitly mocked
	return nil, nil
}
func (m *mockCPIClient) GetRuntimeArtifacts(ctx context.Context) ([]cpi.RuntimeArtifact, error) {
	return m.runtimeArts, m.runtimeArtsErr
}
func (m *mockCPIClient) DeployArtifact(ctx context.Context, artifactID, artifactVersion string, artifactType consts.ArtifactType) (string, error) {
	return "", nil
}
func (m *mockCPIClient) RuntimeArtifact(ctx context.Context, artifactId string) (cpi.RuntimeArtifact, error) {
	return cpi.RuntimeArtifact{}, nil
}
func (m *mockCPIClient) GetDesignTimeArtifact(ctx context.Context, artifactID, version string, artifactType consts.ArtifactType) (cpi.ArtifactCommonItem, error) {
	return cpi.ArtifactCommonItem{}, nil
}
func (m *mockCPIClient) DownloadArtifactZip(ctx context.Context, artifactID, version string, artifactType consts.ArtifactType) ([]byte, error) {
	return nil, nil
}
func (m *mockCPIClient) Authenticate(ctx context.Context) error { return nil }

// mockCPIClientWithDesignTime extends the mock to return specific design-time versions.
// Used by tests that exercise checkVersionDowngradeInTenant.
type mockCPIClientWithDesignTime struct {
	mockCPIClient
	artifactVersions map[string]string // artifactID → version (type-agnostic for simplicity)
	notFoundAs404    bool              // when true, missing artifacts return HttpResponseError{404}
}

func (m *mockCPIClientWithDesignTime) GetDesignTimeArtifact(ctx context.Context, artifactID, version string, artifactType consts.ArtifactType) (cpi.ArtifactCommonItem, error) {
	if v, ok := m.artifactVersions[artifactID]; ok {
		return cpi.ArtifactCommonItem{ID: artifactID, Version: v}, nil
	}
	if m.notFoundAs404 {
		return cpi.ArtifactCommonItem{}, &env.HttpResponseError{StatusCode: 404}
	}
	return cpi.ArtifactCommonItem{}, fmt.Errorf("artifact %s not found", artifactID)
}

type mockRuntimeCPI struct {
	mockCPIClient
	deployErrs  map[string]error
	runtimeByID map[string]cpi.RuntimeArtifact
	runtimeErrs map[string]error
}

func (m *mockRuntimeCPI) DeployArtifact(ctx context.Context, artifactID, artifactVersion string, artifactType consts.ArtifactType) (string, error) {
	if m.deployErrs != nil {
		if err, ok := m.deployErrs[artifactID]; ok {
			return "", err
		}
	}
	return "task-" + artifactID, nil
}

func (m *mockRuntimeCPI) RuntimeArtifact(ctx context.Context, artifactID string) (cpi.RuntimeArtifact, error) {
	if m.runtimeErrs != nil {
		if err, ok := m.runtimeErrs[artifactID]; ok {
			return cpi.RuntimeArtifact{}, err
		}
	}
	if m.runtimeByID != nil {
		if rt, ok := m.runtimeByID[artifactID]; ok {
			return rt, nil
		}
	}
	return cpi.RuntimeArtifact{}, fmt.Errorf("runtime artifact %s not found", artifactID)
}

type mockStatusTMS struct {
	mockTMSClient
	warnLogs map[string][]string
	errLogs  map[string][]string
}

func tmsLogKey(trNumber string, nodeID uint) string {
	return fmt.Sprintf("%s:%d", trNumber, nodeID)
}

func (m *mockStatusTMS) ErrLogsInTransportLog(ctx context.Context, trNumber string, nodeID uint) ([]string, error) {
	if m.errLogs != nil {
		if logs, ok := m.errLogs[tmsLogKey(trNumber, nodeID)]; ok {
			return logs, nil
		}
	}
	return nil, nil
}

func (m *mockStatusTMS) WarnLogsInTransportLog(ctx context.Context, trNumber string, nodeID uint) ([]string, error) {
	if m.warnLogs != nil {
		if logs, ok := m.warnLogs[tmsLogKey(trNumber, nodeID)]; ok {
			return logs, nil
		}
	}
	return nil, nil
}

func waitFor(t *testing.T, description string, fn func() error) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := fn(); err == nil {
			return
		} else {
			lastErr = err
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %v", description, lastErr)
}

// --- Seed Helpers ---

// seedTenant creates an onboarded CpiTenant in the test DB, tracks it for cleanup, and returns it.
func seedTenant(t *testing.T, tc *testCleanup, name string) db.CpiTenant {
	t.Helper()
	tenant := db.CpiTenant{
		Name:                  name,
		PirApiDestinationName: name, // use tenant name as destination key for mock dispatch
		// CfApiEndpoint and CfOrg must be unique across active tenants (B1 fix).
		// Use the tenant name as a stable, distinct placeholder.
		CfApiEndpoint:  "https://api.test/" + name,
		CfOrg:          "org-" + name,
		LifecycleState: lifecycle.TenantReady,
	}
	if err := testDB.Create(&tenant).Error; err != nil {
		t.Fatalf("seedTenant(%s) failed: %v", name, err)
	}
	tc.trackTenant(tenant.ID)
	return tenant
}

// seedTopologyForRule creates a DIRECT DeliveryTopology covering source and any
// non-source tenants in included, tracks it for cleanup, and returns its ID.
func seedTopologyForRule(t *testing.T, tc *testCleanup, topoName string, source db.CpiTenant, included []db.CpiTenant) uint {
	t.Helper()
	// Normalize name to lowercase DNS-1123 subdomain so topology.Validate accepts it.
	var sb strings.Builder
	for _, r := range strings.ToLower(topoName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	norm := strings.Trim(sb.String(), "-")
	if norm == "" {
		norm = "test-topo"
	}
	stages := []db.TopologyStage{
		{Name: "source", Members: db.TopologyMembers{Tenants: []string{source.Name}}},
	}
	var targetNames []string
	for _, tn := range included {
		if tn.ID != source.ID && tn.Name != "" {
			targetNames = append(targetNames, tn.Name)
		}
	}
	if len(targetNames) > 0 {
		stages = append(stages, db.TopologyStage{
			Name:     "target",
			Upstream: "source",
			Members:  db.TopologyMembers{Tenants: targetNames},
		})
	}
	def := db.TopologyDefinition{
		Name:          norm,
		TransportMode: db.TransportModeDirect,
		Stages:        stages,
	}
	row := db.DeliveryTopology{Name: norm, CurrentRevision: 1}
	if err := testDB.Create(&row).Error; err != nil {
		t.Fatalf("seedTopology(%s) failed: %v", norm, err)
	}
	rev := db.DeliveryTopologyRevision{
		TopologyID:     row.ID,
		Revision:       1,
		Definition:     def,
		DefinitionHash: fmt.Sprintf("test-hash-%d", row.ID),
	}
	if err := testDB.Create(&rev).Error; err != nil {
		t.Fatalf("seedTopology revision(%s) failed: %v", norm, err)
	}
	tc.trackTopology(row.ID)
	return row.ID
}

// seedRule creates a DeliveryRule bound to a topology covering source and
// included tenants, tracks both for cleanup, and returns the rule.
func seedRule(t *testing.T, tc *testCleanup, name string, source db.CpiTenant, included []db.CpiTenant, active bool) db.DeliveryRule {
	t.Helper()
	topoID := seedTopologyForRule(t, tc, "topo-"+name, source, included)
	rule := db.DeliveryRule{
		Name:           name,
		TopologyID:     &topoID,
		Active:         active,
		VersionPattern: "*",
	}
	if err := testDB.Create(&rule).Error; err != nil {
		t.Fatalf("seedRule(%s) failed: %v", name, err)
	}
	tc.trackRule(rule.ID)
	return rule
}

// seedSnapshot creates a VersionCompareSnapshot directly in the DB.
// The snapshot's DeliveryRuleID should belong to a rule already tracked by tc.
func seedSnapshot(t *testing.T, snap db.VersionCompareSnapshot) db.VersionCompareSnapshot {
	t.Helper()
	if err := testDB.Create(&snap).Error; err != nil {
		t.Fatalf("seedSnapshot failed: %v", err)
	}
	return snap
}

// waitForSnapshotComplete polls the DB until the snapshot for ruleID reaches a terminal
// status (completed or failed) or the timeout expires.
func waitForSnapshotComplete(t *testing.T, ruleID uint, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var snap db.VersionCompareSnapshot
		if err := testDB.Where(&db.VersionCompareSnapshot{DeliveryRuleID: ruleID}).First(&snap).Error; err == nil {
			if snap.Status == consts.SnapshotStatusCompleted || snap.Status == consts.SnapshotStatusFailed {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("snapshot for rule %d did not reach terminal status within %v", ruleID, timeout)
}

// --- Mock TMS Client ---

// mockTMSClient implements tms.TransportService for testing.
type mockTMSClient struct {
	nodes    []db.TransportNode
	nodesErr error

	// getNodesWait, when > 0, makes GetNodes sleep before returning. Used to
	// widen the validate→commit window in concurrency tests.
	getNodesWait time.Duration

	routes    []db.TransportRoute
	routesErr error

	importTRResult uint
	importTRErr    error

	// getTransportRequest maps TR number → response. If trErr is set for a number, that error is returned.
	transportRequests map[string]*tms.TransportRequestV1
	trErr             map[string]error

	// trNodeStatuses maps TR number → node status map
	nodeStatuses    map[string]map[uint]tms.TrNodeStatus
	nodeStatusesErr map[string]error
}

func (m *mockTMSClient) GetNodes(ctx context.Context) ([]db.TransportNode, error) {
	if m.getNodesWait > 0 {
		time.Sleep(m.getNodesWait)
	}
	return m.nodes, m.nodesErr
}
func (m *mockTMSClient) GetRoutes(ctx context.Context) ([]db.TransportRoute, error) {
	return m.routes, m.routesErr
}
func (m *mockTMSClient) ImportTransportRequest(ctx context.Context, nodeID uint, trs []uint) (uint, error) {
	return m.importTRResult, m.importTRErr
}
func (m *mockTMSClient) GetTransportRequest(ctx context.Context, TrNumber string) (*tms.TransportRequestV1, error) {
	if m.trErr != nil {
		if e, ok := m.trErr[TrNumber]; ok {
			return nil, e
		}
	}
	if m.transportRequests != nil {
		if tr, ok := m.transportRequests[TrNumber]; ok {
			return tr, nil
		}
	}
	return nil, fmt.Errorf("transport request %s not found", TrNumber)
}
func (m *mockTMSClient) TrNodeStatuses(ctx context.Context, trNumber string) (map[uint]tms.TrNodeStatus, error) {
	if m.nodeStatusesErr != nil {
		if e, ok := m.nodeStatusesErr[trNumber]; ok {
			return nil, e
		}
	}
	if m.nodeStatuses != nil {
		if s, ok := m.nodeStatuses[trNumber]; ok {
			return s, nil
		}
	}
	return nil, fmt.Errorf("no node statuses for TR %s", trNumber)
}
func (m *mockTMSClient) ErrLogsInTransportLog(ctx context.Context, trNumber string, nodeID uint) ([]string, error) {
	return nil, nil
}
func (m *mockTMSClient) WarnLogsInTransportLog(ctx context.Context, trNumber string, nodeID uint) ([]string, error) {
	return nil, nil
}
func (m *mockTMSClient) GetNodeTransportRequests(ctx context.Context, nodeID uint) ([]tms.NodeTransportRequest, error) {
	return nil, nil
}

// --- Mock Notifier ---

// mockNotifier implements Notifier as a no-op for testing.
type mockNotifier struct{}

func (m *mockNotifier) OnApprovalRequested(drID uint, requestor string, description string) error {
	return nil
}
func (m *mockNotifier) OnStatusChanged(drID uint, status string, message string) error {
	return nil
}
func (m *mockNotifier) OnDeliveryComment(issueKey string, drID uint, message string, status string) error {
	return nil
}

// failingNotifier implements Notifier but returns an error for all notifications.
type failingNotifier struct {
	err error
}

func (m *failingNotifier) OnApprovalRequested(drID uint, requestor string, description string) error {
	return m.err
}
func (m *failingNotifier) OnStatusChanged(drID uint, status string, message string) error {
	return m.err
}
func (m *failingNotifier) OnDeliveryComment(issueKey string, drID uint, message string, status string) error {
	return m.err
}

// --- Mock CAS Client ---

// mockCasClient implements cas.CasService for testing.
type mockCasClient struct {
	catalog       []cas.CatalogContentResource
	catalogErr    error
	exportResp    *cas.ExportResponse
	exportErr     error
	pollStatus    *cas.OperationStatus
	pollErr       error
	opConfig      *cas.OperationConfig
	opConfigErr   error
	panicOnExport bool // if true, TriggerExport panics instead of returning
}

func (m *mockCasClient) ListCloudIntegrationResources(_ context.Context, _ []string) ([]cas.CatalogContentResource, error) {
	return m.catalog, m.catalogErr
}
func (m *mockCasClient) TriggerExport(_ context.Context, _ cas.ExportRequest) (*cas.ExportResponse, error) {
	if m.panicOnExport {
		panic("simulated CAS client panic")
	}
	return m.exportResp, m.exportErr
}
func (m *mockCasClient) PollOperation(_ context.Context, _ string) (*cas.OperationStatus, error) {
	return m.pollStatus, m.pollErr
}
func (m *mockCasClient) GetOperationConfig(_ context.Context, _ string) (*cas.OperationConfig, error) {
	return m.opConfig, m.opConfigErr
}
func (m *mockCasClient) Authenticate(_ context.Context) error { return nil }

// --- Additional Seed Helpers ---

var seedSeq atomic.Uint64

// seedDeliveryRequest creates a DR in the test DB, tracks it for cleanup, and returns it.
// When SourceTenantID or DeliveryRuleID is omitted (0), a minimal backing tenant
// and/or rule is created automatically so real PostgreSQL foreign-key constraints hold.
func seedDeliveryRequest(t *testing.T, tc *testCleanup, dr db.DeliveryRequest) db.DeliveryRequest {
	t.Helper()
	if dr.SourceTenantID == 0 {
		seq := seedSeq.Add(1)
		src := db.CpiTenant{
			Name:          fmt.Sprintf("seed-src-%d", seq),
			CfApiEndpoint: "https://api.cf.test.local",
			CfOrg:         fmt.Sprintf("seed-org-%d", seq),
		}
		if err := testDB.Create(&src).Error; err != nil {
			t.Fatalf("seedDeliveryRequest: create default source tenant: %v", err)
		}
		tc.trackTenant(src.ID)
		dr.SourceTenantID = src.ID
	}
	if dr.DeliveryRuleID == 0 {
		seq := seedSeq.Add(1)
		rule := db.DeliveryRule{
			Name:           fmt.Sprintf("seed-rule-%d", seq),
			VersionPattern: "*.*.*",
			Active:         true,
		}
		if err := testDB.Create(&rule).Error; err != nil {
			t.Fatalf("seedDeliveryRequest: create default delivery rule: %v", err)
		}
		tc.trackRule(rule.ID)
		dr.DeliveryRuleID = rule.ID
	}
	if err := testDB.Create(&dr).Error; err != nil {
		t.Fatalf("seedDeliveryRequest failed: %v", err)
	}
	tc.trackDR(dr.ID)
	return dr
}

// seedOp creates an ArtifactTenantOperation in the test DB and returns it.
// The op's DeliveryRequestID should already be tracked by tc.
func seedOp(t *testing.T, op db.ArtifactTenantOperation) db.ArtifactTenantOperation {
	t.Helper()
	if err := testDB.Create(&op).Error; err != nil {
		t.Fatalf("seedOp failed: %v", err)
	}
	return op
}

// validTR returns a valid RELEASED TransportRequestV1 for testing.
// It matches the given artifact metadata and originates from the given sourceTenantNodeName.
func validTR(trNumber string, sourceTenantNodeName string, artifactTechID string, artifactVersion string, artifactType consts.ArtifactType) *tms.TransportRequestV1 {
	return &tms.TransportRequestV1{
		ID:     1,
		State:  "RELEASED",
		Origin: sourceTenantNodeName,
		Content: []tms.Content{
			{
				Metadata: []tms.Metadata{
					{
						Name:    artifactTechID,
						Version: artifactVersion,
						Type:    artifactType,
					},
				},
			},
		},
	}
}
