package service

import (
	"context"
	"errors"
	"gorm.io/gorm"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

// ── fixtures ─────────────────────────────────────────────────────────────────

type topoFixture struct {
	t       *testing.T
	svc     *Service
	tenants map[string]uint
}

func newTopoFixture(t *testing.T, tmsClient *mockTMSClient) *topoFixture {
	t.Helper()
	var svc *Service
	if tmsClient != nil {
		svc = newTestService(nil, testServiceOpts{tms: tmsClient})
	} else {
		svc = newTestService(nil)
	}
	f := &topoFixture{t: t, svc: svc, tenants: map[string]uint{}}
	t.Cleanup(func() {
		testDB.Exec("DELETE FROM delivery_topology_revisions")
		testDB.Exec("DELETE FROM delivery_topologies")
		testDB.Exec("DELETE FROM central_tms_contexts")
		for _, id := range f.tenants {
			testDB.Unscoped().Delete(&db.CpiTenant{}, id)
		}
	})
	return f
}

// tenant creates an onboarded, TMS-ready tenant bound to node.
func (f *topoFixture) tenant(name string, node uint, labels map[string]string) uint {
	f.t.Helper()
	t := db.CpiTenant{Name: name, CfApiEndpoint: "https://api.cf." + name, CfOrg: name,
		LifecycleState: lifecycle.TenantReady, TmsExtensionState: lifecycle.TmsBootstrapped,
		TmsSourceNodeID: node, Labels: labels}
	if err := testDB.Create(&t).Error; err != nil {
		f.t.Fatalf("create tenant %s: %v", name, err)
	}
	f.tenants[name] = t.ID
	return t.ID
}

func yamlInput(t *testing.T, y string) TopologyInput {
	t.Helper()
	docs, err := topology.Decode([]byte(y))
	if err != nil || len(docs) != 1 {
		t.Fatalf("decode: %v (%d docs)", err, len(docs))
	}
	return TopologyInput{Doc: docs[0].Doc, DecodeErrors: docs[0].Errors, DecodeWarnings: docs[0].Warnings}
}

const p1TopoYAML = `schemaVersion: 1
kind: DeliveryTopology
name: p1-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p1-src]}
  - name: prod
    upstream: src
    members:
      selector: {tier: p1prod}
`

func (f *topoFixture) create(y string) TopologyPreview {
	f.t.Helper()
	p, err := f.svc.CreateTopology(context.Background(), yamlInput(f.t, y), "alice", false)
	if err != nil {
		f.t.Fatalf("create: %v %+v", err, p)
	}
	return p
}

func revisionCount(t *testing.T, id uint) int64 {
	var n int64
	testDB.Model(&db.DeliveryTopologyRevision{}).Where("topology_id = ?", id).Count(&n)
	return n
}

// ── create / update ─────────────────────────────────────────────────────────

func TestCreateTopology_DryRunAndApply(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	f.tenant("p1-prod-a", 0, map[string]string{"tier": "p1prod"})
	ctx := context.Background()

	dry, err := f.svc.CreateTopology(ctx, yamlInput(t, p1TopoYAML), "alice", true)
	if err != nil || len(dry.Violations) != 0 || dry.Resolved == nil {
		t.Fatalf("dry-run: %v %+v", err, dry)
	}
	var n int64
	testDB.Model(&db.DeliveryTopology{}).Count(&n)
	if n != 0 {
		t.Fatal("dry-run must not persist")
	}

	p := f.create(p1TopoYAML)
	if p.TopologyID == 0 || p.Revision != 1 || p.Resolved.Origin.TopologyID != p.TopologyID {
		t.Fatalf("unexpected preview %+v", p)
	}
	var rev db.DeliveryTopologyRevision
	testDB.Where("topology_id = ?", p.TopologyID).First(&rev)
	if rev.CreatedBy != "alice" || rev.Definition.Stages[0].Members.Tenants[0] != "p1-src" {
		t.Fatalf("revision stored wrong: %+v", rev)
	}

	cur, plan, err := f.svc.GetTopology(ctx, p.TopologyID)
	if err != nil || cur.Revision.Definition.Stages[0].Members.Tenants[0] != "p1-src" {
		t.Fatalf("detail: %v %+v", err, cur.Revision.Definition)
	}
	if got := plan.Resolved.Stages[1].Members; len(got) != 1 || got[0].Tenant != "p1-prod-a" {
		t.Fatalf("plan members %+v", got)
	}
}

func TestCreateTopology_Rejections(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()

	bad := strings.Replace(p1TopoYAML, "[p1-src]", "[ghost]", 1)
	p, err := f.svc.CreateTopology(ctx, yamlInput(t, bad), "alice", false)
	if !errors.Is(err, ErrTopologyInvalid) || p.Violations[0].Code != topology.ErrTenantNotFound {
		t.Fatalf("want ErrTopologyInvalid/TENANT_NOT_FOUND, got %v %+v", err, p)
	}

	f.create(p1TopoYAML)
	p, err = f.svc.CreateTopology(ctx, yamlInput(t, p1TopoYAML), "alice", false)
	if !errors.Is(err, ErrTopologyInvalid) || p.Violations[0].Code != errTopologyNameTaken {
		t.Fatalf("want name taken, got %v %+v", err, p)
	}
}

func TestUpdateTopology_Revisions(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	f.tenant("p1-prod-a", 0, map[string]string{"tier": "p1prod"})
	f.tenant("p1-prod-b", 0, nil)
	ctx := context.Background()
	id := f.create(p1TopoYAML).TopologyID

	// Same definition with explicit defaults → no new revision.
	same := p1TopoYAML + "    exit: {threshold: ALL}\n    entry: {requireApproval: false}\n"
	p, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, same), "bob", false)
	if err != nil || p.Changed || p.Revision != 1 || revisionCount(t, id) != 1 {
		t.Fatalf("no-op update: %v changed=%v rev=%d count=%d", err, p.Changed, p.Revision, revisionCount(t, id))
	}

	// Real change → revision 2, diff shows added member.
	changed := strings.Replace(p1TopoYAML, "selector: {tier: p1prod}", "selector: {tier: p1prod}\n      tenants: [p1-prod-b]", 1)
	p, err = f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, changed), "bob", false)
	if err != nil || !p.Changed || p.Revision != 2 || p.Resolved.Origin.Revision != 2 || revisionCount(t, id) != 2 {
		t.Fatalf("update: %v %+v", err, p)
	}
	if len(p.Changes) != 1 || p.Changes[0].Kind != topology.ChangeMembersAdded {
		t.Fatalf("changes %+v", p.Changes)
	}

	// Stale base revision → conflict.
	if _, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, p1TopoYAML), "bob", false); !errors.Is(err, ErrTopologyRevisionConflict) {
		t.Fatalf("want conflict, got %v", err)
	}

	revs, err := f.svc.ListTopologyRevisions(ctx, id)
	if err != nil || len(revs) != 2 || revs[0].Revision != 2 || revs[0].CreatedBy != "bob" {
		t.Fatalf("revisions %v %+v", err, revs)
	}
	doc, rev, err := f.svc.GetTopologyRevisionDocument(ctx, id, 1)
	if err != nil || rev != 1 || len(doc.Stages[1].Members.Tenants) != 0 {
		t.Fatalf("revision 1 document: %v %+v", err, doc)
	}
}

func TestGetTopologyRevisionDocument_NotFound(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	id := f.create(p1TopoYAML).TopologyID
	ctx := context.Background()
	if _, _, err := f.svc.GetTopologyRevisionDocument(ctx, id, 9); !errors.Is(err, ErrTopologyRevisionNotFound) || errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("missing revision must have its own error: %v", err)
	}
	if _, _, err := f.svc.GetTopologyRevisionDocument(ctx, id+1000, 9); !errors.Is(err, ErrTopologyNotFound) || errors.Is(err, ErrTopologyRevisionNotFound) {
		t.Fatalf("missing topology must not be a missing revision: %v", err)
	}
	if revisionCount(t, id) != 1 {
		t.Fatal("reading a missing revision must not write any revision")
	}
	if err := f.svc.DeleteTopology(ctx, id, "bob"); err != nil {
		t.Fatal(err)
	}
	for _, revision := range []int{0, 1, 9} {
		if _, _, err := f.svc.GetTopologyRevisionDocument(ctx, id, revision); !errors.Is(err, ErrTopologyNotFound) || errors.Is(err, ErrTopologyRevisionNotFound) {
			t.Fatalf("deleted topology, revision %d: %v", revision, err)
		}
	}
}

func TestTopologyPreviewRevisionIsShared(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	preview, err := f.svc.CreateTopology(ctx, yamlInput(t, p1TopoYAML), "alice", true)
	if err != nil || preview.Revision != 1 || preview.Resolved.Origin.Revision != preview.Revision {
		t.Fatalf("create preview: %v %+v", err, preview)
	}
	created := f.create(p1TopoYAML)
	if created.Revision != preview.Revision || created.Revision != created.Resolved.Origin.Revision {
		t.Fatalf("create must share the preview revision: %+v", created)
	}
	for index, description := range []string{"second", "third"} {
		base := index + 1
		input := yamlInput(t, strings.Replace(p1TopoYAML, "transportMode: DIRECT", "description: "+description+"\ntransportMode: DIRECT", 1))
		preview, err = f.svc.UpdateTopology(ctx, created.TopologyID, base, input, "bob", true)
		if err != nil || preview.Revision != base+1 || preview.Resolved.Origin.Revision != preview.Revision {
			t.Fatalf("update preview: %v %+v", err, preview)
		}
		applied, err := f.svc.UpdateTopology(ctx, created.TopologyID, base, input, "bob", false)
		if err != nil || applied.Revision != preview.Revision || applied.Revision != applied.Resolved.Origin.Revision {
			t.Fatalf("update apply: %v %+v", err, applied)
		}
		stored, err := f.svc.loadTopology(ctx, created.TopologyID)
		if err != nil || stored.Topology.CurrentRevision != applied.Revision || stored.Revision.Revision != applied.Revision {
			t.Fatalf("stored revision differs from preview: %v %+v", err, stored)
		}
		noop, err := f.svc.UpdateTopology(ctx, created.TopologyID, applied.Revision, input, "bob", false)
		if err != nil || noop.Changed || noop.Revision != applied.Revision || noop.Revision != noop.Resolved.Origin.Revision || revisionCount(t, created.TopologyID) != int64(applied.Revision) {
			t.Fatalf("no-op must reuse the current revision: %v %+v", err, noop)
		}
	}
}

func TestUpdateTopology_NoChangePlanOrigin(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	id := f.create(p1TopoYAML).TopologyID
	ctx := context.Background()

	for _, c := range []struct {
		name   string
		yaml   string
		dryRun bool
	}{
		{"apply same definition", p1TopoYAML, false},
		{"preview same definition", p1TopoYAML, true},
		{"apply explicit defaults", p1TopoYAML + "    exit: {threshold: ALL}\n    entry: {requireApproval: false}\n", false},
		{"preview explicit defaults", p1TopoYAML + "    exit: {threshold: ALL}\n    entry: {requireApproval: false}\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, c.yaml), "bob", c.dryRun)
			if err != nil || p.Changed || p.Resolved == nil {
				t.Fatalf("no-op: err=%v preview=%+v", err, p)
			}
			if p.Resolved.Origin.TopologyID != id || p.Resolved.Origin.Revision != 1 {
				t.Fatalf("no-op must use current origin: %+v", p.Resolved.Origin)
			}
			if p.Revision != p.Resolved.Origin.Revision {
				t.Fatalf("response and plan revisions differ: response=%d origin=%d", p.Revision, p.Resolved.Origin.Revision)
			}
			if revisionCount(t, id) != 1 {
				t.Fatal("no-op must not write a revision")
			}
		})
	}
}

func TestUpdateTopology_UnchangedHashDoesNotSkipValidation(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	id := f.create(p1TopoYAML).TopologyID
	// Source gates are invalid and not retained by hash normalization. The hash
	// therefore stays equal, but this must not turn an invalid request into a no-op.
	invalid := strings.Replace(p1TopoYAML, "members: {tenants: [p1-src]}", "members: {tenants: [p1-src]}\n    entry: {requireApproval: true}", 1)
	for _, dryRun := range []bool{true, false} {
		p, err := f.svc.UpdateTopology(context.Background(), id, 1, yamlInput(t, invalid), "bob", dryRun)
		if p.Changed || !hasWarning(p.Violations, topology.ErrSourceGate) || p.Resolved != nil {
			t.Fatalf("hash equality must not suppress structural validation: %+v", p)
		}
		if (dryRun && err != nil) || (!dryRun && !errors.Is(err, ErrTopologyInvalid)) {
			t.Fatalf("dryRun=%v: unexpected error %v", dryRun, err)
		}
		if revisionCount(t, id) != 1 {
			t.Fatal("invalid no-op request must not write a revision")
		}
	}
}

func TestDeleteTopology(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	id := f.create(p1TopoYAML).TopologyID
	ctx := context.Background()
	if err := f.svc.DeleteTopology(ctx, id, "bob"); err != nil {
		t.Fatal(err)
	}
	var deleted db.DeliveryTopology
	if err := testDB.Unscoped().First(&deleted, id).Error; err != nil || !deleted.DeletedAt.Valid || deleted.UpdatedBy != "bob" || deleted.CurrentRevision != 1 {
		t.Fatalf("deletion audit: %+v (%v)", deleted, err)
	}
	var revision db.DeliveryTopologyRevision
	if err := testDB.Where("topology_id = ?", id).First(&revision).Error; err != nil || revision.CreatedBy != "alice" || revisionCount(t, id) != 1 {
		t.Fatalf("deletion must preserve revision history: %+v (%v)", revision, err)
	}
	if _, _, err := f.svc.GetTopology(ctx, id); !errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	if err := f.svc.DeleteTopology(ctx, id, "carol"); !errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	var unchanged db.DeliveryTopology
	if err := testDB.Unscoped().First(&unchanged, id).Error; err != nil || unchanged.UpdatedBy != "bob" || !unchanged.DeletedAt.Time.Equal(deleted.DeletedAt.Time) || !unchanged.UpdatedAt.Equal(deleted.UpdatedAt) {
		t.Fatalf("a repeated delete must not overwrite its audit: %+v (%v)", unchanged, err)
	}
	// The name can be reused after soft delete; the deleted topology stays hidden.
	f.create(p1TopoYAML)
	if list, _ := f.svc.ListTopologies(ctx); len(list) != 1 || list[0].Topology.ID == id {
		t.Fatalf("list after recreate: %+v", list)
	}
	if _, err := f.svc.ListTopologyRevisions(ctx, id); !errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("revisions of a deleted topology: %v", err)
	}
}

func TestDeleteTopology_RollsBackAuditOnFailure(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	id := f.create(p1TopoYAML).TopologyID
	var before db.DeliveryTopology
	if err := testDB.First(&before, id).Error; err != nil {
		t.Fatal(err)
	}
	deleteError := errors.New("delete failed")
	called := false
	if err := testDB.Callback().Delete().Before("gorm:delete").Register(t.Name(), func(tx *gorm.DB) {
		if tx.Statement.Table == "delivery_topologies" {
			called = true
			tx.AddError(deleteError)
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer testDB.Callback().Delete().Remove(t.Name())
	if err := f.svc.DeleteTopology(context.Background(), id, "bob"); !errors.Is(err, deleteError) || !called {
		t.Fatalf("expected injected delete failure, got %v (callback=%v)", err, called)
	}
	var after db.DeliveryTopology
	if err := testDB.Unscoped().First(&after, id).Error; err != nil || after.DeletedAt.Valid || after.UpdatedBy != before.UpdatedBy || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("failed deletion must roll back its audit: before=%+v after=%+v (%v)", before, after, err)
	}
	if revisionCount(t, id) != 1 {
		t.Fatal("failed deletion must preserve revision history")
	}
}

func TestUpdateTopology_CompareAndSwapConflict(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	id := f.create(p1TopoYAML).TopologyID
	changed := strings.Replace(p1TopoYAML, "transportMode: DIRECT", "description: x\ntransportMode: DIRECT", 1)
	p, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, changed), "bob", true)
	if err != nil {
		t.Fatal(err)
	}
	// Another update commits between the pre-check and the write.
	if _, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, changed), "carol", false); err != nil {
		t.Fatal(err)
	}
	if err := testDB.Transaction(func(tx *gorm.DB) error {
		return writeRevisionWithTx(tx, id, 1, p, "bob")
	}); !errors.Is(err, ErrTopologyRevisionConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if revisionCount(t, id) != 2 {
		t.Fatalf("the losing write must not add a revision: %d", revisionCount(t, id))
	}
}

func TestUpdateTopology_Rename(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	id := f.create(p1TopoYAML).TopologyID
	other := f.create(strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-other", 1)).TopologyID
	gone := f.create(strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-gone", 1)).TopologyID
	if err := f.svc.DeleteTopology(ctx, gone, "bob"); err != nil {
		t.Fatal(err)
	}

	// Taken by another active topology → violation.
	taken := strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-other", 1)
	if p, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, taken), "bob", false); !errors.Is(err, ErrTopologyInvalid) ||
		p.Violations[len(p.Violations)-1].Code != errTopologyNameTaken {
		t.Fatalf("want name taken, got %v %+v", err, p.Violations)
	}
	// Keeping its own name is not a conflict; a soft-deleted topology's name is free.
	free := strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-gone", 1)
	p, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, free), "bob", false)
	if err != nil || p.Revision != 2 {
		t.Fatalf("rename to a deleted topology's name: %v %+v", err, p)
	}
	if cur, plan, _ := f.svc.GetTopology(ctx, id); cur.Topology.Name != "p1-gone" || plan.Resolved.Origin.TopologyName != "p1-gone" {
		t.Fatalf("detail after rename: %+v", cur)
	}
	if cur, _, _ := f.svc.GetTopology(ctx, other); cur.Topology.Name != "p1-other" {
		t.Fatalf("other topology changed: %+v", cur)
	}
}

func TestListTopologies_CurrentRevisionOnly(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	id := f.create(p1TopoYAML).TopologyID
	changed := strings.Replace(p1TopoYAML, "transportMode: DIRECT", "description: second\ntransportMode: DIRECT", 1)
	if _, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, changed), "bob", false); err != nil {
		t.Fatal(err)
	}
	list, err := f.svc.ListTopologies(ctx)
	if err != nil || len(list) != 1 || list[0].Topology.CurrentRevision != 2 || list[0].Revision.Definition.Description != "second" {
		t.Fatalf("list: %v %+v", err, list)
	}
}

// ── TMS environment ─────────────────────────────────────────────────────────

func TestTopologyEnv_TmsAvailability(t *testing.T) {
	ctx := context.Background()

	f := newTopoFixture(t, nil)
	env, err := f.svc.TopologyEnv(ctx, true)
	if err != nil || env.Tms != nil || env.TmsUnavailable != lifecycle.TmsReasonCentralTmsNotConfigured {
		t.Fatalf("not configured: %v %+v", err, env.TmsUnavailable)
	}
	testDB.Create(&db.CentralTmsContext{TmsApiDestinationName: "TMS_DEST"})
	if env, _ = f.svc.TopologyEnv(ctx, true); env.TmsUnavailable != lifecycle.TmsReasonCentralTmsNotLoaded {
		t.Fatalf("not loaded: %s", env.TmsUnavailable)
	}

	failing := newTopoFixture(t, &mockTMSClient{nodesErr: errors.New("boom")})
	if env, _ = failing.svc.TopologyEnv(ctx, true); env.TmsUnavailable != TmsReasonReadFailed {
		t.Fatalf("read failed: %s", env.TmsUnavailable)
	}

	ok := newTopoFixture(t, &mockTMSClient{
		nodes:  []db.TransportNode{{ID: 1, Name: "N1"}, {ID: 2, Name: "N2"}},
		routes: []db.TransportRoute{{SourceNodeID: 1, TargetNodeID: 2}},
	})
	env, _ = ok.svc.TopologyEnv(ctx, true)
	if env.Tms == nil || env.Tms.Nodes[2] != "N2" || len(env.Tms.Routes) != 1 {
		t.Fatalf("graph %+v", env.Tms)
	}
}

func TestTopologyPlan_TmsUnreachable(t *testing.T) {
	f := newTopoFixture(t, &mockTMSClient{
		nodes:  []db.TransportNode{{ID: 1, Name: "N1"}, {ID: 2, Name: "N2"}, {ID: 3, Name: "N3"}},
		routes: []db.TransportRoute{{SourceNodeID: 1, TargetNodeID: 2}},
	})
	f.tenant("p1-src", 1, nil)
	f.tenant("p1-prod-a", 2, map[string]string{"tier": "p1prod"})
	f.tenant("p1-prod-b", 3, map[string]string{"tier": "p1prod"})
	p := f.create(strings.Replace(p1TopoYAML, "DIRECT", "TMS", 1))

	var x *topology.Exclusion
	for i := range p.Resolved.Report.Excluded {
		if p.Resolved.Report.Excluded[i].Tenant == "p1-prod-b" {
			x = &p.Resolved.Report.Excluded[i]
		}
	}
	if x == nil || x.Cause != topology.CauseUnreachable || !strings.Contains(x.Detail, "p1-src") {
		t.Fatalf("p1-prod-b should be UNREACHABLE: %+v", p.Resolved.Report.Excluded)
	}
}

// ── labels ──────────────────────────────────────────────────────────────────

const p1TwoStageYAML = `schemaVersion: 1
kind: DeliveryTopology
name: p1-two
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [p1-src]}
  - name: test
    upstream: src
    members: {selector: {tier: p1test}}
  - name: prod
    upstream: test
    members: {selector: {tier: p1prod}}
`

func TestNewValueWarnings_OnlyEditedValues(t *testing.T) {
	env := topology.Env{Tenants: map[uint]topology.TenantInfo{
		1: {ID: 1, Name: "edited", Labels: map[string]string{"tier": "prod", "region": "eu", "empty": ""}},
		2: {ID: 2, Name: "other", Labels: map[string]string{"tier": "test", "region": "us", "shared": "existing"}},
	}}
	for _, c := range []struct {
		name   string
		labels map[string]string
		keys   []string
	}{
		{"unchanged unique values", map[string]string{"tier": "prod", "region": "eu", "empty": ""}, nil},
		{"added unused values sorted", map[string]string{"tier": "prod", "z": "new", "a": "new"}, []string{"a", "z"}},
		{"changed unused value", map[string]string{"tier": "prod", "region": "ap"}, []string{"region"}},
		{"changed value used by another tenant", map[string]string{"tier": "prod", "region": "us"}, nil},
		{"added value used by another tenant", map[string]string{"shared": "existing"}, nil},
		{"added empty value", map[string]string{"newEmpty": ""}, []string{"newEmpty"}},
		{"unchanged empty value", map[string]string{"empty": ""}, nil},
		{"changed to empty value", map[string]string{"region": ""}, []string{"region"}},
		{"removed labels", map[string]string{}, nil},
		{"nil labels", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			warnings := newValueWarnings(env, 1, c.labels)
			var keys []string
			for _, warning := range warnings {
				if warning.Code != LabelWarnNewValue || !strings.Contains(warning.Message, warning.Path+"="+c.labels[warning.Path]) {
					t.Fatalf("unexpected warning: %+v", warning)
				}
				keys = append(keys, warning.Path)
			}
			if !slices.Equal(keys, c.keys) {
				t.Fatalf("want warnings for %v, got %+v", c.keys, warnings)
			}
		})
	}
}

func TestTenantLabels_NewValueWarningOnlyForCurrentEdit(t *testing.T) {
	f := newTopoFixture(t, nil)
	id := f.tenant("p1-unique", 0, map[string]string{"tier": "prod", "region": "eu"})
	ctx := context.Background()
	res, err := f.svc.PlanTenantLabels(ctx, id, map[string]string{"tier": "prod", "region": "eu"})
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("no-op must not repeat unique values: %v %+v", err, res.Warnings)
	}
	labels := map[string]string{"tier": "prod", "region": "ap"}
	for _, apply := range []bool{false, true} {
		if apply {
			res, err = f.svc.ApplyTenantLabels(ctx, id, labels, false, "alice")
		} else {
			res, err = f.svc.PlanTenantLabels(ctx, id, labels)
		}
		if err != nil || len(res.Warnings) != 1 || res.Warnings[0].Code != LabelWarnNewValue || res.Warnings[0].Path != "region" {
			t.Fatalf("only this edit's new region should warn: apply=%v err=%v warnings=%+v", apply, err, res.Warnings)
		}
	}
	res, err = f.svc.PlanTenantLabels(ctx, id, labels)
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("after apply the value is unchanged, not new again: %v %+v", err, res.Warnings)
	}
}

func TestTenantLabels_PrefixedKeys(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	tenantID := f.tenant("p1-prefixed", 0, nil)
	prefixed := "delivery.example.com/tier"
	topologyID := f.create(strings.Replace(p1TopoYAML, "selector: {tier: p1prod}", "selector: {"+prefixed+": p1prod}", 1)).TopologyID
	ctx := context.Background()
	labels := map[string]string{prefixed: "p1prod"}
	preview, err := f.svc.PlanTenantLabels(ctx, tenantID, labels)
	if err != nil || len(preview.Violations) != 0 || len(preview.Changes) != 1 || preview.Changes[0].Kind != LabelChangeJoin || preview.Changes[0].ToStage != "prod" {
		t.Fatalf("prefixed labels must preview a selector join: %+v (%v)", preview, err)
	}
	var before db.CpiTenant
	if err := testDB.First(&before, tenantID).Error; err != nil || len(before.Labels) != 0 {
		t.Fatalf("preview must not write labels: %+v (%v)", before.Labels, err)
	}
	applied, err := f.svc.ApplyTenantLabels(ctx, tenantID, labels, false, "alice")
	if err != nil || applied.Labels[prefixed] != "p1prod" || len(applied.Labels) != 1 {
		t.Fatalf("prefixed labels must apply without normalization: %+v (%v)", applied, err)
	}
	_, detailPlan, err := f.svc.GetTopology(ctx, topologyID)
	if err != nil || detailPlan.Resolved == nil || len(detailPlan.Resolved.Stages[1].Members) != 1 || detailPlan.Resolved.Stages[1].Members[0].TenantID != tenantID {
		t.Fatalf("prefixed selector must resolve the stored labels: %+v (%v)", detailPlan.Resolved, err)
	}
	usage, err := f.svc.LabelUsage(ctx)
	if err != nil || len(usage) != 1 || usage[0].Key != prefixed || len(usage[0].Values) != 1 || usage[0].Values[0].Value != "p1prod" || usage[0].Values[0].Count != 1 {
		t.Fatalf("label usage must preserve the full key: %+v (%v)", usage, err)
	}
	invalid := map[string]string{"Delivery.example.com/tier": "p1prod"}
	if _, err := f.svc.PlanTenantLabels(ctx, tenantID, invalid); !errors.Is(err, ErrLabelsInvalid) {
		t.Fatalf("invalid prefix must be rejected by shared validation: %v", err)
	}
	if _, err := f.svc.ApplyTenantLabels(ctx, tenantID, invalid, false, "bob"); !errors.Is(err, ErrLabelsInvalid) {
		t.Fatalf("invalid prefix must not apply: %v", err)
	}
	var after db.CpiTenant
	if err := testDB.First(&after, tenantID).Error; err != nil || len(after.Labels) != 1 || after.Labels[prefixed] != "p1prod" {
		t.Fatalf("invalid input must preserve stored labels: %+v (%v)", after.Labels, err)
	}
}

func TestTenantLabels_PlanAndApply(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	f.tenant("p1-other", 0, map[string]string{"tier": "p1prod"})
	tid := f.tenant("p1-new", 0, nil)
	id := f.create(p1TwoStageYAML).TopologyID
	ctx := context.Background()

	// Join.
	res, err := f.svc.PlanTenantLabels(ctx, tid, map[string]string{"tier": "p1test"})
	if err != nil || len(res.Changes) != 1 || res.Changes[0].Kind != LabelChangeJoin || res.Changes[0].ToStage != "test" {
		t.Fatalf("join: %v %+v", err, res)
	}
	if !hasWarning(res.Warnings, LabelWarnNewValue) {
		t.Fatalf("p1test is a new value: %+v", res.Warnings)
	}
	if hasWarning(res.Warnings, topology.RejectStageEmpty) {
		t.Fatalf("joining the empty stage removes STAGE_EMPTY, it must not warn: %+v", res.Warnings)
	}
	if _, err := f.svc.ApplyTenantLabels(ctx, tid, map[string]string{"tier": "p1test"}, false, "alice"); err != nil {
		t.Fatal(err)
	}
	var stored db.CpiTenant
	testDB.First(&stored, tid)
	if stored.Labels["tier"] != "p1test" || stored.UpdatedBy != "alice" {
		t.Fatalf("labels not stored: %+v", stored.Labels)
	}

	// Move across stages requires confirm.
	if _, err := f.svc.ApplyTenantLabels(ctx, tid, map[string]string{"tier": "p1prod"}, false, "alice"); !errors.Is(err, ErrLabelsConfirmRequired) {
		t.Fatalf("want confirm required, got %v", err)
	}
	if res, err = f.svc.ApplyTenantLabels(ctx, tid, map[string]string{"tier": "p1prod"}, true, "alice"); err != nil || res.Changes[0].Kind != LabelChangeMove {
		t.Fatalf("move: %v %+v", err, res)
	}
	// p1-new was the only member of test: the move empties it, a new rejection
	// reported as a warning that does not block apply.
	if !hasWarning(res.Warnings, topology.RejectStageEmpty) {
		t.Fatalf("emptying test should warn STAGE_EMPTY: %+v", res.Warnings)
	}

	// Leave all topologies.
	res, _ = f.svc.PlanTenantLabels(ctx, tid, map[string]string{})
	if len(res.Changes) != 1 || res.Changes[0].Kind != LabelChangeLeave || !hasWarning(res.Warnings, LabelWarnLeavesAll) {
		t.Fatalf("leave: %+v", res)
	}

	// I4: matching two stages at once is rejected.
	both := strings.Replace(p1TwoStageYAML, "{selector: {tier: p1prod}}", "{selector: {zone: p1z}}", 1)
	both = strings.Replace(both, "{selector: {tier: p1test}}", "{selector: {tier: p1prod}}", 1)
	if _, err := f.svc.UpdateTopology(ctx, id, 1, yamlInput(t, both), "bob", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ApplyTenantLabels(ctx, tid, map[string]string{"tier": "p1prod", "zone": "p1z"}, true, "alice"); !errors.Is(err, ErrLabelsI4Violation) {
		t.Fatalf("want I4 violation, got %v", err)
	}
	// Another tenant's existing I4 violation does not block this tenant.
	var other db.CpiTenant
	testDB.Where("name = ?", "p1-other").First(&other)
	other.Labels = map[string]string{"tier": "p1prod", "zone": "p1z"}
	testDB.Model(&other).Select("labels").Updates(&other)
	if _, plan, err := f.svc.GetTopology(ctx, id); err != nil || !hasWarning(plan.Violations, topology.ErrTenantInManyStages) {
		t.Fatalf("setup: p1-other should violate I4: %v %+v", err, plan.Violations)
	}
	if res, err = f.svc.PlanTenantLabels(ctx, tid, map[string]string{"tier": "p1prod"}); err != nil || len(res.Violations) != 0 {
		t.Fatalf("other tenant's violation leaked: %v %+v", err, res.Violations)
	}

	// Invalid label format.
	if _, err := f.svc.PlanTenantLabels(ctx, tid, map[string]string{"-bad": "x"}); !errors.Is(err, ErrLabelsInvalid) {
		t.Fatalf("want invalid, got %v", err)
	}
	if _, err := f.svc.PlanTenantLabels(ctx, 999999, nil); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
}

func TestTenantLabels_CascadingExecutionChanges(t *testing.T) {
	f := newTopoFixture(t, &mockTMSClient{
		nodes:  []db.TransportNode{{ID: 1, Name: "src"}, {ID: 2, Name: "preprod-x"}, {ID: 3, Name: "prod-a"}, {ID: 4, Name: "preprod-y"}, {ID: 5, Name: "prod-b"}, {ID: 6, Name: "prod-old"}},
		routes: []db.TransportRoute{{SourceNodeID: 1, TargetNodeID: 2}, {SourceNodeID: 1, TargetNodeID: 4}, {SourceNodeID: 2, TargetNodeID: 3}, {SourceNodeID: 4, TargetNodeID: 5}},
	})
	f.tenant("p1-src", 1, nil)
	x := f.tenant("preprod-x", 2, map[string]string{"tier": "p1test"})
	f.tenant("preprod-y", 4, map[string]string{"tier": "p1test"})
	a := f.tenant("prod-a", 3, map[string]string{"tier": "p1prod"})
	f.tenant("prod-b", 5, map[string]string{"tier": "p1prod"})
	f.tenant("prod-old", 6, map[string]string{"tier": "p1prod"}) // unreachable before and after
	yaml := strings.Replace(p1TwoStageYAML, "transportMode: DIRECT", "transportMode: TMS", 1)
	first := f.create(yaml).TopologyID
	second := f.create(strings.Replace(yaml, "name: p1-two", "name: p1-second", 1)).TopologyID
	ctx := context.Background()

	check := func(res LabelPlanResult, kind topology.ChangeKind) {
		t.Helper()
		if len(res.Changes) != 2 || len(res.ExecutionChanges) != 4 || res.RequiresConfirm || len(res.Violations) != 0 {
			t.Fatalf("expected own changes plus downstream changes in both topologies: %+v", res)
		}
		seen := map[uint]map[string]bool{}
		for _, c := range res.ExecutionChanges {
			if (c.TopologyID != first && c.TopologyID != second) || c.Topology == "" || c.Kind != kind {
				t.Fatalf("wrong topology or kind: %+v", c)
			}
			if seen[c.TopologyID] == nil {
				seen[c.TopologyID] = map[string]bool{}
			}
			seen[c.TopologyID][c.Stage] = true
			want := "preprod-x"
			if c.Stage == "prod" {
				want = "prod-a"
			} else if c.Stage != "test" {
				t.Fatalf("unexpected stage: %+v", c)
			}
			if len(c.Tenants) != 1 || c.Tenants[0] != want {
				t.Fatalf("unrelated members leaked: %+v", c)
			}
			if kind == topology.ChangeMembersLeft && c.Stage == "prod" {
				if len(c.Excluded) != 1 || c.Excluded[0].Tenant != "prod-a" || c.Excluded[0].Stage != "prod" ||
					c.Excluded[0].Cause != topology.CauseUnreachable || c.Excluded[0].Detail == "" {
					t.Fatalf("missing downstream exclusion reason: %+v", c)
				}
			} else if len(c.Excluded) != 0 {
				t.Fatalf("unrelated or old exclusions leaked: %+v", c)
			}
		}
		for _, id := range []uint{first, second} {
			if !seen[id]["test"] || !seen[id]["prod"] {
				t.Fatalf("missing stage changes: %+v", seen)
			}
		}
		if hasWarning(res.Warnings, topology.RejectStageEmpty) || hasWarning(res.Warnings, LabelWarnUnreachable) {
			t.Fatalf("neither an empty stage nor a new own reachability failure: %+v", res.Warnings)
		}
	}

	res, err := f.svc.PlanTenantLabels(ctx, x, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	check(res, topology.ChangeMembersLeft)
	// A preview must not mutate labels or topology revisions.
	var stored db.CpiTenant
	testDB.First(&stored, x)
	if stored.Labels["tier"] != "p1test" || revisionCount(t, first) != 1 || revisionCount(t, second) != 1 {
		t.Fatal("preview changed stored data")
	}
	res, err = f.svc.ApplyTenantLabels(ctx, x, map[string]string{}, false, "alice")
	if err != nil {
		t.Fatalf("downstream losses must not block apply or require confirm: %v", err)
	}
	check(res, topology.ChangeMembersLeft)
	// Changing labels on x never changes the downstream tenant's stored labels.
	var downstream db.CpiTenant
	testDB.First(&downstream, a)
	if downstream.Labels["tier"] != "p1prod" {
		t.Fatal("downstream tenant labels changed")
	}
	res, err = f.svc.PlanTenantLabels(ctx, x, map[string]string{})
	if err != nil || len(res.ExecutionChanges) != 0 || res.ExecutionChanges == nil || len(res.Changes) != 0 {
		t.Fatalf("no-op must have empty arrays, not replay existing exclusions: %v %+v", err, res)
	}
	res, err = f.svc.PlanTenantLabels(ctx, x, map[string]string{"note": "new"})
	if err != nil || len(res.ExecutionChanges) != 0 {
		t.Fatalf("irrelevant label must not replay existing exclusions: %v %+v", err, res)
	}
	res, err = f.svc.ApplyTenantLabels(ctx, x, map[string]string{"tier": "p1test"}, false, "alice")
	if err != nil {
		t.Fatal(err)
	}
	check(res, topology.ChangeMembersAdded)
}

func TestTenantLabels_UnreadableTmsDoesNotInventCascade(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 1, nil)
	x := f.tenant("preprod-x", 2, map[string]string{"tier": "p1test"})
	f.tenant("prod-a", 3, map[string]string{"tier": "p1prod"})
	f.create(strings.Replace(p1TwoStageYAML, "transportMode: DIRECT", "transportMode: TMS", 1))
	res, err := f.svc.PlanTenantLabels(context.Background(), x, map[string]string{})
	if err != nil || len(res.ExecutionChanges) != 1 || res.ExecutionChanges[0].Stage != "test" ||
		len(res.ExecutionChanges[0].Excluded) != 0 {
		t.Fatalf("unreadable cTMS must not invent downstream exclusions: %v %+v", err, res)
	}
}

func TestLabelEffectOn_MultipleStagesKeepsIndependentResults(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	id := f.tenant("p1-new", 0, map[string]string{"tier": "p1test"})
	yaml := strings.Replace(p1TwoStageYAML, "{selector: {tier: p1prod}}", "{selector: {zone: p1z}}", 1)
	topologyID := f.create(yaml).TopologyID
	ctx := context.Background()
	cur, err := f.svc.loadTopology(ctx, topologyID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.svc.TopologyEnv(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	after, ok := withLabels(before, id, map[string]string{"tier": "p1test", "zone": "p1z"})
	if !ok {
		t.Fatal("expected tenant to exist in env")
	}
	e := labelEffectOn(*cur, before, after, id, "p1-new")
	if len(e.stagesAfter) != 2 || e.change != nil || len(e.violations) != 1 || e.violations[0].Code != topology.ErrTenantInManyStages {
		t.Fatalf("I4 must be a violation, not a membership summary: %+v", e)
	}
	if len(e.warnings) != 0 {
		t.Fatalf("I4 must not turn into an entry warning: %+v", e.warnings)
	}
	if len(e.executionChanges) != 1 || e.executionChanges[0].Stage != "prod" || e.executionChanges[0].Kind != topology.ChangeMembersAdded {
		t.Fatalf("I4 must not suppress independent execution changes: %+v", e.executionChanges)
	}
}

func TestWithLabels_MissingTenantReturnsFalse(t *testing.T) {
	before := topology.Env{Tenants: map[uint]topology.TenantInfo{
		1: {ID: 1, Name: "p1-a", Labels: map[string]string{"tier": "test"}},
	}}
	if _, ok := withLabels(before, 999, map[string]string{"tier": "prod"}); ok {
		t.Fatal("expected ok=false when tenant is absent from env")
	}
	if _, exists := before.Tenants[999]; exists {
		t.Fatal("missing tenant must not mutate original env")
	}
}

func TestTenantLabels_NotReadyWarningAndMembership(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	tid := f.tenant("p1-new", 0, nil)
	testDB.Model(&db.CpiTenant{}).Where("id = ?", tid).Update("lifecycle_state", lifecycle.TenantConfigured)
	f.create(p1TwoStageYAML)
	ctx := context.Background()

	res, err := f.svc.PlanTenantLabels(ctx, tid, map[string]string{"tier": "p1test"})
	if err != nil || !hasWarning(res.Warnings, LabelWarnNotReady) {
		t.Fatalf("want NOT_READY warning: %v %+v", err, res.Warnings)
	}
	if len(res.ExecutionChanges) != 0 {
		t.Fatalf("joining unready changes membership, not execution members: %+v", res.ExecutionChanges)
	}
	if _, err := f.svc.ApplyTenantLabels(ctx, tid, map[string]string{"tier": "p1test"}, false, "alice"); err != nil {
		t.Fatal(err)
	}
	ms, err := f.svc.TenantTopologies(ctx, tid)
	if err != nil || len(ms) != 1 || ms[0].Stage != "test" || ms[0].Status != MembershipStatus(topology.CauseNotReady) {
		t.Fatalf("membership: %v %+v", err, ms)
	}
	ms, _ = f.svc.TenantTopologies(ctx, f.tenants["p1-src"])
	if len(ms) != 1 || ms[0].Status != MembershipMember {
		t.Fatalf("source membership: %+v", ms)
	}

	usage, err := f.svc.LabelUsage(ctx)
	if err != nil || len(usage) != 1 || usage[0].Key != "tier" || usage[0].Values[0].Count != 1 {
		t.Fatalf("usage: %v %+v", err, usage)
	}
}

func TestTenantLabels_ApplyDetectsConcurrentChange(t *testing.T) {
	f := newTopoFixture(t, nil)
	tid := f.tenant("p1-new", 0, map[string]string{"tier": "a"})
	basis := map[string]string{"tier": "a"}
	// Another apply commits after this one planned on {tier: a}.
	if err := testDB.Transaction(func(tx *gorm.DB) error {
		return writeLabelsWithTx(tx, tid, basis, map[string]string{"tier": "b"}, "carol")
	}); err != nil {
		t.Fatal(err)
	}
	if err := testDB.Transaction(func(tx *gorm.DB) error {
		return writeLabelsWithTx(tx, tid, basis, map[string]string{"tier": "c"}, "bob")
	}); !errors.Is(err, ErrLabelsChanged) {
		t.Fatalf("want ErrLabelsChanged, got %v", err)
	}
	var stored db.CpiTenant
	testDB.First(&stored, tid)
	if stored.Labels["tier"] != "b" || stored.UpdatedBy != "carol" {
		t.Fatalf("the first apply must win: %+v %s", stored.Labels, stored.UpdatedBy)
	}
}

func TestTenantLabels_ApplyOnDeletedTenant(t *testing.T) {
	f := newTopoFixture(t, nil)
	tid := f.tenant("p1-gone", 0, nil)
	testDB.Delete(&db.CpiTenant{}, tid)
	if _, err := f.svc.ApplyTenantLabels(context.Background(), tid, map[string]string{"tier": "x"}, true, "alice"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("want ErrTenantNotFound, got %v", err)
	}
}

func TestTenantLabels_TmsUnreadableWarning(t *testing.T) {
	f := newTopoFixture(t, nil) // no Central TMS configured → R3
	f.tenant("p1-src", 1, nil)
	tid := f.tenant("p1-new", 2, nil)
	f.create(strings.Replace(p1TwoStageYAML, "transportMode: DIRECT", "transportMode: TMS", 1))

	res, err := f.svc.PlanTenantLabels(context.Background(), tid, map[string]string{"tier": "p1test"})
	if err != nil || !hasWarning(res.Warnings, LabelWarnReachabilityUnknown) || len(res.Violations) != 0 {
		t.Fatalf("want REACHABILITY_UNKNOWN warning: %v %+v", err, res)
	}
}

func TestTopology_RuleReferencesAndDeleteProtection(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	f.tenant("p1-prod", 0, map[string]string{"tier": "p1prod"})
	topoID := f.create(p1TopoYAML).TopologyID

	r1 := db.DeliveryRule{Name: "p2-rule-b", VersionPattern: "1.*.*", TopologyID: &topoID, Active: true}
	r2 := db.DeliveryRule{Name: "p2-rule-a", VersionPattern: "2.*.*", TopologyID: &topoID, Active: true}
	if err := testDB.Create(&r1).Error; err != nil {
		t.Fatal(err)
	}
	if err := testDB.Create(&r2).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		testDB.Unscoped().Delete(&db.DeliveryRule{}, r1.ID)
		testDB.Unscoped().Delete(&db.DeliveryRule{}, r2.ID)
	})

	ctx := context.Background()
	list, err := f.svc.ListTopologies(ctx)
	if err != nil || len(list) != 1 || len(list[0].ReferencedByRules) != 2 ||
		list[0].ReferencedByRules[0] != "p2-rule-a" || list[0].ReferencedByRules[1] != "p2-rule-b" {
		t.Fatalf("ListTopologies referencedByRules: %v %+v", err, list)
	}

	cur, _, err := f.svc.GetTopology(ctx, topoID)
	if err != nil || len(cur.ReferencedByRules) != 2 {
		t.Fatalf("GetTopology referencedByRules: %v %+v", err, cur.ReferencedByRules)
	}

	preview, err := f.svc.UpdateTopology(ctx, topoID, 1, yamlInput(t, p1TopoYAML), "bob", true)
	if err != nil || preview.ReferencedRuleCount != 2 {
		t.Fatalf("UpdateTopology dryRun referencedRuleCount: %v %+v", err, preview)
	}

	// Deletion must be rejected and leave updated_by untouched.
	if err := f.svc.DeleteTopology(ctx, topoID, "deleter"); !errors.Is(err, ErrTopologyInUse) {
		t.Fatalf("expected ErrTopologyInUse, got %v", err)
	}
	var stored db.DeliveryTopology
	if err := testDB.First(&stored, topoID).Error; err != nil || stored.UpdatedBy == "deleter" {
		t.Fatalf("rejected delete mutated topology: %v %+v", err, stored)
	}

	// Soft-deleting the referencing rules unblocks deletion.
	testDB.Delete(&db.DeliveryRule{}, r1.ID)
	testDB.Delete(&db.DeliveryRule{}, r2.ID)
	if err := f.svc.DeleteTopology(ctx, topoID, "deleter"); err != nil {
		t.Fatalf("DeleteTopology after rules deleted failed: %v", err)
	}
}

func TestGetTopologyTmsView(t *testing.T) {
	ctx := context.Background()
	tmsMock := &mockTMSClient{
		nodes: []db.TransportNode{
			{ID: 61, Name: "N-61"},
			{ID: 62, Name: "N-62"},
			{ID: 63, Name: "N-63"},
		},
		routes: []db.TransportRoute{
			{SourceNodeID: 61, TargetNodeID: 62},
		},
	}
	f := newTopoFixture(t, tmsMock)
	f.tenant("tv-src", 61, nil)
	f.tenant("tv-ok", 62, map[string]string{"env": "tv"})
	f.tenant("tv-miss", 63, map[string]string{"env": "tv"})

	topoID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: tv-tms-topo
transportMode: TMS
stages:
  - name: src
    members: {tenants: [tv-src]}
  - name: prod
    upstream: src
    members: {selector: {env: tv}}
`).TopologyID

	view, err := f.svc.GetTopologyTmsView(ctx, topoID)
	if err != nil {
		t.Fatalf("GetTopologyTmsView: %v", err)
	}
	if !view.Available || len(view.Nodes) != 3 || len(view.Routes) != 1 || view.Routes[0].Kind != topology.TmsRouteSupport {
		t.Fatalf("unexpected tmsView: %+v", view)
	}
	if len(view.MissingRoutes) != 1 || view.MissingRoutes[0].TargetTenant != "tv-miss" {
		t.Fatalf("expected missing R2 for tv-miss, got %+v", view.MissingRoutes)
	}

	directID := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: tv-direct-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [tv-src]}
`).TopologyID
	if _, err := f.svc.GetTopologyTmsView(ctx, directID); !errors.Is(err, ErrTopologyNotTMS) {
		t.Fatalf("expected ErrTopologyNotTMS for DIRECT topology, got %v", err)
	}
}

func hasWarning(ws []topology.Issue, code topology.IssueCode) bool {
	for _, w := range ws {
		if w.Code == code {
			return true
		}
	}
	return false
}

// ── no legacy rule / tenant group reads after P2 cutover ────────────────────

func TestDeliveryPathHasNoLegacyRuleReads(t *testing.T) {
	legacyTokens := []string{"IncludedTenants", "ExcludedTenants", "TargetNodes", "TargetRoutes", ".Group"}
	for _, f := range []string{"sync_status.go", "deliver.go", "approve.go", "dr.go", "checks.go", "version_compare.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		for _, tok := range legacyTokens {
			if strings.Contains(src, tok) {
				t.Fatalf("%s still references legacy token %q after P2 cutover", f, tok)
			}
		}
	}
}
