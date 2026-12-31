package handler

// p2_e2e_integration_test.go — RFC 032 P2 Phase 6 end-to-end HTTP integration
// rehearsal covering all 11 scenarios in 06-p2-topology-cutover.md §5 Phase 6
// through the real Gin router, scope middleware, handlers, service, and DB.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/consts"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cf"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cpi"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tms"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

type e2eTmsClient struct {
	tms.TransportService
	nodes  []db.TransportNode
	routes []db.TransportRoute
	trs    map[string]*tms.TransportRequestV1
}

func (c *e2eTmsClient) GetNodes(_ context.Context) ([]db.TransportNode, error) {
	return c.nodes, nil
}

func (c *e2eTmsClient) GetRoutes(_ context.Context) ([]db.TransportRoute, error) {
	return c.routes, nil
}

func (c *e2eTmsClient) GetTransportRequest(_ context.Context, trNumber string) (*tms.TransportRequestV1, error) {
	if tr, ok := c.trs[trNumber]; ok {
		return tr, nil
	}
	return nil, fmt.Errorf("TR %s not found", trNumber)
}

func (c *e2eTmsClient) TrNodeStatuses(_ context.Context, _ string) (map[uint]tms.TrNodeStatus, error) {
	return map[uint]tms.TrNodeStatus{}, nil
}

type e2eTmsProvider struct {
	client *e2eTmsClient
}

func (p *e2eTmsProvider) Get(_ context.Context) (tms.TransportService, uint64, error) {
	return p.client, 1, nil
}
func (p *e2eTmsProvider) Destination(_ context.Context) (cf.Destination, error) {
	return cf.Destination{Name: "CENTRAL_TMS"}, nil
}
func (p *e2eTmsProvider) RuntimeInfo(_ context.Context) (tms.RuntimeInfo, error) {
	return tms.RuntimeInfo{Loaded: true, DestinationName: "CENTRAL_TMS"}, nil
}
func (p *e2eTmsProvider) Reconfigure(_ context.Context, destName string, commit func(cf.Destination, time.Time) (uint64, error)) (tms.RuntimeInfo, error) {
	_, err := commit(cf.Destination{Name: destName}, time.Now())
	return tms.RuntimeInfo{Loaded: true, DestinationName: destName}, err
}

type e2eCpiClient struct {
	cpi.IntegrationService
	versions map[string]string
}

func (c *e2eCpiClient) GetDesignTimeArtifact(_ context.Context, artifactID, _ string, _ consts.ArtifactType) (cpi.ArtifactCommonItem, error) {
	if v, ok := c.versions[artifactID]; ok {
		return cpi.ArtifactCommonItem{ID: artifactID, Version: v}, nil
	}
	return cpi.ArtifactCommonItem{}, fmt.Errorf("404 not found")
}

type e2eCpiProvider struct {
	client *e2eCpiClient
}

func (p *e2eCpiProvider) Get(_ context.Context, _ uint) (cpi.IntegrationService, error) {
	return p.client, nil
}

func (p *e2eCpiProvider) Invalidate(_ uint) {}

type e2eNoopNotifier struct{}

func (e2eNoopNotifier) OnApprovalRequested(_ uint, _, _ string) error         { return nil }
func (e2eNoopNotifier) OnStatusChanged(_ uint, _, _ string) error             { return nil }
func (e2eNoopNotifier) OnDeliveryComment(_ string, _ uint, _, _ string) error { return nil }

const e2eFullScopes = "DeliveryRule.Read,DeliveryRule.Manage,CpiTenant.Read,CpiTenant.Manage,DeliveryRequest.Read,DeliveryRequest.Write,DeliveryRequest.Operate"

func newP2E2ERouter(t *testing.T) (*gin.Engine, *gorm.DB, *e2eTmsClient) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(
		&db.CpiTenant{}, &db.CentralTmsContext{}, &db.DeliveryTopology{}, &db.DeliveryTopologyRevision{},
		&db.DeliveryRule{}, &db.DeliveryRequest{}, &db.ArtifactTenantOperation{}, &db.Condition{}, &db.DataMigration{},
	); err != nil {
		t.Fatal(err)
	}
	// Seed Central TMS context so TopologyEnv loads TMS graph.
	database.Create(&db.CentralTmsContext{TmsApiDestinationName: "CENTRAL_TMS", Generation: 1})

	tmsClient := &e2eTmsClient{
		nodes: []db.TransportNode{
			{ID: 101, Name: "N-HOTFIX"},
			{ID: 102, Name: "N-CTEST"},
			{ID: 103, Name: "N-PROD1"},
			{ID: 104, Name: "N-PROD2"},
			{ID: 105, Name: "N-PROD3"},
		},
		routes: []db.TransportRoute{
			{SourceNodeID: 101, TargetNodeID: 102},
			{SourceNodeID: 102, TargetNodeID: 103},
			{SourceNodeID: 102, TargetNodeID: 104},
			// Note: N-PROD3 (105) intentionally has NO route initially (Scenario 8).
		},
		trs: map[string]*tms.TransportRequestV1{
			"10001": {
				ID:          10001,
				State:       "RELEASED",
				Origin:      "N-HOTFIX",
				Description: "iflow-order 1.0.0",
				Content: []tms.Content{{
					Metadata: []tms.Metadata{{
						Name:    "Order",
						Type:    consts.Artifact_Type_Iflow,
						Version: "1.0.0",
					}},
				}},
			},
			"10002": {
				ID:          10002,
				State:       "RELEASED",
				Origin:      "N-HOTFIX",
				Description: "iflow-billing 1.0.0",
				Content: []tms.Content{{
					Metadata: []tms.Metadata{{
						Name:    "Billing",
						Type:    consts.Artifact_Type_Iflow,
						Version: "1.0.0",
					}},
				}},
			},
		},
	}
	cpiClient := &e2eCpiClient{versions: map[string]string{"iflow-order": "0.9.0", "iflow-billing": "0.9.0"}}

	l, _ := zap.NewDevelopment()
	svc := &service.Service{
		DB:           database,
		TMS:          &e2eTmsProvider{client: tmsClient},
		CPI:          &e2eCpiProvider{client: cpiClient},
		GetUserEmail: func(_ context.Context, userID string) (string, error) { return userID + "@example.com", nil },
		Notifier:     e2eNoopNotifier{},
		Logger:       l.Sugar(),
	}
	h := &Handler{db: database, svc: svc}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		user := c.GetHeader("X-Test-User")
		if user == "" {
			user = "alice"
		}
		claim := auth.UaaClaims{
			UserID: user,
			Scope:  strings.Split(c.GetHeader("X-Test-Scopes"), ","),
		}
		claim.Subject = user
		c.Set("uaa_claim", claim)
	})
	requireScope := func(scope string) gin.HandlerFunc {
		return func(c *gin.Context) {
			for _, s := range strings.Split(c.GetHeader("X-Test-Scopes"), ",") {
				if s == scope {
					c.Next()
					return
				}
			}
			c.AbortWithStatus(http.StatusForbidden)
		}
	}
	h.SetupRoutes(r.Group("/api/v1"), r.Group("/api/v2"), requireScope)
	return r, database, tmsClient
}

func e2eCall(r *gin.Engine, user, method, path, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("X-Test-Scopes", e2eFullScopes)
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestPhase6_P2EndToEndScenarios(t *testing.T) {
	r, database, tmsClient := newP2E2ERouter(t)

	// Seed CPI tenants: hotfix (source), ctest, prod-01 (env=prod), prod-02 (unlabeled initially),
	// prod-03 (no route, unlabeled initially), and direct-only (not in any TMS topology).
	seedSeq := 0
	seed := func(name string, nodeID uint, nodeName string, labels map[string]string) db.CpiTenant {
		seedSeq++
		tn := db.CpiTenant{
			Name: name, Revision: 1, CfApiEndpoint: "https://api.cf.example",
			CfOrg:             fmt.Sprintf("11111111-1111-1111-1111-%012d", seedSeq),
			CfSpace:           fmt.Sprintf("22222222-2222-2222-2222-%012d", seedSeq),
			LifecycleState:    lifecycle.TenantReady,
			TmsExtensionState: lifecycle.TmsBootstrapped,
			TmsSourceNodeID:   nodeID,
			TmsSourceNodeName: nodeName,
			Labels:            labels,
		}
		if nodeID == 0 {
			tn.TmsExtensionState = lifecycle.TmsNotStarted
		}
		if err := database.Create(&tn).Error; err != nil {
			t.Fatal(err)
		}
		return tn
	}
	tHotfix := seed("e2e-hotfix", 101, "N-HOTFIX", nil)
	_ = seed("e2e-ctest", 102, "N-CTEST", nil)
	tProd1 := seed("e2e-prod-01", 103, "N-PROD1", map[string]string{"env": "prod"})
	tProd2 := seed("e2e-prod-02", 104, "N-PROD2", nil)
	tProd3 := seed("e2e-prod-03", 105, "N-PROD3", nil)
	tDirect := seed("e2e-direct-only", 0, "", nil)

	// ── Scenario 1 & 11: Historical DR preserved, unbound rule rejects DR creation ──
	unboundRule := db.DeliveryRule{Name: "2602-hotfix", Revision: 1, VersionPattern: "*", Active: true}
	database.Create(&unboundRule)
	histDR := db.DeliveryRequest{
		Name: "historical-dr", DeliveryRuleID: unboundRule.ID, SourceTenantID: tHotfix.ID,
		ResolvedTopology: nil, AggregateStatus: lifecycle.AggDeployed, CreatedBy: "legacy",
	}
	database.Create(&histDR)

	// Unbound rule rejects DR creation with 400 RULE_NO_TOPOLOGY.
	w := e2eCall(r, "alice", "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-before-bind","DeliveryRuleID":%d}`, unboundRule.ID))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "RULE_NO_TOPOLOGY") {
		t.Fatalf("Scenario 1: expected 400 RULE_NO_TOPOLOGY, got %d %s", w.Code, w.Body.String())
	}

	// Historical DR drift returns computed=false (Scenario 11).
	w = e2eCall(r, "alice", "GET", fmt.Sprintf("/api/v1/deliveryRequest/%d/drift", histDR.ID), "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"computed":false`) {
		t.Fatalf("Scenario 11: expected computed=false for historical DR, got %d %s", w.Code, w.Body.String())
	}

	// Create Topology A (TMS) via JSON (same format used by TopologyFormEditor).
	topoAJSON := `{"schemaVersion":1,"kind":"DeliveryTopology","name":"topo-a","transportMode":"TMS","stages":[{"name":"hotfix","members":{"tenants":["e2e-hotfix"]}},{"name":"ctest","upstream":"hotfix","members":{"tenants":["e2e-ctest"]}},{"name":"prod","upstream":"ctest","members":{"selector":{"env":"prod"}}}]}`
	w = e2eCall(r, "alice", "POST", "/api/v1/deliveryTopology", "application/json", topoAJSON)
	if w.Code != http.StatusOK {
		t.Fatalf("create topo-a: %d %s", w.Code, w.Body.String())
	}
	var topoAResp struct {
		Data struct {
			Result struct {
				TopologyID uint `json:"topologyId"`
			} `json:"result"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &topoAResp)
	topoAID := topoAResp.Data.Result.TopologyID

	// Bind 2602-hotfix to topo-a via declarative PUT /:name.
	w = e2eCall(r, "alice", "PUT", "/api/v1/deliveryRule/2602-hotfix?baseRevision=1", "application/json",
		`{"schemaVersion":1,"kind":"DeliveryRule","name":"2602-hotfix","topology":"topo-a","versionPattern":"*","active":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("bind rule: %d %s", w.Code, w.Body.String())
	}

	// ── Scenario 10: Tenant TMS requirement (GET /cpiTenant/:name/topologies) ──
	w = e2eCall(r, "alice", "GET", "/api/v1/cpiTenant/e2e-prod-01/topologies", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"transportMode":"TMS"`) || !strings.Contains(w.Body.String(), `"topology":"topo-a"`) {
		t.Fatalf("Scenario 10: expected TMS membership for e2e-prod-01, got %d %s", w.Code, w.Body.String())
	}
	w = e2eCall(r, "alice", "GET", "/api/v1/cpiTenant/e2e-direct-only/topologies", "", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"transportMode":"TMS"`) {
		t.Fatalf("Scenario 10: expected no TMS membership for e2e-direct-only, got %d %s", w.Code, w.Body.String())
	}
	_ = tProd1

	// ── Scenario 2 & 3: Create DR → add tenant to topology → drift shows +X → refreshTopology joins X, seq+1 ──
	w = e2eCall(r, "alice", "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-main","DeliveryRuleID":%d}`, unboundRule.ID))
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 2: create DR failed: %d %s", w.Code, w.Body.String())
	}
	var drResp struct {
		Data db.DeliveryRequest `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &drResp)
	drID := drResp.Data.ID
	if drResp.Data.ContentSeq != 0 || drResp.Data.ResolvedTopology == nil {
		t.Fatalf("Scenario 2: unexpected initial DR: %+v", drResp.Data)
	}

	// Label e2e-prod-02 with env=prod -> drift reports +e2e-prod-02.
	tenantPut := func(tn db.CpiTenant, baseRev int, labelsJSON string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"schemaVersion":1,"kind":"CpiTenant","name":%q,"cfApiEndpoint":%q,"cfOrg":%q,"cfSpace":%q,"labels":%s}`,
			tn.Name, tn.CfApiEndpoint, tn.CfOrg, tn.CfSpace, labelsJSON)
		return e2eCall(r, "alice", "PUT", fmt.Sprintf("/api/v1/cpiTenant/%s?baseRevision=%d", tn.Name, baseRev), "application/json", body)
	}
	w = tenantPut(tProd2, 1, `{"env":"prod"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 3: label e2e-prod-02 failed: %d %s", w.Code, w.Body.String())
	}
	w = e2eCall(r, "alice", "GET", fmt.Sprintf("/api/v1/deliveryRequest/%d/drift", drID), "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "MEMBERS_ADDED") || !strings.Contains(w.Body.String(), "e2e-prod-02") {
		t.Fatalf("Scenario 3: expected MEMBERS_ADDED e2e-prod-02 in drift, got %d %s", w.Code, w.Body.String())
	}

	// Refresh topology -> e2e-prod-02 joins and contentSeq becomes 1.
	w = e2eCall(r, "alice", "POST", fmt.Sprintf("/api/v1/deliveryRequest/%d/refreshTopology", drID), "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "e2e-prod-02") || !strings.Contains(w.Body.String(), `"contentSeq":1`) {
		t.Fatalf("Scenario 3: refreshTopology failed: %d %s", w.Code, w.Body.String())
	}

	// ── Scenario 4: Approver opens page at contentSeq=1, another user inserts op -> seq=2 -> stale approve 409 ──
	w = e2eCall(r, "alice", "POST", "/api/v1/deliveryRequest/insertOps", "application/json",
		fmt.Sprintf(`{"deliveryRequestID":%d,"ops":[{"TenantID":%d,"ArtifactTechID":"iflow-order","ArtifactName":"Order","ArtifactVersion":"1.0.0","ArtifactType":%q,"PackageID":"pkg1","TransportRequestNumber":"10001"}]}`, drID, tHotfix.ID, consts.Artifact_Type_Iflow))
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 4: insertOps failed: %d %s", w.Code, w.Body.String())
	}
	// Approver bob submits stale contentSeq=1 -> 409 CONTENT_CHANGED.
	w = e2eCall(r, "bob", "POST", "/api/v1/deliveryRequest/approve", "application/json",
		fmt.Sprintf(`{"deliveryRequestId":%d,"contentSeq":1}`, drID))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "CONTENT_CHANGED") {
		t.Fatalf("Scenario 4: expected 409 CONTENT_CHANGED, got %d %s", w.Code, w.Body.String())
	}

	// ── Scenario 5: Draft TMS member loses route -> approve fails APPROVAL_VERIFICATION_FAILED -> restore route -> approve succeeds ──
	savedRoutes := append([]db.TransportRoute(nil), tmsClient.routes...)
	tmsClient.routes = []db.TransportRoute{
		{SourceNodeID: 101, TargetNodeID: 102},
		{SourceNodeID: 102, TargetNodeID: 103},
		// 102 -> 104 (e2e-prod-02) removed
	}
	w = e2eCall(r, "bob", "POST", "/api/v1/deliveryRequest/approve", "application/json",
		fmt.Sprintf(`{"deliveryRequestId":%d,"contentSeq":2}`, drID))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "APPROVAL_VERIFICATION_FAILED") || !strings.Contains(w.Body.String(), "UNREACHABLE") {
		t.Fatalf("Scenario 5: expected 400 APPROVAL_VERIFICATION_FAILED/UNREACHABLE, got %d %s", w.Code, w.Body.String())
	}

	// Restore route and approve with contentSeq=2.
	tmsClient.routes = savedRoutes
	w = e2eCall(r, "bob", "POST", "/api/v1/deliveryRequest/approve", "application/json",
		fmt.Sprintf(`{"deliveryRequestId":%d,"contentSeq":2}`, drID))
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 5: approve after restoring route failed: %d %s", w.Code, w.Body.String())
	}

	// ── Scenario 6 & 9: Concurrent topology edit (409 conflict) + post-approval drift on frozen DR ──
	topoAUpdateV2 := strings.Replace(topoAJSON, `"transportMode":"TMS"`, `"description":"rev2","transportMode":"TMS"`, 1)
	// User 1 updates baseRevision=1 -> rev 2.
	_ = topoAID
	w = e2eCall(r, "alice", "PUT", "/api/v1/deliveryTopology/topo-a?baseRevision=1", "application/json", topoAUpdateV2)
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 9: user 1 update failed: %d %s", w.Code, w.Body.String())
	}
	// User 2 submits with stale baseRevision=1 -> 409 TOPOLOGY_REVISION_CONFLICT.
	w = e2eCall(r, "bob", "PUT", "/api/v1/deliveryTopology/topo-a?baseRevision=1", "application/json", topoAUpdateV2)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TOPOLOGY_REVISION_CONFLICT") {
		t.Fatalf("Scenario 9: expected 409 TOPOLOGY_REVISION_CONFLICT, got %d %s", w.Code, w.Body.String())
	}

	// Remove e2e-prod-02 label after DR approval -> frozen DR keeps e2e-prod-02, drift reports MEMBERS_REMOVED.
	w = tenantPut(tProd2, 2, `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 6: clear label failed: %d %s", w.Code, w.Body.String())
	}
	w = e2eCall(r, "alice", "GET", fmt.Sprintf("/api/v1/deliveryRequest/%d", drID), "", "")
	if !strings.Contains(w.Body.String(), "e2e-prod-02") {
		t.Fatalf("Scenario 6: frozen DR must keep e2e-prod-02, got %s", w.Body.String())
	}
	w = e2eCall(r, "alice", "GET", fmt.Sprintf("/api/v1/deliveryRequest/%d/drift", drID), "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "MEMBERS_REMOVED") || !strings.Contains(w.Body.String(), "e2e-prod-02") {
		t.Fatalf("Scenario 6: expected drift MEMBERS_REMOVED e2e-prod-02, got %d %s", w.Code, w.Body.String())
	}

	// ── Scenario 8: Label new prod tenant without cTMS route -> excluded in next DR + missing in tmsView ──
	w = tenantPut(tProd3, 1, `{"env":"prod"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 8: label e2e-prod-03 failed: %d %s", w.Code, w.Body.String())
	}
	w = e2eCall(r, "alice", "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-excl-check","DeliveryRuleID":%d}`, unboundRule.ID))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"cause":"UNREACHABLE"`) || !strings.Contains(w.Body.String(), "e2e-prod-03") {
		t.Fatalf("Scenario 8: expected e2e-prod-03 excluded UNREACHABLE in new DR, got %d %s", w.Code, w.Body.String())
	}
	w = e2eCall(r, "alice", "GET", "/api/v1/deliveryTopology/topo-a/tmsView", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"targetTenant":"e2e-prod-03"`) {
		t.Fatalf("Scenario 8: expected missing R2 for e2e-prod-03 in tmsView, got %d %s", w.Code, w.Body.String())
	}

	// ── Scenario 7: Rebind rule from topo-a to topo-c -> existing DR unaffected, drift includes ruleTopologyNote, new DR uses topo-c ──
	topoCJSON := `{"schemaVersion":1,"kind":"DeliveryTopology","name":"topo-c","transportMode":"DIRECT","stages":[{"name":"hotfix","members":{"tenants":["e2e-hotfix"]}},{"name":"direct-stage","upstream":"hotfix","members":{"tenants":["e2e-direct-only"]}}]}`
	w = e2eCall(r, "alice", "POST", "/api/v1/deliveryTopology", "application/json", topoCJSON)
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 7: create topo-c failed: %d %s", w.Code, w.Body.String())
	}
	var topoCResp struct {
		Data struct {
			Result struct {
				TopologyID uint `json:"topologyId"`
			} `json:"result"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &topoCResp)
	topoCID := topoCResp.Data.Result.TopologyID

	_ = topoCID
	w = e2eCall(r, "alice", "PUT", "/api/v1/deliveryRule/2602-hotfix?baseRevision=2", "application/json",
		`{"schemaVersion":1,"kind":"DeliveryRule","name":"2602-hotfix","topology":"topo-c","versionPattern":"*","active":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("Scenario 7: rebind rule to topo-c failed: %d %s", w.Code, w.Body.String())
	}

	// Existing DR drift reports ruleTopologyNote mentioning topo-c while still bound to topo-a.
	w = e2eCall(r, "alice", "GET", fmt.Sprintf("/api/v1/deliveryRequest/%d/drift", drID), "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "topo-c") || !strings.Contains(w.Body.String(), "ruleTopologyNote") {
		t.Fatalf("Scenario 7: expected ruleTopologyNote mentioning topo-c, got %d %s", w.Code, w.Body.String())
	}

	// New DR created from rebound rule uses topo-c.
	w = e2eCall(r, "alice", "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-using-topo-c","DeliveryRuleID":%d}`, unboundRule.ID))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"topologyName":"topo-c"`) || !strings.Contains(w.Body.String(), "e2e-direct-only") {
		t.Fatalf("Scenario 7: expected new DR to use topo-c, got %d %s", w.Code, w.Body.String())
	}

	// ── TMS Node 1:1 Uniqueness: selecting a node already bound to another active tenant returns 409 TMS_NODE_ALREADY_BOUND ──
	w = e2eCall(r, "alice", "POST", "/api/v1/cpiTenant/e2e-direct-only/tmsExtension/node", "application/json",
		`{"nodeId":103,"nodeName":"N-PROD1"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TMS_NODE_ALREADY_BOUND") || !strings.Contains(w.Body.String(), "e2e-prod-01") {
		t.Fatalf("expected 409 TMS_NODE_ALREADY_BOUND naming e2e-prod-01, got %d %s", w.Code, w.Body.String())
	}
	var directAfter db.CpiTenant
	database.First(&directAfter, tDirect.ID)
	if directAfter.TmsSourceNodeID != 0 || directAfter.TmsExtensionState != lifecycle.TmsNotStarted {
		t.Fatalf("rejected SelectTmsNode mutated tDirect: nodeID=%d state=%s", directAfter.TmsSourceNodeID, directAfter.TmsExtensionState)
	}
}
