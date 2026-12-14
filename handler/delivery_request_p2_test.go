package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
)

func TestCreateDr_GeneratesResolvedTopologyAndGetAllDrOmitsIt(t *testing.T) {
	r, database := newTopologyRouter(t)
	if err := database.AutoMigrate(&db.DeliveryRequest{}, &db.ArtifactTenantOperation{}, &db.Condition{}); err != nil {
		t.Fatal(err)
	}

	drScopes := allScopes + ",DeliveryRequest.Read,DeliveryRequest.Write"

	// 1. Rule without topology → 400 RULE_NO_TOPOLOGY
	unboundRule := db.DeliveryRule{Name: "unbound-dr-rule", VersionPattern: "*", Active: true}
	if err := database.Create(&unboundRule).Error; err != nil {
		t.Fatal(err)
	}
	w := call(r, "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-unbound","DeliveryRuleID":%d}`, unboundRule.ID), drScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "RULE_NO_TOPOLOGY") {
		t.Fatalf("expected 400 RULE_NO_TOPOLOGY, got %d %s", w.Code, w.Body.String())
	}

	// 2. Create valid topology and bound rule
	w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create topology: %d %s", w.Code, w.Body.String())
	}
	var topoResp struct {
		Data struct {
			Result struct {
				TopologyID uint `json:"topologyId"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &topoResp); err != nil {
		t.Fatal(err)
	}
	topoID := topoResp.Data.Result.TopologyID

	boundRule := db.DeliveryRule{Name: "bound-dr-rule", VersionPattern: "*", TopologyID: &topoID, Active: true}
	if err := database.Create(&boundRule).Error; err != nil {
		t.Fatal(err)
	}

	// 3. Create DR → 200 with resolvedTopology populated and SourceTenantID derived from plan
	w = call(r, "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-valid","DeliveryRuleID":%d}`, boundRule.ID), drScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create DR failed: %d %s", w.Code, w.Body.String())
	}
	var createResp struct {
		Data db.DeliveryRequest `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &createResp); err != nil {
		t.Fatal(err)
	}
	if createResp.Data.ResolvedTopology == nil || createResp.Data.ResolvedTopology.Origin.TopologyID != topoID {
		t.Fatalf("expected resolvedTopology with topologyId=%d, got %+v", topoID, createResp.Data.ResolvedTopology)
	}
	if createResp.Data.SourceTenantID == 0 {
		t.Fatalf("expected SourceTenantID derived from execution plan, got 0")
	}

	// 4. GET /api/v1/deliveryRequest (list) must omit resolvedTopology
	w = call(r, "GET", "/api/v1/deliveryRequest", "", "", drScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("list DRs failed: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"resolvedTopology"`) {
		t.Fatalf("GetAllDr must omit resolved_topology column, got %s", w.Body.String())
	}

	// 5. Make source tenant not onboarded → CreateDr returns 400 TOPOLOGY_RESOLUTION_BLOCKED with reasons
	database.Model(&db.CpiTenant{}).Where("name = ?", "h-src").Update("lifecycle_state", lifecycle.TenantConfigured)
	w = call(r, "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-blocked","DeliveryRuleID":%d}`, boundRule.ID), drScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_RESOLUTION_BLOCKED") || !strings.Contains(w.Body.String(), "SOURCE_UNAVAILABLE") {
		t.Fatalf("expected 400 TOPOLOGY_RESOLUTION_BLOCKED/SOURCE_UNAVAILABLE, got %d %s", w.Code, w.Body.String())
	}
}

func TestPhase3_UpdateDrRuleImmutable_RefreshPlan_AndApproveContentSeq(t *testing.T) {
	r, database := newTopologyRouter(t)
	if err := database.AutoMigrate(&db.DeliveryRequest{}, &db.ArtifactTenantOperation{}, &db.Condition{}); err != nil {
		t.Fatal(err)
	}
	scopes := allScopes + ",DeliveryRequest.Read,DeliveryRequest.Write,DeliveryRequest.Operate"

	// Create topology and two rules.
	w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, scopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create topology: %d %s", w.Code, w.Body.String())
	}
	var topoResp struct {
		Data struct {
			Result struct {
				TopologyID uint `json:"topologyId"`
			} `json:"result"`
		} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &topoResp)
	topoID := topoResp.Data.Result.TopologyID

	rule1 := db.DeliveryRule{Name: "p3-h-rule1", VersionPattern: "*", TopologyID: &topoID, Active: true}
	rule2 := db.DeliveryRule{Name: "p3-h-rule2", VersionPattern: "*", TopologyID: &topoID, Active: true}
	database.Create(&rule1)
	database.Create(&rule2)

	// Create DR.
	w = call(r, "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-p3","DeliveryRuleID":%d}`, rule1.ID), scopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create DR: %d %s", w.Code, w.Body.String())
	}
	var createResp struct {
		Data db.DeliveryRequest `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &createResp)
	drID := createResp.Data.ID

	// 1. UpdateDr rejects changing DeliveryRuleID → 400 DR_RULE_IMMUTABLE
	w = call(r, "PUT", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"ID":%d,"Name":"dr-p3","DeliveryRuleID":%d}`, drID, rule2.ID), scopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "DR_RULE_IMMUTABLE") {
		t.Fatalf("expected 400 DR_RULE_IMMUTABLE, got %d %s", w.Code, w.Body.String())
	}

	// 2. UpdateDr allows updating Name without incrementing content_seq
	w = call(r, "PUT", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"ID":%d,"Name":"dr-p3-renamed","DeliveryRuleID":%d}`, drID, rule1.ID), scopes)
	if w.Code != http.StatusOK {
		t.Fatalf("update DR name failed: %d %s", w.Code, w.Body.String())
	}
	var updated db.DeliveryRequest
	database.First(&updated, drID)
	if updated.Name != "dr-p3-renamed" || updated.ContentSeq != 0 {
		t.Fatalf("metadata update must preserve contentSeq=0: %+v", updated)
	}

	// 3. POST /deliveryRequest/:id/refreshTopology increments content_seq to 1
	w = call(r, "POST", fmt.Sprintf("/api/v1/deliveryRequest/%d/refreshTopology", drID), "", "", scopes)
	if w.Code != http.StatusOK {
		t.Fatalf("refreshTopology failed: %d %s", w.Code, w.Body.String())
	}
	database.First(&updated, drID)
	if updated.ContentSeq != 1 {
		t.Fatalf("expected contentSeq=1 after refreshTopology, got %d", updated.ContentSeq)
	}

	// 4. POST /deliveryRequest/approve without contentSeq → 400
	w = call(r, "POST", "/api/v1/deliveryRequest/approve", "application/json",
		fmt.Sprintf(`{"deliveryRequestId":%d}`, drID), scopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "contentSeq") {
		t.Fatalf("missing contentSeq must return 400, got %d %s", w.Code, w.Body.String())
	}

	// 5. POST /deliveryRequest/approve with stale contentSeq=0 → 409 CONTENT_CHANGED
	op := db.ArtifactTenantOperation{
		DeliveryRequestID: drID, TenantID: updated.SourceTenantID, ArtifactTechID: "art-1", ArtifactVersion: "1.0.0",
	}
	database.Create(&op)
	w = call(r, "POST", "/api/v1/deliveryRequest/approve", "application/json",
		fmt.Sprintf(`{"deliveryRequestId":%d,"contentSeq":0}`, drID), scopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "CONTENT_CHANGED") {
		t.Fatalf("stale contentSeq must return 409 CONTENT_CHANGED, got %d %s", w.Code, w.Body.String())
	}

	// 6. Once approved (frozen), UpdateDr and POST /cpiTenant/:id/generateTR return 409 DR_FROZEN
	now := time.Now()
	database.Model(&db.DeliveryRequest{}).Where("id = ?", drID).Updates(map[string]any{
		"approved_at":      &now,
		"aggregate_status": lifecycle.AggAwaitingImport,
	})
	w = call(r, "PUT", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"ID":%d,"Name":"dr-p3-after-approve","DeliveryRuleID":%d}`, drID, rule1.ID), scopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "DR_FROZEN") {
		t.Fatalf("UpdateDr on approved DR must return 409 DR_FROZEN, got %d %s", w.Code, w.Body.String())
	}
	w = call(r, "POST", fmt.Sprintf("/api/v1/cpiTenant/%d/generateTR", updated.SourceTenantID), "application/json",
		fmt.Sprintf(`{"deliveryRequestID":%d,"artifactOperationIDs":[%d]}`, drID, op.ID), scopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "DR_FROZEN") {
		t.Fatalf("generateTR on approved DR must return 409 DR_FROZEN, got %d %s", w.Code, w.Body.String())
	}

	// 7. GET /deliveryRequest/:id/drift (DeliveryRequest.Read): returns 200 with report; unknown id → 404
	w = call(r, "GET", fmt.Sprintf("/api/v1/deliveryRequest/%d/drift", drID), "", "", "DeliveryRequest.Read")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"computed":true`) || !strings.Contains(w.Body.String(), `"snapRevision":1`) {
		t.Fatalf("expected 200 drift report, got %d %s", w.Code, w.Body.String())
	}
	w = call(r, "GET", "/api/v1/deliveryRequest/999999/drift", "", "", "DeliveryRequest.Read")
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "DR_NOT_FOUND") {
		t.Fatalf("expected 404 DR_NOT_FOUND for unknown DR drift, got %d %s", w.Code, w.Body.String())
	}
}
