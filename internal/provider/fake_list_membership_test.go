// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the Lists v3 membership endpoints
// (/crm/v3/lists/{listId}/memberships[...]) for hubspot_list_membership,
// modeled on HubSpot's published v3 Lists spec. It emulates:
//   - MANUAL / SNAPSHOT only: membership writes to a DYNAMIC list are a 400,
//   - records must exist (seedRecords) for the list's object type; unknown IDs
//     come back in recordIdsMissing and are neither added nor removed,
//   - the response field spelled "recordsIdsAdded" (sic) as in the real API,
//   - membership reads ordered by record ID, limit default 100 / max 250, with
//     an `after` cursor,
//   - 404 for a missing (purged) list. A deleted list's memberships stay
//     readable, so a deleted list must be detected via the list's deletedAt.

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// fakeMembershipRequest records a membership write for wire assertions.
type fakeMembershipRequest struct {
	Op     string // "add-and-remove", "add", "remove", "delete-all"
	ListID string
	Add    []string
	Remove []string
}

// fakeListMemberships is the membership state, created lazily (caller holds
// f.mu).
type fakeListMemberships struct {
	members  map[string]map[string]bool // listID -> recordID set
	records  map[string]map[string]bool // objectTypeID -> existing record IDs
	requests []fakeMembershipRequest
}

func (f *fakeHubSpot) memberships() *fakeListMemberships {
	if f.listMembers == nil {
		f.listMembers = &fakeListMemberships{
			members: map[string]map[string]bool{},
			records: map[string]map[string]bool{},
		}
	}
	return f.listMembers
}

// seedRecords makes CRM records of an object type exist, so they can be
// added to lists of that type.
func (f *fakeHubSpot) seedRecords(objectTypeID string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.memberships()
	if m.records[objectTypeID] == nil {
		m.records[objectTypeID] = map[string]bool{}
	}
	for _, id := range ids {
		m.records[objectTypeID][id] = true
	}
}

// listMembersOf returns a list's members, sorted numerically.
func (f *fakeHubSpot) listMembersOf(listID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sortedRecordIDs(f.memberships().members[listID])
}

// addListMembersOOB adds members out of band (a UI edit), bypassing checks.
func (f *fakeHubSpot) addListMembersOOB(listID string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.memberships()
	if m.members[listID] == nil {
		m.members[listID] = map[string]bool{}
	}
	for _, id := range ids {
		m.members[listID][id] = true
	}
}

// seedList creates a list directly (e.g. a list managed outside this config)
// and returns its ID.
func (f *fakeHubSpot) seedList(name, objectTypeID, processingType string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCounter++
	l := &fakeList{
		ListID:         strconv.Itoa(f.listCounter),
		Name:           name,
		ObjectTypeID:   objectTypeID,
		ProcessingType: processingType,
	}
	f.lists[l.ListID] = l
	return l.ListID
}

// membershipRequests returns every membership write received so far.
func (f *fakeHubSpot) membershipRequests() []fakeMembershipRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeMembershipRequest(nil), f.memberships().requests...)
}

func sortedRecordIDs(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := strconv.ParseInt(out[i], 10, 64)
		b, _ := strconv.ParseInt(out[j], 10, 64)
		return a < b
	})
	return out
}

// listMembershipsRoute serves crm/v3/lists/{listId}/memberships[/{op}]. The
// caller holds f.mu.
func (f *fakeHubSpot) listMembershipsRoute(w http.ResponseWriter, r *http.Request, listID string, rest []string) {
	l := f.lists[listID]
	if l == nil || (l.Archived && r.Method != http.MethodGet) {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "list "+listID+" not found")
		return
	}
	m := f.memberships()

	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		f.getListMemberships(w, r, listID)
		return
	case len(rest) == 0 && r.Method == http.MethodDelete:
		if !manualOrSnapshot(w, l) {
			return
		}
		m.requests = append(m.requests, fakeMembershipRequest{Op: "delete-all", ListID: listID})
		delete(m.members, listID)
		w.WriteHeader(http.StatusNoContent)
		return
	case len(rest) == 1 && r.Method == http.MethodPut && (rest[0] == "add" || rest[0] == "remove" || rest[0] == "add-and-remove"):
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "unhandled membership route "+r.Method+" "+r.URL.Path)
		return
	}

	if !manualOrSnapshot(w, l) {
		return
	}
	var add, remove []string
	switch rest[0] {
	case "add", "remove":
		var ids []string
		if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "body must be a JSON array of record IDs: "+err.Error())
			return
		}
		if rest[0] == "add" {
			add = ids
		} else {
			remove = ids
		}
	case "add-and-remove":
		var in struct {
			RecordIDsToAdd    *[]string `json:"recordIdsToAdd"`
			RecordIDsToRemove *[]string `json:"recordIdsToRemove"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid JSON: "+err.Error())
			return
		}
		if in.RecordIDsToAdd == nil || in.RecordIDsToRemove == nil {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "recordIdsToAdd and recordIdsToRemove are required")
			return
		}
		add, remove = *in.RecordIDsToAdd, *in.RecordIDsToRemove
	}
	m.requests = append(m.requests, fakeMembershipRequest{Op: rest[0], ListID: listID, Add: add, Remove: remove})

	if m.members[listID] == nil {
		m.members[listID] = map[string]bool{}
	}
	exists := m.records[l.ObjectTypeID]
	added, removed, missing := []string{}, []string{}, []string{}
	for _, id := range add {
		if !exists[id] {
			missing = append(missing, id)
			continue
		}
		if !m.members[listID][id] {
			m.members[listID][id] = true
			added = append(added, id)
		}
	}
	for _, id := range remove {
		if !exists[id] {
			missing = append(missing, id)
			continue
		}
		if m.members[listID][id] {
			delete(m.members[listID], id)
			removed = append(removed, id)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"recordsIdsAdded":  added, // sic: the real API's spelling
		"recordIdsRemoved": removed,
		"recordIdsMissing": missing,
	})
}

// manualOrSnapshot rejects membership writes to a DYNAMIC list like HubSpot.
func manualOrSnapshot(w http.ResponseWriter, l *fakeList) bool {
	if l.ProcessingType == "MANUAL" || l.ProcessingType == "SNAPSHOT" {
		return true
	}
	writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
		"List "+l.ListID+" has processingType "+l.ProcessingType+"; memberships can only be changed on MANUAL or SNAPSHOT lists.")
	return false
}

func (f *fakeHubSpot) getListMemberships(w http.ResponseWriter, r *http.Request, listID string) {
	q := r.URL.Query()
	limit := 100
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 250 {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "limit must be between 1 and 250")
			return
		}
		limit = n
	}
	ids := sortedRecordIDs(f.memberships().members[listID])
	start := 0
	if after := q.Get("after"); after != "" {
		n, err := strconv.Atoi(after)
		if err != nil || n < 0 {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid after cursor")
			return
		}
		start = min(n, len(ids))
	}
	end := min(start+limit, len(ids))
	results := make([]map[string]any, 0, end-start)
	for _, id := range ids[start:end] {
		results = append(results, map[string]any{"recordId": id, "membershipTimestamp": "2026-12-01T00:00:00Z"})
	}
	resp := map[string]any{"results": results, "total": len(ids)}
	if end < len(ids) {
		resp["paging"] = map[string]any{"next": map[string]any{"after": strconv.Itoa(end)}}
	}
	writeJSON(w, http.StatusOK, resp)
}

// isMembershipPath reports whether a lists sub-path is a membership route.
func isMembershipPath(rest []string) bool {
	return len(rest) >= 2 && strings.EqualFold(rest[1], "memberships")
}
