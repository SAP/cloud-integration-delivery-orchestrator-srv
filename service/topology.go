package service

// topology.go — delivery topology persistence, environment snapshot and
// plan / apply (RFC 032 P1). The model itself lives in pkg/topology.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

var (
	ErrTopologyNotFound            = errcode.NewNotFound("TOPOLOGY_NOT_FOUND", "topology not found")
	ErrTopologyRevisionNotFound    = errcode.NewNotFound("TOPOLOGY_REVISION_NOT_FOUND", "topology revision not found")
	ErrTopologyInvalid             = errcode.NewInvalid("TOPOLOGY_INVALID", "topology definition is invalid")
	ErrTopologyNameExists          = errcode.NewConflict("TOPOLOGY_NAME_EXISTS", "topology name already exists")
	ErrTopologyRevisionConflict    = errcode.NewConflict("TOPOLOGY_REVISION_CONFLICT", "topology has been modified by someone else")
	ErrTopologyInUse               = errcode.NewConflict("TOPOLOGY_IN_USE", "topology is referenced by delivery rules")
	ErrTopologyNotTMS              = errcode.NewInvalid("TOPOLOGY_NOT_TMS", "TMS view is only available for TMS-mode topologies")
	ErrTopologyBaseRevisionInvalid = errcode.NewInvalid("INVALID_BASE_REVISION", "baseRevision cannot be specified when creating a new resource with allowMissing=true")
)

// TmsReasonReadFailed: Central TMS is loaded but reading nodes / routes failed.
const TmsReasonReadFailed = "TMS_READ_FAILED"

const errTopologyNameImmutable topology.IssueCode = "TOPOLOGY_NAME_IMMUTABLE"

// DeliveryTopology is the sole canonical resource representation of a
// DeliveryTopology (RFC 032 P7 Decision 2, Google AIP-157):
//   - List (GET /deliveryTopology) populates the DB-backed fields and omits
//     the live resolution fields to avoid N remote cTMS reads.
//   - Get (GET /deliveryTopology/:name) and WriteResult.resource populate both
//     the authoritative definition and live environment resolution.
//
// ResolvedTopology is NEVER persisted on delivery_topologies; it is computed
// live on demand (frozen snapshots live only on DeliveryRequest).
type DeliveryTopology struct {
	ID                uint              `json:"id"`
	Name              string            `json:"name"`
	Revision          int               `json:"revision"`
	Labels            map[string]string `json:"labels"`
	Document          topology.Document `json:"document"`
	ReferencedByRules []string          `json:"referencedByRules"`
	UpdatedBy         string            `json:"updatedBy"`
	UpdatedAt         time.Time         `json:"updatedAt"`

	ResolvedTopology *topology.ResolvedTopology `json:"resolvedTopology,omitempty"`
	Violations       []topology.Issue           `json:"violations,omitempty"`
	Rejections       []topology.Issue           `json:"rejections,omitempty"`
}

// TopologyWriteResult extends the shared flat write envelope with topology
// plan diagnostics (RFC 032 P7 Decision 2).
type TopologyWriteResult struct {
	resource.WriteResult[DeliveryTopology]
	ReferencedRuleCount int                       `json:"referencedRuleCount"`
	Rejections          []topology.Issue          `json:"rejections"`
	Changes             []topology.TopologyChange `json:"changes"`
}

func toDeliveryTopology(c CurrentTopology, res *topology.Resolution) DeliveryTopology {
	out := DeliveryTopology{
		ID:                c.Topology.ID,
		Name:              c.Topology.Name,
		Revision:          c.Topology.CurrentRevision,
		Labels:            nonNilLabels(c.Revision.Definition.Labels),
		Document:          topology.NewDocument(c.Revision.Definition),
		ReferencedByRules: nonNil(c.ReferencedByRules),
		UpdatedBy:         c.Topology.UpdatedBy,
		UpdatedAt:         c.Topology.UpdatedAt,
	}
	if res != nil {
		out.ResolvedTopology = res.Resolved
		out.Violations = resource.NonNilIssues(res.Violations)
		out.Rejections = resource.NonNilIssues(res.Rejections)
	}
	return out
}

func buildTopologyWriteResult(dryRun bool, p TopologyPreview, cur *CurrentTopology) TopologyWriteResult {
	var res *DeliveryTopology
	if cur != nil {
		t := toDeliveryTopology(*cur, &p.Resolution)
		res = &t
	}
	changes := p.Changes
	if changes == nil {
		changes = []topology.TopologyChange{}
	}
	return TopologyWriteResult{
		WriteResult: resource.WriteResult[DeliveryTopology]{
			DryRun:     dryRun,
			Changed:    p.Changed,
			Resource:   res,
			Violations: resource.NonNilIssues(p.Violations),
			Warnings:   []topology.Issue{},
		},
		ReferencedRuleCount: p.ReferencedRuleCount,
		Rejections:          resource.NonNilIssues(p.Rejections),
		Changes:             changes,
	}
}

// TopologyPreview is the pure read-only plan result produced by previewTopology
// (RFC 032 P1): target Revision, normalized Definition/hash, live Resolution,
// Changes, and ReferencedRuleCount.
type TopologyPreview struct {
	TopologyID uint
	Name       string
	// Target revision computed by previewTopology: predicted in dry-run, stored
	// after a successful apply. Zero means the target could not be computed.
	Revision            int
	Changed             bool // definition differs from the current revision
	ReferencedRuleCount int  // non-deleted rules referencing this topology (05 §3)
	topology.Resolution
	Changes []topology.TopologyChange

	def  topology.Definition
	hash string
}

// ── environment snapshot ────────────────────────────────────────────────────

// TopologyEnv collects the environment snapshot used by plan: all tenants and,
// when needTms, the Central TMS node / route graph.
func (s *Service) TopologyEnv(ctx context.Context, needTms bool) (topology.Env, error) {
	env := topology.Env{Tenants: map[uint]topology.TenantInfo{}}

	var tenants []db.CpiTenant
	if err := s.DB.WithContext(ctx).Find(&tenants).Error; err != nil {
		return env, err
	}
	for i := range tenants {
		env.Tenants[tenants[i].ID] = tenantInfo(&tenants[i])
	}

	if needTms {
		env.Tms, env.TmsUnavailable, env.TmsUnavailableDetail = s.tmsGraph(ctx)
	}
	return env, nil
}

func tenantInfo(t *db.CpiTenant) topology.TenantInfo {
	return topology.TenantInfo{
		ID:                t.ID,
		Name:              t.Name,
		Labels:            t.Labels,
		LifecycleState:    string(t.LifecycleState),
		Onboarded:         t.IsOnboarded(),
		TmsExtensionState: string(t.TmsExtensionState),
		TmsBlockingReason: t.TmsBlockingReason,
		TmsReady:          t.IsTmsReady(),
		TmsNodeID:         t.TmsSourceNodeID,
	}
}

func (s *Service) tmsGraph(ctx context.Context) (*topology.TmsGraph, string, string) {
	client, _, err := s.TMS.Get(ctx)
	if err != nil {
		return nil, s.CentralTmsUnavailableReason(ctx), err.Error()
	}
	nodes, err := client.GetNodes(ctx)
	if err != nil {
		return nil, TmsReasonReadFailed, err.Error()
	}
	routes, err := client.GetRoutes(ctx)
	if err != nil {
		return nil, TmsReasonReadFailed, err.Error()
	}
	g := &topology.TmsGraph{Nodes: make(map[uint]string, len(nodes))}
	for _, n := range nodes {
		g.Nodes[n.ID] = n.Name
	}
	for _, r := range routes {
		g.Routes = append(g.Routes, topology.Route{Source: r.SourceNodeID, Target: r.TargetNodeID})
	}
	return g, "", ""
}

// CentralTmsUnavailableReason distinguishes "never configured" from "configured
// but the runtime client is not loaded" when the TMS manager cannot serve a client.
func (s *Service) CentralTmsUnavailableReason(ctx context.Context) string {
	var cfg db.CentralTmsContext
	if err := s.DB.WithContext(ctx).First(&cfg).Error; err != nil || cfg.TmsApiDestinationName == "" {
		return lifecycle.TmsReasonCentralTmsNotConfigured
	}
	return lifecycle.TmsReasonCentralTmsNotLoaded
}

// ── read ────────────────────────────────────────────────────────────────────

// CurrentTopology pairs an active topology row with its current immutable
// revision and (when populated by read endpoints) the names of non-deleted
// delivery rules referencing it.
type CurrentTopology struct {
	Topology          db.DeliveryTopology
	Revision          db.DeliveryTopologyRevision
	ReferencedByRules []string
}

// loadCurrentTopology reads one active topology row matching query/args and its
// current immutable revision. No transaction is needed: revisions are insert-only,
// so the revision the row pointed to when it was read still exists unchanged.
func (s *Service) loadCurrentTopology(ctx context.Context, query string, args ...any) (*CurrentTopology, error) {
	tx := s.DB.WithContext(ctx)
	var cur CurrentTopology
	if err := tx.Where(query, args...).First(&cur.Topology).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTopologyNotFound
		}
		return nil, err
	}
	if err := tx.Where("topology_id = ? AND revision = ?", cur.Topology.ID, cur.Topology.CurrentRevision).
		First(&cur.Revision).Error; err != nil {
		return nil, fmt.Errorf("load current revision of topology %q: %w", cur.Topology.Name, err)
	}
	return &cur, nil
}

func (s *Service) rulesByTopology(ctx context.Context, ids []uint) (map[uint][]string, error) {
	out := make(map[uint][]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rules []db.DeliveryRule
	if err := s.DB.WithContext(ctx).
		Select("name", "topology_id").
		Where("topology_id IN ?", ids).
		Order("name").
		Find(&rules).Error; err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r.TopologyID != nil {
			out[*r.TopologyID] = append(out[*r.TopologyID], r.Name)
		}
	}
	return out, nil
}

// ListTopologies returns every active topology (ordered by name) with DB-backed
// fields only (omitting live resolution; Google AIP-157).
func (s *Service) ListTopologies(ctx context.Context) ([]DeliveryTopology, error) {
	cur, err := s.currentTopologies(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uint, 0, len(cur))
	for _, c := range cur {
		ids = append(ids, c.Topology.ID)
	}
	refs, err := s.rulesByTopology(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]DeliveryTopology, 0, len(cur))
	for i := range cur {
		cur[i].ReferencedByRules = nonNil(refs[cur[i].Topology.ID])
		out = append(out, toDeliveryTopology(cur[i], nil))
	}
	return out, nil
}

// currentTopologies returns every active topology with its current revision, ordered by name.
func (s *Service) currentTopologies(ctx context.Context) ([]CurrentTopology, error) {
	var rows []db.DeliveryTopology
	if err := s.DB.WithContext(ctx).Order("name").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	// Exact (topology_id, revision) pairs from the rows just read: revisions are
	// insert-only, so these stay valid even if an update commits in between.
	pairs := make([][]any, 0, len(rows))
	for _, r := range rows {
		pairs = append(pairs, []any{r.ID, r.CurrentRevision})
	}
	var revs []db.DeliveryTopologyRevision
	if err := s.DB.WithContext(ctx).Where("(topology_id, revision) IN ?", pairs).Find(&revs).Error; err != nil {
		return nil, err
	}
	byKey := make(map[[2]int]db.DeliveryTopologyRevision, len(revs))
	for _, r := range revs {
		byKey[[2]int{int(r.TopologyID), r.Revision}] = r
	}
	out := make([]CurrentTopology, 0, len(rows))
	for _, row := range rows {
		rev, ok := byKey[[2]int{int(row.ID), row.CurrentRevision}]
		if !ok {
			return nil, fmt.Errorf("topology %d: current revision %d missing", row.ID, row.CurrentRevision)
		}
		out = append(out, CurrentTopology{Topology: row, Revision: rev})
	}
	return out, nil
}

// GetTopology returns the canonical DeliveryTopology addressed by its immutable
// name, populated with live environment resolution (non-persisted; AIP-157).
func (s *Service) GetTopology(ctx context.Context, name string) (DeliveryTopology, error) {
	cur, err := s.loadCurrentTopology(ctx, "name = ?", name)
	if err != nil {
		return DeliveryTopology{}, err
	}
	refs, err := s.rulesByTopology(ctx, []uint{cur.Topology.ID})
	if err != nil {
		return DeliveryTopology{}, err
	}
	def := cur.Revision.Definition
	env, err := s.TopologyEnv(ctx, def.TransportMode == db.TransportModeTMS)
	if err != nil {
		return DeliveryTopology{}, err
	}
	res := topology.Resolve(def, env, originOf(cur.Topology.ID, cur.Topology.CurrentRevision, def))
	cur.ReferencedByRules = nonNil(refs[cur.Topology.ID])
	return toDeliveryTopology(*cur, &res), nil
}

// GetTopologyTmsView builds the read-only Central TMS node/route view for a
// TMS-mode topology's current revision (RFC 032 03 §6.3, P2 Decision 9).
func (s *Service) GetTopologyTmsView(ctx context.Context, name string) (topology.TmsView, error) {
	cur, err := s.loadCurrentTopology(ctx, "name = ?", name)
	if err != nil {
		return topology.TmsView{}, err
	}
	def := cur.Revision.Definition
	if def.TransportMode != db.TransportModeTMS {
		return topology.TmsView{}, ErrTopologyNotTMS
	}
	env, err := s.TopologyEnv(ctx, true)
	if err != nil {
		return topology.TmsView{}, err
	}
	return topology.BuildTmsView(def, env)
}

func (s *Service) ListTopologyRevisions(ctx context.Context, name string) ([]db.DeliveryTopologyRevision, error) {
	cur, err := s.loadCurrentTopology(ctx, "name = ?", name)
	if err != nil {
		return nil, err
	}
	var revs []db.DeliveryTopologyRevision
	if err := s.DB.WithContext(ctx).Select("revision", "created_by", "created_at").
		Where("topology_id = ?", cur.Topology.ID).Order("revision DESC").Find(&revs).Error; err != nil {
		return nil, err
	}
	return revs, nil
}

// GetTopologyRevisionDocument returns the document of a revision (0 = current).
func (s *Service) GetTopologyRevisionDocument(ctx context.Context, name string, revision int) (topology.Document, int, error) {
	cur, err := s.loadCurrentTopology(ctx, "name = ?", name)
	if err != nil {
		return topology.Document{}, 0, err
	}
	rev := cur.Revision
	if revision != 0 && revision != cur.Topology.CurrentRevision {
		rev = db.DeliveryTopologyRevision{}
		if err := s.DB.WithContext(ctx).Where("topology_id = ? AND revision = ?", cur.Topology.ID, revision).First(&rev).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return topology.Document{}, 0, fmt.Errorf("%w: topology %q, revision %d", ErrTopologyRevisionNotFound, cur.Topology.Name, revision)
			}
			return topology.Document{}, 0, err
		}
	}
	return topology.NewDocument(rev.Definition), rev.Revision, nil
}

// DeleteTopology records the deleting actor and soft-deletes the topology
// addressed by its immutable name in one transaction. Deletion is rejected with
// ErrTopologyInUse when any non-deleted DeliveryRule references the topology
// (RFC 032 05 §4, P2 Decision 9).
func (s *Service) DeleteTopology(ctx context.Context, name, user string) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var topo db.DeliveryTopology
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("name = ?", name).First(&topo).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTopologyNotFound
			}
			return err
		}
		var refs []db.DeliveryRule
		if err := tx.Select("id", "name").Where("topology_id = ?", topo.ID).Order("name").Find(&refs).Error; err != nil {
			return err
		}
		if len(refs) > 0 {
			names := make([]string, 0, len(refs))
			for _, r := range refs {
				names = append(names, r.Name)
			}
			return fmt.Errorf("%w: %s", ErrTopologyInUse, strings.Join(names, ", "))
		}
		res := tx.Model(&db.DeliveryTopology{}).Where("id = ?", topo.ID).Update("updated_by", user)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrTopologyNotFound
		}
		res = tx.Delete(&db.DeliveryTopology{}, topo.ID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrTopologyNotFound
		}
		return nil
	})
}

// ── plan / apply ────────────────────────────────────────────────────────────

// CreateTopology previews (dryRun) or creates one topology from a pure
// topology.Definition. With violations and !dryRun it returns ErrTopologyInvalid
// together with the structured TopologyWriteResult.
func (s *Service) CreateTopology(ctx context.Context, def topology.Definition, user string, dryRun bool) (TopologyWriteResult, error) {
	env, err := s.TopologyEnv(ctx, def.TransportMode == db.TransportModeTMS)
	if err != nil {
		return TopologyWriteResult{}, err
	}
	p := s.previewTopology(env, def, nil)
	predicted := CurrentTopology{
		Topology:          db.DeliveryTopology{Name: p.Name, CurrentRevision: p.Revision},
		Revision:          db.DeliveryTopologyRevision{Revision: p.Revision, Definition: p.def, DefinitionHash: p.hash},
		ReferencedByRules: []string{},
	}
	if dryRun {
		if len(p.Violations) == 0 {
			if err := s.checkNameFree(ctx, p.Name, 0); err != nil {
				return buildTopologyWriteResult(true, p, nil), err
			}
		}
		return buildTopologyWriteResult(true, p, &predicted), nil
	}
	if len(p.Violations) > 0 {
		return buildTopologyWriteResult(false, p, &predicted), ErrTopologyInvalid
	}

	// Real create relies directly on PostgreSQL ux_delivery_topologies_name.
	var saved CurrentTopology
	err = s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := db.DeliveryTopology{Name: p.Name, CurrentRevision: p.Revision, CreatedBy: user, UpdatedBy: user}
		if err := tx.Create(&row).Error; err != nil {
			if db.IsUniqueViolation(err) {
				return ErrTopologyNameExists
			}
			return err
		}
		rev := db.DeliveryTopologyRevision{TopologyID: row.ID, Revision: p.Revision, Definition: p.def,
			DefinitionHash: p.hash, CreatedBy: user}
		if err := tx.Create(&rev).Error; err != nil {
			return err
		}
		p.TopologyID = row.ID
		if p.Resolved != nil {
			p.Resolved.Origin.TopologyID = row.ID
		}
		saved = CurrentTopology{
			Topology:          row,
			Revision:          rev,
			ReferencedByRules: []string{},
		}
		return nil
	})
	if err != nil {
		return buildTopologyWriteResult(false, p, nil), err
	}
	return buildTopologyWriteResult(false, p, &saved), nil
}

// UpdateTopology previews (dryRun) or writes a new revision addressed by
// immutable :name. Supports ?allowMissing=true for declarative upsert (P7 Decision 2).
func (s *Service) UpdateTopology(
	ctx context.Context,
	pathName string,
	opts resource.WriteOptions,
	def topology.Definition,
	user string,
) (TopologyWriteResult, error) {
	cur, err := s.loadCurrentTopology(ctx, "name = ?", pathName)
	if errors.Is(err, ErrTopologyNotFound) {
		if !opts.AllowMissing {
			return TopologyWriteResult{}, ErrTopologyNotFound
		}
		if opts.HasBaseRev {
			return TopologyWriteResult{}, ErrTopologyBaseRevisionInvalid
		}
		if def.Name != pathName {
			res := TopologyWriteResult{
				WriteResult: resource.WriteResult[DeliveryTopology]{
					DryRun:   opts.DryRun,
					Changed:  true,
					Warnings: []topology.Issue{},
					Violations: []topology.Issue{{
						Code:    errTopologyNameImmutable,
						Path:    "name",
						Message: fmt.Sprintf("document name %q must match path name %q", def.Name, pathName),
					}},
				},
				Rejections: []topology.Issue{},
				Changes:    []topology.TopologyChange{},
			}
			if opts.DryRun {
				return res, nil
			}
			return res, ErrTopologyInvalid
		}
		return s.CreateTopology(ctx, def, user, opts.DryRun)
	}
	if err != nil {
		return TopologyWriteResult{}, err
	}

	if opts.HasBaseRev && opts.BaseRevision != cur.Topology.CurrentRevision {
		return TopologyWriteResult{
			WriteResult: resource.WriteResult[DeliveryTopology]{
				DryRun:     opts.DryRun,
				Violations: []topology.Issue{},
				Warnings:   []topology.Issue{},
			},
			Rejections: []topology.Issue{},
			Changes:    []topology.TopologyChange{},
		}, ErrTopologyRevisionConflict
	}

	needTms := def.TransportMode == db.TransportModeTMS || cur.Revision.Definition.TransportMode == db.TransportModeTMS
	env, err := s.TopologyEnv(ctx, needTms)
	if err != nil {
		return TopologyWriteResult{}, err
	}
	p := s.previewTopology(env, def, cur)
	refsMap, err := s.rulesByTopology(ctx, []uint{cur.Topology.ID})
	if err != nil {
		return buildTopologyWriteResult(opts.DryRun, p, nil), err
	}
	refNames := nonNil(refsMap[cur.Topology.ID])
	p.ReferencedRuleCount = len(refNames)
	predictedTopo := cur.Topology
	predictedTopo.CurrentRevision = p.Revision
	predicted := CurrentTopology{
		Topology:          predictedTopo,
		Revision:          db.DeliveryTopologyRevision{TopologyID: cur.Topology.ID, Revision: p.Revision, Definition: p.def, DefinitionHash: p.hash},
		ReferencedByRules: refNames,
	}
	if def.Name != cur.Topology.Name {
		p.Violations = append(p.Violations, topology.Issue{
			Code:    errTopologyNameImmutable,
			Path:    "name",
			Message: fmt.Sprintf("topology name %q is immutable and cannot be changed to %q", cur.Topology.Name, def.Name),
		})
	}
	if opts.DryRun {
		return buildTopologyWriteResult(true, p, &predicted), nil
	}
	if len(p.Violations) > 0 {
		return buildTopologyWriteResult(false, p, &predicted), ErrTopologyInvalid
	}
	if !p.Changed {
		cur.ReferencedByRules = refNames
		return buildTopologyWriteResult(false, p, cur), nil
	}

	expectedRev := cur.Topology.CurrentRevision
	if opts.HasBaseRev {
		expectedRev = opts.BaseRevision
	}
	var saved CurrentTopology
	if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var txErr error
		saved, txErr = writeRevisionWithTx(tx, cur.Topology.ID, expectedRev, p, user)
		if txErr != nil {
			return txErr
		}
		saved.ReferencedByRules = refNames
		return nil
	}); err != nil {
		return buildTopologyWriteResult(false, p, &predicted), err
	}
	return buildTopologyWriteResult(false, p, &saved), nil
}

// writeRevisionWithTx stores the revision already computed by previewTopology.
// compare-and-swap on current_revision makes a concurrent update that
// committed first leave no matching row. Name is immutable (P7 Decision 1).
func writeRevisionWithTx(tx *gorm.DB, id uint, baseRevision int, p TopologyPreview, user string) (CurrentTopology, error) {
	res := tx.Model(&db.DeliveryTopology{}).
		Where("id = ? AND current_revision = ?", id, baseRevision).
		Updates(map[string]any{"current_revision": p.Revision, "updated_by": user})
	if res.Error != nil {
		return CurrentTopology{}, res.Error
	}
	if res.RowsAffected == 0 {
		return CurrentTopology{}, ErrTopologyRevisionConflict
	}
	rev := db.DeliveryTopologyRevision{TopologyID: id, Revision: p.Revision, Definition: p.def,
		DefinitionHash: p.hash, CreatedBy: user}
	if err := tx.Create(&rev).Error; err != nil {
		return CurrentTopology{}, err
	}
	var updatedRow db.DeliveryTopology
	if err := tx.First(&updatedRow, id).Error; err != nil {
		return CurrentTopology{}, err
	}
	return CurrentTopology{Topology: updatedRow, Revision: rev}, nil
}

// previewTopology validates and plans one definition; cur is the topology being
// updated (nil for create). Pure read-only: never receives dryRun.
func (s *Service) previewTopology(env topology.Env, def topology.Definition, cur *CurrentTopology) TopologyPreview {
	p := TopologyPreview{
		Name:    def.Name,
		Changes: []topology.TopologyChange{},
	}

	names := make(map[string]bool, len(env.Tenants))
	for _, t := range env.Tenants {
		names[t.Name] = true
	}
	p.def, p.hash = def, topology.Hash(def)
	p.Revision = 1

	var base *topology.ResolvedTopology
	if cur != nil {
		p.TopologyID = cur.Topology.ID
		p.Changed = p.hash != cur.Revision.DefinitionHash
		p.Revision = cur.Topology.CurrentRevision
		if p.Changed {
			p.Revision++
		}
		base = topology.Resolve(cur.Revision.Definition, env, originOf(cur.Topology.ID, cur.Topology.CurrentRevision, cur.Revision.Definition)).Resolved
	} else {
		p.Changed = true
	}

	p.Resolution = topology.Resolve(def, env, originOf(p.TopologyID, p.Revision, def))
	p.Violations = append(p.Violations, topology.UnknownTenants(def, func(n string) bool { return names[n] })...)
	p.Changes = nonNil(topology.Diff(base, p.Resolved))
	return p
}

// checkNameFree returns ErrTopologyNameExists (409 Conflict) when another active
// topology already uses name (AIP-133 / K8s: existence conflicts never enter
// 400-class Violations). The partial unique index remains the final concurrent guard.
func (s *Service) checkNameFree(ctx context.Context, name string, exceptID uint) error {
	if name == "" {
		return nil
	}
	var n int64
	if err := s.DB.WithContext(ctx).Model(&db.DeliveryTopology{}).
		Where("name = ? AND id <> ?", name, exceptID).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: %q", ErrTopologyNameExists, name)
	}
	return nil
}

// originOf identifies def as revision rev of topology id. The name is the
// definition's, i.e. that revision's, not the topology's current name.
func originOf(id uint, rev int, def topology.Definition) topology.Origin {
	return topology.Origin{TopologyID: id, TopologyName: def.Name, Revision: rev, GeneratedAt: time.Now().UTC()}
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
