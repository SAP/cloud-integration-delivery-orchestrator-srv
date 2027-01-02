package tms

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/internal/testpg"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cf"

	"gorm.io/gorm"
)

var tmsPgServer *testpg.Server

func TestMain(m *testing.M) {
	var err error
	tmsPgServer, err = testpg.Start()
	if err != nil {
		fmt.Printf("FATAL: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	tmsPgServer.Stop()
	os.Exit(code)
}

// tmsBackend is an httptest server that plays all three roles the Manager needs:
// the Destination Service (GET subaccountDestinations/{name}), the OAuth token
// endpoint, and the TMS API (GET /v2/nodes for candidate validation).
//
// getNodesStatus lets a test make validation fail.
type tmsBackend struct {
	server         *httptest.Server
	getNodesStatus int32 // atomic; 200 by default
}

func newTmsBackend(t *testing.T) *tmsBackend {
	t.Helper()
	b := &tmsBackend{getNodesStatus: http.StatusOK}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/oauth/token"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/subaccountDestinations/"):
			name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cf.Destination{
				Name: name, URL: b.server.URL, Authentication: "OAuth2ClientCredentials",
				TokenServiceURL: b.server.URL + "/oauth/token", ClientId: "cid", ClientSecret: "sec",
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v2/nodes"):
			if s := atomic.LoadInt32(&b.getNodesStatus); s != http.StatusOK {
				w.WriteHeader(int(s))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"nodes": []map[string]any{{"id": 1, "name": "N1"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *tmsBackend) resolver(t *testing.T) *cf.DestinationServiceClient {
	t.Helper()
	r, err := cf.NewDestinationServiceClient(context.Background(), map[string]any{
		"clientid": "p", "clientsecret": "s", "url": b.server.URL, "uri": b.server.URL,
	})
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	return r
}

func newTmsTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	d := tmsPgServer.NewDatabase(t)
	if err := d.AutoMigrate(&db.CentralTmsContext{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return d
}

func okCommit(cf.Destination, time.Time) (uint64, error) { return 1, nil }

// A successful Reconfigure installs the validated candidate as the active
// client; a second one replaces it with a fresh instance. (The config version
// is owned by the DB row, exercised at the service layer — not here.)
func TestReconfigure_InstallsValidatedCandidate(t *testing.T) {
	b := newTmsBackend(t)
	m := NewManager(newTmsTestDB(t), b.resolver(t))

	if _, err := m.Reconfigure(context.Background(), "dest-a", okCommit); err != nil {
		t.Fatalf("first reconfigure: %v", err)
	}
	c1, _, err := m.Get(context.Background())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := m.Reconfigure(context.Background(), "dest-b", okCommit); err != nil {
		t.Fatalf("second reconfigure: %v", err)
	}
	c2, _, _ := m.Get(context.Background())
	if c1 == c2 {
		t.Fatal("expected a new active client after the second reconfigure")
	}
}

// Validation failure (GetNodes non-200) returns an error, does not run commit,
// and does not replace the active client.
func TestReconfigure_ValidationFailurePreservesState(t *testing.T) {
	b := newTmsBackend(t)
	m := NewManager(newTmsTestDB(t), b.resolver(t))

	// Seed a good active entry first.
	if _, err := m.Reconfigure(context.Background(), "good", okCommit); err != nil {
		t.Fatalf("seed reconfigure: %v", err)
	}
	active, _, _ := m.Get(context.Background())

	// Now make GetNodes fail and attempt another reconfigure.
	atomic.StoreInt32(&b.getNodesStatus, http.StatusInternalServerError)
	committed := false
	_, err := m.Reconfigure(context.Background(), "bad", func(cf.Destination, time.Time) (uint64, error) {
		committed = true
		return 0, nil
	})
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if committed {
		t.Fatal("commit must not run when validation fails")
	}
	after, _, _ := m.Get(context.Background())
	if after != active {
		t.Fatal("active client must be preserved after failed reconfigure")
	}
}

// Commit failure (e.g. DB transaction error, version conflict) returns the
// commit error and does not replace the active client.
func TestReconfigure_CommitFailurePreservesState(t *testing.T) {
	b := newTmsBackend(t)
	m := NewManager(newTmsTestDB(t), b.resolver(t))

	if _, err := m.Reconfigure(context.Background(), "good", okCommit); err != nil {
		t.Fatalf("seed reconfigure: %v", err)
	}
	active, _, _ := m.Get(context.Background())

	wantErr := "db boom"
	_, err := m.Reconfigure(context.Background(), "next", func(cf.Destination, time.Time) (uint64, error) {
		return 0, errTest(wantErr)
	})
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("expected commit error %q, got %v", wantErr, err)
	}
	after, _, _ := m.Get(context.Background())
	if after != active {
		t.Fatal("active client must be preserved after commit failure")
	}
}

// Cold-start lazy build (no prior Reconfigure) builds a usable client from the
// saved CentralTmsContext, without running any commit or Rule 4.
func TestEnsureLoaded_ColdStartBuildsClient(t *testing.T) {
	b := newTmsBackend(t)
	d := newTmsTestDB(t)
	if err := d.Create(&db.CentralTmsContext{TmsApiDestinationName: "seeded"}).Error; err != nil {
		t.Fatalf("seed ctx: %v", err)
	}
	m := NewManager(d, b.resolver(t))

	c, _, err := m.Get(context.Background())
	if err != nil {
		t.Fatalf("get (lazy build): %v", err)
	}
	if c == nil {
		t.Fatal("expected a client after lazy build")
	}
}

// Get returns the client together with the generation it was built from: on
// cold-load, the generation of the seeded config row; after a Reconfigure, the
// value that commit returned. Client and generation come from one atomic
// snapshot (L2 fix — callers no longer read the DB separately).
func TestGet_ReportsSourceGeneration(t *testing.T) {
	b := newTmsBackend(t)
	d := newTmsTestDB(t)
	if err := d.Create(&db.CentralTmsContext{TmsApiDestinationName: "seeded", Generation: 7}).Error; err != nil {
		t.Fatalf("seed ctx: %v", err)
	}
	m := NewManager(d, b.resolver(t))

	// Cold-load reports the seeded row's generation.
	_, gen, err := m.Get(context.Background())
	if err != nil {
		t.Fatalf("Get (cold): %v", err)
	}
	if gen != 7 {
		t.Fatalf("cold-load generation = %d, want 7 (from seeded row)", gen)
	}

	// Reconfigure stores the generation its commit returns.
	if _, err := m.Reconfigure(context.Background(), "next", func(cf.Destination, time.Time) (uint64, error) {
		return 42, nil
	}); err != nil {
		t.Fatalf("reconfigure: %v", err)
	}
	_, gen, err = m.Get(context.Background())
	if err != nil {
		t.Fatalf("Get (post-reconfigure): %v", err)
	}
	if gen != 42 {
		t.Fatalf("post-reconfigure generation = %d, want 42 (commit's return value)", gen)
	}
}

// A caller that already obtained a TransportService reference before a
// Reconfigure can continue using it after the swap — the old client is not
// invalidated, only unreachable through subsequent Get calls. Both clients
// reference the same test backend, so GetNodes succeeds on both.
//
// Once a caller has obtained a reference to a TransportService, the swap does
// not invalidate it — the old client is still usable for in-flight work
// (§5.3). This is sequential, not concurrent: both clients point at the same
// test backend.
func TestReconfigure_OldClientRemainsUsableAfterSwap(t *testing.T) {
	b := newTmsBackend(t)
	m := NewManager(newTmsTestDB(t), b.resolver(t))

	if _, err := m.Reconfigure(context.Background(), "dest-a", okCommit); err != nil {
		t.Fatalf("first reconfigure: %v", err)
	}
	c1, _, err := m.Get(context.Background())
	if err != nil {
		t.Fatalf("get c1: %v", err)
	}

	if _, err := m.Reconfigure(context.Background(), "dest-b", okCommit); err != nil {
		t.Fatalf("second reconfigure: %v", err)
	}
	c2, _, err := m.Get(context.Background())
	if err != nil {
		t.Fatalf("get c2: %v", err)
	}

	if c1 == c2 {
		t.Fatal("expected a new active client after the second reconfigure")
	}

	// Old client (c1) is still usable — calling GetNodes must succeed even
	// though the manager's active entry has been replaced by c2.
	if _, err := c1.GetNodes(context.Background()); err != nil {
		t.Fatalf("old client GetNodes after swap: %v (expected usable)", err)
	}

	// New client (c2) is also fully functional.
	if _, err := c2.GetNodes(context.Background()); err != nil {
		t.Fatalf("new client GetNodes: %v", err)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
