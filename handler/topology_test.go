package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

// newTopologyRouter wires the real routes with a requireScope stub that reads
// the granted scopes from the X-Test-Scopes header.
func newTopologyRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=private"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.CentralTmsContext{}, &db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}); err != nil {
		t.Fatal(err)
	}
	l, _ := zap.NewDevelopment()
	h := &Handler{db: database, svc: &service.Service{DB: database, TMS: &handlerMockTmsProvider{}, Logger: l.Sugar()}}

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("uaa_claim", db.UaaClaims{UserID: "test-user"}) })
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

	for i, name := range []string{"h-src", "h-prod"} {
		tn := db.CpiTenant{Name: name, CfApiEndpoint: "https://api.cf.example", CfOrg: name,
			LifecycleState: lifecycle.TenantReady, Labels: map[string]string{"tier": "hprod"}}
		if i == 0 {
			tn.Labels = nil
		}
		if err := database.Create(&tn).Error; err != nil {
			t.Fatal(err)
		}
	}
	return r, database
}

const allScopes = "DeliveryRule.Read,DeliveryRule.Manage,CpiTenant.Read,CpiTenant.Manage"

func call(r *gin.Engine, method, path, contentType, body, scopes string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("X-Test-Scopes", scopes)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

const handlerTopoYAML = `schemaVersion: 1
kind: DeliveryTopology
name: h-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [h-src]}
  - name: prod
    upstream: src
    members: {selector: {tier: hprod}}
`

func TestTopologyAPI_CreateUpdateExport(t *testing.T) {
	r, _ := newTopologyRouter(t)

	w := call(r, "POST", "/api/v1/deliveryTopology?dryRun=true", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"dryRun":true`) {
		t.Fatalf("dry-run: %d %s", w.Code, w.Body.String())
	}

	w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			Result service.TopologyPreview `json:"result"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.Data.Result.Revision != 1 {
		t.Fatalf("create body %s", w.Body.String())
	}
	id := created.Data.Result.TopologyID
	base := "/api/v1/deliveryTopology/" + itoa(id)

	if w = call(r, "PUT", base, "application/yaml", handlerTopoYAML, allScopes); w.Code != 400 {
		t.Fatalf("missing baseRevision: %d", w.Code)
	}
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", handlerTopoYAML+"---\n"+handlerTopoYAML, allScopes); w.Code != 400 {
		t.Fatalf("two documents: %d", w.Code)
	}
	changed := strings.Replace(handlerTopoYAML, "transportMode: DIRECT", "description: changed\ntransportMode: DIRECT", 1)
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", changed, allScopes); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":2`) {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", handlerTopoYAML, allScopes); w.Code != 409 || !strings.Contains(w.Body.String(), "TOPOLOGY_REVISION_CONFLICT") {
		t.Fatalf("stale base: %d %s", w.Code, w.Body.String())
	}

	w = call(r, "GET", base+"/export?revision=1", "", "", allScopes)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/yaml") ||
		!strings.Contains(w.Body.String(), "kind: DeliveryTopology") || strings.Contains(w.Body.String(), "description: changed") {
		t.Fatalf("export: %d %s %s", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	if w = call(r, "GET", base+"/revisions", "", "", allScopes); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":2`) {
		t.Fatalf("revisions: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "GET", base+"/revisions/9", "", "", allScopes); w.Code != 404 {
		t.Fatalf("missing revision: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "GET", base, "", "", "DeliveryRule.Read"); w.Code != 200 || !strings.Contains(w.Body.String(), `"tenant":"h-prod"`) {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, "DeliveryRule.Read"); w.Code != 403 {
		t.Fatalf("create without Manage: %d", w.Code)
	}
	if w = call(r, "DELETE", base, "", "", allScopes); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	if w = call(r, "GET", base, "", "", allScopes); w.Code != 404 {
		t.Fatalf("after delete: %d", w.Code)
	}
}

func TestTopologyAPI_InvalidAndJSON(t *testing.T) {
	r, _ := newTopologyRouter(t)

	bad := strings.Replace(handlerTopoYAML, "[h-src]", "[ghost]", 1)
	w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", bad, allScopes)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "TOPOLOGY_INVALID") || !strings.Contains(w.Body.String(), "TENANT_NOT_FOUND") {
		t.Fatalf("invalid: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML+"---\n"+handlerTopoYAML, allScopes); w.Code != 400 {
		t.Fatalf("create with two documents: %d", w.Code)
	}
	if w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", "a: [", allScopes); w.Code != 400 || !strings.Contains(w.Body.String(), "TOPOLOGY_PARSE_ERROR") {
		t.Fatalf("parse error: %d %s", w.Code, w.Body.String())
	}

	js := `{"schemaVersion":1,"kind":"DeliveryTopology","name":"h-json","transportMode":"DIRECT",
	        "stages":[{"name":"src","members":{"tenants":["h-src"]}}],"status":{"x":1}}`
	w = call(r, "POST", "/api/v1/deliveryTopology", "application/json", js, allScopes)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "UNKNOWN_FIELD") {
		t.Fatalf("json create: %d %s", w.Code, w.Body.String())
	}
}

func TestLabelsAPI_ScopesAndUpsertIgnoresLabels(t *testing.T) {
	r, database := newTopologyRouter(t)
	var tn db.CpiTenant
	database.Where("name = ?", "h-src").First(&tn)
	path := "/api/v1/cpiTenant/" + itoa(tn.ID) + "/labels"

	if w := call(r, "PUT", path, "application/json", `{"labels":{"tier":"x"}}`, "CpiTenant.Read,CpiTenant.Manage"); w.Code != 403 {
		t.Fatalf("without DeliveryRule.Manage: %d", w.Code)
	}
	if w := call(r, "POST", path+"/plan", "application/json", `{"labels":{"tier":"x"}}`, "CpiTenant.Read,CpiTenant.Manage"); w.Code != 403 {
		t.Fatalf("plan without DeliveryRule.Manage: %d", w.Code)
	}
	// A missing labels key must not clear the labels.
	if w := call(r, "PUT", path, "application/json", `{"confirm":true}`, allScopes); w.Code != 400 {
		t.Fatalf("missing labels: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "GET", "/api/v1/cpiTenant/999999/topologies", "", "", "CpiTenant.Read"); w.Code != 404 {
		t.Fatalf("topologies of a missing tenant: %d", w.Code)
	}
	if w := call(r, "PUT", path, "application/json", `{"labels":{"bad key":"x"}}`, allScopes); w.Code != 400 {
		t.Fatalf("invalid labels: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "PUT", path, "application/json", `{"labels":{"tier":"x"}}`, allScopes); w.Code != 200 {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "GET", "/api/v1/cpiTenant/labels", "", "", "CpiTenant.Read"); w.Code != 200 || !strings.Contains(w.Body.String(), `"key":"tier"`) {
		t.Fatalf("usage: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "GET", "/api/v1/cpiTenant/"+itoa(tn.ID)+"/topologies", "", "", "CpiTenant.Read"); w.Code != 200 {
		t.Fatalf("topologies: %d %s", w.Code, w.Body.String())
	}

	// The generic upsert whitelist does not include labels.
	body := `{"ID":` + itoa(tn.ID) + `,"Name":"h-src","Labels":{"tier":"hacked"}}`
	if w := call(r, "POST", "/api/v1/cpiTenant", "application/json", body, allScopes); w.Code != 200 {
		t.Fatalf("upsert: %d %s", w.Code, w.Body.String())
	}
	var after db.CpiTenant
	database.First(&after, tn.ID)
	if after.Labels["tier"] != "x" {
		t.Fatalf("upsert must not change labels, got %v", after.Labels)
	}

	// Clearing all labels needs an explicit empty object.
	if w := call(r, "PUT", path, "application/json", `{"labels":{}}`, allScopes); w.Code != 200 {
		t.Fatalf("explicit clear: %d %s", w.Code, w.Body.String())
	}
	database.First(&after, tn.ID)
	if len(after.Labels) != 0 {
		t.Fatalf("labels not cleared: %v", after.Labels)
	}
}

func itoa(n uint) string { return strconv.FormatUint(uint64(n), 10) }
