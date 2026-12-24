package services

import (
	"encoding/base64"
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

// HolderReport says who holds the fleet's root key and what is wrong with that.
type HolderReport struct {
	// HolderKeys is false for a fleet that keeps its root sealed with the fleet
	// secret, where every serving node can sign.
	HolderKeys bool     `json:"holder_keys"`
	Holders    []string `json:"holders"`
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
	WarnOneHolder = "Only one node holds the fleet's root key. If it is lost for good and its CA directory and holder key are not backed up, the fleet can never sign again and every node has to be enrolled under a new root. Add a second holder."
	WarnNoHolder  = "No node holds the fleet's root key, so nothing in the fleet can be signed. If a holder's CA directory and holder key are backed up, restore them on a node. See docs/fleet.md."
)

// HolderReport lists the holders and the nodes that could become one.
func (s *CAService) HolderReport() HolderReport {
	r := HolderReport{HolderKeys: s.holderFleet(), Holders: []string{}, Candidates: []HolderCandidate{}, Warnings: []string{}}
	if !r.HolderKeys {
		return r
	}
	r.Holders = s.Holders()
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
	switch len(r.Holders) {
	case 0:
		r.Warnings = append(r.Warnings, WarnNoHolder)
	case 1:
		r.Warnings = append(r.Warnings, WarnOneHolder)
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
