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
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/topology"
)

var (
	ErrTopologyNotFound         = errors.New("topology not found")
	ErrTopologyRevisionNotFound = errors.New("topology revision not found")
	ErrTopologyInvalid          = errors.New("topology definition is invalid")
	ErrTopologyNameExists       = errors.New("topology name already exists")
	ErrTopologyRevisionConflict = errors.New("topology has been modified by someone else")
	ErrTopologyInUse            = errors.New("topology is referenced by delivery rules")
	ErrTopologyNotTMS           = errors.New("TMS view is only available for TMS-mode topologies")
)

// TmsReasonReadFailed: Central TMS is loaded but reading nodes / routes failed.
const TmsReasonReadFailed = "TMS_READ_FAILED"

// errTopologyNameTaken is reported as a violation so that dry-run shows it.
const errTopologyNameTaken topology.IssueCode = "TOPOLOGY_NAME_EXISTS"

// TopologyInput is one decoded document submitted for create / update.
type TopologyInput struct {
	Doc            topology.Document
	DecodeErrors   []topology.Issue
	DecodeWarnings []topology.Issue
}

// TopologyPreview is the plan / apply result for one document. Its
// Violations also carry the decode errors, unknown tenant names and a
// taken topology name: everything that blocks apply.
type TopologyPreview struct {
	TopologyID uint   `json:"topologyId,omitempty"`
	Name       string `json:"name"`
	// Target revision computed by previewTopology: predicted in dry-run, stored
	// after a successful apply. Zero means the target could not be computed.
	Revision            int              `json:"revision,omitempty"`
	Changed             bool             `json:"changed"`             // definition differs from the current revision
	ReferencedRuleCount int              `json:"referencedRuleCount"` // non-deleted rules referencing this topology (05 §3)
	Warnings            []topology.Issue `json:"warnings"` // decode warnings; resolution warnings are in resolvedTopology.report
	topology.Resolution
	Changes []topology.TopologyChange `json:"changes"`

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

// loadTopology reads the topology row and then its current revision. No
// transaction is needed: revisions are insert-only, so the revision the row
// pointed to when it was read still exists unchanged.
func (s *Service) loadTopology(ctx context.Context, id uint) (*CurrentTopology, error) {
	tx := s.DB.WithContext(ctx)
	var cur CurrentTopology
	if err := tx.First(&cur.Topology, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrTopologyNotFound
		}
		return nil, err
	}
	if err := tx.Where("topology_id = ? AND revision = ?", id, cur.Topology.CurrentRevision).
		First(&cur.Revision).Error; err != nil {
		return nil, fmt.Errorf("load current revision of topology %d: %w", id, err)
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

// ListTopologies returns every active topology (ordered by name) paired with
// its current revision and referencing rule names.
func (s *Service) ListTopologies(ctx context.Context) ([]CurrentTopology, error) {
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
	for i := range cur {
		cur[i].ReferencedByRules = nonNil(refs[cur[i].Topology.ID])
	}
	return cur, nil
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

// GetTopology returns the topology's current state and a live resolution for
// its current revision.
func (s *Service) GetTopology(ctx context.Context, id uint) (CurrentTopology, topology.Resolution, error) {
	cur, err := s.loadTopology(ctx, id)
	if err != nil {
		return CurrentTopology{}, topology.Resolution{}, err
	}
	refs, err := s.rulesByTopology(ctx, []uint{id})
	if err != nil {
		return CurrentTopology{}, topology.Resolution{}, err
	}
	def := cur.Revision.Definition
	env, err := s.TopologyEnv(ctx, def.TransportMode == db.TransportModeTMS)
	if err != nil {
		return CurrentTopology{}, topology.Resolution{}, err
	}
	res := topology.Resolve(def, env, originOf(cur.Topology.ID, cur.Topology.CurrentRevision, def))
	cur.ReferencedByRules = nonNil(refs[id])
	return *cur, res, nil
}

// GetTopologyTmsView builds the read-only Central TMS node/route view for a
// TMS-mode topology's current revision (RFC 032 03 §6.3, P2 Decision 9).
func (s *Service) GetTopologyTmsView(ctx context.Context, id uint) (topology.TmsView, error) {
	cur, err := s.loadTopology(ctx, id)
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

func (s *Service) ListTopologyRevisions(ctx context.Context, id uint) ([]db.DeliveryTopologyRevision, error) {
	if _, err := s.loadTopology(ctx, id); err != nil {
		return nil, err
	}
	var revs []db.DeliveryTopologyRevision
	if err := s.DB.WithContext(ctx).Select("revision", "created_by", "created_at").
		Where("topology_id = ?", id).Order("revision DESC").Find(&revs).Error; err != nil {
		return nil, err
	}
	return revs, nil
}

// GetTopologyRevisionDocument returns the document of a revision (0 = current).
func (s *Service) GetTopologyRevisionDocument(ctx context.Context, id uint, revision int) (topology.Document, int, error) {
	cur, err := s.loadTopology(ctx, id)
	if err != nil {
		return topology.Document{}, 0, err
	}
	rev := cur.Revision
	if revision != 0 && revision != cur.Topology.CurrentRevision {
		rev = db.DeliveryTopologyRevision{}
		if err := s.DB.WithContext(ctx).Where("topology_id = ? AND revision = ?", id, revision).First(&rev).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return topology.Document{}, 0, fmt.Errorf("%w: topology %d, revision %d", ErrTopologyRevisionNotFound, id, revision)
			}
			return topology.Document{}, 0, err
		}
	}
	return topology.NewDocument(rev.Definition), rev.Revision, nil
}

// DeleteTopology records the deleting actor and soft-deletes the topology in
// one transaction. Deletion is rejected with ErrTopologyInUse when any
// non-deleted DeliveryRule references the topology (RFC 032 05 §4, P2 Decision 9).
// The conditional audit update also keeps a repeated delete from overwriting
// the original deleting actor.
func (s *Service) DeleteTopology(ctx context.Context, id uint, user string) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var topo db.DeliveryTopology
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&topo, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrTopologyNotFound
			}
			return err
		}
		var refs []db.DeliveryRule
		if err := tx.Select("id", "name").Where("topology_id = ?", id).Order("name").Find(&refs).Error; err != nil {
			return err
		}
		if len(refs) > 0 {
			names := make([]string, 0, len(refs))
			for _, r := range refs {
				names = append(names, r.Name)
			}
			return fmt.Errorf("%w: %s", ErrTopologyInUse, strings.Join(names, ", "))
		}
		res := tx.Model(&db.DeliveryTopology{}).Where("id = ?", id).Update("updated_by", user)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrTopologyNotFound
		}
		res = tx.Delete(&db.DeliveryTopology{}, id)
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

// CreateTopology plans (dryRun) or creates one topology. With violations and
// !dryRun it returns ErrTopologyInvalid together with the preview.
func (s *Service) CreateTopology(ctx context.Context, in TopologyInput, user string, dryRun bool) (TopologyPreview, error) {
	env, err := s.TopologyEnv(ctx, in.Doc.TransportMode == db.TransportModeTMS)
	if err != nil {
		return TopologyPreview{}, err
	}
	p := s.previewTopology(env, in, nil)
	if err := s.checkNameFree(ctx, &p, 0); err != nil {
		return p, err
	}
	if dryRun {
		return p, nil
	}
	if len(p.Violations) > 0 {
		return p, ErrTopologyInvalid
	}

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
		return nil
	})
	return p, err
}

// UpdateTopology plans (dryRun) or writes a new revision. baseRevision must
// equal the current revision (optimistic concurrency, 05 §4). A definition
// with the same normalised hash as the current revision is still validated
// but writes no new revision.
func (s *Service) UpdateTopology(ctx context.Context, id uint, baseRevision int, in TopologyInput, user string, dryRun bool) (TopologyPreview, error) {
	cur, err := s.loadTopology(ctx, id)
	if err != nil {
		return TopologyPreview{}, err
	}
	needTms := in.Doc.TransportMode == db.TransportModeTMS || cur.Revision.Definition.TransportMode == db.TransportModeTMS
	env, err := s.TopologyEnv(ctx, needTms)
	if err != nil {
		return TopologyPreview{}, err
	}
	p := s.previewTopology(env, in, cur)
	var refCount int64
	if err := s.DB.WithContext(ctx).Model(&db.DeliveryRule{}).Where("topology_id = ?", id).Count(&refCount).Error; err != nil {
		return p, err
	}
	p.ReferencedRuleCount = int(refCount)
	if err := s.checkNameFree(ctx, &p, id); err != nil {
		return p, err
	}
	if baseRevision != cur.Topology.CurrentRevision {
		return p, ErrTopologyRevisionConflict
	}
	if dryRun {
		return p, nil
	}
	if len(p.Violations) > 0 {
		return p, ErrTopologyInvalid
	}
	if !p.Changed {
		return p, nil
	}

	if err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return writeRevisionWithTx(tx, id, baseRevision, p, user)
	}); err != nil {
		return p, err
	}
	return p, nil
}

// writeRevisionWithTx stores the revision already computed by previewTopology.
// compare-and-swap on current_revision makes a concurrent update that
// committed first leave no matching row.
func writeRevisionWithTx(tx *gorm.DB, id uint, baseRevision int, p TopologyPreview, user string) error {
	res := tx.Model(&db.DeliveryTopology{}).
		Where("id = ? AND current_revision = ?", id, baseRevision).
		Updates(map[string]any{"name": p.Name, "current_revision": p.Revision, "updated_by": user})
	if res.Error != nil {
		if db.IsUniqueViolation(res.Error) {
			return ErrTopologyNameExists
		}
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrTopologyRevisionConflict
	}
	return tx.Create(&db.DeliveryTopologyRevision{TopologyID: id, Revision: p.Revision, Definition: p.def,
		DefinitionHash: p.hash, CreatedBy: user}).Error
}

// previewTopology converts, validates and plans one document; cur is the
// topology being updated (nil for create).
func (s *Service) previewTopology(env topology.Env, in TopologyInput, cur *CurrentTopology) TopologyPreview {
	p := TopologyPreview{
		Name:     in.Doc.Name,
		Warnings: nonNil(in.DecodeWarnings),
		Changes:  []topology.TopologyChange{},
	}
	if len(in.DecodeErrors) > 0 {
		p.Resolution = topology.Resolution{Violations: in.DecodeErrors, Rejections: []topology.Issue{}}
		return p
	}

	names := make(map[string]bool, len(env.Tenants))
	for _, t := range env.Tenants {
		names[t.Name] = true
	}
	def := in.Doc.TopologyDefinition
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

// checkNameFree reports a name already used by another active topology as a
// violation, so that dry-run shows it. The unique index still guards
// the write against concurrent creates and renames.
func (s *Service) checkNameFree(ctx context.Context, p *TopologyPreview, exceptID uint) error {
	var n int64
	if err := s.DB.WithContext(ctx).Model(&db.DeliveryTopology{}).
		Where("name = ? AND id <> ?", p.Name, exceptID).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		p.Violations = append(p.Violations, topology.Issue{Code: errTopologyNameTaken, Path: "name",
			Message: fmt.Sprintf("a topology named %q already exists", p.Name)})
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
