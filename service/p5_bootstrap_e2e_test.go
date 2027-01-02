package service

// p5_bootstrap_e2e_test.go — RFC 032 P5 Phase 4 test closure for:
//   - P0 L21: Phase 2 (ReasonInspectFailed) & Phase 3 (ReasonApplyStartFailed) rollback
//   - RFC 033 §12 remaining 3 items:
//       (1) bootstrap destination write invalidates BOTH resolver (providerDest) and
//           CPI manager cache so next Get returns the new URL
//       (2) provider destination write succeeds -> subsequent DB persist fails ->
//           old cached CPI client is STILL invalidated
//       (3) re-select TMS node + Apply writes subscriber TransportManagementService
//           destination with SourceSystemId == new node name

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudfoundry-community/go-cfenv"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cf"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cpi"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
)

// fakeJWT builds an unsigned JWT carrying user_id and a future exp so both
// NewTenantInspector and go-cfclient/v3 accept it as a valid short-lived token.
func fakeJWT(userID string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`{"user_id":%q,"exp":%d}`, userID, time.Now().Add(time.Hour).Unix(),
	)))
	return hdr + "." + pay + ".sig"
}

// fakeDestService simulates a BTP Destination Service (OAuth token + CRUD).
type fakeDestService struct {
	mu    sync.RWMutex
	dests map[string]cf.Destination
	srv   *httptest.Server
}

func newFakeDestService(t *testing.T) *fakeDestService {
	t.Helper()
	f := &fakeDestService{dests: make(map[string]cf.Destination)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/oauth/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "dest-tok",
				"token_type":   "bearer",
				"expires_in":   3600,
			})
		case strings.HasPrefix(r.URL.Path, "/destination-configuration/v1/subaccountDestinations/"):
			name := strings.TrimPrefix(r.URL.Path, "/destination-configuration/v1/subaccountDestinations/")
			f.mu.RLock()
			d, ok := f.dests[name]
			f.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(d)
		case r.URL.Path == "/destination-configuration/v1/subaccountDestinations":
			switch r.Method {
			case http.MethodGet:
				f.mu.RLock()
				list := make([]cf.Destination, 0, len(f.dests))
				for _, d := range f.dests {
					list = append(list, d)
				}
				f.mu.RUnlock()
				_ = json.NewEncoder(w).Encode(list)
			case http.MethodPost, http.MethodPut:
				var d cf.Destination
				if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				f.mu.Lock()
				f.dests[d.Name] = d
				f.mu.Unlock()
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
				} else {
					w.WriteHeader(http.StatusOK)
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDestService) clientWithTTL(t *testing.T) *cf.DestinationServiceClient {
	t.Helper()
	appEnv := &cfenv.App{
		Services: cfenv.Services{
			"destination": []cfenv.Service{
				{
					Label: "destination",
					Credentials: map[string]any{
						"url":          f.srv.URL,
						"uri":          f.srv.URL,
						"clientid":     "cid",
						"clientsecret": "csec",
					},
				},
			},
		},
	}
	c, err := cf.NewDestinationServiceClientFromVCAP(appEnv)
	if err != nil {
		t.Fatalf("NewDestinationServiceClientFromVCAP: %v", err)
	}
	return c
}

func (f *fakeDestService) put(d cf.Destination) {
	f.mu.Lock()
	f.dests[d.Name] = d
	f.mu.Unlock()
}

func (f *fakeDestService) get(name string) (cf.Destination, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	d, ok := f.dests[name]
	return d, ok
}

// fakeCFServer simulates the minimal CF v3 API subset used by TenantInspector
// and bootstrapApplier.
type fakeCFServer struct {
	mu           sync.RWMutex
	failInspect  bool
	spaceGUID    string
	orgGUID      string
	keyCreds     map[string]map[string]any
	createdKeys  map[string]string // name -> guid
	keySeq       int
	srv          *httptest.Server
}

func newFakeCFServer(t *testing.T, orgGUID, spaceGUID string) *fakeCFServer {
	t.Helper()
	f := &fakeCFServer{
		spaceGUID:   spaceGUID,
		orgGUID:     orgGUID,
		keyCreds:    make(map[string]map[string]any),
		createdKeys: make(map[string]string),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		base := "http://" + r.Host

		// CF v3 root discovery endpoint called by go-cfclient/v3 client.New().
		if r.URL.Path == "/" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"links": map[string]any{
					"self":                 map[string]any{"href": base},
					"cloud_controller_v3":  map[string]any{"href": base + "/v3"},
					"uaa":                  map[string]any{"href": base + "/uaa"},
					"login":                map[string]any{"href": base + "/login"},
				},
			})
			return
		}

		f.mu.RLock()
		failInspect := f.failInspect
		f.mu.RUnlock()
		if failInspect {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errors":[{"title":"CF-UnknownError","detail":"boom","code":10001}]}`))
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v3/spaces/"+f.spaceGUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"guid": f.spaceGUID,
				"name": "test-space",
				"relationships": map[string]any{
					"organization": map[string]any{
						"data": map[string]any{"guid": f.orgGUID},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v3/roles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pagination": map[string]any{"total_results": 1, "total_pages": 1},
				"resources":  []any{map[string]any{"guid": "role-1", "type": "space_developer"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v3/service_plans":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pagination": map[string]any{"total_results": 1, "total_pages": 1},
				"resources":  []any{map[string]any{"guid": "plan-1", "name": "api"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v3/service_instances":
			name := r.URL.Query().Get("names")
			var resources []any
			if name == instanceNamePirApi {
				resources = append(resources, map[string]any{"guid": "pir-inst-1", "name": instanceNamePirApi})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pagination": map[string]any{"total_results": len(resources), "total_pages": 1},
				"resources":  resources,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v3/service_credential_bindings":
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.keySeq++
			guid := fmt.Sprintf("temp-key-%d", f.keySeq)
			f.createdKeys[body.Name] = guid
			// Copy temp destination key creds if configured under "__temp_dest__".
			if creds, ok := f.keyCreds["__temp_dest__"]; ok {
				f.keyCreds[guid] = creds
			}
			f.mu.Unlock()
			w.Header().Set("Location", base+"/v3/jobs/job-ok")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v3/service_credential_bindings/"):
			w.Header().Set("Location", base+"/v3/jobs/job-ok")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == "/v3/jobs/job-ok":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"guid":  "job-ok",
				"state": "COMPLETE",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v3/service_credential_bindings":
			name := r.URL.Query().Get("names")
			instGUID := r.URL.Query().Get("service_instance_guids")
			var resources []any
			f.mu.RLock()
			if name != "" {
				if g, ok := f.createdKeys[name]; ok {
					resources = append(resources, map[string]any{"guid": g, "name": name, "type": "key"})
				}
			} else if instGUID == "pir-inst-1" {
				resources = append(resources, map[string]any{"guid": "pir-key-1", "name": keyNamePirApi, "type": "key"})
			}
			f.mu.RUnlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pagination": map[string]any{"total_results": len(resources), "total_pages": 1},
				"resources":  resources,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/details"):
			guid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v3/service_credential_bindings/"), "/details")
			f.mu.RLock()
			creds, ok := f.keyCreds[guid]
			f.mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"credentials": creds})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// ── P0 L21: Phase 2 (ReasonInspectFailed) & Phase 3 (ReasonApplyStartFailed) ──

func TestApplyBootstrap_Phase2InspectFailed_RollsBack(t *testing.T) {
	database := newTestDB(t)
	cfSrv := newFakeCFServer(t, "org-1", "space-1")
	cfSrv.failInspect = true

	l, _ := zap.NewDevelopment()
	svc := &Service{DB: database, Logger: l.Sugar(), CPI: &mockCpiProvider{}, CAS: &mockCasProvider{}}

	tenant := db.CpiTenant{
		Name:           "p5-l21-inspect",
		CfApiEndpoint:  cfSrv.srv.URL,
		CfOrg:          "org-1",
		CfSpace:        "space-1",
		LifecycleState: lifecycle.TenantConfigured,
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ApplyBootstrap(context.Background(), tenant.Name, fakeJWT("u1")); err == nil {
		t.Fatal("expected ApplyBootstrap to fail during Phase 2 inspect")
	}

	var got db.CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.LifecycleState != lifecycle.TenantConfigured {
		t.Errorf("LifecycleState = %q, want %q after Phase 2 rollback", got.LifecycleState, lifecycle.TenantConfigured)
	}
	if got.BlockingReason != lifecycle.ReasonInspectFailed {
		t.Errorf("BlockingReason = %q, want %q", got.BlockingReason, lifecycle.ReasonInspectFailed)
	}
}

func TestApplyTmsExtension_Phase2InspectFailed_RollsBack(t *testing.T) {
	database := newTestDB(t)
	cfSrv := newFakeCFServer(t, "org-1", "space-1")
	cfSrv.failInspect = true

	l, _ := zap.NewDevelopment()
	svc := &Service{DB: database, Logger: l.Sugar(), CPI: &mockCpiProvider{}, CAS: &mockCasProvider{}}

	tenant := db.CpiTenant{
		Name:              "p5-l21-tms-inspect",
		CfApiEndpoint:     cfSrv.srv.URL,
		CfOrg:             "org-1",
		CfSpace:           "space-1",
		LifecycleState:    lifecycle.TenantReady,
		TmsExtensionState: lifecycle.TmsNodeConfirmed,
		TmsSourceNodeID:   10,
		TmsSourceNodeName: "NODE-10",
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ApplyTmsExtension(context.Background(), tenant.Name, fakeJWT("u1")); err == nil {
		t.Fatal("expected ApplyTmsExtension to fail during Phase 2 inspect")
	}

	var got db.CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.TmsExtensionState != lifecycle.TmsNodeConfirmed {
		t.Errorf("TmsExtensionState = %q, want %q after Phase 2 rollback", got.TmsExtensionState, lifecycle.TmsNodeConfirmed)
	}
	if got.TmsBlockingReason != lifecycle.ReasonInspectFailed {
		t.Errorf("TmsBlockingReason = %q, want %q", got.TmsBlockingReason, lifecycle.ReasonInspectFailed)
	}
}

func TestApplyBootstrap_Phase3ApplyStartFailed_RollsBack(t *testing.T) {
	database := newTestDB(t)
	cfSrv := newFakeCFServer(t, "org-1", "space-1")
	l, _ := zap.NewDevelopment()
	svc := &Service{DB: database, Logger: l.Sugar(), CPI: &mockCpiProvider{}, CAS: &mockCasProvider{}}

	tenant := db.CpiTenant{
		Name:           "p5-l21-startfail",
		CfApiEndpoint:  cfSrv.srv.URL,
		CfOrg:          "org-1",
		CfSpace:        "space-1",
		LifecycleState: lifecycle.TenantConfigured,
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}

	// Inject a DB failure specifically when Phase 3 tries to insert TenantBootstrapJob.
	if err := database.Callback().Create().Before("gorm:create").Register("test:fail_job_create", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Table == "tenant_bootstrap_jobs" {
			_ = tx.AddError(errors.New("simulated job insert failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ApplyBootstrap(context.Background(), tenant.Name, fakeJWT("u1")); err == nil {
		t.Fatal("expected ApplyBootstrap to fail in Phase 3 job creation")
	}

	var got db.CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.LifecycleState != lifecycle.TenantConfigured {
		t.Errorf("LifecycleState = %q, want %q after Phase 3 rollback", got.LifecycleState, lifecycle.TenantConfigured)
	}
	if got.BlockingReason != lifecycle.ReasonApplyStartFailed {
		t.Errorf("BlockingReason = %q, want %q", got.BlockingReason, lifecycle.ReasonApplyStartFailed)
	}
}

func TestApplyTmsExtension_Phase3ApplyStartFailed_RollsBack(t *testing.T) {
	database := newTestDB(t)
	seedCentralTmsGen(t, database, 1)
	cfSrv := newFakeCFServer(t, "org-1", "space-1")
	l, _ := zap.NewDevelopment()
	svc := &Service{
		DB:     database,
		Logger: l.Sugar(),
		CPI:    &mockCpiProvider{},
		CAS:    &mockCasProvider{},
		TMS: &mockTmsProvider{
			client: &mockTMSClient{nodes: []db.TransportNode{{ID: 10, Name: "NODE-10"}}},
			db:     database,
		},
	}

	tenant := db.CpiTenant{
		Name:              "p5-l21-tms-startfail",
		CfApiEndpoint:     cfSrv.srv.URL,
		CfOrg:             "org-1",
		CfSpace:           "space-1",
		LifecycleState:    lifecycle.TenantReady,
		TmsExtensionState: lifecycle.TmsNodeConfirmed,
		TmsSourceNodeID:   10,
		TmsSourceNodeName: "NODE-10",
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}

	if err := database.Callback().Create().Before("gorm:create").Register("test:fail_tms_job_create", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Table == "tenant_bootstrap_jobs" {
			_ = tx.AddError(errors.New("simulated tms job insert failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ApplyTmsExtension(context.Background(), tenant.Name, fakeJWT("u1")); err == nil {
		t.Fatal("expected ApplyTmsExtension to fail in Phase 3 job creation")
	}

	var got db.CpiTenant
	if err := database.First(&got, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got.TmsExtensionState != lifecycle.TmsNodeConfirmed {
		t.Errorf("TmsExtensionState = %q, want %q after Phase 3 rollback", got.TmsExtensionState, lifecycle.TmsNodeConfirmed)
	}
	if got.TmsBlockingReason != lifecycle.ReasonApplyStartFailed {
		t.Errorf("TmsBlockingReason = %q, want %q", got.TmsBlockingReason, lifecycle.ReasonApplyStartFailed)
	}
}

// ── RFC 033 §12 (1): Bootstrap write invalidates BOTH resolver & CPI manager ──

func TestRunBootstrap_InvalidatesResolverAndManager_ReturnsNewURL(t *testing.T) {
	database := newTestDB(t)
	providerDestSrv := newFakeDestService(t)
	providerDest := providerDestSrv.clientWithTTL(t)

	// Fake CPI v1 and v2 OAuth/API endpoints to observe which URL the CPI client uses.
	var hitV1, hitV2 int
	cpiV1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth/token") {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-v1", "expires_in": 3600})
			return
		}
		hitV1++
		_ = json.NewEncoder(w).Encode(map[string]any{"d": map[string]any{"results": []any{}}})
	}))
	defer cpiV1.Close()

	cpiV2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth/token") {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-v2", "expires_in": 3600})
			return
		}
		hitV2++
		_ = json.NewEncoder(w).Encode(map[string]any{"d": map[string]any{"results": []any{}}})
	}))
	defer cpiV2.Close()

	cfSrv := newFakeCFServer(t, "org-1", "space-1")
	cfSrv.keyCreds["pir-key-1"] = map[string]any{
		"oauth": map[string]any{
			"url":          cpiV2.URL,
			"tokenurl":     cpiV2.URL + "/oauth/token",
			"clientid":     "cid-v2",
			"clientsecret": "csec-v2",
		},
	}

	tenant := db.CpiTenant{
		Name:           "p5-033-e2e",
		CfApiEndpoint:  cfSrv.srv.URL,
		CfOrg:          "org-1",
		CfSpace:        "space-1",
		LifecycleState: lifecycle.TenantReadying,
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	destName := fmt.Sprintf("CPIDELIVERY_PIR_%d", tenant.ID)
	database.Model(&tenant).Update("pir_api_destination_name", destName)
	tenant.PirApiDestinationName = destName

	// Seed v1 destination and warm BOTH resolver (TTL cache) and CPI manager cache.
	providerDestSrv.put(cf.Destination{
		Name:            destName,
		URL:             cpiV1.URL,
		TokenServiceURL: cpiV1.URL + "/oauth/token",
		ClientId:        "cid-v1",
		ClientSecret:    "csec-v1",
	})
	cpiMgr := cpi.NewManager(database, providerDest)
	cl1, err := cpiMgr.Get(context.Background(), tenant.ID)
	if err != nil {
		t.Fatalf("initial cpiMgr.Get: %v", err)
	}
	if _, err := cl1.GetPackages(context.Background()); err != nil {
		t.Fatalf("v1 GetPackages: %v", err)
	}
	if hitV1 != 1 {
		t.Fatalf("expected hitV1=1, got %d", hitV1)
	}

	job := db.TenantBootstrapJob{CpiTenantID: tenant.ID, Layer: lifecycle.LayerBase, State: lifecycle.JobRunning}
	if err := database.Create(&job).Error; err != nil {
		t.Fatal(err)
	}

	l, _ := zap.NewDevelopment()
	svc := &Service{
		DB:           database,
		Logger:       l.Sugar(),
		ProviderDest: providerDest,
		CPI:          cpiMgr,
		CAS:          &mockCasProvider{},
	}

	result := &InspectionResult{
		OrgGUID:            "org-1",
		PirApiInstanceGUID: "pir-inst-1",
		ServiceKeyGUIDs:    map[string]string{"pir-inst-1": "pir-key-1"},
	}
	svc.runBootstrap(&tenant, job.ID, fakeJWT("u1"), result)

	// Immediately query CPI manager again: BOTH resolver TTL cache and manager cache
	// must have been invalidated by bootstrap write, so GetPackages hits cpiV2.
	cl2, err := cpiMgr.Get(context.Background(), tenant.ID)
	if err != nil {
		t.Fatalf("post-bootstrap cpiMgr.Get: %v", err)
	}
	if _, err := cl2.GetPackages(context.Background()); err != nil {
		t.Fatalf("v2 GetPackages: %v", err)
	}
	if hitV2 != 1 {
		t.Fatalf("expected hitV2=1 after bootstrap invalidation, got hitV1=%d hitV2=%d", hitV1, hitV2)
	}
}

// ── RFC 033 §12 (2): Destination write succeeds -> persist fails -> old client still invalidated ──

func TestRunBootstrap_PersistFailsAfterDestWrite_StillInvalidatesClient(t *testing.T) {
	database := newTestDB(t)
	providerDestSrv := newFakeDestService(t)
	providerDest := providerDestSrv.clientWithTTL(t)

	var hitV2 int
	cpiV1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth/token") {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-v1", "expires_in": 3600})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"d": map[string]any{"results": []any{}}})
	}))
	defer cpiV1.Close()

	cpiV2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth/token") {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok-v2", "expires_in": 3600})
			return
		}
		hitV2++
		_ = json.NewEncoder(w).Encode(map[string]any{"d": map[string]any{"results": []any{}}})
	}))
	defer cpiV2.Close()

	cfSrv := newFakeCFServer(t, "org-1", "space-1")
	cfSrv.keyCreds["pir-key-1"] = map[string]any{
		"oauth": map[string]any{
			"url":          cpiV2.URL,
			"tokenurl":     cpiV2.URL + "/oauth/token",
			"clientid":     "cid-v2",
			"clientsecret": "csec-v2",
		},
	}

	tenant := db.CpiTenant{
		Name:           "p5-033-persist-fail",
		CfApiEndpoint:  cfSrv.srv.URL,
		CfOrg:          "org-1",
		CfSpace:        "space-1",
		LifecycleState: lifecycle.TenantReadying,
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}
	destName := fmt.Sprintf("CPIDELIVERY_PIR_%d", tenant.ID)
	database.Model(&tenant).Update("pir_api_destination_name", destName)
	tenant.PirApiDestinationName = destName

	providerDestSrv.put(cf.Destination{
		Name:            destName,
		URL:             cpiV1.URL,
		TokenServiceURL: cpiV1.URL + "/oauth/token",
		ClientId:        "cid-v1",
		ClientSecret:    "csec-v1",
	})
	cpiMgr := cpi.NewManager(database, providerDest)
	if _, err := cpiMgr.Get(context.Background(), tenant.ID); err != nil {
		t.Fatalf("warm cache: %v", err)
	}

	job := db.TenantBootstrapJob{CpiTenantID: tenant.ID, Layer: lifecycle.LayerBase, State: lifecycle.JobRunning}
	if err := database.Create(&job).Error; err != nil {
		t.Fatal(err)
	}

	// Fail ONLY the post-destination-write persist step (pir_api_destination_name update).
	if err := database.Callback().Update().Before("gorm:update").Register("test:fail_persist_dest", func(tx *gorm.DB) {
		if m, ok := tx.Statement.Dest.(map[string]any); ok {
			if _, has := m["pir_api_destination_name"]; has {
				_ = tx.AddError(errors.New("simulated persist failure"))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}

	l, _ := zap.NewDevelopment()
	svc := &Service{
		DB:           database,
		Logger:       l.Sugar(),
		ProviderDest: providerDest,
		CPI:          cpiMgr,
		CAS:          &mockCasProvider{},
	}

	svc.runBootstrap(&tenant, job.ID, fakeJWT("u1"), &InspectionResult{
		OrgGUID:            "org-1",
		PirApiInstanceGUID: "pir-inst-1",
		ServiceKeyGUIDs:    map[string]string{"pir-inst-1": "pir-key-1"},
	})

	// Job failed and tenant rolled back, yet old v1 client MUST already be invalidated.
	var gotJob db.TenantBootstrapJob
	database.First(&gotJob, job.ID)
	if gotJob.State != lifecycle.JobFailed {
		t.Fatalf("job state = %q, want %q", gotJob.State, lifecycle.JobFailed)
	}
	cl2, err := cpiMgr.Get(context.Background(), tenant.ID)
	if err != nil {
		t.Fatalf("cpiMgr.Get after failed persist: %v", err)
	}
	if _, err := cl2.GetPackages(context.Background()); err != nil {
		t.Fatalf("v2 GetPackages: %v", err)
	}
	if hitV2 != 1 {
		t.Fatalf("expected stale v1 client invalidated so GetPackages hits v2 (hitV2=%d)", hitV2)
	}
}

// ── RFC 033 §12 (3): Re-select node + Apply writes subscriber snapshot with new SourceSystemId ──

func TestTmsExtensionBootstrap_ReselectNodeWritesNewSourceSystemId(t *testing.T) {
	database := newTestDB(t)
	seedCentralTmsGen(t, database, 1)

	providerDestSrv := newFakeDestService(t)
	subscriberDestSrv := newFakeDestService(t)
	cfSrv := newFakeCFServer(t, "org-1", "space-1")

	cfSrv.keyCreds["pir-key-1"] = map[string]any{
		"oauth": map[string]any{
			"url":          "https://cpi-sub.example.com",
			"tokenurl":     "https://uaa.example.com/oauth/token",
			"clientid":     "pir-cid",
			"clientsecret": "pir-csec",
		},
	}
	cfSrv.keyCreds["cas-app-key-1"] = map[string]any{
		"url": "https://cas-app.example.com",
		"uaa": map[string]any{
			"url":          "https://uaa.example.com",
			"clientid":     "cas-app-cid",
			"clientsecret": "cas-app-csec",
		},
	}
	cfSrv.keyCreds["cas-std-key-1"] = map[string]any{
		"url": "https://cas-std.example.com",
		"uaa": map[string]any{
			"url":          "https://uaa.example.com",
			"clientid":     "cas-std-cid",
			"clientsecret": "cas-std-csec",
		},
	}
	cfSrv.keyCreds["__temp_dest__"] = map[string]any{
		"url":          subscriberDestSrv.srv.URL,
		"uri":          subscriberDestSrv.srv.URL,
		"clientid":     "sub-dest-cid",
		"clientsecret": "sub-dest-csec",
	}

	tmsProv := &mockTmsProvider{
		client: &mockTMSClient{nodes: []db.TransportNode{{ID: 200, Name: "NODE_REBOUND_200"}}},
		db:     database,
	}
	// Wrap mockTmsProvider.Destination to return a valid TMS destination snapshot.
	l, _ := zap.NewDevelopment()
	svc := &Service{
		DB:           database,
		Logger:       l.Sugar(),
		ProviderDest: providerDestSrv.clientWithTTL(t),
		CPI:          &mockCpiProvider{},
		CAS:          &mockCasProvider{},
		TMS: &destSnapshotTmsProvider{
			mockTmsProvider: tmsProv,
			dest: cf.Destination{
				Name:            "CENTRAL_TMS",
				Type:            "HTTP",
				URL:             "https://tms.example.com",
				Authentication:  "OAuth2ClientCredentials",
				TokenServiceURL: "https://tms-uaa.example.com/oauth/token",
				ClientId:        "tms-cid",
				ClientSecret:    "tms-csec",
			},
		},
	}

	tenant := db.CpiTenant{
		Name:              "p5-033-reselect",
		CfApiEndpoint:     cfSrv.srv.URL,
		CfOrg:             "org-1",
		CfSpace:           "space-1",
		LifecycleState:    lifecycle.TenantReady,
		TmsExtensionState: lifecycle.TmsBootstrapped,
		TmsSourceNodeID:   100,
		TmsSourceNodeName: "NODE_OLD_100",
	}
	if err := database.Create(&tenant).Error; err != nil {
		t.Fatal(err)
	}

	// Step 1: Re-select TMS node to NODE_REBOUND_200.
	if err := svc.SelectTmsNode(context.Background(), tenant.Name, 200, "NODE_REBOUND_200"); err != nil {
		t.Fatalf("SelectTmsNode: %v", err)
	}
	if err := database.First(&tenant, tenant.ID).Error; err != nil {
		t.Fatal(err)
	}
	if tenant.TmsSourceNodeName != "NODE_REBOUND_200" || tenant.TmsExtensionState != lifecycle.TmsNodeConfirmed {
		t.Fatalf("unexpected tenant after SelectTmsNode: %+v", tenant)
	}

	// Step 2: Transition to bootstrapping and run TMS extension bootstrap.
	if err := svc.TransitionTms(tenant.ID, TmsEventApplyStarted); err != nil {
		t.Fatalf("TransitionTms: %v", err)
	}
	job := db.TenantBootstrapJob{CpiTenantID: tenant.ID, Layer: lifecycle.LayerTMS, State: lifecycle.JobRunning}
	if err := database.Create(&job).Error; err != nil {
		t.Fatal(err)
	}

	svc.runTmsExtensionBootstrap(&tenant, job.ID, fakeJWT("u1"), &InspectionResult{
		OrgGUID:                        "org-1",
		PirApiInstanceGUID:             "pir-inst-1",
		CasApplicationInstanceGUID:     "cas-app-inst-1",
		CasStandardInstanceGUID:        "cas-std-inst-1",
		DestinationServiceInstanceGUID: "dest-inst-1",
		ServiceKeyGUIDs: map[string]string{
			"pir-inst-1":     "pir-key-1",
			"cas-app-inst-1": "cas-app-key-1",
			"cas-std-inst-1": "cas-std-key-1",
		},
	})

	var got db.CpiTenant
	database.First(&got, tenant.ID)
	if got.TmsExtensionState != lifecycle.TmsBootstrapped {
		var gotJob db.TenantBootstrapJob
		database.First(&gotJob, job.ID)
		t.Fatalf("TmsExtensionState = %q, want %q (job err=%q)", got.TmsExtensionState, lifecycle.TmsBootstrapped, gotJob.ErrorDetail)
	}

	// Verify subscriber Destination Service received TransportManagementService
	// with SourceSystemId equal to the newly selected node name.
	tmsDest, ok := subscriberDestSrv.get("TransportManagementService")
	if !ok {
		t.Fatal("subscriber Destination Service missing TransportManagementService")
	}
	if tmsDest.SourceSystemId != "NODE_REBOUND_200" {
		t.Errorf("SourceSystemId = %q, want %q", tmsDest.SourceSystemId, "NODE_REBOUND_200")
	}
	if _, ok := subscriberDestSrv.get("CloudIntegration"); !ok {
		t.Error("subscriber Destination Service missing CloudIntegration")
	}
	if _, ok := subscriberDestSrv.get("ContentAssemblyService"); !ok {
		t.Error("subscriber Destination Service missing ContentAssemblyService")
	}
	if _, ok := providerDestSrv.get(fmt.Sprintf("CPIDELIVERY_CAS_%d", tenant.ID)); !ok {
		t.Error("provider Destination Service missing CPIDELIVERY_CAS_<id>")
	}
}

type destSnapshotTmsProvider struct {
	*mockTmsProvider
	dest cf.Destination
}

func (p *destSnapshotTmsProvider) Destination(_ context.Context) (cf.Destination, error) {
	return p.dest, nil
}
