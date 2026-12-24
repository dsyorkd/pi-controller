package services

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/models"
)

// HolderCandidate is a node that published a holder key but does not hold the
// root. An admin compares Fingerprint with what that node shows before adding it.
type HolderCandidate struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

// HolderHealth is what the fleet knows about whether a holder is there.
type HolderHealth struct {
	// Member says the node is a current member of the fleet.
	Member bool
	// SeenKnown says whether Seen means anything: without gossip, nothing says
	// how recently a node was seen.
	SeenKnown bool
	// Seen says the node has been heard from recently.
	Seen bool
}

// SetHolderHealth tells the CA how to find out whether a holder is a member and
// alive. Without it the report does not judge holders by that.
func (s *CAService) SetHolderHealth(f func(id string) HolderHealth) {
	s.mu.Lock()
	s.health = f
	s.mu.Unlock()
}

// HolderStatus is one holder as the fleet sees it.
type HolderStatus struct {
	ID string `json:"id"`
	// Intact says the sealed copy is there and well formed.
	Intact bool `json:"intact"`
	Member bool `json:"member"`
	// Seen is false for a holder that has not been heard from recently.
	Seen bool `json:"seen"`
	// Working says the holder counts: intact, a member, and seen.
	Working bool `json:"working"`
}

// HolderReport says who holds the fleet's root key and what is wrong with that.
type HolderReport struct {
	// HolderKeys is false for a fleet that keeps its root sealed with the fleet
	// secret, where every serving node can sign.
	HolderKeys bool     `json:"holder_keys"`
	Holders    []string `json:"holders"`
	// Status says how each holder is doing.
	Status []HolderStatus `json:"status"`
	// Recent is the last changes of the holders, newest first.
	Recent []CAAuditEntry `json:"recent"`
	// Candidates are nodes that could be added.
	Candidates []HolderCandidate `json:"candidates"`
	// Warnings are things an admin should fix, in plain words.
	Warnings []string `json:"warnings"`
	// ThisNode is set when this node's own id is known.
	ThisNode        string `json:"this_node,omitempty"`
	ThisIsHolder    bool   `json:"this_is_holder"`
	ThisFingerprint string `json:"this_fingerprint,omitempty"`
}

// Warnings the report gives.
const (
	WarnOneHolder  = "Only one node holds the fleet's root key. If it is lost for good and its CA directory and holder key are not backed up, the fleet can never sign again and every node has to be enrolled under a new root. Add a second holder."
	WarnOneWorking = "Only one holder of the fleet's root key is working (the others are not members of the fleet, have not been seen recently, or have no intact sealed copy). If it is lost, the fleet can never sign again. Fix or replace the others."
	WarnNoWorking  = "No holder of the fleet's root key is working right now, so nothing can be signed until one is back. See docs/fleet.md."
	WarnNoHolder   = "No node holds the fleet's root key, so nothing in the fleet can be signed. If a holder's CA directory and holder key are backed up, restore them on a node. See docs/fleet.md."
)

// HolderReport lists the holders and the nodes that could become one.
func (s *CAService) HolderReport() HolderReport {
	r := HolderReport{HolderKeys: s.holderFleet(), Holders: []string{}, Status: []HolderStatus{}, Recent: []CAAuditEntry{}, Candidates: []HolderCandidate{}, Warnings: []string{}}
	if !r.HolderKeys {
		return r
	}
	r.Holders = s.Holders()
	r.Recent = s.CAAudit(20)
	s.mu.Lock()
	health := s.health
	s.mu.Unlock()
	working := 0
	for _, id := range r.Holders {
		st := HolderStatus{ID: id, Intact: s.sealedIntact(id), Member: true, Seen: true}
		if health != nil {
			h := health(id)
			st.Member = h.Member
			st.Seen = !h.SeenKnown || h.Seen
		}
		st.Working = st.Intact && st.Member && st.Seen
		if st.Working {
			working++
		}
		r.Status = append(r.Status, st)
		switch {
		case !st.Intact:
			r.Warnings = append(r.Warnings, fmt.Sprintf("The sealed copy of the root for holder %s is missing or damaged.", id))
		case !st.Member:
			r.Warnings = append(r.Warnings, fmt.Sprintf("Holder %s is not a current member of the fleet.", id))
		case !st.Seen:
			r.Warnings = append(r.Warnings, fmt.Sprintf("Holder %s has not been seen recently.", id))
		}
	}
	have := map[string]bool{}
	for _, h := range r.Holders {
		have[h] = true
	}
	var rows []models.Setting
	if err := s.db.DB().Where("key LIKE ?", caHolderPrefix+"%").Find(&rows).Error; err == nil {
		for _, row := range rows {
			id := strings.TrimPrefix(row.Key, caHolderPrefix)
			pub, err := base64.StdEncoding.DecodeString(row.Value)
			if have[id] || err != nil {
				continue
			}
			r.Candidates = append(r.Candidates, HolderCandidate{ID: id, Fingerprint: ca.HolderFingerprint(pub)})
		}
	}
	sort.Slice(r.Candidates, func(i, j int) bool { return r.Candidates[i].ID < r.Candidates[j].ID })
	switch {
	case len(r.Holders) == 0:
		r.Warnings = append(r.Warnings, WarnNoHolder)
	case len(r.Holders) == 1:
		r.Warnings = append(r.Warnings, WarnOneHolder)
	case working == 0:
		r.Warnings = append(r.Warnings, WarnNoWorking)
	case working == 1:
		r.Warnings = append(r.Warnings, WarnOneWorking)
	}
	if h := s.holderMode(); h != nil {
		r.ThisNode, r.ThisIsHolder, r.ThisFingerprint = h.nodeID, s.IsHolder(), h.key.Fingerprint()
	}
	return r
}

// HolderReportFor is HolderReport for a command run beside a node that may be
// stopped: it names this node and reads its holder key without making one.
func (s *CAService) HolderReportFor(nodeID, keyDir string) HolderReport {
	r := s.HolderReport()
	r.ThisNode = nodeID
	r.ThisIsHolder = s.attested(nodeID)
	if fp, err := ca.HolderKeyFingerprintAt(filepath.Clean(keyDir)); err == nil {
		r.ThisFingerprint = fp
	}
	return r
}
