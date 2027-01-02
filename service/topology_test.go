package service

import (
	"context"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/tenant"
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
	seq := len(f.tenants) + 1
	t := db.CpiTenant{
		Name:              name,
		Revision:          1,
		CfApiEndpoint:     "https://api.cf." + name + ".example.com",
		CfOrg:             fmt.Sprintf("11111111-1111-1111-1111-%012d", seq),
		CfSpace:           fmt.Sprintf("22222222-2222-2222-2222-%012d", seq),
		LifecycleState:    lifecycle.TenantReady,
		TmsExtensionState: lifecycle.TmsBootstrapped,
		TmsSourceNodeID:   node,
		Labels:            labels,
	}
	if err := testDB.Create(&t).Error; err != nil {
		f.t.Fatalf("create tenant %s: %v", name, err)
	}
	f.tenants[name] = t.ID
	return t.ID
}

// updateLabels previews (dryRun=true) or applies a label replacement through the
// sole canonical CpiTenant write entrypoint (UpdateCpiTenant, RFC 032 P7).
func (f *topoFixture) updateLabels(ctx context.Context, tenantID uint, labels map[string]string, dryRun bool, user string) (TenantWriteResult, error) {
	var row db.CpiTenant
	if err := testDB.First(&row, tenantID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return TenantWriteResult{}, ErrTenantNotFound
		}
		return TenantWriteResult{}, err
	}
	def := tenant.Definition{
		Name:          row.Name,
		CfApiEndpoint: row.CfApiEndpoint,
		CfOrg:         row.CfOrg,
		CfSpace:       row.CfSpace,
		Labels:        labels,
	}
	return f.svc.UpdateCpiTenant(ctx, row.Name, resource.WriteOptions{
		DryRun:       dryRun,
		HasBaseRev:   true,
		BaseRevision: row.Revision,
	}, def, user)
}

func yamlDef(t *testing.T, y string) topology.Definition {
	t.Helper()
	d, err := resource.DecodeSingleYAML(
		[]byte(y),
		topology.KindTopology,
		topology.SchemaVersion,
		func(doc topology.Document) bool {
			return doc.SchemaVersion == 0 && doc.Kind == "" && doc.Name == "" && len(doc.Labels) == 0 &&
				doc.Description == "" && doc.TransportMode == "" && len(doc.Stages) == 0
		},
		func(doc topology.Document) (string, int) { return doc.Kind, doc.SchemaVersion },
	)
	if err != nil || len(d.Errors) > 0 {
		t.Fatalf("decode: err=%v errors=%+v", err, d.Errors)
	}
	return d.Doc.TopologyDefinition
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

func (f *topoFixture) create(y string) DeliveryTopology {
	f.t.Helper()
	res, err := f.svc.CreateTopology(context.Background(), yamlDef(f.t, y), "alice", false)
	if err != nil || res.Resource == nil {
		f.t.Fatalf("create: %v %+v", err, res)
	}
	return *res.Resource
}

func (f *topoFixture) update(name string, baseRev int, y, user string, dryRun bool) (TopologyWriteResult, error) {
	f.t.Helper()
	return f.svc.UpdateTopology(context.Background(), name, resource.WriteOptions{
		DryRun:       dryRun,
		HasBaseRev:   true,
		BaseRevision: baseRev,
	}, yamlDef(f.t, y), user)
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

	dry, err := f.svc.CreateTopology(ctx, yamlDef(t, p1TopoYAML), "alice", true)
	if err != nil || len(dry.Violations) != 0 || dry.Resource == nil || dry.Resource.ResolvedTopology == nil {
		t.Fatalf("dry-run: %v %+v", err, dry)
	}
	var n int64
	testDB.Model(&db.DeliveryTopology{}).Count(&n)
	if n != 0 {
		t.Fatal("dry-run must not persist")
	}

	p := f.create(p1TopoYAML)
	if p.ID == 0 || p.Revision != 1 || p.ResolvedTopology.Origin.TopologyID != p.ID {
		t.Fatalf("unexpected created topology %+v", p)
	}
	var rev db.DeliveryTopologyRevision
	testDB.Where("topology_id = ?", p.ID).First(&rev)
	if rev.CreatedBy != "alice" || rev.Definition.Stages[0].Members.Tenants[0] != "p1-src" {
		t.Fatalf("revision stored wrong: %+v", rev)
	}

	got, err := f.svc.GetTopology(ctx, p.Name)
	if err != nil || got.Document.Stages[0].Members.Tenants[0] != "p1-src" {
		t.Fatalf("detail: %v %+v", err, got.Document)
	}
	if members := got.ResolvedTopology.Stages[1].Members; len(members) != 1 || members[0].Tenant != "p1-prod-a" {
		t.Fatalf("plan members %+v", members)
	}
}

func TestCreateTopology_Rejections(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()

	bad := strings.Replace(p1TopoYAML, "[p1-src]", "[ghost]", 1)
	p, err := f.svc.CreateTopology(ctx, yamlDef(t, bad), "alice", false)
	if !errors.Is(err, ErrTopologyInvalid) || p.Violations[0].Code != topology.ErrTenantNotFound {
		t.Fatalf("want ErrTopologyInvalid/TENANT_NOT_FOUND, got %v %+v", err, p)
	}

	f.create(p1TopoYAML)
	for _, dry := range []bool{true, false} {
		if _, err = f.svc.CreateTopology(ctx, yamlDef(t, p1TopoYAML), "alice", dry); !errors.Is(err, ErrTopologyNameExists) {
			t.Fatalf("dry=%v: want ErrTopologyNameExists (409), got %v", dry, err)
		}
	}
	// 4-stage pipeline contract: when an existing name ALSO has 400 validation errors,
	// Stage 2 (400 violations) takes precedence over Stage 3 (409) in both dryRun and apply.
	if dryBad, err := f.svc.CreateTopology(ctx, yamlDef(t, bad), "alice", true); err != nil || len(dryBad.Violations) == 0 || dryBad.Violations[0].Code != topology.ErrTenantNotFound {
		t.Fatalf("dryRun with both validation error and existing name must report 400 violations first: err=%v %+v", err, dryBad)
	}
	if _, err := f.svc.CreateTopology(ctx, yamlDef(t, bad), "alice", false); !errors.Is(err, ErrTopologyInvalid) {
		t.Fatalf("apply with both validation error and existing name must return ErrTopologyInvalid (400) first: got %v", err)
	}
}

func TestUpdateTopology_Revisions(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	f.tenant("p1-prod-a", 0, map[string]string{"tier": "p1prod"})
	f.tenant("p1-prod-b", 0, nil)
	ctx := context.Background()
	created := f.create(p1TopoYAML)
	id := created.ID

	// Same definition with explicit defaults → no new revision.
	same := p1TopoYAML + "    exit: {threshold: ALL}\n    entry: {requireApproval: false}\n"
	p, err := f.update(created.Name, 1, same, "bob", false)
	if err != nil || p.Changed || p.Resource.Revision != 1 || revisionCount(t, id) != 1 {
		t.Fatalf("no-op update: %v changed=%v rev=%d count=%d", err, p.Changed, p.Resource.Revision, revisionCount(t, id))
	}

	// Real change → revision 2, diff shows added member.
	changed := strings.Replace(p1TopoYAML, "selector: {tier: p1prod}", "selector: {tier: p1prod}\n      tenants: [p1-prod-b]", 1)
	p, err = f.update(created.Name, 1, changed, "bob", false)
	if err != nil || !p.Changed || p.Resource.Revision != 2 || p.Resource.ResolvedTopology.Origin.Revision != 2 || revisionCount(t, id) != 2 {
		t.Fatalf("update: %v %+v", err, p)
	}
	if len(p.Changes) != 1 || p.Changes[0].Kind != topology.ChangeMembersAdded {
		t.Fatalf("changes %+v", p.Changes)
	}

	// Stale base revision → conflict.
	if _, err := f.update(created.Name, 1, p1TopoYAML, "bob", false); !errors.Is(err, ErrTopologyRevisionConflict) {
		t.Fatalf("want conflict, got %v", err)
	}

	revs, err := f.svc.ListTopologyRevisions(ctx, created.Name)
	if err != nil || len(revs) != 2 || revs[0].Revision != 2 || revs[0].CreatedBy != "bob" {
		t.Fatalf("revisions %v %+v", err, revs)
	}
	doc, rev, err := f.svc.GetTopologyRevisionDocument(ctx, created.Name, 1)
	if err != nil || rev != 1 || len(doc.Stages[1].Members.Tenants) != 0 {
		t.Fatalf("revision 1 document: %v %+v", err, doc)
	}
}

func TestGetTopologyRevisionDocument_NotFound(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	created := f.create(p1TopoYAML)
	ctx := context.Background()
	if _, _, err := f.svc.GetTopologyRevisionDocument(ctx, created.Name, 9); !errors.Is(err, ErrTopologyRevisionNotFound) || errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("missing revision must have its own error: %v", err)
	}
	if _, _, err := f.svc.GetTopologyRevisionDocument(ctx, "no-such-topo", 9); !errors.Is(err, ErrTopologyNotFound) || errors.Is(err, ErrTopologyRevisionNotFound) {
		t.Fatalf("missing topology must not be a missing revision: %v", err)
	}
	if revisionCount(t, created.ID) != 1 {
		t.Fatal("reading a missing revision must not write any revision")
	}
	if err := f.svc.DeleteTopology(ctx, created.Name, "bob"); err != nil {
		t.Fatal(err)
	}
	for _, revision := range []int{0, 1, 9} {
		if _, _, err := f.svc.GetTopologyRevisionDocument(ctx, created.Name, revision); !errors.Is(err, ErrTopologyNotFound) || errors.Is(err, ErrTopologyRevisionNotFound) {
			t.Fatalf("deleted topology, revision %d: %v", revision, err)
		}
	}
}

func TestTopologyPreviewRevisionIsShared(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	preview, err := f.svc.CreateTopology(ctx, yamlDef(t, p1TopoYAML), "alice", true)
	if err != nil || preview.Resource.Revision != 1 || preview.Resource.ResolvedTopology.Origin.Revision != preview.Resource.Revision {
		t.Fatalf("create preview: %v %+v", err, preview)
	}
	created := f.create(p1TopoYAML)
	if created.Revision != preview.Resource.Revision || created.Revision != created.ResolvedTopology.Origin.Revision {
		t.Fatalf("create must share the preview revision: %+v", created)
	}
	for index, description := range []string{"second", "third"} {
		base := index + 1
		y := strings.Replace(p1TopoYAML, "transportMode: DIRECT", "description: "+description+"\ntransportMode: DIRECT", 1)
		preview, err = f.update(created.Name, base, y, "bob", true)
		if err != nil || preview.Resource.Revision != base+1 || preview.Resource.ResolvedTopology.Origin.Revision != preview.Resource.Revision {
			t.Fatalf("update preview: %v %+v", err, preview)
		}
		applied, err := f.update(created.Name, base, y, "bob", false)
		if err != nil || applied.Resource.Revision != preview.Resource.Revision || applied.Resource.Revision != applied.Resource.ResolvedTopology.Origin.Revision {
			t.Fatalf("update apply: %v %+v", err, applied)
		}
		stored, err := f.svc.loadCurrentTopology(ctx, "id = ?", created.ID)
		if err != nil || stored.Topology.CurrentRevision != applied.Resource.Revision || stored.Revision.Revision != applied.Resource.Revision {
			t.Fatalf("stored revision differs from preview: %v %+v", err, stored)
		}
		noop, err := f.update(created.Name, applied.Resource.Revision, y, "bob", false)
		if err != nil || noop.Changed || noop.Resource.Revision != applied.Resource.Revision || noop.Resource.Revision != noop.Resource.ResolvedTopology.Origin.Revision || revisionCount(t, created.ID) != int64(applied.Resource.Revision) {
			t.Fatalf("no-op must reuse the current revision: %v %+v", err, noop)
		}
	}
}

func TestUpdateTopology_NoChangePlanOrigin(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	created := f.create(p1TopoYAML)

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
			p, err := f.update(created.Name, 1, c.yaml, "bob", c.dryRun)
			if err != nil || p.Changed || p.Resource == nil || p.Resource.ResolvedTopology == nil {
				t.Fatalf("no-op: err=%v preview=%+v", err, p)
			}
			if p.Resource.ResolvedTopology.Origin.TopologyID != created.ID || p.Resource.ResolvedTopology.Origin.Revision != 1 {
				t.Fatalf("no-op must use current origin: %+v", p.Resource.ResolvedTopology.Origin)
			}
			if p.Resource.Revision != p.Resource.ResolvedTopology.Origin.Revision {
				t.Fatalf("response and plan revisions differ: response=%d origin=%d", p.Resource.Revision, p.Resource.ResolvedTopology.Origin.Revision)
			}
			if revisionCount(t, created.ID) != 1 {
				t.Fatal("no-op must not write a revision")
			}
		})
	}
}

func TestUpdateTopology_UnchangedHashDoesNotSkipValidation(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	created := f.create(p1TopoYAML)
	// Source gates are invalid and not retained by hash normalization. The hash
	// therefore stays equal, but this must not turn an invalid request into a no-op.
	invalid := strings.Replace(p1TopoYAML, "members: {tenants: [p1-src]}", "members: {tenants: [p1-src]}\n    entry: {requireApproval: true}", 1)
	for _, dryRun := range []bool{true, false} {
		p, err := f.update(created.Name, 1, invalid, "bob", dryRun)
		if p.Changed || !hasWarning(p.Violations, topology.ErrSourceGate) || p.Resource.ResolvedTopology != nil {
			t.Fatalf("hash equality must not suppress structural validation: %+v", p)
		}
		if (dryRun && err != nil) || (!dryRun && !errors.Is(err, ErrTopologyInvalid)) {
			t.Fatalf("dryRun=%v: unexpected error %v", dryRun, err)
		}
		if revisionCount(t, created.ID) != 1 {
			t.Fatal("invalid no-op request must not write a revision")
		}
	}
}

func TestDeleteTopology(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	created := f.create(p1TopoYAML)
	id := created.ID
	ctx := context.Background()
	if err := f.svc.DeleteTopology(ctx, created.Name, "bob"); err != nil {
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
	if _, err := f.svc.GetTopology(ctx, created.Name); !errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
	if err := f.svc.DeleteTopology(ctx, created.Name, "carol"); !errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	var unchanged db.DeliveryTopology
	if err := testDB.Unscoped().First(&unchanged, id).Error; err != nil || unchanged.UpdatedBy != "bob" || !unchanged.DeletedAt.Time.Equal(deleted.DeletedAt.Time) || !unchanged.UpdatedAt.Equal(deleted.UpdatedAt) {
		t.Fatalf("a repeated delete must not overwrite its audit: %+v (%v)", unchanged, err)
	}
	// The name can be reused after soft delete; the deleted topology stays hidden.
	f.create(p1TopoYAML)
	if list, _ := f.svc.ListTopologies(ctx); len(list) != 1 || list[0].ID == id {
		t.Fatalf("list after recreate: %+v", list)
	}
	if _, err := f.svc.ListTopologyRevisions(ctx, "no-such-deleted-topo"); !errors.Is(err, ErrTopologyNotFound) {
		t.Fatalf("revisions of a missing topology: %v", err)
	}
}

func TestDeleteTopology_RollsBackAuditOnFailure(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	created := f.create(p1TopoYAML)
	id := created.ID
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
	if err := f.svc.DeleteTopology(context.Background(), created.Name, "bob"); !errors.Is(err, deleteError) || !called {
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
	created := f.create(p1TopoYAML)
	id := created.ID
	changed := strings.Replace(p1TopoYAML, "transportMode: DIRECT", "description: x\ntransportMode: DIRECT", 1)
	cur, err := f.svc.loadCurrentTopology(ctx, "id = ?", id)
	if err != nil {
		t.Fatal(err)
	}
	env, err := f.svc.TopologyEnv(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	p := f.svc.previewTopology(env, yamlDef(t, changed), cur)
	// Another update commits between the pre-check and the write.
	if _, err := f.update(created.Name, 1, changed, "carol", false); err != nil {
		t.Fatal(err)
	}
	if err := testDB.Transaction(func(tx *gorm.DB) error {
		_, err := writeRevisionWithTx(tx, id, 1, p, "bob")
		return err
	}); !errors.Is(err, ErrTopologyRevisionConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if revisionCount(t, id) != 2 {
		t.Fatalf("the losing write must not add a revision: %d", revisionCount(t, id))
	}
}

func TestUpdateTopology_NameImmutable(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	created := f.create(p1TopoYAML)
	other := f.create(strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-other", 1))
	gone := f.create(strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-gone", 1))
	if err := f.svc.DeleteTopology(ctx, gone.Name, "bob"); err != nil {
		t.Fatal(err)
	}

	// Renaming via UpdateTopology is always rejected (P7 Decision 1).
	for _, target := range []string{"p1-other", "p1-gone"} {
		renamed := strings.Replace(p1TopoYAML, "name: p1-topo", "name: "+target, 1)
		if p, err := f.update(created.Name, 1, renamed, "bob", false); !errors.Is(err, ErrTopologyInvalid) ||
			p.Violations[len(p.Violations)-1].Code != errTopologyNameImmutable {
			t.Fatalf("rename to %q: want TOPOLOGY_NAME_IMMUTABLE, got %v %+v", target, err, p.Violations)
		}
	}

	// A soft-deleted topology's name can still be reused on Create (D31).
	recreated, err := f.svc.CreateTopology(ctx, yamlDef(t, strings.Replace(p1TopoYAML, "name: p1-topo", "name: p1-gone", 1)), "bob", false)
	if err != nil || recreated.Resource.Revision != 1 {
		t.Fatalf("recreate deleted topology name: %v %+v", err, recreated)
	}
	if cur, _ := f.svc.GetTopology(ctx, other.Name); cur.Name != "p1-other" {
		t.Fatalf("other topology changed: %+v", cur)
	}
}

func TestListTopologies_CurrentRevisionOnly(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	ctx := context.Background()
	created := f.create(p1TopoYAML)
	changed := strings.Replace(p1TopoYAML, "transportMode: DIRECT", "description: second\ntransportMode: DIRECT", 1)
	if _, err := f.update(created.Name, 1, changed, "bob", false); err != nil {
		t.Fatal(err)
	}
	list, err := f.svc.ListTopologies(ctx)
	if err != nil || len(list) != 1 || list[0].Revision != 2 || list[0].Document.Description != "second" {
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
	for i := range p.ResolvedTopology.Report.Excluded {
		if p.ResolvedTopology.Report.Excluded[i].Tenant == "p1-prod-b" {
			x = &p.ResolvedTopology.Report.Excluded[i]
		}
	}
	if x == nil || x.Cause != topology.CauseUnreachable || !strings.Contains(x.Detail, "p1-src") {
		t.Fatalf("p1-prod-b should be UNREACHABLE: %+v", p.ResolvedTopology.Report.Excluded)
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
	res, err := f.updateLabels(ctx, id, map[string]string{"tier": "prod", "region": "eu"}, true, "alice")
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("no-op must not repeat unique values: %v %+v", err, res.Warnings)
	}
	labels := map[string]string{"tier": "prod", "region": "ap"}
	for _, dryRun := range []bool{true, false} {
		res, err = f.updateLabels(ctx, id, labels, dryRun, "alice")
		if err != nil || len(res.Warnings) != 1 || res.Warnings[0].Code != LabelWarnNewValue || res.Warnings[0].Path != "region" {
			t.Fatalf("only this edit's new region should warn: dryRun=%v err=%v warnings=%+v", dryRun, err, res.Warnings)
		}
	}
	res, err = f.updateLabels(ctx, id, labels, true, "alice")
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("after apply the value is unchanged, not new again: %v %+v", err, res.Warnings)
	}
}

func TestTenantLabels_PrefixedKeys(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	tenantID := f.tenant("p1-prefixed", 0, nil)
	prefixed := "delivery.example.com/tier"
	topo := f.create(strings.Replace(p1TopoYAML, "selector: {tier: p1prod}", "selector: {"+prefixed+": p1prod}", 1))
	ctx := context.Background()
	labels := map[string]string{prefixed: "p1prod"}
	preview, err := f.updateLabels(ctx, tenantID, labels, true, "alice")
	if err != nil || len(preview.Violations) != 0 || len(preview.Changes) != 1 || preview.Changes[0].Kind != LabelChangeJoin || preview.Changes[0].ToStage != "prod" {
		t.Fatalf("prefixed labels must preview a selector join: %+v (%v)", preview, err)
	}
	var before db.CpiTenant
	if err := testDB.First(&before, tenantID).Error; err != nil || len(before.Labels) != 0 {
		t.Fatalf("preview must not write labels: %+v (%v)", before.Labels, err)
	}
	applied, err := f.updateLabels(ctx, tenantID, labels, false, "alice")
	if err != nil || applied.Resource == nil || applied.Resource.Labels[prefixed] != "p1prod" || len(applied.Resource.Labels) != 1 {
		t.Fatalf("prefixed labels must apply without normalization: %+v (%v)", applied, err)
	}
	gotTopo, err := f.svc.GetTopology(ctx, topo.Name)
	if err != nil || gotTopo.ResolvedTopology == nil || len(gotTopo.ResolvedTopology.Stages[1].Members) != 1 || gotTopo.ResolvedTopology.Stages[1].Members[0].TenantID != tenantID {
		t.Fatalf("prefixed selector must resolve the stored labels: %+v (%v)", gotTopo.ResolvedTopology, err)
	}
	usage, err := f.svc.LabelUsage(ctx)
	if err != nil || len(usage) != 1 || usage[0].Key != prefixed || len(usage[0].Values) != 1 || usage[0].Values[0].Value != "p1prod" || usage[0].Values[0].Count != 1 {
		t.Fatalf("label usage must preserve the full key: %+v (%v)", usage, err)
	}
	invalid := map[string]string{"Delivery.example.com/tier": "p1prod"}
	if dry, err := f.updateLabels(ctx, tenantID, invalid, true, "bob"); err != nil || !hasIssueCode(dry.Violations, tenant.IssueLabelsInvalid) {
		t.Fatalf("invalid prefix must report LABELS_INVALID on dryRun: err=%v violations=%+v", err, dry.Violations)
	}
	if _, err := f.updateLabels(ctx, tenantID, invalid, false, "bob"); !errors.Is(err, ErrTenantInvalid) {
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
	topo := f.create(p1TwoStageYAML)
	ctx := context.Background()

	// Join.
	res, err := f.updateLabels(ctx, tid, map[string]string{"tier": "p1test"}, true, "alice")
	if err != nil || len(res.Changes) != 1 || res.Changes[0].Kind != LabelChangeJoin || res.Changes[0].ToStage != "test" {
		t.Fatalf("join: %v %+v", err, res)
	}
	if !hasWarning(res.Warnings, LabelWarnNewValue) {
		t.Fatalf("p1test is a new value: %+v", res.Warnings)
	}
	if hasWarning(res.Warnings, topology.RejectStageEmpty) {
		t.Fatalf("joining the empty stage removes STAGE_EMPTY, it must not warn: %+v", res.Warnings)
	}
	if _, err := f.updateLabels(ctx, tid, map[string]string{"tier": "p1test"}, false, "alice"); err != nil {
		t.Fatal(err)
	}
	var stored db.CpiTenant
	testDB.First(&stored, tid)
	if stored.Labels["tier"] != "p1test" || stored.UpdatedBy != "alice" || stored.Revision != 2 {
		t.Fatalf("labels not stored or revision not bumped: %+v rev=%d", stored.Labels, stored.Revision)
	}

	// Move across stages: apply itself is confirmation (P7 Decision 4).
	if res, err = f.updateLabels(ctx, tid, map[string]string{"tier": "p1prod"}, false, "alice"); err != nil || res.Changes[0].Kind != LabelChangeMove {
		t.Fatalf("move: %v %+v", err, res)
	}
	// p1-new was the only member of test: the move empties it, a new rejection
	// reported as a warning that does not block apply.
	if !hasWarning(res.Warnings, topology.RejectStageEmpty) {
		t.Fatalf("emptying test should warn STAGE_EMPTY: %+v", res.Warnings)
	}

	// Leave all topologies.
	res, _ = f.updateLabels(ctx, tid, map[string]string{}, true, "alice")
	if len(res.Changes) != 1 || res.Changes[0].Kind != LabelChangeLeave || !hasWarning(res.Warnings, LabelWarnLeavesAll) {
		t.Fatalf("leave: %+v", res)
	}

	// I4: matching two stages at once is rejected.
	both := strings.Replace(p1TwoStageYAML, "{selector: {tier: p1prod}}", "{selector: {zone: p1z}}", 1)
	both = strings.Replace(both, "{selector: {tier: p1test}}", "{selector: {tier: p1prod}}", 1)
	if _, err := f.update(topo.Name, 1, both, "bob", false); err != nil {
		t.Fatal(err)
	}
	if i4Res, err := f.updateLabels(ctx, tid, map[string]string{"tier": "p1prod", "zone": "p1z"}, false, "alice"); !errors.Is(err, ErrTenantInvalid) || !hasIssueCode(i4Res.Violations, topology.ErrTenantInManyStages) {
		t.Fatalf("want I4 violation, got err=%v violations=%+v", err, i4Res.Violations)
	}
	// Another tenant's existing I4 violation does not block this tenant.
	var other db.CpiTenant
	testDB.Where("name = ?", "p1-other").First(&other)
	other.Labels = map[string]string{"tier": "p1prod", "zone": "p1z"}
	testDB.Model(&other).Select("labels").Updates(&other)
	if gotTopo, err := f.svc.GetTopology(ctx, topo.Name); err != nil || !hasWarning(gotTopo.Violations, topology.ErrTenantInManyStages) {
		t.Fatalf("setup: p1-other should violate I4: %v %+v", err, gotTopo.Violations)
	}
	if res, err = f.updateLabels(ctx, tid, map[string]string{"tier": "p1prod"}, true, "alice"); err != nil || len(res.Violations) != 0 {
		t.Fatalf("other tenant's violation leaked: %v %+v", err, res.Violations)
	}

	// Invalid label format & missing tenant.
	if badRes, err := f.updateLabels(ctx, tid, map[string]string{"-bad": "x"}, false, "alice"); !errors.Is(err, ErrTenantInvalid) || !hasIssueCode(badRes.Violations, tenant.IssueLabelsInvalid) {
		t.Fatalf("want invalid labels, got err=%v violations=%+v", err, badRes.Violations)
	}
	if _, err := f.svc.UpdateCpiTenant(ctx, "no-such-tenant", resource.WriteOptions{HasBaseRev: true, BaseRevision: 1}, tenant.Definition{Name: "no-such-tenant"}, "alice"); !errors.Is(err, ErrTenantNotFound) {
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
	first := f.create(yaml).ID
	second := f.create(strings.Replace(yaml, "name: p1-two", "name: p1-second", 1)).ID
	ctx := context.Background()

	check := func(res TenantWriteResult, kind topology.ChangeKind) {
		t.Helper()
		if len(res.Changes) != 2 || len(res.ExecutionChanges) != 4 || len(res.Violations) != 0 {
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

	res, err := f.updateLabels(ctx, x, map[string]string{}, true, "alice")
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
	res, err = f.updateLabels(ctx, x, map[string]string{}, false, "alice")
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
	res, err = f.updateLabels(ctx, x, map[string]string{}, true, "alice")
	if err != nil || len(res.ExecutionChanges) != 0 || res.ExecutionChanges == nil || len(res.Changes) != 0 {
		t.Fatalf("no-op must have empty arrays, not replay existing exclusions: %v %+v", err, res)
	}
	res, err = f.updateLabels(ctx, x, map[string]string{"note": "new"}, true, "alice")
	if err != nil || len(res.ExecutionChanges) != 0 {
		t.Fatalf("irrelevant label must not replay existing exclusions: %v %+v", err, res)
	}
	res, err = f.updateLabels(ctx, x, map[string]string{"tier": "p1test"}, false, "alice")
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
	res, err := f.updateLabels(context.Background(), x, map[string]string{}, true, "alice")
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
	topologyID := f.create(yaml).ID
	ctx := context.Background()
	cur, err := f.svc.loadCurrentTopology(ctx, "id = ?", topologyID)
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

	res, err := f.updateLabels(ctx, tid, map[string]string{"tier": "p1test"}, true, "alice")
	if err != nil || !hasWarning(res.Warnings, LabelWarnNotReady) {
		t.Fatalf("want NOT_READY warning: %v %+v", err, res.Warnings)
	}
	if len(res.ExecutionChanges) != 0 {
		t.Fatalf("joining unready changes membership, not execution members: %+v", res.ExecutionChanges)
	}
	if _, err := f.updateLabels(ctx, tid, map[string]string{"tier": "p1test"}, false, "alice"); err != nil {
		t.Fatal(err)
	}
	ms, err := f.svc.TenantTopologies(ctx, "p1-new")
	if err != nil || len(ms) != 1 || ms[0].Stage != "test" || ms[0].Status != MembershipStatus(topology.CauseNotReady) {
		t.Fatalf("membership: %v %+v", err, ms)
	}
	ms, _ = f.svc.TenantTopologies(ctx, "p1-src")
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
	ctx := context.Background()
	// Another apply commits after this one planned on {tier: a} at revision 1.
	if _, err := f.svc.applyUpdateTenantLabels(ctx, tid, 1, basis, map[string]string{"tier": "b"}, "carol"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.applyUpdateTenantLabels(ctx, tid, 1, basis, map[string]string{"tier": "c"}, "bob"); !errors.Is(err, ErrTenantRevisionConflict) {
		t.Fatalf("want ErrTenantRevisionConflict, got %v", err)
	}
	// Even with matching revision, a stale basisLabels snapshot is rejected.
	if _, err := f.svc.applyUpdateTenantLabels(ctx, tid, 2, basis, map[string]string{"tier": "c"}, "bob"); !errors.Is(err, ErrTenantLabelsChanged) {
		t.Fatalf("want ErrTenantLabelsChanged, got %v", err)
	}
	var stored db.CpiTenant
	testDB.First(&stored, tid)
	if stored.Labels["tier"] != "b" || stored.UpdatedBy != "carol" || stored.Revision != 2 {
		t.Fatalf("the first apply must win: %+v %s rev=%d", stored.Labels, stored.UpdatedBy, stored.Revision)
	}
}

func TestTenantLabels_ApplyOnDeletedTenant(t *testing.T) {
	f := newTopoFixture(t, nil)
	tid := f.tenant("p1-gone", 0, nil)
	testDB.Delete(&db.CpiTenant{}, tid)
	if _, err := f.svc.UpdateCpiTenant(context.Background(), "p1-gone", resource.WriteOptions{HasBaseRev: true, BaseRevision: 1}, tenant.Definition{Name: "p1-gone", Labels: map[string]string{"tier": "x"}}, "alice"); !errors.Is(err, ErrTenantNotFound) {
		t.Fatalf("want ErrTenantNotFound, got %v", err)
	}
}

func TestTenantLabels_TmsUnreadableWarning(t *testing.T) {
	f := newTopoFixture(t, nil) // no Central TMS configured → R3
	f.tenant("p1-src", 1, nil)
	tid := f.tenant("p1-new", 2, nil)
	f.create(strings.Replace(p1TwoStageYAML, "transportMode: DIRECT", "transportMode: TMS", 1))

	res, err := f.updateLabels(context.Background(), tid, map[string]string{"tier": "p1test"}, true, "alice")
	if err != nil || !hasWarning(res.Warnings, LabelWarnReachabilityUnknown) || len(res.Violations) != 0 {
		t.Fatalf("want REACHABILITY_UNKNOWN warning: %v %+v", err, res)
	}
}

func TestTopology_RuleReferencesAndDeleteProtection(t *testing.T) {
	f := newTopoFixture(t, nil)
	f.tenant("p1-src", 0, nil)
	f.tenant("p1-prod", 0, map[string]string{"tier": "p1prod"})
	topo := f.create(p1TopoYAML)
	topoID := topo.ID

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

	cur, err := f.svc.GetTopology(ctx, topo.Name)
	if err != nil || len(cur.ReferencedByRules) != 2 {
		t.Fatalf("GetTopology referencedByRules: %v %+v", err, cur.ReferencedByRules)
	}

	preview, err := f.update(topo.Name, 1, p1TopoYAML, "bob", true)
	if err != nil || preview.ReferencedRuleCount != 2 {
		t.Fatalf("UpdateTopology dryRun referencedRuleCount: %v %+v", err, preview)
	}

	// Deletion must be rejected and leave updated_by untouched.
	if err := f.svc.DeleteTopology(ctx, topo.Name, "deleter"); !errors.Is(err, ErrTopologyInUse) {
		t.Fatalf("expected ErrTopologyInUse, got %v", err)
	}
	var stored db.DeliveryTopology
	if err := testDB.First(&stored, topoID).Error; err != nil || stored.UpdatedBy == "deleter" {
		t.Fatalf("rejected delete mutated topology: %v %+v", err, stored)
	}

	// Soft-deleting the referencing rules unblocks deletion.
	testDB.Delete(&db.DeliveryRule{}, r1.ID)
	testDB.Delete(&db.DeliveryRule{}, r2.ID)
	if err := f.svc.DeleteTopology(ctx, topo.Name, "deleter"); err != nil {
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

	tmsTopo := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: tv-tms-topo
transportMode: TMS
stages:
  - name: src
    members: {tenants: [tv-src]}
  - name: prod
    upstream: src
    members: {selector: {env: tv}}
`)

	view, err := f.svc.GetTopologyTmsView(ctx, tmsTopo.Name)
	if err != nil {
		t.Fatalf("GetTopologyTmsView: %v", err)
	}
	if !view.Available || len(view.Nodes) != 3 || len(view.Routes) != 1 || view.Routes[0].Kind != topology.TmsRouteSupport {
		t.Fatalf("unexpected tmsView: %+v", view)
	}
	if len(view.MissingRoutes) != 1 || view.MissingRoutes[0].TargetTenant != "tv-miss" {
		t.Fatalf("expected missing R2 for tv-miss, got %+v", view.MissingRoutes)
	}

	directTopo := f.create(`schemaVersion: 1
kind: DeliveryTopology
name: tv-direct-topo
transportMode: DIRECT
stages:
  - name: src
    members: {tenants: [tv-src]}
`)
	if _, err := f.svc.GetTopologyTmsView(ctx, directTopo.Name); !errors.Is(err, ErrTopologyNotTMS) {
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
