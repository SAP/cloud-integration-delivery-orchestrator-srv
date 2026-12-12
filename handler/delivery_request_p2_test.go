package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
)

func TestCreateDr_GeneratesExecutionPlanAndGetAllDrOmitsIt(t *testing.T) {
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

	// 3. Create DR → 200 with executionPlan populated and SourceTenantID derived from plan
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
	if createResp.Data.ExecutionPlan == nil || createResp.Data.ExecutionPlan.Origin.TopologyID != topoID {
		t.Fatalf("expected executionPlan with topologyId=%d, got %+v", topoID, createResp.Data.ExecutionPlan)
	}
	if createResp.Data.SourceTenantID == 0 {
		t.Fatalf("expected SourceTenantID derived from execution plan, got 0")
	}

	// 4. GET /api/v1/deliveryRequest (list) must omit executionPlan
	w = call(r, "GET", "/api/v1/deliveryRequest", "", "", drScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("list DRs failed: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"executionPlan"`) {
		t.Fatalf("GetAllDr must omit execution_plan column, got %s", w.Body.String())
	}

	// 5. Make source tenant not onboarded → CreateDr returns 400 EXECUTION_PLAN_BLOCKED with reasons
	database.Model(&db.CpiTenant{}).Where("name = ?", "h-src").Update("lifecycle_state", lifecycle.TenantConfigured)
	w = call(r, "POST", "/api/v1/deliveryRequest", "application/json",
		fmt.Sprintf(`{"Name":"dr-blocked","DeliveryRuleID":%d}`, boundRule.ID), drScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "EXECUTION_PLAN_BLOCKED") || !strings.Contains(w.Body.String(), "SOURCE_UNAVAILABLE") {
		t.Fatalf("expected 400 EXECUTION_PLAN_BLOCKED/SOURCE_UNAVAILABLE, got %d %s", w.Code, w.Body.String())
	}
}
