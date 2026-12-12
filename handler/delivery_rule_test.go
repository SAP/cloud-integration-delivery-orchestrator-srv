package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tms"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

type panicTmsProvider struct {
	handlerMockTmsProvider
}

func (p *panicTmsProvider) Get(context.Context) (tms.TransportService, uint64, error) {
	panic("TMS must not be called when saving a delivery rule")
}

func TestDeliveryRule_BindTopology(t *testing.T) {
	r, database := newTopologyRouter(t)

	// Create a topology via the real API.
	w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create topology failed: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			Result struct {
				TopologyID uint `json:"topologyId"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	topoID := created.Data.Result.TopologyID
	if topoID == 0 {
		t.Fatalf("expected non-zero topologyId: %s", w.Body.String())
	}

	// 1. Missing TopologyID → 400 TOPOLOGY_REQUIRED
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json",
		`{"Name":"rule-no-topo","VersionPattern":"1.*.*","Active":true}`, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_REQUIRED") {
		t.Fatalf("missing topology should fail with 400 TOPOLOGY_REQUIRED, got %d %s", w.Code, w.Body.String())
	}

	// 2. Non-existent TopologyID → 400 TOPOLOGY_NOT_FOUND
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json",
		`{"Name":"rule-bad-topo","VersionPattern":"1.*.*","TopologyID":99999,"Active":true}`, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_NOT_FOUND") {
		t.Fatalf("unknown topology should fail with 400 TOPOLOGY_NOT_FOUND, got %d %s", w.Code, w.Body.String())
	}

	// 3. Valid TopologyID → 200 and returns preloaded Topology
	body := fmt.Sprintf(`{"Name":"rule-a","VersionPattern":"1.*.*","TopologyID":%d,"Active":true,"SkipApprove":true,"RequireJira":false}`, topoID)
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json", body, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create rule failed: %d %s", w.Code, w.Body.String())
	}
	var ruleResp struct {
		Data db.DeliveryRule `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ruleResp); err != nil {
		t.Fatal(err)
	}
	if ruleResp.Data.ID == 0 || ruleResp.Data.TopologyID == nil || *ruleResp.Data.TopologyID != topoID {
		t.Fatalf("unexpected saved rule: %+v", ruleResp.Data)
	}
	if ruleResp.Data.Topology == nil || ruleResp.Data.Topology.Name != "h-topo" {
		t.Fatalf("expected Topology preloaded, got %+v", ruleResp.Data.Topology)
	}
	if ruleResp.Data.CreatedBy != "test-user" {
		t.Fatalf("CreatedBy = %q, want test-user", ruleResp.Data.CreatedBy)
	}

	// 4. Duplicate rule name is rejected by the unique index.
	// Note: Postgres SQLSTATE 23505 maps to 409 RULE_NAME_EXISTS via db.IsUniqueViolation;
	// SQLite returns a non-pgconn error (500) because IsUniqueViolation intentionally does
	// not branch on SQLite test errors.
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json", body, allScopes)
	if w.Code == http.StatusOK {
		t.Fatalf("duplicate rule name must be rejected, got 200 %s", w.Body.String())
	}

	// 5. Update rule preserves CreatedBy and updates fields
	updateBody := fmt.Sprintf(`{"ID":%d,"Name":"rule-a","VersionPattern":"2.*.*","TopologyID":%d,"Active":false,"SkipApprove":false,"RequireJira":true}`, ruleResp.Data.ID, topoID)
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json", updateBody, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("update rule failed: %d %s", w.Code, w.Body.String())
	}
	var updated db.DeliveryRule
	if err := database.First(&updated, ruleResp.Data.ID).Error; err != nil {
		t.Fatal(err)
	}
	if updated.VersionPattern != "2.*.*" || updated.Active || updated.SkipApprove || !updated.RequireJira || updated.CreatedBy != "test-user" {
		t.Fatalf("unexpected updated rule: %+v", updated)
	}

	// 6. Topology list, detail, and dryRun report referencing rules
	w = call(r, "GET", "/api/v1/deliveryTopology", "", "", allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("list topologies failed: %d %s", w.Code, w.Body.String())
	}
	var listResp struct {
		Data []struct {
			ID                uint     `json:"id"`
			Name              string   `json:"name"`
			ReferencedByRules []string `json:"referencedByRules"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Data) != 1 || len(listResp.Data[0].ReferencedByRules) != 1 || listResp.Data[0].ReferencedByRules[0] != "rule-a" {
		t.Fatalf("expected referencedByRules=[rule-a], got %+v", listResp.Data)
	}

	w = call(r, "PUT", fmt.Sprintf("/api/v1/deliveryTopology/%d?baseRevision=1&dryRun=true", topoID), "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("dryRun failed: %d %s", w.Code, w.Body.String())
	}
	var previewResp struct {
		Data struct {
			Result service.TopologyPreview `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &previewResp); err != nil {
		t.Fatal(err)
	}
	if previewResp.Data.Result.ReferencedRuleCount != 1 {
		t.Fatalf("referencedRuleCount = %d, want 1", previewResp.Data.Result.ReferencedRuleCount)
	}

	// 7. Deleting a topology referenced by a rule → 409 TOPOLOGY_IN_USE
	w = call(r, "DELETE", fmt.Sprintf("/api/v1/deliveryTopology/%d", topoID), "", "", allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TOPOLOGY_IN_USE") || !strings.Contains(w.Body.String(), "rule-a") {
		t.Fatalf("deleting referenced topology should return 409 TOPOLOGY_IN_USE, got %d %s", w.Code, w.Body.String())
	}

	// 8. After deleting the rule, deleting the topology succeeds, and referencing the deleted topology fails
	w = call(r, "DELETE", fmt.Sprintf("/api/v1/deliveryRule/%d", ruleResp.Data.ID), "", "", allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("delete rule failed: %d %s", w.Code, w.Body.String())
	}
	w = call(r, "DELETE", fmt.Sprintf("/api/v1/deliveryTopology/%d", topoID), "", "", allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("delete unreferenced topology failed: %d %s", w.Code, w.Body.String())
	}

	w = call(r, "POST", "/api/v1/deliveryRule", "application/json",
		fmt.Sprintf(`{"Name":"rule-deleted-topo","VersionPattern":"1.*.*","TopologyID":%d,"Active":true}`, topoID), allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_NOT_FOUND") {
		t.Fatalf("soft-deleted topology should fail with 400 TOPOLOGY_NOT_FOUND, got %d %s", w.Code, w.Body.String())
	}
}

func TestDeliveryRule_SaveDoesNotCallTMS(t *testing.T) {
	_, database := newTopologyRouter(t)

	topo := db.DeliveryTopology{Name: "no-tms-topo", CurrentRevision: 1}
	if err := database.Create(&topo).Error; err != nil {
		t.Fatal(err)
	}

	h := &Handler{db: database, svc: &service.Service{DB: database, TMS: &panicTmsProvider{}}}
	r := newRouterWithHandler(h)

	w := call(r, "POST", "/api/v1/deliveryRule", "application/json",
		fmt.Sprintf(`{"Name":"rule-no-tms","VersionPattern":"*.*.*","TopologyID":%d,"Active":true}`, topo.ID), allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("save rule failed: %d %s", w.Code, w.Body.String())
	}
}

func newRouterWithHandler(h *Handler) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		claim := db.UaaClaims{UserID: "test-user"}
		claim.Subject = "test-user"
		c.Set("uaa_claim", claim)
	})
	h.SetupRoutes(r.Group("/api/v1"), r.Group("/api/v2"), func(string) gin.HandlerFunc {
		return func(c *gin.Context) { c.Next() }
	})
	return r
}
