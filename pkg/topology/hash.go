package topology

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
)

// Hash returns the SHA-256 of the normalised definition. Two definitions that
// differ only in ordering (tenant lists, stage order) or in spelling out default
// entry/exit values have the same hash, so re-submitting them writes no new
// revision (05 §4). The source stage's entry / exit are dropped, so an equal
// hash does not prove the definition passes Validate.
func Hash(def Definition) string {
	b, _ := json.Marshal(normalize(def)) // map keys are sorted by encoding/json
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func normalize(def Definition) Definition {
	out := Definition{Name: def.Name, Description: def.Description, TransportMode: def.TransportMode}
	if len(def.Labels) > 0 {
		out.Labels = def.Labels
	}
	out.Stages = make([]Stage, len(def.Stages))
	for i, s := range def.Stages {
		n := Stage{Name: s.Name, Upstream: s.Upstream, AutoPromote: s.AutoPromote}
		n.Members.Tenants = sortedNames(s.Members.Tenants)
		n.Members.Exclude = sortedNames(s.Members.Exclude)
		if len(s.Members.Selector) > 0 {
			n.Members.Selector = s.Members.Selector
		}
		if s.Upstream != "" {
			n.Entry, n.Exit = effectiveGates(s)
		}
		out.Stages[i] = n
	}
	sort.Slice(out.Stages, func(i, j int) bool { return out.Stages[i].Name < out.Stages[j].Name })
	return out
}

// effectiveGates fills defaults: requireApproval=false, threshold=ALL.
func effectiveGates(s Stage) (*db.StageEntry, *db.StageExit) {
	entry := db.StageEntry{}
	if s.Entry != nil {
		entry = *s.Entry
	}
	exit := db.StageExit{Threshold: db.ThresholdAll}
	if s.Exit != nil {
		exit = *s.Exit
		if exit.Threshold == "" {
			exit.Threshold = db.ThresholdAll
		}
	}
	return &entry, &exit
}

func sortedNames(names []string) []string {
	d := dedupe(names)
	if len(d) == 0 {
		return nil
	}
	out := append([]string(nil), d...)
	sort.Strings(out)
	return out
}
