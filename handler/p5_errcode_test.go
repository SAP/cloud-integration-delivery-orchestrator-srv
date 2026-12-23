package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cf"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tms"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

type stubTmsNodesProvider struct {
	nodes []db.TransportNode
	err   error
	gen   uint64
}

func (p *stubTmsNodesProvider) Get(_ context.Context) (tms.TransportService, uint64, error) {
	if p.err != nil {
		return nil, 0, p.err
	}
	return &e2eTmsClient{nodes: p.nodes}, p.gen, nil
}
func (p *stubTmsNodesProvider) Destination(_ context.Context) (cf.Destination, error) {
	return cf.Destination{}, p.err
}
func (p *stubTmsNodesProvider) RuntimeInfo(_ context.Context) (tms.RuntimeInfo, error) {
	return tms.RuntimeInfo{}, p.err
}
func (p *stubTmsNodesProvider) Reconfigure(_ context.Context, _ string, _ func(cf.Destination, time.Time) (uint64, error)) (tms.RuntimeInfo, error) {
	return tms.RuntimeInfo{}, p.err
}

func decodeErrBody(t *testing.T, w *httptest.ResponseRecorder) (code, msg string) {
	t.Helper()
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal error body %q: %v", w.Body.String(), err)
	}
	return body.Code, body.Message
}

// TestP5_BootstrapAndTmsExtensionErrorCodes verifies P0 L2: bootstrap and TMS
// extension endpoints translate domain errors via FailErr into 400/404/409/502
// instead of collapsing everything into 500 or 409.
func TestP5_BootstrapAndTmsExtensionErrorCodes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	database := pgServer.NewDatabase(t)
	if err := database.AutoMigrate(
		&db.CpiTenant{}, &db.CentralTmsContext{}, &db.TenantBootstrapJob{},
		&db.DeliveryTopology{}, &db.DeliveryTopologyRevision{},
		&db.DeliveryRule{}, &db.DeliveryRequest{}, &db.ArtifactTenantOperation{},
	); err != nil {
		t.Fatal(err)
	}
	if err := database.Create(&db.CentralTmsContext{TmsApiDestinationName: "TMS", Generation: 1}).Error; err != nil {
		t.Fatal(err)
	}

	l, _ := zap.NewDevelopment()
	tmsProv := &stubTmsNodesProvider{nodes: []db.TransportNode{{ID: 10, Name: "NODE-10"}}, gen: 1}
	h := &Handler{
		db: database,
		svc: &service.Service{
			DB:     database,
			Logger: l.Sugar(),
			TMS:    tmsProv,
		},
	}

	r := gin.New()
	r.POST("/api/v1/cpiTenant/:id/bootstrap/preview", h.PreviewBootstrap)
	r.POST("/api/v1/cpiTenant/:id/bootstrap/apply", h.ApplyBootstrap)
	r.GET("/api/v1/cpiTenant/:id/bootstrap/status", h.GetBootstrapStatus)
	r.POST("/api/v1/cpiTenant/:id/bootstrap/retry", h.RetryBootstrap)
	r.POST("/api/v1/cpiTenant/:id/bootstrap/reset", h.ResetBootstrap)
	r.POST("/api/v1/cpiTenant/:id/tms-extension/node", h.SelectTmsNode)
	r.GET("/api/v1/cpiTenant/:id/tms-extension/routes", h.GetTmsExtensionRoutes)
	r.POST("/api/v1/cpiTenant/:id/tms-extension/preview", h.PreviewTmsExtension)
	r.POST("/api/v1/cpiTenant/:id/tms-extension/apply", h.ApplyTmsExtension)
	r.POST("/api/v1/cpiTenant/:id/tms-extension/reset", h.ResetTmsExtension)
	r.GET("/api/v1/deliveryRequest/:id", h.GetDeliveryRequest)
	r.GET("/api/v1/deliveryRule/:id", h.GetDeliveryRule)
	r.POST("/api/v1/deliveryRule/check", h.RuleCheck)

	req := func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		httpReq := httptest.NewRequest(method, path, strings.NewReader(body))
		httpReq.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, httpReq)
		return w
	}

	// Seed tenants in distinct states for error-code assertions.
	draft := db.CpiTenant{Name: "t-draft", CfApiEndpoint: "https://cf.a", CfOrg: "org-1", LifecycleState: lifecycle.TenantDraft}
	configured := db.CpiTenant{Name: "t-cfg", CfApiEndpoint: "https://cf.a", CfOrg: "org-2", LifecycleState: lifecycle.TenantConfigured}
	readying := db.CpiTenant{Name: "t-readying", CfApiEndpoint: "https://cf.a", CfOrg: "org-3", LifecycleState: lifecycle.TenantReadying, TmsExtensionState: lifecycle.TmsNodeConfirmed}
	tmsBootstrapping := db.CpiTenant{Name: "t-tms-ing", CfApiEndpoint: "https://cf.a", CfOrg: "org-4", LifecycleState: lifecycle.TenantReady, TmsExtensionState: lifecycle.TmsBootstrapping}
	for _, tn := range []*db.CpiTenant{&draft, &configured, &readying, &tmsBootstrapping} {
		if err := database.Create(tn).Error; err != nil {
			t.Fatal(err)
		}
	}

	idStr := func(id uint) string { return strconv.FormatUint(uint64(id), 10) }

	// 1. 404 NOT FOUND across bootstrap / TMS / legacy R3-L2 endpoints.
	for _, tc := range []struct {
		name, method, path, body, wantCode string
	}{
		{"PreviewBootstrap 404", "POST", "/api/v1/cpiTenant/99999/bootstrap/preview", `{"cfToken":"tok"}`, "TENANT_NOT_FOUND"},
		{"ApplyBootstrap 404", "POST", "/api/v1/cpiTenant/99999/bootstrap/apply", `{"cfToken":"tok"}`, "TENANT_NOT_FOUND"},
		{"GetBootstrapStatus 404", "GET", "/api/v1/cpiTenant/" + idStr(configured.ID) + "/bootstrap/status", "", "BOOTSTRAP_JOB_NOT_FOUND"},
		{"ResetBootstrap 404", "POST", "/api/v1/cpiTenant/99999/bootstrap/reset", "", "TENANT_NOT_FOUND"},
		{"PreviewTmsExtension 404", "POST", "/api/v1/cpiTenant/99999/tms-extension/preview", `{"cfToken":"tok"}`, "TENANT_NOT_FOUND"},
		{"ApplyTmsExtension 404", "POST", "/api/v1/cpiTenant/99999/tms-extension/apply", `{"cfToken":"tok"}`, "TENANT_NOT_FOUND"},
		{"ResetTmsExtension 404", "POST", "/api/v1/cpiTenant/99999/tms-extension/reset", "", "TENANT_NOT_FOUND"},
		{"GetTmsExtensionRoutes 404", "GET", "/api/v1/cpiTenant/99999/tms-extension/routes", "", "TENANT_NOT_FOUND"},
		{"GetDeliveryRequest 404 (R3-L2)", "GET", "/api/v1/deliveryRequest/99999", "", "DR_NOT_FOUND"},
		{"GetDeliveryRule 404 (R3-L2)", "GET", "/api/v1/deliveryRule/99999", "", "RULE_NOT_FOUND"},
		{"RuleCheck 404 (R3-L2)", "POST", "/api/v1/deliveryRule/check", `{"deliveryRequestID":99999,"ops":[]}`, "DR_NOT_FOUND"},
	} {
		w := req(tc.method, tc.path, tc.body)
		code, _ := decodeErrBody(t, w)
		if w.Code != http.StatusNotFound || code != tc.wantCode {
			t.Errorf("%s: got %d (%s), want 404 (%s); body=%s", tc.name, w.Code, code, tc.wantCode, w.Body.String())
		}
	}

	// 2. 409 CONFLICT for state-machine & mutual-exclusion guards (formerly 500!).
	for _, tc := range []struct {
		name, method, path, body, wantCode string
	}{
		{"ApplyBootstrap on draft -> 409", "POST", "/api/v1/cpiTenant/" + idStr(draft.ID) + "/bootstrap/apply", `{"cfToken":"tok"}`, "TRANSITION_NOT_ALLOWED"},
		{"ApplyBootstrap while TMS bootstrapping -> 409", "POST", "/api/v1/cpiTenant/" + idStr(tmsBootstrapping.ID) + "/bootstrap/apply", `{"cfToken":"tok"}`, "BOOTSTRAP_CONFLICT"},
		{"ResetBootstrap on readying -> 409", "POST", "/api/v1/cpiTenant/" + idStr(readying.ID) + "/bootstrap/reset", "", "TRANSITION_NOT_ALLOWED"},
		{"ApplyTmsExtension on not onboarded -> 409", "POST", "/api/v1/cpiTenant/" + idStr(configured.ID) + "/tms-extension/apply", `{"cfToken":"tok"}`, "TENANT_NOT_ONBOARDED"},
		{"ApplyTmsExtension while BASE readying -> 409", "POST", "/api/v1/cpiTenant/" + idStr(readying.ID) + "/tms-extension/apply", `{"cfToken":"tok"}`, "BOOTSTRAP_CONFLICT"},
		{"ResetTmsExtension while bootstrapping -> 409", "POST", "/api/v1/cpiTenant/" + idStr(tmsBootstrapping.ID) + "/tms-extension/reset", "", "TMS_TRANSITION_NOT_ALLOWED"},
		{"SelectTmsNode on draft -> 409", "POST", "/api/v1/cpiTenant/" + idStr(draft.ID) + "/tms-extension/node", `{"nodeId":10,"nodeName":"NODE-10"}`, "TENANT_IN_DRAFT"},
		{"SelectTmsNode unknown node -> 409", "POST", "/api/v1/cpiTenant/" + idStr(configured.ID) + "/tms-extension/node", `{"nodeId":99,"nodeName":"MISSING"}`, "TMS_NODE_NOT_FOUND"},
	} {
		w := req(tc.method, tc.path, tc.body)
		code, _ := decodeErrBody(t, w)
		if w.Code != http.StatusConflict || code != tc.wantCode {
			t.Errorf("%s: got %d (%s), want 409 (%s); body=%s", tc.name, w.Code, code, tc.wantCode, w.Body.String())
		}
	}

	// 3. 400 BAD REQUEST for missing node on routes query & invalid inspector token.
	w := req("GET", "/api/v1/cpiTenant/"+idStr(configured.ID)+"/tms-extension/routes", "")
	code, _ := decodeErrBody(t, w)
	if w.Code != http.StatusBadRequest || code != "TMS_NODE_NOT_REGISTERED" {
		t.Errorf("GetTmsExtensionRoutes unbound: got %d (%s), want 400 (TMS_NODE_NOT_REGISTERED)", w.Code, code)
	}

	w = req("POST", "/api/v1/cpiTenant/"+idStr(configured.ID)+"/bootstrap/preview", `{"cfToken":"not-a-jwt"}`)
	code, _ = decodeErrBody(t, w)
	if w.Code != http.StatusBadRequest || code != "BOOTSTRAP_PRECONDITION_FAILED" {
		t.Errorf("PreviewBootstrap invalid JWT: got %d (%s), want 400 (BOOTSTRAP_PRECONDITION_FAILED)", w.Code, code)
	}

	// 4. 502 BAD GATEWAY when Central TMS dependency is unavailable (both SelectTmsNode and GetTmsExtensionRoutes).
	tmsProv.err = context.DeadlineExceeded
	w = req("POST", "/api/v1/cpiTenant/"+idStr(configured.ID)+"/tms-extension/node", `{"nodeId":10,"nodeName":"NODE-10"}`)
	code, _ = decodeErrBody(t, w)
	if w.Code != http.StatusBadGateway || code != "GATEWAY_UNAVAILABLE" {
		t.Errorf("SelectTmsNode TMS down: got %d (%s), want 502 (GATEWAY_UNAVAILABLE)", w.Code, code)
	}

	bound := db.CpiTenant{
		Name:              "t-bound",
		CfApiEndpoint:     "https://cf.a",
		CfOrg:             "org-5",
		LifecycleState:    lifecycle.TenantReady,
		TmsExtensionState: lifecycle.TmsNodeConfirmed,
		TmsSourceNodeID:   10,
		TmsSourceNodeName: "NODE-10",
	}
	if err := database.Create(&bound).Error; err != nil {
		t.Fatal(err)
	}
	w = req("GET", "/api/v1/cpiTenant/"+idStr(bound.ID)+"/tms-extension/routes", "")
	code, _ = decodeErrBody(t, w)
	if w.Code != http.StatusBadGateway || code != "GATEWAY_UNAVAILABLE" {
		t.Errorf("GetTmsExtensionRoutes TMS down: got %d (%s), want 502 (GATEWAY_UNAVAILABLE)", w.Code, code)
	}

	// 5. SelectTmsNode concurrent TMS config change returns 409 TMS_CONFIG_CHANGED
	// (matching frontend SystemConfigView contract).
	tmsProv.err = nil
	tmsProv.gen = 999 // mismatches DB generation=1
	w = req("POST", "/api/v1/cpiTenant/"+idStr(configured.ID)+"/tms-extension/node", `{"nodeId":10,"nodeName":"NODE-10"}`)
	code, _ = decodeErrBody(t, w)
	if w.Code != http.StatusConflict || code != "TMS_CONFIG_CHANGED" {
		t.Errorf("SelectTmsNode config conflict: got %d (%s), want 409 (TMS_CONFIG_CHANGED)", w.Code, code)
	}
}
