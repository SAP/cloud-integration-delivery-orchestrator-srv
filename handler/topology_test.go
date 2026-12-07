package handler

import (
	"bytes"
	"encoding/json"
	"mime"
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
	var preview struct {
		Data struct {
			Result service.TopologyPreview `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || preview.Data.Result.Revision != 1 {
		t.Fatalf("dry-run must return its predicted revision: %v %s", err, w.Body.String())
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
	w = call(r, "PUT", base+"?baseRevision=1&dryRun=true", "application/yaml", changed, allScopes)
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || w.Code != 200 || preview.Data.Result.Revision != 2 || preview.Data.Result.Plan == nil || preview.Data.Result.Plan.Origin.Revision != 2 {
		t.Fatalf("update dry-run must return revision 2: %v %d %s", err, w.Code, w.Body.String())
	}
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

func TestTopologyAPI_ResourceNameValidation(t *testing.T) {
	for _, name := range []string{"Prod", " prod", "prod ", "prod_name", "生产", "prod..test", strings.Repeat("a", 254)} {
		t.Run(name, func(t *testing.T) {
			r, database := newTopologyRouter(t)
			body := strings.Replace(handlerTopoYAML, "name: h-topo", "name: "+strconv.Quote(name), 1)
			preview := call(r, "POST", "/api/v1/deliveryTopology?dryRun=true", "application/yaml", body, allScopes)
			if preview.Code != 200 || !strings.Contains(preview.Body.String(), "NAME_INVALID") {
				t.Fatalf("invalid name must appear in preview violations: %d %s", preview.Code, preview.Body.String())
			}
			applied := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", body, allScopes)
			if applied.Code != 400 || !strings.Contains(applied.Body.String(), "TOPOLOGY_INVALID") || !strings.Contains(applied.Body.String(), "NAME_INVALID") {
				t.Fatalf("invalid name must block apply: %d %s", applied.Code, applied.Body.String())
			}
			var count int64
			database.Model(&db.DeliveryTopology{}).Count(&count)
			if count != 0 {
				t.Fatal("invalid input must not create a topology")
			}
		})
	}
}

func TestTopologyAPI_ExportLegacyUnicodeName(t *testing.T) {
	r, database := newTopologyRouter(t)
	// Older stored revisions must remain exportable; adopting the name contract
	// does not rewrite or prohibit reading their original definitions.
	row := db.DeliveryTopology{Name: "生产", CurrentRevision: 1}
	if err := database.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	revision := db.DeliveryTopologyRevision{TopologyID: row.ID, Revision: 1, Definition: db.TopologyDefinition{
		Name: "生产", TransportMode: db.TransportModeDirect,
		Stages: []db.TopologyStage{{Name: "src", Members: db.TopologyMembers{Tenants: []string{"h-src"}}}},
	}}
	if err := database.Create(&revision).Error; err != nil {
		t.Fatal(err)
	}
	w := call(r, "GET", "/api/v1/deliveryTopology/"+itoa(row.ID)+"/export", "", "", allScopes)
	disposition, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
	if w.Code != 200 || err != nil || disposition != "attachment" || params["filename"] != "生产.yaml" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "filename*=utf-8''") || !strings.Contains(w.Body.String(), "name: 生产") {
		t.Fatalf("UTF-8 export filename or original YAML lost: %d %v %s %s", w.Code, err, w.Header().Get("Content-Disposition"), w.Body.String())
	}
}

func TestTopologyAPI_UnknownFieldWithSpaces(t *testing.T) {
	for _, c := range []struct {
		name        string
		contentType string
		body        string
	}{
		{"YAML", "application/yaml", handlerTopoYAML + "unknown key: true\n"},
		{"JSON", "application/json", `{"schemaVersion":1,"kind":"DeliveryTopology","name":"h-json","transportMode":"DIRECT","stages":[{"name":"src","members":{"tenants":["h-src"]}}],"unknown key":true}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := newTopologyRouter(t)
			w := call(r, "POST", "/api/v1/deliveryTopology", c.contentType, c.body, allScopes)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "UNKNOWN_FIELD") || !strings.Contains(w.Body.String(), "unknown key") {
				t.Fatalf("unknown field must not block apply: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestTopologyAPI_SourceExcludeRejected(t *testing.T) {
	for _, exclude := range []string{"[h-prod]", "[]"} {
		t.Run(exclude, func(t *testing.T) {
			r, _ := newTopologyRouter(t)
			body := strings.Replace(handlerTopoYAML, "members: {tenants: [h-src]}", "members: {tenants: [h-src], exclude: "+exclude+"}", 1)
			w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", body, allScopes)
			if w.Code != 400 || !strings.Contains(w.Body.String(), "SOURCE_MEMBERS") {
				t.Fatalf("source exclude must block apply: %d %s", w.Code, w.Body.String())
			}
		})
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

func TestLabelsAPI_ExecutionChanges(t *testing.T) {
	r, database := newTopologyRouter(t)
	if w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var tenant db.CpiTenant
	database.Where("name = ?", "h-prod").First(&tenant)
	path := "/api/v1/cpiTenant/" + itoa(tenant.ID) + "/labels"
	for _, req := range []struct{ method, path string }{{"POST", path + "/plan"}, {"PUT", path}} {
		w := call(r, req.method, req.path, "application/json", `{"labels":{}}`, allScopes)
		var body struct {
			Data service.LabelPlanResult `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("%s: %d %s (%v)", req.method, w.Code, w.Body.String(), err)
		}
		if len(body.Data.ExecutionChanges) != 1 || body.Data.ExecutionChanges[0].Stage != "prod" ||
			body.Data.ExecutionChanges[0].Kind != "MEMBERS_REMOVED" || body.Data.ExecutionChanges[0].Tenants[0] != "h-prod" || body.Data.RequiresConfirm {
			t.Fatalf("bad member delta response: %s", w.Body.String())
		}
		if req.method == "POST" {
			var unchanged db.CpiTenant
			database.First(&unchanged, tenant.ID)
			if unchanged.Labels["tier"] != "hprod" {
				t.Fatal("plan modified labels")
			}
		}
	}
}

func itoa(n uint) string { return strconv.FormatUint(uint64(n), 10) }
