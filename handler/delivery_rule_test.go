package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tms"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

type panicTmsProvider struct {
	handlerMockTmsProvider
}

func (p *panicTmsProvider) Get(context.Context) (tms.TransportService, uint64, error) {
	panic("TMS must not be called when saving a delivery rule")
}

func TestDeliveryRule_DeclarativeLifecycle(t *testing.T) {
	r, database := newTopologyRouter(t)

	// Create a topology via the real API.
	w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create topology failed: %d %s", w.Code, w.Body.String())
	}
	var createdTopo struct {
		Data service.TopologyWriteResult `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &createdTopo); err != nil {
		t.Fatal(err)
	}
	topoID := createdTopo.Data.Resource.ID

	// 1. Missing topology → 400 RULE_INVALID with TOPOLOGY_REQUIRED violation
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json",
		`{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-no-topo","versionPattern":"1.*.*","active":true}`, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_REQUIRED") {
		t.Fatalf("missing topology: got %d %s", w.Code, w.Body.String())
	}

	// 2. Non-existent topology name → 400 RULE_INVALID with TOPOLOGY_NOT_FOUND
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json",
		`{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-bad-topo","topology":"ghost-topo","versionPattern":"1.*.*","active":true}`, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_NOT_FOUND") {
		t.Fatalf("unknown topology: got %d %s", w.Code, w.Body.String())
	}

	// 3. Invalid resource name (uppercase / space) → 400 INVALID_NAME
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json",
		`{"schemaVersion":1,"kind":"DeliveryRule","name":"Bad Name","topology":"h-topo","versionPattern":"1.*.*","active":true}`, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_NAME") {
		t.Fatalf("invalid name: got %d %s", w.Code, w.Body.String())
	}

	// 4. dryRun create with YAML + shared optional labels + unknown field warning: does not persist
	ruleYAML := "schemaVersion: 1\nkind: DeliveryRule\nname: rule-a\nlabels:\n  team: commerce\ntopology: h-topo\nversionPattern: \"1.*.*\"\nactive: true\nskipApprove: true\nrequireJira: false\nextraField: ignored\n"
	w = call(r, "POST", "/api/v1/deliveryRule?dryRun=true", "application/yaml", ruleYAML, allScopes)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"dryRun":true`) || !strings.Contains(w.Body.String(), `"UNKNOWN_FIELD"`) {
		t.Fatalf("dryRun create failed: %d %s", w.Code, w.Body.String())
	}
	// Invalid labels on DeliveryRule are rejected by generic syntax validation (LABELS_INVALID).
	badLabelRule := `{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-bad-lbl","labels":{"bad key":"x"},"topology":"h-topo","versionPattern":"1.*.*","active":true}`
	w = call(r, "POST", "/api/v1/deliveryRule", "application/json", badLabelRule, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "LABELS_INVALID") {
		t.Fatalf("invalid labels on DeliveryRule must fail with LABELS_INVALID: %d %s", w.Code, w.Body.String())
	}
	var count int64
	database.Model(&db.DeliveryRule{}).Count(&count)
	if count != 0 {
		t.Fatalf("dryRun must not persist rule, found %d", count)
	}

	// 5. Real create via YAML → 200 with authoritative homomorphic resource (revision 1)
	w = call(r, "POST", "/api/v1/deliveryRule", "application/yaml", ruleYAML, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("create rule failed: %d %s", w.Code, w.Body.String())
	}
	var writeResp struct {
		Data resource.WriteResult[service.DeliveryRule] `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), `"DeletedAt"`) {
		t.Fatalf("HTTP resource must not leak gorm DeletedAt: %s", w.Body.String())
	}
	if writeResp.Data.DryRun || !writeResp.Data.Changed || writeResp.Data.Resource == nil {
		t.Fatalf("unexpected write result: %+v", writeResp.Data)
	}
	res := writeResp.Data.Resource
	if res.ID == 0 || res.Name != "rule-a" || res.Revision != 1 || res.Topology != "h-topo" || res.Labels["team"] != "commerce" || res.CreatedBy != "test-user" {
		t.Fatalf("unexpected resource: %+v", res)
	}

	// 6. GET /deliveryRule/:name matches write response (read/write homomorphic)
	w = call(r, "GET", "/api/v1/deliveryRule/rule-a", "", "", allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("get rule failed: %d %s", w.Code, w.Body.String())
	}
	var getResp struct {
		Data service.DeliveryRule `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if getResp.Data.ID != res.ID || getResp.Data.Revision != res.Revision ||
		getResp.Data.Name != res.Name || getResp.Data.Topology != res.Topology ||
		getResp.Data.VersionPattern != res.VersionPattern || getResp.Data.Active != res.Active ||
		getResp.Data.SkipApprove != res.SkipApprove || getResp.Data.RequireJira != res.RequireJira {
		t.Fatalf("GET and POST resource diverged: get=%+v post=%+v", getResp.Data, res)
	}

	// 7. Export YAML round-trip
	w = call(r, "GET", "/api/v1/deliveryRule/rule-a/export", "", "", allScopes)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "kind: DeliveryRule") || !strings.Contains(w.Body.String(), "topology: h-topo") {
		t.Fatalf("export YAML failed: %d %s", w.Code, w.Body.String())
	}

	// 8. Duplicate POST → 409 Conflict RULE_NAME_EXISTS (P7 Decision 2 / P7-M1)
	w = call(r, "POST", "/api/v1/deliveryRule", "application/yaml", ruleYAML, allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "RULE_NAME_EXISTS") {
		t.Fatalf("duplicate create must return 409 RULE_NAME_EXISTS, got %d %s", w.Code, w.Body.String())
	}

	// 9. No-op PUT with baseRevision=1 → changed: false, revision stays 1
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-a?baseRevision=1", "application/yaml", ruleYAML, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("no-op PUT failed: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if writeResp.Data.Changed || writeResp.Data.Resource.Revision != 1 {
		t.Fatalf("expected no-op changed=false rev=1, got %+v", writeResp.Data)
	}

	// 10. Rename attempt via PUT → 400 RULE_NAME_IMMUTABLE
	renameBody := `{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-renamed","topology":"h-topo","versionPattern":"2.*.*","active":false}`
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-a?baseRevision=1", "application/json", renameBody, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "RULE_NAME_IMMUTABLE") {
		t.Fatalf("rename should fail with RULE_NAME_IMMUTABLE, got %d %s", w.Code, w.Body.String())
	}

	// 11. Real update via PUT with baseRevision=1 → revision 2, preserves CreatedBy
	updateBody := `{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-a","topology":"h-topo","versionPattern":"2.*.*","active":false,"skipApprove":false,"requireJira":true}`
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-a?baseRevision=1", "application/json", updateBody, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if !writeResp.Data.Changed || writeResp.Data.Resource.Revision != 2 || writeResp.Data.Resource.CreatedBy != "test-user" || !writeResp.Data.Resource.RequireJira {
		t.Fatalf("unexpected updated result: %+v", writeResp.Data)
	}

	// 12. Stale baseRevision=1 → 409 RULE_REVISION_CONFLICT
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-a?baseRevision=1", "application/json", updateBody, allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "RULE_REVISION_CONFLICT") {
		t.Fatalf("stale baseRevision should return 409 RULE_REVISION_CONFLICT, got %d %s", w.Code, w.Body.String())
	}

	// 13. Missing baseRevision without allowMissing → 400; missing rule without allowMissing → 404
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-a", "application/json", updateBody, allScopes)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing baseRevision without allowMissing should be 400, got %d", w.Code)
	}
	upsertDoc := `{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-upsert","topology":"h-topo","versionPattern":"3.*.*","active":true}`
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-upsert?baseRevision=1", "application/json", upsertDoc, allScopes)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "RULE_NOT_FOUND") {
		t.Fatalf("missing rule without allowMissing should be 404, got %d %s", w.Code, w.Body.String())
	}

	// 14. allowMissing=true with baseRevision on missing resource → 400 INVALID_BASE_REVISION
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-upsert?allowMissing=true&baseRevision=1", "application/json", upsertDoc, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_BASE_REVISION") {
		t.Fatalf("allowMissing create with baseRevision should be 400, got %d %s", w.Code, w.Body.String())
	}

	// 15. allowMissing=true creates missing resource (rev 1), second call updates (rev 2)
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-upsert?allowMissing=true", "application/json", upsertDoc, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("allowMissing create failed: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if writeResp.Data.Resource.Revision != 1 || writeResp.Data.Resource.Name != "rule-upsert" {
		t.Fatalf("allowMissing create unexpected: %+v", writeResp.Data)
	}
	upsertDocV2 := `{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-upsert","topology":"h-topo","versionPattern":"4.*.*","active":true}`
	w = call(r, "PUT", "/api/v1/deliveryRule/rule-upsert?allowMissing=true", "application/json", upsertDocV2, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("allowMissing update failed: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if writeResp.Data.Resource.Revision != 2 || writeResp.Data.Resource.VersionPattern != "4.*.*" {
		t.Fatalf("allowMissing update unexpected: %+v", writeResp.Data)
	}

	// 16. Topology referencedByRules and DELETE protection still work
	_ = topoID
	w = call(r, "DELETE", "/api/v1/deliveryTopology/h-topo", "", "", allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TOPOLOGY_IN_USE") {
		t.Fatalf("deleting referenced topology should return 409 TOPOLOGY_IN_USE, got %d %s", w.Code, w.Body.String())
	}

	// 17. DELETE /deliveryRule/:name returns 204 No Content, repeated DELETE returns 404
	w = call(r, "DELETE", "/api/v1/deliveryRule/rule-a", "", "", allScopes)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete rule-a: got %d, want 204", w.Code)
	}
	w = call(r, "DELETE", "/api/v1/deliveryRule/rule-a", "", "", allScopes)
	if w.Code != http.StatusNotFound {
		t.Fatalf("repeat delete rule-a: got %d, want 404", w.Code)
	}
	w = call(r, "DELETE", "/api/v1/deliveryRule/rule-upsert", "", "", allScopes)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete rule-upsert: got %d, want 204", w.Code)
	}
	w = call(r, "DELETE", "/api/v1/deliveryTopology/h-topo", "", "", allScopes)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete unreferenced topology failed: %d %s", w.Code, w.Body.String())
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
		`{"schemaVersion":1,"kind":"DeliveryRule","name":"rule-no-tms","topology":"no-tms-topo","versionPattern":"*.*.*","active":true}`, allScopes)
	if w.Code != http.StatusOK {
		t.Fatalf("save rule failed: %d %s", w.Code, w.Body.String())
	}
}

func newRouterWithHandler(h *Handler) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		claim := auth.UaaClaims{UserID: "test-user"}
		claim.Subject = "test-user"
		c.Set("uaa_claim", claim)
	})
	h.SetupRoutes(r.Group("/api/v1"), r.Group("/api/v2"), func(string) gin.HandlerFunc {
		return func(c *gin.Context) { c.Next() }
	})
	return r
}
