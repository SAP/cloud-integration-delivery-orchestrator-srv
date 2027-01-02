package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

// newTestHandler creates a Handler with an isolated PostgreSQL DB for use in handler tests.
func newTestHandler(t *testing.T) (*Handler, *gorm.DB) {
	t.Helper()
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}, &db.DeliveryRule{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	h := &Handler{db: database, svc: &service.Service{DB: database}}
	return h, database
}

func doGET(t *testing.T, handlerFunc gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request, _ = http.NewRequest(http.MethodGet, "/", nil)
	handlerFunc(c)
	return w
}

func postJSON(t *testing.T, handlerFunc gin.HandlerFunc, body any) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("uaa_claim", auth.UaaClaims{UserID: "test-user"})
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	c.Request, _ = http.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
	c.Request.Header.Set("Content-Type", "application/json")
	handlerFunc(c)
	return w
}

// TestCpiTenant_DeclarativeLifecycle covers P7 Decisions 1–5 for CpiTenant:
// required CF triplet, strict lowercase UUID validation, immutable identity
// (no PUT /cpiTenant/:name), create with labels (I4 + D8), dedicated
// PUT /cpiTenant/:name/labels?baseRevision=&dryRun=, YAML export, DELETE 204.
func TestCpiTenant_DeclarativeLifecycle(t *testing.T) {
	r, _ := newTopologyRouter(t)

	// 1. Missing CF triplet → 400 TENANT_INVALID
	w := call(r, "POST", "/api/v1/cpiTenant", "application/json",
		`{"schemaVersion":1,"kind":"CpiTenant","name":"t-missing-cf"}`, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_CF_ENDPOINT") {
		t.Fatalf("missing CF triplet must fail: %d %s", w.Code, w.Body.String())
	}

	// 2. Uppercase UUID is strictly rejected (never silently mutated).
	upperUUID := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-upper","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"33333333-3333-3333-3333-AAAAAAAAAAAA","cfSpace":"44444444-4444-4444-4444-bbbbbbbbbbbb"}`
	w = call(r, "POST", "/api/v1/cpiTenant", "application/json", upperUUID, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "INVALID_CF_ORG") {
		t.Fatalf("uppercase UUID must fail with INVALID_CF_ORG: %d %s", w.Code, w.Body.String())
	}

	// 3. Create with labels requires only CpiTenant.Manage (D8 revised in P7); missing CpiTenant.Manage → 403.
	withLabels := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-labeled","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"33333333-3333-3333-3333-aaaaaaaaaaaa","cfSpace":"44444444-4444-4444-4444-bbbbbbbbbbbb","labels":{"tier":"qa"}}`
	w = call(r, "POST", "/api/v1/cpiTenant", "application/json", withLabels, "CpiTenant.Read,DeliveryRule.Manage")
	if w.Code != http.StatusForbidden {
		t.Fatalf("create without CpiTenant.Manage must be 403, got %d %s", w.Code, w.Body.String())
	}
	w = call(r, "POST", "/api/v1/cpiTenant?dryRun=true", "application/json", withLabels, "CpiTenant.Read,CpiTenant.Manage")
	if w.Code != http.StatusOK {
		t.Fatalf("dryRun create with labels under CpiTenant.Manage must succeed: %d %s", w.Code, w.Body.String())
	}

	// 4. Create without labels with CpiTenant.Manage alone succeeds, starts configured, canonicalizes endpoint scheme+host.
	noLabelsYAML := "schemaVersion: 1\nkind: CpiTenant\nname: t-alpha\ncfApiEndpoint: HTTPS://API.CF.EU10.HANA.ONDEMAND.COM///\ncfOrg: 33333333-3333-3333-3333-aaaaaaaaaaaa\ncfSpace: 44444444-4444-4444-4444-bbbbbbbbbbbb\n"
	w = call(r, "POST", "/api/v1/cpiTenant", "application/yaml", noLabelsYAML, "CpiTenant.Read,CpiTenant.Manage")
	if w.Code != http.StatusOK {
		t.Fatalf("create without labels failed: %d %s", w.Code, w.Body.String())
	}
	var writeResp struct {
		Data service.TenantWriteResult `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &writeResp); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.Body.String(), `"DeletedAt"`) {
		t.Fatalf("HTTP resource must not leak gorm DeletedAt: %s", w.Body.String())
	}
	res := writeResp.Data.Resource
	if res == nil || res.Revision != 1 || res.LifecycleState != lifecycle.TenantConfigured ||
		res.CfApiEndpoint != "https://api.cf.eu10.hana.ondemand.com" ||
		res.CfOrg != "33333333-3333-3333-3333-aaaaaaaaaaaa" ||
		res.CfSpace != "44444444-4444-4444-4444-bbbbbbbbbbbb" {
		t.Fatalf("unexpected created tenant: %+v", res)
	}

	// 5. Duplicate name and duplicate (cfApiEndpoint, cfOrg) → 409 Conflict (P7 Decision 2 / P7-M1).
	w = call(r, "POST", "/api/v1/cpiTenant", "application/yaml", noLabelsYAML, allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TENANT_NAME_EXISTS") {
		t.Fatalf("duplicate tenant name must return 409 TENANT_NAME_EXISTS: %d %s", w.Code, w.Body.String())
	}
	dupOrg := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-dup-org","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"33333333-3333-3333-3333-aaaaaaaaaaaa","cfSpace":"55555555-5555-5555-5555-cccccccccccc"}`
	w = call(r, "POST", "/api/v1/cpiTenant", "application/json", dupOrg, allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "CF_IDENTITY_EXISTS") {
		t.Fatalf("duplicate endpoint+org must return 409 CF_IDENTITY_EXISTS: %d %s", w.Code, w.Body.String())
	}

	// 6. Standard PUT /cpiTenant/:name enforces immutable name & CF identity (400),
	//    and legacy PUT /cpiTenant/:name/labels is removed (404).
	w = call(r, "PUT", "/api/v1/cpiTenant/t-alpha/labels?baseRevision=1", "application/json", `{"labels":{"env":"qa"}}`, allScopes)
	if w.Code != http.StatusNotFound {
		t.Fatalf("legacy PUT /cpiTenant/:name/labels must not be registered, got %d %s", w.Code, w.Body.String())
	}
	renameDoc := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-renamed","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"33333333-3333-3333-3333-aaaaaaaaaaaa","cfSpace":"44444444-4444-4444-4444-bbbbbbbbbbbb"}`
	w = call(r, "PUT", "/api/v1/cpiTenant/t-alpha?baseRevision=1", "application/json", renameDoc, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TENANT_NAME_IMMUTABLE") {
		t.Fatalf("rename via PUT must fail with TENANT_NAME_IMMUTABLE, got %d %s", w.Code, w.Body.String())
	}
	changeCFDoc := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-alpha","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"33333333-3333-3333-3333-aaaaaaaaaaaa","cfSpace":"99999999-4444-4444-4444-bbbbbbbbbbbb"}`
	w = call(r, "PUT", "/api/v1/cpiTenant/t-alpha?baseRevision=1", "application/json", changeCFDoc, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "CF_IDENTITY_IMMUTABLE") {
		t.Fatalf("changing CF space via PUT must fail with CF_IDENTITY_IMMUTABLE, got %d %s", w.Code, w.Body.String())
	}

	// 7. Standard PUT /cpiTenant/:name updates labels with revision CAS (1 -> 2), stale baseRevision → 409,
	//    and exported YAML can be edited and re-applied via PUT ?allowMissing=true.
	labelUpdateDoc := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-alpha","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"33333333-3333-3333-3333-aaaaaaaaaaaa","cfSpace":"44444444-4444-4444-4444-bbbbbbbbbbbb","labels":{"env":"qa"}}`
	w = call(r, "PUT", "/api/v1/cpiTenant/t-alpha?baseRevision=1", "application/json", labelUpdateDoc, allScopes)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"revision":2`) || strings.Contains(w.Body.String(), `"requiresConfirm"`) {
		t.Fatalf("update labels via PUT /cpiTenant/:name failed: %d %s", w.Code, w.Body.String())
	}
	w = call(r, "PUT", "/api/v1/cpiTenant/t-alpha?baseRevision=1", "application/json", labelUpdateDoc, allScopes)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TENANT_REVISION_CONFLICT") {
		t.Fatalf("stale baseRevision must return 409 TENANT_REVISION_CONFLICT: %d %s", w.Code, w.Body.String())
	}

	// 8. Create with labels violating I4 on an existing topology is rejected (F7).
	twoStageTopo := `schemaVersion: 1
kind: DeliveryTopology
name: i4-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [h-src]}
  - name: s1
    upstream: src
    members: {selector: {a: "1"}}
  - name: s2
    upstream: s1
    members: {selector: {b: "2"}}
`
	if w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", twoStageTopo, allScopes); w.Code != http.StatusOK {
		t.Fatalf("create i4-topo: %d %s", w.Code, w.Body.String())
	}
	i4Tenant := `{"schemaVersion":1,"kind":"CpiTenant","name":"t-i4-bad","cfApiEndpoint":"https://api.cf.eu10.hana.ondemand.com","cfOrg":"77777777-7777-7777-7777-eeeeeeeeeeee","cfSpace":"88888888-8888-8888-8888-ffffffffffff","labels":{"a":"1","b":"2"}}`
	w = call(r, "POST", "/api/v1/cpiTenant", "application/json", i4Tenant, allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TENANT_IN_MULTIPLE_STAGES") {
		t.Fatalf("create violating I4 must be rejected: %d %s", w.Code, w.Body.String())
	}

	// 9. Export YAML round-trip (edit labels & re-apply via PUT ?allowMissing=true) and DELETE 204.
	w = call(r, "GET", "/api/v1/cpiTenant/t-alpha/export", "", "", allScopes)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "kind: CpiTenant") || !strings.Contains(w.Body.String(), "env: qa") {
		t.Fatalf("export YAML failed: %d %s", w.Code, w.Body.String())
	}
	reimportYAML := strings.Replace(w.Body.String(), "env: qa", "env: staging", 1)
	w = call(r, "PUT", "/api/v1/cpiTenant/t-alpha?allowMissing=true", "application/yaml", reimportYAML, allScopes)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"revision":3`) || !strings.Contains(w.Body.String(), `"env":"staging"`) {
		t.Fatalf("YAML export -> edit -> PUT upsert failed: %d %s", w.Code, w.Body.String())
	}
	w = call(r, "DELETE", "/api/v1/cpiTenant/t-alpha", "", "", "CpiTenant.Read,CpiTenant.Manage")
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE tenant: got %d, want 204", w.Code)
	}
	w = call(r, "GET", "/api/v1/cpiTenant/t-alpha", "", "", allScopes)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE: got %d, want 404", w.Code)
	}
}
