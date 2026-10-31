package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	gossh "golang.org/x/crypto/ssh"
)

type hostKeyInfo struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

// handleHostKeys lists the TOFU host keys pinned by this process. Admin-only:
// the IDs reveal instance OCIDs / internal addresses.
func (s *Server) handleHostKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	knownHostKeysMu.Lock()
	list := make([]hostKeyInfo, 0, len(knownHostKeys))
	for id, key := range knownHostKeys {
		list = append(list, hostKeyInfo{ID: id, Fingerprint: gossh.FingerprintSHA256(key)})
	}
	knownHostKeysMu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	jsonOK(w, map[string]interface{}{"data": list, "total": len(list)})
}

// handleHostKeysReset forgets pinned TOFU keys. Body may contain:
//   - id: exact key id (instanceOCID|host)
//   - instance_id: removes every key for that instance
//
// An empty body clears all pinned keys. Use after intentionally recreating an
// instance at the same address, when the old host key is no longer valid.
func (s *Server) handleHostKeysReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID         string `json:"id"`
		InstanceID string `json:"instance_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		s.apiErr(w, r, "invalid body: ", err)
		return
	}

	knownHostKeysMu.Lock()
	cleared := 0
	switch {
	case req.ID != "":
		if _, ok := knownHostKeys[req.ID]; ok {
			delete(knownHostKeys, req.ID)
			cleared = 1
		}
	case req.InstanceID != "":
		// Instance lists use "tenantID:ocid"; host keys are keyed by the bare
		// OCID, so accept both forms.
		prefix := bareOCID(req.InstanceID) + "|"
		for id := range knownHostKeys {
			if strings.HasPrefix(id, prefix) {
				delete(knownHostKeys, id)
				cleared++
			}
		}
	default:
		cleared = len(knownHostKeys)
		knownHostKeys = make(map[string]gossh.PublicKey)
	}
	knownHostKeysMu.Unlock()

	s.audit(0, "ssh:hostkeys:reset", strings.TrimSpace(req.ID+" "+req.InstanceID), r)
	jsonOK(w, map[string]interface{}{"status": "ok", "cleared": cleared})
}
