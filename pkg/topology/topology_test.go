package topology

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
)

type mem = db.TopologyMembers

// ── fixtures ─────────────────────────────────────────────────────────────────

func tenant(id uint, name string, node uint, labels map[string]string) TenantInfo {
	return TenantInfo{ID: id, Name: name, Labels: labels, LifecycleState: "ready", Onboarded: true,
		TmsExtensionState: "bootstrapped", TmsReady: true, TmsNodeID: node}
}

func env(ts ...TenantInfo) Env {
	e := Env{Tenants: map[uint]TenantInfo{}}
	for _, t := range ts {
		e.Tenants[t.ID] = t
	}
	return e
}

func graph(routes ...[2]uint) *TmsGraph {
	g := &TmsGraph{Nodes: map[uint]string{}}
	for _, r := range routes {
		g.Nodes[r[0]] = nodeLabel(r[0])
		g.Nodes[r[1]] = nodeLabel(r[1])
		g.Routes = append(g.Routes, Route{Source: r[0], Target: r[1]})
	}
	return g
}

func nodeLabel(id uint) string { return "N" + string(rune('0'+id%10)) + string(rune('0'+id/10%10)) }

// chain: src(1) → mid(2) → end(3,4)
func chainDef(mode db.TransportMode) Definition {
	return Definition{Name: "t", TransportMode: mode, Stages: []Stage{
		{Name: "src", Members: mem{Tenants: []string{"src-t"}}},
		{Name: "mid", Upstream: "src", Members: mem{Tenants: []string{"mid-t"}}},
		{Name: "end", Upstream: "mid", Members: mem{Selector: map[string]string{"tier": "prod"}}},
	}}
}

func chainEnv() Env {
	e := env(
		tenant(1, "src-t", 10, nil),
		tenant(2, "mid-t", 20, nil),
		tenant(3, "prod-a", 30, map[string]string{"tier": "prod"}),
		tenant(4, "prod-b", 40, map[string]string{"tier": "prod", "region": "eu"}),
		tenant(5, "test-a", 50, map[string]string{"tier": "test"}),
	)
	e.Tms = graph([2]uint{10, 20}, [2]uint{20, 30}, [2]uint{20, 40})
	return e
}

func codes(issues []Issue) []string {
	out := make([]string, 0, len(issues))
	for _, i := range issues {
		out = append(out, string(i.Code))
	}
	return out
}

func hasCode(issues []Issue, code IssueCode) bool {
	for _, i := range issues {
		if i.Code == code {
			return true
		}
	}
	return false
}

func members(p *ResolvedTopology, stage string) []string {
	for _, s := range p.Stages {
		if s.Name == stage {
			return memberNames(s.Members)
		}
	}
	return nil
}

func exclusion(p *ResolvedTopology, tenant string) *Exclusion {
	for i, e := range p.Report.Excluded {
		if e.Tenant == tenant {
			return &p.Report.Excluded[i]
		}
	}
	return nil
}

// ── Validate ─────────────────────────────────────────────────────────────────

func TestValidate(t *testing.T) {
	ok := chainDef(db.TransportModeDirect)
	if errs := Validate(ok); len(errs) != 0 {
		t.Fatalf("valid definition: unexpected errors %v", errs)
	}

	cases := []struct {
		name   string
		mutate func(d *Definition)
		want   IssueCode
	}{
		{"name required", func(d *Definition) { d.Name = " " }, ErrNameRequired},
		{"resource name uppercase", func(d *Definition) { d.Name = "Prod" }, ErrNameInvalid},
		{"resource name leading whitespace", func(d *Definition) { d.Name = " prod" }, ErrNameInvalid},
		{"resource name too long", func(d *Definition) { d.Name = strings.Repeat("a", 254) }, ErrNameInvalid},
		{"transport mode", func(d *Definition) { d.TransportMode = "FTP" }, ErrTransportMode},
		{"no stages", func(d *Definition) { d.Stages = nil }, ErrNoStages},
		{"stage name required", func(d *Definition) { d.Stages[2].Name = "" }, ErrStageNameRequired},
		{"stage name duplicate", func(d *Definition) { d.Stages[2].Name = "mid" }, ErrStageNameDuplicate},
		{"two sources (I2)", func(d *Definition) { d.Stages[1].Upstream = "" }, ErrSourceCount},
		{"no source (I2)", func(d *Definition) { d.Stages[0].Upstream = "end" }, ErrSourceCount},
		{"source with selector (I2)", func(d *Definition) { d.Stages[0].Members.Selector = map[string]string{"a": "b"} }, ErrSourceMembers},
		{"source with exclude (I2)", func(d *Definition) { d.Stages[0].Members.Exclude = []string{"test-a"} }, ErrSourceMembers},
		{"source with empty exclude (I2)", func(d *Definition) { d.Stages[0].Members.Exclude = []string{} }, ErrSourceMembers},
		{"source with two tenants (I2)", func(d *Definition) { d.Stages[0].Members.Tenants = []string{"src-t", "mid-t"} }, ErrSourceMembers},
		{"source with entry (I2)", func(d *Definition) { d.Stages[0].Entry = &db.StageEntry{RequireApproval: true} }, ErrSourceGate},
		{"upstream not found (I1)", func(d *Definition) { d.Stages[2].Upstream = "nope" }, ErrUpstreamNotFound},
		{"self upstream (I1)", func(d *Definition) { d.Stages[2].Upstream = "end" }, ErrUpstreamCycle},
		{"cycle (I1/I3)", func(d *Definition) {
			d.Stages = append(d.Stages, Stage{Name: "x", Upstream: "y", Members: mem{Tenants: []string{"x-t"}}},
				Stage{Name: "y", Upstream: "x", Members: mem{Tenants: []string{"y-t"}}})
		}, ErrUpstreamCycle},
		{"members empty", func(d *Definition) { d.Stages[1].Members = mem{} }, ErrMembersEmpty},
		{"selector empty", func(d *Definition) { d.Stages[2].Members.Selector = map[string]string{} }, ErrSelectorEmpty},
		{"selector invalid", func(d *Definition) { d.Stages[2].Members.Selector = map[string]string{"-bad": "x"} }, ErrSelectorInvalid},
		{"tenant in exclude", func(d *Definition) { d.Stages[1].Members.Exclude = []string{"mid-t"} }, ErrTenantInExclude},
		{"threshold invalid", func(d *Definition) { d.Stages[1].Exit = &db.StageExit{Threshold: "MOST"} }, ErrThresholdInvalid},
		{"n without AT_LEAST_N", func(d *Definition) { d.Stages[1].Exit = &db.StageExit{Threshold: db.ThresholdAll, N: 2} }, ErrNInvalid},
		{"AT_LEAST_N without n", func(d *Definition) { d.Stages[1].Exit = &db.StageExit{Threshold: db.ThresholdAtLeastN} }, ErrNInvalid},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := chainDef(db.TransportModeDirect)
			c.mutate(&d)
			errs := Validate(d)
			if !hasCode(errs, c.want) {
				t.Fatalf("want %s, got %v", c.want, codes(errs))
			}
		})
	}

	t.Run("empty exit threshold defaults to ALL", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[1].Exit = &db.StageExit{}
		if errs := Validate(d); len(errs) != 0 {
			t.Fatalf("unexpected errors %v", errs)
		}
	})
}

func TestValidateUpstreamChainCycleMessage(t *testing.T) {
	d := chainDef(db.TransportModeDirect)
	d.Stages = append(d.Stages,
		Stage{Name: "x", Upstream: "y", Members: mem{Tenants: []string{"x-t"}}},
		Stage{Name: "y", Upstream: "x", Members: mem{Tenants: []string{"y-t"}}},
		Stage{Name: "z", Upstream: "x", Members: mem{Tenants: []string{"z-t"}}},
	)
	issues := Validate(d)
	if len(issues) != 3 {
		t.Fatalf("want cycle diagnostics for x, y and z, got %+v", issues)
	}
	for i, stage := range []string{"x", "y", "z"} {
		issue := issues[i]
		if issue.Code != ErrUpstreamCycle || issue.Stage != stage ||
			!strings.Contains(issue.Message, "upstream chain") ||
			!strings.Contains(issue.Message, "contains a cycle") ||
			strings.Contains(issue.Message, "part of an upstream cycle") {
			t.Fatalf("incorrect cycle diagnostic for %s: %+v", stage, issue)
		}
	}
}

// ── Codec ────────────────────────────────────────────────────────────────────

const sampleYAML = `schemaVersion: 1
kind: DeliveryTopology
name: commerce
description: demo
transportMode: TMS
stages:
  - name: src
    members:
      tenants: [src-t]
  - name: mid
    upstream: src
    members:
      tenants: [mid-t]
    exit:
      threshold: AT_LEAST_N
      n: 1
  - name: end
    upstream: mid
    members:
      selector: { tier: prod }
      exclude: [prod-b]
    entry:
      requireApproval: true
`

func TestValidateResourceNameDoesNotChangeNestedNames(t *testing.T) {
	d := chainDef(db.TransportModeDirect)
	d.Name = "commerce.prod"
	d.Stages[0].Name = "Development Stage"
	d.Stages[1].Upstream = "Development Stage"
	d.Stages[0].Members.Tenants = []string{"Legacy_Tenant"}
	if issues := Validate(d); len(issues) != 0 {
		t.Fatalf("only the topology resource's own name adopts DNS rules: %+v", issues)
	}
}

func decodeTopologyDoc(data []byte) (resource.DecodedDocument[Document], error) {
	return resource.DecodeSingleYAML(
		data,
		KindTopology,
		SchemaVersion,
		func(d Document) bool {
			return d.SchemaVersion == 0 && d.Kind == "" && d.Name == "" && len(d.Labels) == 0 &&
				d.Description == "" && d.TransportMode == "" && len(d.Stages) == 0
		},
		func(d Document) (string, int) { return d.Kind, d.SchemaVersion },
	)
}

func TestCodecRoundTripKeepsHash(t *testing.T) {
	d, err := decodeTopologyDoc([]byte(sampleYAML))
	if err != nil || len(d.Errors) != 0 || len(d.Warnings) != 0 {
		t.Fatalf("decode: err=%v doc=%+v", err, d)
	}
	def := d.Doc.TopologyDefinition
	out, err := resource.EncodeYAML(NewDocument(def))
	if err != nil {
		t.Fatal(err)
	}
	d2, err := decodeTopologyDoc(out)
	if err != nil || len(d2.Errors) != 0 || len(d2.Warnings) != 0 {
		t.Fatalf("re-decode: %v %+v\n%s", err, d2, out)
	}
	if Hash(def) != Hash(d2.Doc.TopologyDefinition) {
		t.Fatalf("hash changed after export/import:\n%s", out)
	}
}

func TestDecode(t *testing.T) {
	t.Run("unknown fields are warned with their line", func(t *testing.T) {
		y := strings.Replace(sampleYAML, "description: demo", "description: demo\nstatus: {x: 1}", 1)
		y = strings.Replace(y, "      tenants: [mid-t]", "      tenants: [mid-t]\n      tenant: [typo]", 1)
		y = strings.Replace(y, "  - name: end", "  - name: end\n    autoPromote: true", 1)
		d, err := decodeTopologyDoc([]byte(y))
		if err != nil || len(d.Errors) != 0 {
			t.Fatalf("err=%v errors=%+v", err, d.Errors)
		}
		var msgs []string
		for _, w := range d.Warnings {
			msgs = append(msgs, w.Message)
		}
		got := strings.Join(msgs, " | ")
		for _, want := range []string{"field status (line 5)", "field tenant (line 15)", "field autoPromote (line 20)"} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %s", want, got)
			}
		}
		if d.Doc.Stages[2].AutoPromote {
			t.Fatal("autoPromote must not be settable from YAML")
		}
	})
	t.Run("unknown field with spaces is a warning", func(t *testing.T) {
		for _, key := range []string{"unknown key", "unknown not found in type key"} {
			y := strings.Replace(sampleYAML, "description: demo", "description: demo\n"+key+": true", 1)
			y = strings.Replace(y, "      tenants: [mid-t]", "      tenants: [mid-t]\n      unknown members: [typo]", 1)
			d, err := decodeTopologyDoc([]byte(y))
			if err != nil {
				t.Fatalf("decode %q: err=%v doc=%+v", key, err, d)
			}
			if len(d.Errors) != 0 || len(d.Warnings) != 2 {
				t.Fatalf("unknown fields must only warn: %+v", d)
			}
			for i, want := range []string{key, "unknown members"} {
				w := d.Warnings[i]
				if w.Code != resource.IssueCodeUnknownField || w.Path == "" || !strings.Contains(w.Message, "field "+want+" (line ") {
					t.Fatalf("missing warning for %q: %+v", want, w)
				}
			}
			if d.Doc.Name != "commerce" || d.Doc.Stages[1].Members.Tenants[0] != "mid-t" {
				t.Fatalf("known fields lost: %+v", d.Doc)
			}
		}
	})
	t.Run("unknown field with spaces does not hide type errors", func(t *testing.T) {
		y := strings.Replace(sampleYAML, "description: demo", "description: demo\nunknown key: true", 1)
		y = strings.Replace(y, "      n: 1", "      n: many", 1)
		d, err := decodeTopologyDoc([]byte(y))
		if err != nil {
			t.Fatalf("decode: err=%v doc=%+v", err, d)
		}
		if len(d.Warnings) != 1 || d.Warnings[0].Code != resource.IssueCodeUnknownField ||
			len(d.Errors) != 1 || d.Errors[0].Code != resource.IssueCodeParse {
			t.Fatalf("want both warning and parse error: %+v", d)
		}
	})
	t.Run("JSON input", func(t *testing.T) {
		d, err := decodeTopologyDoc([]byte(`{"schemaVersion":1,"kind":"DeliveryTopology","name":"x","transportMode":"DIRECT","stages":[{"name":"s","members":{"tenants":["a"]},"foo":1}]}`))
		if err != nil || len(d.Errors) != 0 {
			t.Fatalf("err=%v doc=%+v", err, d)
		}
		if len(d.Warnings) != 1 || d.Doc.Stages[0].Members.Tenants[0] != "a" {
			t.Fatalf("unexpected %+v", d)
		}
	})
	t.Run("multi-document stream is rejected (single document only)", func(t *testing.T) {
		y := sampleYAML + "---\n" + sampleYAML
		if _, err := decodeTopologyDoc([]byte(y)); !errors.Is(err, resource.ErrDocumentCountInvalid) {
			t.Fatalf("want ErrDocumentCountInvalid, got %v", err)
		}
	})
	t.Run("unsupported kind drops unknown-field warnings", func(t *testing.T) {
		y := "schemaVersion: 1\nkind: Tenant\nname: x\nlabels: {a: b}\n"
		d, err := decodeTopologyDoc([]byte(y))
		if err != nil || !hasCode(d.Errors, resource.IssueCodeKind) || len(d.Warnings) != 0 {
			t.Fatalf("unexpected %v %+v", err, d)
		}
	})
	t.Run("schemaVersion must be 1", func(t *testing.T) {
		d, _ := decodeTopologyDoc([]byte(strings.Replace(sampleYAML, "schemaVersion: 1", "schemaVersion: 2", 1)))
		if !hasCode(d.Errors, resource.IssueCodeSchemaVersion) {
			t.Fatalf("want UNSUPPORTED_SCHEMA_VERSION, got %+v", d.Errors)
		}
	})
	t.Run("type error is a parse error", func(t *testing.T) {
		d, _ := decodeTopologyDoc([]byte(strings.Replace(sampleYAML, "      n: 1", "      n: many", 1)))
		if !hasCode(d.Errors, resource.IssueCodeParse) {
			t.Fatalf("want PARSE_ERROR, got %+v", d.Errors)
		}
	})
	t.Run("invalid stream", func(t *testing.T) {
		if _, err := decodeTopologyDoc([]byte("a: [")); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestUnknownTenants(t *testing.T) {
	d, _ := decodeTopologyDoc([]byte(strings.Replace(sampleYAML, "[mid-t]", "[ghost]", 1)))
	e := chainEnv()
	errs := UnknownTenants(d.Doc.TopologyDefinition, func(n string) bool {
		for _, t := range e.Tenants {
			if t.Name == n {
				return true
			}
		}
		return false
	})
	if len(errs) != 1 || errs[0].Code != ErrTenantNotFound || errs[0].Path != "stages[1].members.tenants[0]" || errs[0].Stage != "mid" {
		t.Fatalf("unexpected %+v", errs)
	}
}

func TestUnknownTenantsDeduplicatesEachList(t *testing.T) {
	d := chainDef(db.TransportModeDirect)
	d.Stages[1].Members = mem{
		Tenants: []string{"src-t", "src-t", "ghost", "ghost", "other", "other"},
		Exclude: []string{"src-t", "ghost", "ghost"},
	}
	d.Stages[2].Members = mem{Tenants: []string{"ghost", "ghost"}}
	issues := UnknownTenants(d, func(name string) bool { return name == "src-t" })
	want := []struct{ stage, path, tenant string }{
		{"mid", "stages[1].members.tenants[2]", "ghost"},
		{"mid", "stages[1].members.tenants[4]", "other"},
		{"mid", "stages[1].members.exclude[1]", "ghost"},
		{"end", "stages[2].members.tenants[0]", "ghost"},
	}
	if len(issues) != len(want) {
		t.Fatalf("want one diagnostic per missing name per list, got %+v", issues)
	}
	for i, w := range want {
		issue := issues[i]
		if issue.Code != ErrTenantNotFound || issue.Stage != w.stage || issue.Path != w.path ||
			!slices.Equal(issue.Tenants, []string{w.tenant}) {
			t.Fatalf("diagnostic %d: want %+v, got %+v", i, w, issue)
		}
	}
}

// ── Hash ─────────────────────────────────────────────────────────────────────

func TestHash(t *testing.T) {
	a := chainDef(db.TransportModeTMS)
	a.Stages[2].Members = mem{Tenants: []string{"prod-a", "prod-b"}}

	b := chainDef(db.TransportModeTMS)
	b.Stages[2].Members = mem{Tenants: []string{"prod-b", "prod-a", "prod-b"}}
	b.Stages[0], b.Stages[2] = b.Stages[2], b.Stages[0]
	b.Stages[1].Exit = &db.StageExit{Threshold: db.ThresholdAll}
	b.Stages[1].Entry = &db.StageEntry{}
	if Hash(a) != Hash(b) {
		t.Fatal("ordering and explicit defaults must not change the hash")
	}

	c := chainDef(db.TransportModeTMS)
	c.Stages[2].Members = mem{Tenants: []string{"prod-a", "prod-b"}}
	c.Description = "changed"
	if Hash(a) == Hash(c) {
		t.Fatal("description change must change the hash")
	}
	d := chainDef(db.TransportModeTMS)
	d.Stages[2].Members = mem{Tenants: []string{"prod-a", "prod-b"}}
	d.Stages[1].Entry = &db.StageEntry{RequireApproval: true}
	if Hash(a) == Hash(d) {
		t.Fatal("gate change must change the hash")
	}
}

// ── Plan ─────────────────────────────────────────────────────────────────────

func TestPlanDirectHappyPath(t *testing.T) {
	r := Resolve(chainDef(db.TransportModeDirect), chainEnv(), Origin{TopologyID: 7, TopologyName: "chain", Revision: 3})
	if len(r.Violations) != 0 || len(r.Rejections) != 0 {
		t.Fatalf("errors=%v rejections=%v", r.Violations, r.Rejections)
	}
	p := r.Resolved
	if p.Version != ResolvedTopologyVersion || p.Origin != (Origin{TopologyID: 7, TopologyName: "chain", Revision: 3}) {
		t.Fatalf("unexpected header %+v", p)
	}
	if got := strings.Join(members(p, "end"), ","); got != "prod-a,prod-b" {
		t.Fatalf("end members = %s", got)
	}
	if p.Stages[0].Role != RoleSource || p.Stages[0].Entry != nil || p.Stages[1].Exit.Threshold != db.ThresholdAll {
		t.Fatalf("roles / effective gates wrong: %+v", p.Stages)
	}
	if len(r.Membership[3]) != 1 || r.Membership[3][0] != "end" {
		t.Fatalf("membership %+v", r.Membership)
	}
}

func TestPlanSelectorUnionAndExclude(t *testing.T) {
	d := chainDef(db.TransportModeDirect)
	d.Stages[2].Members = mem{
		Tenants:  []string{"test-a"},
		Selector: map[string]string{"tier": "prod", "region": "eu"}, // AND → prod-b only
		Exclude:  []string{"prod-b", "prod-a"},                      // prod-a not a candidate → not recorded
	}
	r := Resolve(d, chainEnv(), Origin{})
	if got := strings.Join(members(r.Resolved, "end"), ","); got != "test-a" {
		t.Fatalf("end members = %s", got)
	}
	if e := exclusion(r.Resolved, "prod-b"); e == nil || e.Cause != CauseSpecExclude {
		t.Fatalf("prod-b should be SPEC_EXCLUDE: %+v", r.Resolved.Report.Excluded)
	}
	if exclusion(r.Resolved, "prod-a") != nil {
		t.Fatal("prod-a was never a candidate and must not be recorded")
	}
}

func TestPlanNotFound(t *testing.T) {
	e := chainEnv()
	delete(e.Tenants, 2)
	r := Resolve(chainDef(db.TransportModeDirect), e, Origin{})
	x := exclusion(r.Resolved, "mid-t")
	if x == nil || x.Cause != CauseNotFound || x.TenantID != 0 {
		t.Fatalf("want NOT_FOUND without tenantId, got %+v", x)
	}
	if !hasCode(r.Rejections, RejectStageEmpty) {
		t.Fatalf("mid stage is empty → STAGE_EMPTY, got %v", codes(r.Rejections))
	}
}

func TestPlanNotReady(t *testing.T) {
	e := chainEnv()
	t3 := e.Tenants[3]
	t3.TmsReady, t3.TmsExtensionState, t3.TmsBlockingReason = false, "node_confirmed", "PIR_KEY_CHANGED"
	e.Tenants[3] = t3
	t4 := e.Tenants[4]
	t4.Onboarded, t4.LifecycleState = false, "configured"
	e.Tenants[4] = t4

	direct := Resolve(chainDef(db.TransportModeDirect), e, Origin{})
	if got := strings.Join(members(direct.Resolved, "end"), ","); got != "prod-a" {
		t.Fatalf("DIRECT ignores TMS readiness; end = %s", got)
	}
	if x := exclusion(direct.Resolved, "prod-b"); x == nil || x.Cause != CauseNotReady || !strings.Contains(x.Detail, "lifecycleState=configured") {
		t.Fatalf("prod-b: %+v", x)
	}

	tms := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
	x := exclusion(tms.Resolved, "prod-a")
	if x == nil || x.Cause != CauseNotReady || !strings.Contains(x.Detail, "tmsExtensionState=node_confirmed") || !strings.Contains(x.Detail, "PIR_KEY_CHANGED") {
		t.Fatalf("prod-a: %+v", x)
	}
	if !hasCode(tms.Rejections, RejectStageEmpty) {
		t.Fatalf("end stage empty in TMS mode, got %v", codes(tms.Rejections))
	}
}

func TestPlanReachability(t *testing.T) {
	t.Run("R1 no node bound", func(t *testing.T) {
		e := chainEnv()
		t3 := e.Tenants[3]
		t3.TmsNodeID = 0
		e.Tenants[3] = t3
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		if x := exclusion(r.Resolved, "prod-a"); x == nil || x.Cause != CauseUnreachable {
			t.Fatalf("%+v", r.Resolved.Report.Excluded)
		}
	})
	t.Run("R1 node missing in cTMS", func(t *testing.T) {
		e := chainEnv()
		t3 := e.Tenants[3]
		t3.TmsNodeID = 99
		e.Tenants[3] = t3
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		if x := exclusion(r.Resolved, "prod-a"); x == nil || !strings.Contains(x.Detail, "does not exist") {
			t.Fatalf("%+v", x)
		}
	})
	t.Run("R2 missing route", func(t *testing.T) {
		e := chainEnv()
		e.Tms = graph([2]uint{10, 20}, [2]uint{20, 30})
		e.Tms.Nodes[40] = "N40"
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		x := exclusion(r.Resolved, "prod-b")
		if x == nil || x.Cause != CauseUnreachable || !strings.Contains(x.Detail, "mid-t") {
			t.Fatalf("%+v", x)
		}
		if got := strings.Join(members(r.Resolved, "end"), ","); got != "prod-a" {
			t.Fatalf("end = %s", got)
		}
	})
	t.Run("R2 cascades when upstream member is excluded", func(t *testing.T) {
		e := chainEnv()
		t2 := e.Tenants[2]
		t2.Onboarded = false
		e.Tenants[2] = t2
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		for _, n := range []string{"prod-a", "prod-b"} {
			if x := exclusion(r.Resolved, n); x == nil || x.Cause != CauseUnreachable {
				t.Fatalf("%s should be unreachable: %+v", n, r.Resolved.Report.Excluded)
			}
		}
	})
	t.Run("R3 cTMS unreadable", func(t *testing.T) {
		e := chainEnv()
		e.Tms, e.TmsUnavailable = nil, "CENTRAL_TMS_NOT_LOADED"
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		if !hasCode(r.Rejections, RejectTmsUnreadable) || len(r.Resolved.Report.Warnings) != 0 {
			t.Fatalf("R3 is a rejection only: rejections=%v warnings=%v", codes(r.Rejections), codes(r.Resolved.Report.Warnings))
		}
		if !strings.Contains(r.Rejections[0].Message, "CENTRAL_TMS_NOT_LOADED") {
			t.Fatalf("reason missing: %s", r.Rejections[0].Message)
		}
	})
	t.Run("DIRECT mode ignores routes", func(t *testing.T) {
		e := chainEnv()
		e.Tms = nil
		r := Resolve(chainDef(db.TransportModeDirect), e, Origin{})
		if len(r.Rejections) != 0 {
			t.Fatalf("%v", codes(r.Rejections))
		}
	})
}

func TestPlanRouteWarnings(t *testing.T) {
	t.Run("W1 route to node outside topology", func(t *testing.T) {
		e := chainEnv()
		e.Tms.Routes = append(e.Tms.Routes, Route{Source: 30, Target: 77})
		e.Tms.Nodes[77] = "outside"
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		if !hasCode(r.Resolved.Report.Warnings, WarnW1) {
			t.Fatalf("%v", codes(r.Resolved.Report.Warnings))
		}
	})
	t.Run("W2 cross-stage route", func(t *testing.T) {
		e := chainEnv()
		e.Tms.Routes = append(e.Tms.Routes, Route{Source: 10, Target: 30})
		r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
		var w *Issue
		for i := range r.Resolved.Report.Warnings {
			if r.Resolved.Report.Warnings[i].Code == WarnW2 {
				w = &r.Resolved.Report.Warnings[i]
			}
		}
		if w == nil || w.Stage != "end" || strings.Join(w.Tenants, ",") != "prod-a" {
			t.Fatalf("%+v", r.Resolved.Report.Warnings)
		}
	})
	t.Run("W3 partial route coverage with non-ALL upstream threshold", func(t *testing.T) {
		d := Definition{Name: "w3", TransportMode: db.TransportModeTMS, Stages: []Stage{
			{Name: "src", Members: mem{Tenants: []string{"src-t"}}},
			{Name: "mid", Upstream: "src", Members: mem{Tenants: []string{"mid-t", "test-a"}}, Exit: &db.StageExit{Threshold: db.ThresholdAny}},
			{Name: "end", Upstream: "mid", Members: mem{Tenants: []string{"prod-a"}}},
		}}
		e := chainEnv()
		e.Tms = graph([2]uint{10, 20}, [2]uint{10, 50}, [2]uint{20, 30})
		r := Resolve(d, e, Origin{})
		if !hasCode(r.Resolved.Report.Warnings, WarnW3) {
			t.Fatalf("%v", codes(r.Resolved.Report.Warnings))
		}
		d.Stages[1].Exit = nil // ALL → no W3
		if hasCode(Resolve(d, e, Origin{}).Resolved.Report.Warnings, WarnW3) {
			t.Fatal("W3 must not fire when upstream threshold is ALL")
		}
	})
}

func TestPlanW2OnlyRemainingMembers(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(*Env)
	}{
		{"not ready", func(e *Env) {
			tenant := e.Tenants[3]
			tenant.Onboarded = false
			e.Tenants[3] = tenant
		}},
		{"node missing", func(e *Env) { delete(e.Tms.Nodes, 30) }},
		{"upstream route missing", func(e *Env) {
			var routes []Route
			for _, route := range e.Tms.Routes {
				if route.Source != 20 || route.Target != 30 {
					routes = append(routes, route)
				}
			}
			e.Tms.Routes = routes
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := chainEnv()
			e.Tms.Routes = append(e.Tms.Routes, Route{Source: 10, Target: 30}, Route{Source: 10, Target: 40})
			c.mutate(&e)
			r := Resolve(chainDef(db.TransportModeTMS), e, Origin{})
			if exclusion(r.Resolved, "prod-a") == nil {
				t.Fatal("test must exclude prod-a")
			}
			var warnings []Issue
			for _, w := range r.Resolved.Report.Warnings {
				if w.Code == WarnW2 {
					warnings = append(warnings, w)
				}
			}
			if len(warnings) != 1 || !slices.Equal(warnings[0].Tenants, []string{"prod-b"}) {
				t.Fatalf("W2 must only describe remaining members: %+v", warnings)
			}
		})
	}
}

// W2 describes the cTMS route configuration: a route from a matched but
// not-ready ancestor tenant still warns, since TMS forwards on any import and
// readiness is transient.
func TestPlanW2SourcesIncludeNotReadyTenants(t *testing.T) {
	d := Definition{Name: "w2src", TransportMode: db.TransportModeTMS, Stages: []Stage{
		{Name: "src", Members: mem{Tenants: []string{"src-t"}}},
		{Name: "a", Upstream: "src", Members: mem{Tenants: []string{"mid-t", "test-a"}}},
		{Name: "b", Upstream: "a", Members: mem{Tenants: []string{"prod-a"}}},
		{Name: "c", Upstream: "b", Members: mem{Tenants: []string{"prod-b"}}},
	}}
	env := func(testAReady bool) Env {
		e := chainEnv()
		e.Tms = graph([2]uint{10, 20}, [2]uint{10, 50}, [2]uint{20, 30}, [2]uint{30, 40}, [2]uint{50, 40})
		testA := e.Tenants[5]
		testA.Onboarded = testAReady
		e.Tenants[5] = testA
		return e
	}
	for _, ready := range []bool{true, false} {
		if w := Resolve(d, env(ready), Origin{}).Resolved.Report.Warnings; !hasCode(w, WarnW2) {
			t.Fatalf("source ready=%v: a cross-stage route from an ancestor tenant must warn W2: %+v", ready, w)
		}
	}
}

func TestPlanW3RequiresEarlyRelease(t *testing.T) {
	for _, n := range []int{1, 2, 3} {
		d := Definition{Name: "w3", TransportMode: db.TransportModeTMS, Stages: []Stage{
			{Name: "src", Members: mem{Tenants: []string{"src-t"}}},
			{Name: "mid", Upstream: "src", Members: mem{Tenants: []string{"mid-t", "test-a"}}, Exit: &db.StageExit{Threshold: db.ThresholdAtLeastN, N: n}},
			{Name: "end", Upstream: "mid", Members: mem{Tenants: []string{"prod-a"}}},
		}}
		e := chainEnv()
		e.Tms = graph([2]uint{10, 20}, [2]uint{10, 50}, [2]uint{20, 30})
		r := Resolve(d, e, Origin{})
		if hasCode(r.Resolved.Report.Warnings, WarnW3) != (n == 1) || hasCode(r.Rejections, RejectStageBelowN) != (n == 3) {
			t.Fatalf("n=%d: warnings=%+v rejections=%+v", n, r.Resolved.Report.Warnings, r.Rejections)
		}
	}
}

func TestPlanNoWarningsForOtherInternalRoutes(t *testing.T) {
	d := chainDef(db.TransportModeTMS)
	d.Stages = append(d.Stages, Stage{Name: "sibling", Upstream: "src", Members: mem{Tenants: []string{"test-a"}}})
	e := chainEnv()
	e.Tms.Nodes[50] = "sibling"
	e.Tms.Routes = append(e.Tms.Routes,
		Route{Source: 10, Target: 50}, // required direct upstream route
		Route{Source: 20, Target: 20}, // same stage
		Route{Source: 30, Target: 40}, // between members of the same stage
		Route{Source: 20, Target: 50}, // between sibling stages
		Route{Source: 30, Target: 20}, // downstream back to upstream
	)
	r := Resolve(d, e, Origin{})
	if len(r.Rejections) != 0 || hasCode(r.Resolved.Report.Warnings, WarnW1) || hasCode(r.Resolved.Report.Warnings, WarnW2) {
		t.Fatalf("other internal routes are neither W1 nor W2: %+v", r)
	}
}

func TestPlanSourceUnavailableReasons(t *testing.T) {
	for _, c := range []struct {
		name   string
		mode   db.TransportMode
		cause  Cause
		mutate func(*Env)
	}{
		{"deleted", db.TransportModeDirect, CauseNotFound, func(e *Env) { delete(e.Tenants, 1) }},
		{"not ready", db.TransportModeDirect, CauseNotReady, func(e *Env) {
			source := e.Tenants[1]
			source.Onboarded, source.LifecycleState = false, "configured"
			e.Tenants[1] = source
		}},
		{"TMS node deleted", db.TransportModeTMS, CauseUnreachable, func(e *Env) { delete(e.Tms.Nodes, 10) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := chainEnv()
			c.mutate(&e)
			r := Resolve(chainDef(c.mode), e, Origin{})
			x := exclusion(r.Resolved, "src-t")
			if x == nil || x.Cause != c.cause || x.Detail == "" || len(r.Resolved.Stages[0].Members) != 0 {
				t.Fatalf("wrong source exclusion: %+v", r.Resolved)
			}
			count := 0
			for _, rejection := range r.Rejections {
				if rejection.Code == RejectSourceUnavailable {
					count++
					if rejection.Stage != "src" || rejection.Message != "the source stage has no usable tenant (see excluded)" {
						t.Fatalf("source rejection must cover every exclusion cause: %+v", rejection)
					}
				}
			}
			if count != 1 {
				t.Fatalf("want one SOURCE_UNAVAILABLE, got %+v", r.Rejections)
			}
		})
	}
}

func TestPlanRejectionsAndGateWarnings(t *testing.T) {
	t.Run("source unavailable", func(t *testing.T) {
		e := chainEnv()
		t1 := e.Tenants[1]
		t1.Onboarded = false
		e.Tenants[1] = t1
		if r := Resolve(chainDef(db.TransportModeDirect), e, Origin{}); !hasCode(r.Rejections, RejectSourceUnavailable) {
			t.Fatalf("%v", codes(r.Rejections))
		}
	})
	t.Run("below n", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[1].Exit = &db.StageExit{Threshold: db.ThresholdAtLeastN, N: 2}
		r := Resolve(d, chainEnv(), Origin{})
		if !hasCode(r.Rejections, RejectStageBelowN) || r.Rejections[0].Stage != "mid" {
			t.Fatalf("rejections=%+v", r.Rejections)
		}
	})
	t.Run("terminal stage: n has no effect, only a warning", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[2].Exit = &db.StageExit{Threshold: db.ThresholdAtLeastN, N: 3}
		r := Resolve(d, chainEnv(), Origin{})
		if hasCode(r.Rejections, RejectStageBelowN) || !hasCode(r.Resolved.Report.Warnings, WarnExitOnTerminal) {
			t.Fatalf("rejections=%v warnings=%v", codes(r.Rejections), codes(r.Resolved.Report.Warnings))
		}
	})
	t.Run("satisfied thresholds are not rejected", func(t *testing.T) {
		for _, exit := range []*db.StageExit{{Threshold: db.ThresholdAny}, {Threshold: db.ThresholdAtLeastN, N: 1}} {
			d := chainDef(db.TransportModeDirect)
			d.Stages[1].Exit = exit
			if r := Resolve(d, chainEnv(), Origin{}); len(r.Rejections) != 0 {
				t.Fatalf("%v: %v", exit.Threshold, codes(r.Rejections))
			}
		}
	})
	t.Run("selector matches nothing", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[2].Members.Selector = map[string]string{"tier": "nope"}
		r := Resolve(d, chainEnv(), Origin{})
		if !hasCode(r.Resolved.Report.Warnings, WarnSelectorNoMatch) || !hasCode(r.Rejections, RejectStageEmpty) {
			t.Fatalf("warnings=%v rejections=%v", codes(r.Resolved.Report.Warnings), codes(r.Rejections))
		}
	})
}

func TestPlanI4(t *testing.T) {
	d := chainDef(db.TransportModeDirect)
	d.Stages[1].Members = mem{Tenants: []string{"mid-t", "prod-a"}}
	r := Resolve(d, chainEnv(), Origin{})
	if !hasCode(r.Violations, ErrTenantInManyStages) || r.Resolved == nil {
		t.Fatalf("violations=%v plan=%v", codes(r.Violations), r.Resolved != nil)
	}
	if len(r.Membership[3]) != 2 {
		t.Fatalf("membership %+v", r.Membership)
	}
}

func TestPlanI4IsIndependentOfReadiness(t *testing.T) {
	for _, mode := range []db.TransportMode{db.TransportModeDirect, db.TransportModeTMS} {
		t.Run(string(mode), func(t *testing.T) {
			d := chainDef(mode)
			d.Stages[1].Members = mem{Tenants: []string{"mid-t", "prod-a"}}
			e := chainEnv()
			for _, ready := range []bool{false, true} {
				tenant := e.Tenants[3]
				tenant.Onboarded, tenant.TmsReady = ready, ready
				e.Tenants[3] = tenant
				r := Resolve(d, e, Origin{})
				if !hasCode(r.Violations, ErrTenantInManyStages) || !slices.Equal(r.Membership[3], []string{"mid", "end"}) {
					t.Fatalf("I4 must already include unready tenants: ready=%v violations=%+v membership=%v", ready, r.Violations, r.Membership[3])
				}
			}
		})
	}
}

func TestPlanInvalidDefinitionHasNoResolve(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(d *Definition)
		want   IssueCode
	}{
		{"malformed tree", func(d *Definition) { d.Stages[1].Upstream = "" }, ErrSourceCount},
		{"invalid threshold", func(d *Definition) { d.Stages[1].Exit = &db.StageExit{Threshold: "MOST"} }, ErrThresholdInvalid},
		{"tenant in exclude", func(d *Definition) { d.Stages[1].Members.Exclude = []string{"mid-t"} }, ErrTenantInExclude},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := chainDef(db.TransportModeDirect)
			c.mutate(&d)
			r := Resolve(d, chainEnv(), Origin{})
			if r.Resolved != nil || !hasCode(r.Violations, c.want) {
				t.Fatalf("plan=%v errors=%v", r.Resolved, codes(r.Violations))
			}
		})
	}
}

func TestTopologyLabels_ValidateAndHash(t *testing.T) {
	base := chainDef(db.TransportModeDirect)
	emptyMap := base
	emptyMap.Labels = map[string]string{}
	if Hash(base) != Hash(emptyMap) {
		t.Fatal("nil and empty labels must normalize to the same hash")
	}

	labeled := base
	labeled.Labels = map[string]string{"team": "commerce"}
	if errs := Validate(labeled); len(errs) != 0 {
		t.Fatalf("valid labels rejected: %+v", errs)
	}
	if Hash(labeled) == Hash(base) {
		t.Fatal("adding labels must change definition hash")
	}

	bad := base
	bad.Labels = map[string]string{"bad key": "x"}
	if errs := Validate(bad); !hasCode(errs, ErrLabelsInvalid) {
		t.Fatalf("invalid labels must report ErrLabelsInvalid, got %+v", errs)
	}
}

// ── Diff ─────────────────────────────────────────────────────────────────────

func TestDiff(t *testing.T) {
	e := chainEnv()
	a := Resolve(chainDef(db.TransportModeDirect), e, Origin{}).Resolved

	d := chainDef(db.TransportModeDirect)
	d.Description = "only description"
	if ch := Diff(a, Resolve(d, e, Origin{Revision: 9}).Resolved); len(ch) != 0 {
		t.Fatalf("description/revision must not produce changes: %+v", ch)
	}

	d = chainDef(db.TransportModeDirect)
	d.Stages[2].Members.Selector = map[string]string{"tier": "test"} // prod-a, prod-b → test-a
	d.Stages[1].Entry = &db.StageEntry{RequireApproval: true}
	d.Stages = append(d.Stages, Stage{Name: "extra", Upstream: "mid", Members: mem{Tenants: []string{"prod-a"}}})
	ch := Diff(a, Resolve(d, e, Origin{}).Resolved)
	got := map[string]bool{}
	for _, c := range ch {
		got[string(c.Kind)+":"+c.Stage] = true
	}
	for _, want := range []string{string(ChangeEntry) + ":mid", string(ChangeMembersAdded) + ":end", string(ChangeMembersLeft) + ":end", string(ChangeStageAdded) + ":extra"} {
		if !got[want] {
			t.Fatalf("missing %s in %+v", want, ch)
		}
	}

	if ch := Diff(nil, a); len(ch) != 3 || ch[0].Kind != ChangeStageAdded {
		t.Fatalf("nil base: %+v", ch)
	}
}

func TestMemberDeltaByName(t *testing.T) {
	for _, c := range []struct {
		name           string
		before, after  []ResolvedMember
		added, removed []string
	}{
		{"same name with new ID", []ResolvedMember{{TenantID: 1, Tenant: "a"}}, []ResolvedMember{{TenantID: 2, Tenant: "a"}}, nil, nil},
		{"different names with same ID", []ResolvedMember{{TenantID: 1, Tenant: "a"}}, []ResolvedMember{{TenantID: 1, Tenant: "b"}}, []string{"b"}, []string{"a"}},
		{"swapped IDs", []ResolvedMember{{TenantID: 1, Tenant: "a"}, {TenantID: 2, Tenant: "b"}}, []ResolvedMember{{TenantID: 2, Tenant: "a"}, {TenantID: 1, Tenant: "b"}}, nil, nil},
		{"order and duplicates", []ResolvedMember{{TenantID: 1, Tenant: "a"}, {TenantID: 2, Tenant: "b"}}, []ResolvedMember{{TenantID: 3, Tenant: "b"}, {TenantID: 4, Tenant: "a"}, {TenantID: 5, Tenant: "a"}}, nil, nil},
		{"sorted changes", []ResolvedMember{{TenantID: 1, Tenant: "d"}, {TenantID: 2, Tenant: "b"}}, []ResolvedMember{{TenantID: 3, Tenant: "c"}, {TenantID: 4, Tenant: "b"}, {TenantID: 5, Tenant: "a"}}, []string{"a", "c"}, []string{"d"}},
		{"all added", nil, []ResolvedMember{{TenantID: 1, Tenant: "b"}, {TenantID: 2, Tenant: "a"}}, []string{"a", "b"}, nil},
		{"all removed", []ResolvedMember{{TenantID: 1, Tenant: "b"}, {TenantID: 2, Tenant: "a"}}, nil, nil, []string{"a", "b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			added, removed := memberDelta(c.before, c.after)
			if !slices.Equal(added, c.added) || !slices.Equal(removed, c.removed) {
				t.Fatalf("want added=%v removed=%v, got added=%v removed=%v", c.added, c.removed, added, removed)
			}
		})
	}
}

func TestDiffRecreatedTenantKeepsName(t *testing.T) {
	for _, id := range []uint{1, 3} { // source and ordinary member
		e := chainEnv()
		base := Resolve(chainDef(db.TransportModeDirect), e, Origin{}).Resolved
		recreated := e.Tenants[id]
		delete(e.Tenants, id)
		recreated.ID += 100
		e.Tenants[recreated.ID] = recreated
		if changes := Diff(base, Resolve(chainDef(db.TransportModeDirect), e, Origin{}).Resolved); len(changes) != 0 {
			t.Fatalf("recreated %q with same name must not produce a semantic diff: %+v", recreated.Name, changes)
		}
	}
}

func TestDiffRenamedSourceStageKeepsTenant(t *testing.T) {
	e := chainEnv()
	base := Resolve(chainDef(db.TransportModeDirect), e, Origin{}).Resolved
	d := chainDef(db.TransportModeDirect)
	d.Stages[0].Name = "origin"
	d.Stages[1].Upstream = "origin"
	changes := Diff(base, Resolve(d, e, Origin{}).Resolved)
	if len(changes) != 3 || changeKeys(changes)[string(ChangeSourceTenant)+":origin"] {
		t.Fatalf("stage rename must not invent a source tenant change: %+v", changes)
	}
}

func changeKeys(ch []TopologyChange) map[string]bool {
	out := map[string]bool{}
	for _, c := range ch {
		out[string(c.Kind)+":"+c.Stage] = true
	}
	return out
}

func TestDiffKinds(t *testing.T) {
	e := chainEnv()
	base := Resolve(chainDef(db.TransportModeDirect), e, Origin{}).Resolved

	t.Run("transport mode", func(t *testing.T) {
		ch := Diff(base, Resolve(chainDef(db.TransportModeTMS), e, Origin{}).Resolved)
		if !changeKeys(ch)[string(ChangeTransportMode)+":"] {
			t.Fatalf("%+v", ch)
		}
	})
	t.Run("source tenant, same stage name", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[0].Members.Tenants = []string{"test-a"}
		ch := Diff(base, Resolve(d, e, Origin{}).Resolved)
		if len(ch) != 1 || ch[0].Kind != ChangeSourceTenant || ch[0].From != "src-t" || ch[0].To != "test-a" {
			t.Fatalf("want exactly one source change, got %+v", ch)
		}
	})
	t.Run("source tenant, renamed source stage", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[0] = Stage{Name: "origin", Members: mem{Tenants: []string{"test-a"}}}
		d.Stages[1].Upstream = "origin"
		got := changeKeys(Diff(base, Resolve(d, e, Origin{}).Resolved))
		for _, want := range []string{string(ChangeSourceTenant) + ":origin", string(ChangeStageRemoved) + ":src",
			string(ChangeStageAdded) + ":origin", string(ChangeUpstream) + ":mid"} {
			if !got[want] {
				t.Fatalf("missing %s in %v", want, got)
			}
		}
	})
	t.Run("source tenant becomes unavailable", func(t *testing.T) {
		unready := chainEnv()
		src := unready.Tenants[1]
		src.Onboarded = false
		unready.Tenants[1] = src
		ch := Diff(base, Resolve(chainDef(db.TransportModeDirect), unready, Origin{}).Resolved)
		if len(ch) != 1 || ch[0].Kind != ChangeMembersLeft || ch[0].Stage != "src" {
			t.Fatalf("the source member leaving must be reported: %+v", ch)
		}
	})
	t.Run("upstream, exit and removed stage", func(t *testing.T) {
		d := chainDef(db.TransportModeDirect)
		d.Stages[2].Upstream = "src"
		d.Stages[1].Exit = &db.StageExit{Threshold: db.ThresholdAny}
		got := changeKeys(Diff(base, Resolve(d, e, Origin{}).Resolved))
		if !got[string(ChangeUpstream)+":end"] || !got[string(ChangeExit)+":mid"] {
			t.Fatalf("%v", got)
		}
		d = chainDef(db.TransportModeDirect)
		d.Stages = d.Stages[:2]
		if got := changeKeys(Diff(base, Resolve(d, e, Origin{}).Resolved)); !got[string(ChangeStageRemoved)+":end"] {
			t.Fatalf("%v", got)
		}
	})
}

func TestPlanFanOutOrder(t *testing.T) {
	d := Definition{Name: "fan", TransportMode: db.TransportModeDirect, Stages: []Stage{
		{Name: "c", Upstream: "a", Members: mem{Tenants: []string{"prod-b"}}},
		{Name: "src", Members: mem{Tenants: []string{"src-t"}}},
		{Name: "a", Upstream: "src", Members: mem{Tenants: []string{"mid-t"}}},
		{Name: "b", Upstream: "src", Members: mem{Tenants: []string{"prod-a"}}},
	}}
	r := Resolve(d, chainEnv(), Origin{})
	var names []string
	for _, s := range r.Resolved.Stages {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, ","); got != "src,a,b,c" {
		t.Fatalf("want parents first, siblings in definition order: %s", got)
	}
}

func TestPlanNoRouteWarningsForDirectUpstreamRoutes(t *testing.T) {
	r := Resolve(chainDef(db.TransportModeTMS), chainEnv(), Origin{})
	if hasCode(r.Resolved.Report.Warnings, WarnW1) || hasCode(r.Resolved.Report.Warnings, WarnW2) {
		t.Fatalf("%v", codes(r.Resolved.Report.Warnings))
	}
}

func TestVerify(t *testing.T) {
	plan := Resolve(chainDef(db.TransportModeTMS), chainEnv(), Origin{TopologyID: 1, TopologyName: "chain", Revision: 1}).Resolved
	if plan == nil {
		t.Fatal("expected valid plan")
	}

	t.Run("valid environment passes without re-resolving labels", func(t *testing.T) {
		env := chainEnv()
		// Even if labels change so selector wouldn't match anymore, Verify
		// only verifies stored members without re-resolving selectors (03 §8.7).
		prod := env.Tenants[3]
		prod.Labels = nil
		env.Tenants[3] = prod
		if issues := Verify(plan, env); len(issues) != 0 {
			t.Fatalf("expected no issues, got %+v", issues)
		}
	})

	t.Run("R3 cTMS unreadable", func(t *testing.T) {
		env := chainEnv()
		env.Tms = nil
		env.TmsUnavailable = "TMS_READ_FAILED"
		issues := Verify(plan, env)
		if !hasCode(issues, RejectTmsUnreadable) {
			t.Fatalf("expected TMS_UNREADABLE, got %+v", issues)
		}
	})

	t.Run("member not ready", func(t *testing.T) {
		env := chainEnv()
		tn := env.Tenants[3]
		tn.TmsReady = false
		tn.TmsExtensionState = "not_started"
		env.Tenants[3] = tn
		issues := Verify(plan, env)
		if !hasCode(issues, IssueCode(CauseNotReady)) {
			t.Fatalf("expected NOT_READY, got %+v", issues)
		}
	})

	t.Run("R1 node missing in cTMS", func(t *testing.T) {
		env := chainEnv()
		delete(env.Tms.Nodes, env.Tenants[3].TmsNodeID)
		issues := Verify(plan, env)
		if !hasCode(issues, IssueCode(CauseUnreachable)) {
			t.Fatalf("expected UNREACHABLE for R1, got %+v", issues)
		}
	})

	t.Run("R2 route missing from upstream stage", func(t *testing.T) {
		env := chainEnv()
		// Remove route mid -> prod-a.
		var kept []Route
		for _, r := range env.Tms.Routes {
			if r.Target != env.Tenants[3].TmsNodeID {
				kept = append(kept, r)
			}
		}
		env.Tms.Routes = kept
		issues := Verify(plan, env)
		if !hasCode(issues, IssueCode(CauseUnreachable)) {
			t.Fatalf("expected UNREACHABLE for R2, got %+v", issues)
		}
	})

	t.Run("member deleted", func(t *testing.T) {
		env := chainEnv()
		delete(env.Tenants, 3)
		issues := Verify(plan, env)
		if !hasCode(issues, IssueCode(CauseNotFound)) {
			t.Fatalf("expected NOT_FOUND, got %+v", issues)
		}
	})

	t.Run("same-name tenant recreated with new ID reports NOT_FOUND", func(t *testing.T) {
		env := chainEnv()
		recreated := env.Tenants[3]
		delete(env.Tenants, 3)
		recreated.ID = 300
		env.Tenants[300] = recreated
		issues := Verify(plan, env)
		if !hasCode(issues, IssueCode(CauseNotFound)) {
			t.Fatalf("expected NOT_FOUND when member ID was recreated, got %+v", issues)
		}
	})

	t.Run("source stage not onboarded and TmsNodeID==0", func(t *testing.T) {
		e1 := chainEnv()
		src := e1.Tenants[1]
		src.Onboarded = false
		src.LifecycleState = "configured"
		e1.Tenants[1] = src
		if issues := Verify(plan, e1); !hasCode(issues, IssueCode(CauseNotReady)) {
			t.Fatalf("expected NOT_READY on source, got %+v", issues)
		}

		e2 := chainEnv()
		t3 := e2.Tenants[3]
		t3.TmsNodeID = 0
		e2.Tenants[3] = t3
		if issues := Verify(plan, e2); !hasCode(issues, IssueCode(CauseUnreachable)) {
			t.Fatalf("expected UNREACHABLE for TmsNodeID==0, got %+v", issues)
		}
	})

	t.Run("L1: upstream member NOT_READY does not cascade false missing-route to downstream", func(t *testing.T) {
		// Upstream ctest has m1 (node 20) and m2 (node 21). Only m1->e1 (20->30) exists.
		// When m1 becomes NOT_READY, Verify must report NOT_READY on m1 only, NOT a
		// false "e1 missing route from m2".
		def := Definition{
			Name:          "verify-no-cascade",
			TransportMode: db.TransportModeTMS,
			Stages: []Stage{
				{Name: "src", Members: db.TopologyMembers{Tenants: []string{"s"}}},
				{Name: "ctest", Upstream: "src", Members: db.TopologyMembers{Tenants: []string{"m1", "m2"}}},
				{Name: "prod", Upstream: "ctest", Members: db.TopologyMembers{Tenants: []string{"e1"}}},
			},
		}
		e := env(tenant(1, "s", 10, nil), tenant(2, "m1", 20, nil), tenant(3, "m2", 21, nil), tenant(4, "e1", 30, nil))
		e.Tms = &TmsGraph{
			Nodes:  map[uint]string{10: "N-S", 20: "N-M1", 21: "N-M2", 30: "N-E1"},
			Routes: []Route{{Source: 10, Target: 20}, {Source: 10, Target: 21}, {Source: 20, Target: 30}},
		}
		resolved := Resolve(def, e, Origin{TopologyID: 1, TopologyName: def.Name, Revision: 1}).Resolved
		if issues := Verify(resolved, e); len(issues) != 0 {
			t.Fatalf("Verify(Resolve(...)) invariant violated: %+v", issues)
		}

		// m1 becomes not ready while route 20->30 still exists.
		m1 := e.Tenants[2]
		m1.TmsReady, m1.TmsExtensionState = false, "not_started"
		e.Tenants[2] = m1

		issues := Verify(resolved, e)
		if len(issues) != 1 || issues[0].Code != IssueCode(CauseNotReady) || issues[0].Stage != "ctest" {
			t.Fatalf("expected only NOT_READY on ctest (no false R2 cascade on prod), got %+v", issues)
		}

		// R2-L1: When ALL upstream members lose their TMS node (e.g. TMS Reset sets TmsNodeID=0)
		// or are deleted, direct children must not get noisy "missing route from (no remaining members)" cascades.
		eReset := env(tenant(1, "s", 10, nil), tenant(2, "m1", 0, nil), tenant(3, "m2", 0, nil), tenant(4, "e1", 30, nil))
		eReset.Tms = e.Tms
		m1r, m2r := eReset.Tenants[2], eReset.Tenants[3]
		m1r.TmsReady, m1r.TmsExtensionState = false, "not_started"
		m2r.TmsReady, m2r.TmsExtensionState = false, "not_started"
		eReset.Tenants[2], eReset.Tenants[3] = m1r, m2r
		issuesReset := Verify(resolved, eReset)
		for _, iss := range issuesReset {
			if iss.Stage == "prod" {
				t.Fatalf("expected no cascaded R2 noise on prod when upstream nodes are 0, got %+v", issuesReset)
			}
		}
	})

	t.Run("L2: R3 cTMS unreadable preserves NOT_READY and NOT_FOUND issues", func(t *testing.T) {
		e := chainEnv()
		e.Tms = nil
		e.TmsUnavailable = "TMS_READ_FAILED"
		delete(e.Tenants, 3)
		issues := Verify(plan, e)
		if !hasCode(issues, RejectTmsUnreadable) || !hasCode(issues, IssueCode(CauseNotFound)) {
			t.Fatalf("expected both TMS_UNREADABLE and NOT_FOUND, got %+v", issues)
		}
	})

	t.Run("DIRECT mode Verify ignores cTMS and checks onboarding", func(t *testing.T) {
		directDef := chainDef(db.TransportModeDirect)
		e := chainEnv()
		e.Tms = nil
		directPlan := Resolve(directDef, e, Origin{TopologyID: 2, TopologyName: "direct", Revision: 1}).Resolved
		if issues := Verify(directPlan, e); len(issues) != 0 {
			t.Fatalf("DIRECT Verify(Resolve) should have no issues without cTMS, got %+v", issues)
		}
		t3 := e.Tenants[3]
		t3.Onboarded = false
		t3.LifecycleState = "draft"
		e.Tenants[3] = t3
		if issues := Verify(directPlan, e); !hasCode(issues, IssueCode(CauseNotReady)) {
			t.Fatalf("DIRECT Verify should report NOT_READY when un-onboarded, got %+v", issues)
		}
	})
}

func TestHashSensitiveToMembersAndN(t *testing.T) {
	base := Hash(chainDef(db.TransportModeDirect))
	for name, mutate := range map[string]func(d *Definition){
		"selector": func(d *Definition) { d.Stages[2].Members.Selector = map[string]string{"tier": "test"} },
		"exclude":  func(d *Definition) { d.Stages[2].Members.Exclude = []string{"prod-b"} },
		"n": func(d *Definition) {
			d.Stages[1].Exit = &db.StageExit{Threshold: db.ThresholdAtLeastN, N: 2}
		},
	} {
		d := chainDef(db.TransportModeDirect)
		mutate(&d)
		if Hash(d) == base {
			t.Fatalf("%s change must change the hash", name)
		}
	}
}

func TestUnknownTenantsInExclude(t *testing.T) {
	d, _ := decodeTopologyDoc([]byte(strings.Replace(sampleYAML, "[prod-b]", "[ghost]", 1)))
	errs := UnknownTenants(d.Doc.TopologyDefinition, func(n string) bool { return n != "ghost" })
	if len(errs) != 1 || errs[0].Path != "stages[2].members.exclude[0]" {
		t.Fatalf("unexpected %+v", errs)
	}
}

// ── Labels ───────────────────────────────────────────────────────────────────

func TestPlanPrefixedSelectorKeys(t *testing.T) {
	prefixed := "delivery.example.com/tier"
	d := chainDef(db.TransportModeDirect)
	d.Stages[2].Members.Selector = map[string]string{prefixed: "prod"}
	if issues := Validate(d); len(issues) != 0 {
		t.Fatalf("prefixed selector must be valid: %+v", issues)
	}
	e := chainEnv()
	tenant := e.Tenants[3]
	tenant.Labels = map[string]string{prefixed: "prod"}
	e.Tenants[3] = tenant
	result := Resolve(d, e, Origin{})
	if result.Resolved == nil || len(result.Violations) != 0 || !slices.Equal(members(result.Resolved, "end"), []string{"prod-a"}) {
		t.Fatalf("only the tenant with the full prefixed key must match: %+v", result)
	}
	d.Stages[2].Members.Selector = map[string]string{"Delivery.example.com/tier": "prod"}
	if issues := Validate(d); !hasCode(issues, ErrSelectorInvalid) {
		t.Fatalf("invalid prefix must remain a selector admission error: %+v", issues)
	}
}
