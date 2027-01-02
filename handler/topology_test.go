package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

// newTopologyRouter wires the real routes with a requireScope stub that reads
// the granted scopes from the X-Test-Scopes header.
func newTopologyRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(&db.CpiTenant{}, &db.CentralTmsContext{}, &db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}, &db.DeliveryRule{}); err != nil {
		t.Fatal(err)
	}
	l, _ := zap.NewDevelopment()
	h := &Handler{db: database, svc: &service.Service{DB: database, TMS: &handlerMockTmsProvider{}, Logger: l.Sugar()}}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		claim := auth.UaaClaims{
			UserID: "test-user",
			Scope:  strings.Split(c.GetHeader("X-Test-Scopes"), ","),
		}
		claim.Subject = "test-user" // service.UserID reads the JWT subject.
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

	seedOrgs := []string{"11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"}
	seedSpaces := []string{"aaaaaaaa-1111-1111-1111-111111111111", "bbbbbbbb-2222-2222-2222-222222222222"}
	for i, name := range []string{"h-src", "h-prod"} {
		tn := db.CpiTenant{Name: name, Revision: 1, CfApiEndpoint: "https://api.cf.example", CfOrg: seedOrgs[i], CfSpace: seedSpaces[i],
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
		Data service.TopologyWriteResult `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || preview.Data.Resource == nil || preview.Data.Resource.Revision != 1 {
		t.Fatalf("dry-run must return its predicted revision: %v %s", err, w.Body.String())
	}

	w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Data service.TopologyWriteResult `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.Data.Resource == nil || created.Data.Resource.Revision != 1 {
		t.Fatalf("create body %s", w.Body.String())
	}
	base := "/api/v1/deliveryTopology/h-topo"

	// Duplicate POST returns 409 TOPOLOGY_NAME_EXISTS (P7 Decision 2 / P7-M1).
	if w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "TOPOLOGY_NAME_EXISTS") {
		t.Fatalf("duplicate POST must return 409 TOPOLOGY_NAME_EXISTS: %d %s", w.Code, w.Body.String())
	}

	if w = call(r, "PUT", base, "application/yaml", handlerTopoYAML, allScopes); w.Code != 400 {
		t.Fatalf("missing baseRevision: %d", w.Code)
	}
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", handlerTopoYAML+"---\n"+handlerTopoYAML, allScopes); w.Code != 400 {
		t.Fatalf("two documents: %d", w.Code)
	}
	// Rename attempt via PUT → 400 TOPOLOGY_NAME_IMMUTABLE
	renamed := strings.Replace(handlerTopoYAML, "name: h-topo", "name: h-topo-new", 1)
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", renamed, allScopes); w.Code != 400 || !strings.Contains(w.Body.String(), "TOPOLOGY_NAME_IMMUTABLE") {
		t.Fatalf("rename must fail with TOPOLOGY_NAME_IMMUTABLE: %d %s", w.Code, w.Body.String())
	}
	changed := strings.Replace(handlerTopoYAML, "transportMode: DIRECT", "description: changed\ntransportMode: DIRECT", 1)
	w = call(r, "PUT", base+"?baseRevision=1&dryRun=true", "application/yaml", changed, allScopes)
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil || w.Code != 200 || preview.Data.Resource == nil || preview.Data.Resource.Revision != 2 || preview.Data.Resource.ResolvedTopology == nil || preview.Data.Resource.ResolvedTopology.Origin.Revision != 2 {
		t.Fatalf("update dry-run must return revision 2: %v %d %s", err, w.Code, w.Body.String())
	}
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", changed, allScopes); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":2`) || !strings.Contains(w.Body.String(), `"resource":`) {
		t.Fatalf("update: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "PUT", base+"?baseRevision=1", "application/yaml", handlerTopoYAML, allScopes); w.Code != 409 || !strings.Contains(w.Body.String(), "TOPOLOGY_REVISION_CONFLICT") {
		t.Fatalf("stale base: %d %s", w.Code, w.Body.String())
	}
	// Declarative upsert via allowMissing=true creates missing topology and updates existing.
	upsertYAML := strings.Replace(handlerTopoYAML, "name: h-topo", "name: h-upsert", 1)
	if w = call(r, "PUT", "/api/v1/deliveryTopology/h-upsert?allowMissing=true", "application/yaml", upsertYAML, allScopes); w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":1`) {
		t.Fatalf("allowMissing create: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "DELETE", "/api/v1/deliveryTopology/h-upsert", "", "", allScopes); w.Code != http.StatusNoContent {
		t.Fatalf("delete h-upsert: %d", w.Code)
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
	if w = call(r, "GET", base, "", "", "DeliveryRule.Read"); w.Code != 200 || !strings.Contains(w.Body.String(), `"tenant":"h-prod"`) || !strings.Contains(w.Body.String(), `"revision":2`) {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	if w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, "DeliveryRule.Read"); w.Code != 403 {
		t.Fatalf("create without Manage: %d", w.Code)
	}
	if w = call(r, "DELETE", base, "", "", allScopes); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", w.Code)
	}
	if w = call(r, "GET", base, "", "", allScopes); w.Code != 404 {
		t.Fatalf("after delete: %d", w.Code)
	}
}

func TestTopologyAPI_NotFoundCodes(t *testing.T) {
	r, _ := newTopologyRouter(t)
	if w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	base := "/api/v1/deliveryTopology/h-topo"
	missing := "/api/v1/deliveryTopology/h-missing"
	for _, c := range []struct{ path, code string }{
		{base + "/revisions/9", "TOPOLOGY_REVISION_NOT_FOUND"},
		{base + "/export?revision=9", "TOPOLOGY_REVISION_NOT_FOUND"},
		{missing, "TOPOLOGY_NOT_FOUND"},
		{missing + "/revisions", "TOPOLOGY_NOT_FOUND"},
		{missing + "/revisions/9", "TOPOLOGY_NOT_FOUND"},
		{missing + "/export?revision=9", "TOPOLOGY_NOT_FOUND"},
	} {
		w := call(r, "GET", c.path, "", "", allScopes)
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusNotFound || body.Code != c.code {
			t.Fatalf("%s: want 404 %s, got %d %s (%v)", c.path, c.code, w.Code, w.Body.String(), err)
		}
	}
	if w := call(r, "DELETE", base, "", "", allScopes); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{base + "/revisions/1", base + "/export?revision=1", base + "/export?revision=9"} {
		w := call(r, "GET", path, "", "", allScopes)
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"code":"TOPOLOGY_NOT_FOUND"`) {
			t.Fatalf("deleted topology must remain TOPOLOGY_NOT_FOUND: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestTopologyAPI_DeleteRecordsActor(t *testing.T) {
	r, database := newTopologyRouter(t)
	if w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var row db.DeliveryTopology
	if err := database.First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Model(&row).Update("updated_by", "previous-editor").Error; err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/deliveryTopology/" + row.Name
	if w := call(r, "DELETE", path, "", "", allScopes); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if err := database.Unscoped().First(&row, row.ID).Error; err != nil || !row.DeletedAt.Valid || row.UpdatedBy != "test-user" {
		t.Fatalf("delete must record the authenticated actor: %+v (%v)", row, err)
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

func TestTopologyAPI_RequestInputLimits(t *testing.T) {
	r, database := newTopologyRouter(t)
	if w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var row db.DeliveryTopology
	if err := database.First(&row).Error; err != nil {
		t.Fatal(err)
	}
	updatePath := "/api/v1/deliveryTopology/" + row.Name + "?baseRevision=1"
	endpoints := []struct{ name, method, path string }{
		{"create", "POST", "/api/v1/deliveryTopology"},
		{"create preview", "POST", "/api/v1/deliveryTopology?dryRun=true"},
		{"update", "PUT", updatePath},
		{"update preview", "PUT", updatePath + "&dryRun=true"},
	}
	for _, c := range []struct {
		name, body, code string
		status           int
	}{
		{"over limit", handlerTopoYAML + strings.Repeat("\n", maxResourceBody+1-len(handlerTopoYAML)), "TOPOLOGY_BODY_TOO_LARGE", http.StatusRequestEntityTooLarge},
		{"multiple documents", handlerTopoYAML + "---\n" + handlerTopoYAML, "TOPOLOGY_DOCUMENT_COUNT_INVALID", http.StatusBadRequest},
	} {
		for _, endpoint := range endpoints {
			t.Run(c.name+"/"+endpoint.name, func(t *testing.T) {
				w := call(r, endpoint.method, endpoint.path, "application/yaml", c.body, allScopes)
				var body struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != c.status || body.Code != c.code {
					t.Fatalf("want %d %s, got %d %s (%v)", c.status, c.code, w.Code, w.Body.String(), err)
				}
			})
		}
	}

	boundaryPost := strings.Replace(handlerTopoYAML, "name: h-topo", "name: h-boundary", 1)
	boundaryPost += strings.Repeat("\n", maxResourceBody-len(boundaryPost))
	boundaryPut := handlerTopoYAML + strings.Repeat("\n", maxResourceBody-len(handlerTopoYAML))
	for _, endpoint := range []struct{ method, path, body string }{
		{"POST", "/api/v1/deliveryTopology?dryRun=true", boundaryPost},
		{"PUT", updatePath + "&dryRun=true", boundaryPut},
	} {
		w := call(r, endpoint.method, endpoint.path, "application/yaml", endpoint.body, allScopes)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"violations":[]`) {
			t.Fatalf("exactly 1 MiB must remain valid: %d %s", w.Code, w.Body.String())
		}
	}
	if err := database.First(&row, row.ID).Error; err != nil || row.CurrentRevision != 1 || row.Name != "h-topo" {
		t.Fatalf("request failures or previews modified the topology: %+v (%v)", row, err)
	}
	for _, model := range []any{&db.DeliveryTopology{}, &db.DeliveryTopologyRevision{}} {
		var count int64
		if err := database.Model(model).Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("request failures or previews wrote rows for %T: count %d (%v)", model, count, err)
		}
	}
}

func TestReadTopologyInput_ReadErrorIsNotBodyTooLarge(t *testing.T) {
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest("POST", "/api/v1/deliveryTopology", nil)
	ctx.Request.Body = io.NopCloser(iotest.ErrReader(errors.New("read failed")))
	if _, _, ok := bindTopologyDoc(ctx, false); ok || w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "cannot read request body: read failed") || strings.Contains(w.Body.String(), "TOPOLOGY_BODY_TOO_LARGE") {
		t.Fatalf("other read errors must remain 400: %d %s", w.Code, w.Body.String())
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
	w := call(r, "GET", "/api/v1/deliveryTopology/%E7%94%9F%E4%BA%A7/export", "", "", allScopes)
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

func tenantPutDoc(tn db.CpiTenant, labelsJSON string) string {
	return fmt.Sprintf(`{"schemaVersion":1,"kind":"CpiTenant","name":%q,"cfApiEndpoint":%q,"cfOrg":%q,"cfSpace":%q,"labels":%s}`,
		tn.Name, tn.CfApiEndpoint, tn.CfOrg, tn.CfSpace, labelsJSON)
}

func TestLabelsAPI_ScopesAndLabelUpdates(t *testing.T) {
	r, database := newTopologyRouter(t)
	var tn db.CpiTenant
	database.Where("name = ?", "h-src").First(&tn)
	path := "/api/v1/cpiTenant/h-src"

	// D8 revised in P7: updating a tenant (including labels) requires CpiTenant.Manage only.
	if w := call(r, "PUT", path+"?baseRevision=1", "application/json", tenantPutDoc(tn, `{"tier":"x"}`), "CpiTenant.Read,DeliveryRule.Manage"); w.Code != 403 {
		t.Fatalf("without CpiTenant.Manage: %d", w.Code)
	}
	if w := call(r, "PUT", path+"?baseRevision=1&dryRun=true", "application/json", tenantPutDoc(tn, `{"tier":"x"}`), "CpiTenant.Read,CpiTenant.Manage"); w.Code != 200 {
		t.Fatalf("dryRun with CpiTenant.Manage only must succeed: %d %s", w.Code, w.Body.String())
	}
	// Missing baseRevision without allowMissing must fail with 400.
	if w := call(r, "PUT", path, "application/json", tenantPutDoc(tn, `{}`), allScopes); w.Code != 400 {
		t.Fatalf("missing baseRevision: %d %s", w.Code, w.Body.String())
	}

	if w := call(r, "GET", "/api/v1/cpiTenant/no-such-tenant/topologies", "", "", "CpiTenant.Read"); w.Code != 404 {
		t.Fatalf("topologies of a missing tenant: %d", w.Code)
	}
	if w := call(r, "PUT", path+"?baseRevision=1", "application/json", tenantPutDoc(tn, `{"bad key":"x"}`), allScopes); w.Code != 400 {
		t.Fatalf("invalid labels: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "PUT", path+"?baseRevision=1", "application/json", tenantPutDoc(tn, `{"tier":"x"}`), allScopes); w.Code != 200 {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "GET", "/api/v1/tenantLabels", "", "", "CpiTenant.Read"); w.Code != 200 || !strings.Contains(w.Body.String(), `"key":"tier"`) {
		t.Fatalf("usage: %d %s", w.Code, w.Body.String())
	}
	if w := call(r, "GET", "/api/v1/cpiTenant/h-src/topologies", "", "", "CpiTenant.Read"); w.Code != 200 {
		t.Fatalf("topologies: %d %s", w.Code, w.Body.String())
	}

	// Clearing all labels via standard PUT /cpiTenant/:name (revision 2 -> 3).
	if w := call(r, "PUT", path+"?baseRevision=2", "application/json", tenantPutDoc(tn, `{}`), allScopes); w.Code != 200 {
		t.Fatalf("explicit clear: %d %s", w.Code, w.Body.String())
	}
	var after db.CpiTenant
	database.First(&after, tn.ID)
	if len(after.Labels) != 0 || after.Revision != 3 {
		t.Fatalf("labels not cleared or revision not bumped: labels=%v rev=%d", after.Labels, after.Revision)
	}
}

func TestLabelsAPI_PrefixedKeys(t *testing.T) {
	r, database := newTopologyRouter(t)
	var tenant db.CpiTenant
	if err := database.Where("name = ?", "h-prod").First(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/cpiTenant/h-prod"
	doc := tenantPutDoc(tenant, `{"delivery.example.com/tier":"prod","tier":"test"}`)
	for _, dry := range []bool{true, false} {
		q := "?baseRevision=1"
		if dry {
			q += "&dryRun=true"
		}
		w := call(r, "PUT", path+q, "application/json", doc, allScopes)
		var body struct {
			Data service.TenantWriteResult `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK || body.Data.Resource == nil ||
			len(body.Data.Resource.Labels) != 2 || body.Data.Resource.Labels["delivery.example.com/tier"] != "prod" || body.Data.Resource.Labels["tier"] != "test" {
			t.Fatalf("prefixed and unprefixed keys must stay distinct (dry=%v): %d %s (%v)", dry, w.Code, w.Body.String(), err)
		}
		if dry {
			var unchanged db.CpiTenant
			if err := database.First(&unchanged, tenant.ID).Error; err != nil || len(unchanged.Labels) != 1 || unchanged.Labels["tier"] != "hprod" {
				t.Fatalf("preview must not write labels: %+v (%v)", unchanged.Labels, err)
			}
		}
	}
	w := call(r, "PUT", path+"?baseRevision=2", "application/json", tenantPutDoc(tenant, `{"Delivery.example.com/tier":"prod"}`), allScopes)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"LABELS_INVALID"`) {
		t.Fatalf("invalid prefix: %d %s", w.Code, w.Body.String())
	}
	var stored db.CpiTenant
	if err := database.First(&stored, tenant.ID).Error; err != nil || len(stored.Labels) != 2 || stored.Labels["delivery.example.com/tier"] != "prod" || stored.Labels["tier"] != "test" {
		t.Fatalf("stored labels must preserve both keys after rejected input: %+v (%v)", stored.Labels, err)
	}
}

func TestLabelsAPI_ExecutionChanges(t *testing.T) {
	r, database := newTopologyRouter(t)
	if w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes); w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var tenant db.CpiTenant
	database.Where("name = ?", "h-prod").First(&tenant)
	path := "/api/v1/cpiTenant/h-prod"
	for _, dry := range []bool{true, false} {
		q := "?baseRevision=1"
		if dry {
			q += "&dryRun=true"
		}
		w := call(r, "PUT", path+q, "application/json", tenantPutDoc(tenant, `{}`), allScopes)
		var body struct {
			Data service.TenantWriteResult `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatalf("dry=%v: %d %s (%v)", dry, w.Code, w.Body.String(), err)
		}
		if len(body.Data.ExecutionChanges) != 1 || body.Data.ExecutionChanges[0].Stage != "prod" ||
			body.Data.ExecutionChanges[0].Kind != "MEMBERS_REMOVED" || body.Data.ExecutionChanges[0].Tenants[0] != "h-prod" {
			t.Fatalf("bad member delta response: %s", w.Body.String())
		}
		if dry {
			var unchanged db.CpiTenant
			database.First(&unchanged, tenant.ID)
			if unchanged.Labels["tier"] != "hprod" {
				t.Fatal("plan modified labels")
			}
		}
	}
}

func TestTopologyAPI_TmsView(t *testing.T) {
	r, _ := newTopologyRouter(t)

	// 1. DIRECT topology -> 400 TOPOLOGY_NOT_TMS
	w := call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", handlerTopoYAML, allScopes)
	if w.Code != 200 {
		t.Fatalf("create direct: %d %s", w.Code, w.Body.String())
	}
	w = call(r, "GET", "/api/v1/deliveryTopology/h-topo/tmsView", "", "", "DeliveryRule.Read")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "TOPOLOGY_NOT_TMS") {
		t.Fatalf("expected 400 TOPOLOGY_NOT_TMS, got %d %s", w.Code, w.Body.String())
	}

	// 2. TMS topology -> 200 (unavailable when Central TMS not configured in router fixture)
	tmsYAML := strings.Replace(handlerTopoYAML, "name: h-topo", "name: h-tms-topo", 1)
	tmsYAML = strings.Replace(tmsYAML, "transportMode: DIRECT", "transportMode: TMS", 1)
	w = call(r, "POST", "/api/v1/deliveryTopology", "application/yaml", tmsYAML, allScopes)
	if w.Code != 200 {
		t.Fatalf("create tms: %d %s", w.Code, w.Body.String())
	}
	w = call(r, "GET", "/api/v1/deliveryTopology/h-tms-topo/tmsView", "", "", "DeliveryRule.Read")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"available":false`) {
		t.Fatalf("expected 200 unavailable tmsView, got %d %s", w.Code, w.Body.String())
	}

	// 3. Unknown topology -> 404
	w = call(r, "GET", "/api/v1/deliveryTopology/no-such-topo/tmsView", "", "", "DeliveryRule.Read")
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "TOPOLOGY_NOT_FOUND") {
		t.Fatalf("expected 404 TOPOLOGY_NOT_FOUND, got %d %s", w.Code, w.Body.String())
	}
}

func itoa(n uint) string { return strconv.FormatUint(uint64(n), 10) }
