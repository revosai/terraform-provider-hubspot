// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the Associations v4 record endpoints for
// hubspot_association, modeled on HubSpot's 2026-03 spec and associations
// guide. Records come from the CRM records fake (fake_crm_records_test.go);
// label definitions from the association-label fake (f.labels). It emulates:
//   - PUT …/associations/default/{to}/{toId}: adds the pair's unlabeled
//     default type (labels are kept),
//   - PUT …/associations/{to}/{toId} [{associationCategory, associationTypeId}]:
//     REPLACES the pair's labels (the default type is always present), 400
//     for a type ID that is not defined for the from→to direction,
//   - GET …/associations/{to}: the from-record's edges to that type, each
//     with associationTypes [{category, typeId, label}] (label null for the
//     default), paged by limit/after; 404 when the from-record is missing,
//   - DELETE …/associations/{to}/{toId}: removes every type of the pair,
//   - POST /crm/v4/associations/{from}/{to}/batch/labels/archive: removes
//     the listed types; removing the default type removes the whole edge,
//   - 404 when either record does not exist (or is archived).
// Edges are stored in the direction they were written (the provider only
// reads from→to). assocPutAppends (a knob) makes the labeled PUT append
// instead of replace, in case the real API differs from the guide.
// labelReappears (a knob) mirrors a real-portal race (2026-12-07, run
// 47933135382): an archived label was gone on the read right after the
// archive but back on every read after that. With the knob set for a type
// ID, the second GET after archiving it restores it (once per arming).

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type fakeAssocTypeSpec struct {
	AssociationCategory string `json:"associationCategory"`
	AssociationTypeID   int64  `json:"associationTypeId"`
}

type fakeAssociations struct {
	edges       map[string]map[int64]bool // "from/fromId/to/toId" -> type IDs
	putAppends  bool
	putRequests int
	// defaultPuts counts unlabeled (default) PUTs.
	defaultPuts int
	// labelReappears: type ID -> remaining restorations; restoreAfter:
	// edge key -> type ID -> GETs to go before the label comes back.
	labelReappears map[int64]int
	restoreAfter   map[string]map[int64]int
}

// fakeDefaultTypeIDs are HubSpot's unlabeled default type IDs per direction.
var fakeDefaultTypeIDs = map[string]int64{
	"contacts/companies": 279, "companies/contacts": 280,
	"deals/companies": 341, "companies/deals": 342,
	"contacts/deals": 4, "deals/contacts": 3,
}

func defaultTypeID(from, to string) int64 {
	if id, ok := fakeDefaultTypeIDs[from+"/"+to]; ok {
		return id
	}
	return 9000 + int64(len(from)*31+len(to))
}

func (f *fakeHubSpot) assocStore() *fakeAssociations {
	if f.associations == nil {
		f.associations = &fakeAssociations{
			edges:          map[string]map[int64]bool{},
			labelReappears: map[int64]int{},
			restoreAfter:   map[string]map[int64]int{},
		}
	}
	return f.associations
}

func edgeKey(from, fromID, to, toID string) string {
	return from + "/" + fromID + "/" + to + "/" + toID
}

// assocTypes returns the type IDs of an edge, sorted (nil when absent).
func (f *fakeHubSpot) assocTypes(from, fromID, to, toID string) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	set := f.assocStore().edges[edgeKey(from, fromID, to, toID)]
	if set == nil {
		return nil
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// setAssocOOB replaces an edge's types out of band (a UI edit); nil deletes.
func (f *fakeHubSpot) setAssocOOB(from, fromID, to, toID string, typeIDs ...int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.assocStore()
	key := edgeKey(from, fromID, to, toID)
	if typeIDs == nil {
		delete(s.edges, key)
		return
	}
	set := map[int64]bool{}
	for _, id := range typeIDs {
		set[id] = true
	}
	s.edges[key] = set
}

// setAssocLabelReappears arms n restorations of an archived label.
func (f *fakeHubSpot) setAssocLabelReappears(typeID int64, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assocStore().labelReappears[typeID] = n
}

// assocDefaultPuts returns how many unlabeled PUTs were received.
func (f *fakeHubSpot) assocDefaultPuts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.assocStore().defaultPuts
}

func (f *fakeHubSpot) setAssocPutAppends(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assocStore().putAppends = on
}

// recordLive reports whether a record exists and is not archived.
func (f *fakeHubSpot) recordLive(objectType, id string) bool {
	r := f.recordStore().records[objectType][id]
	return r != nil && !r.Archived
}

// labelFor finds a defined label of the from→to direction.
func (f *fakeHubSpot) labelFor(from, to string, typeID int64) *fakeAssocLabel {
	for _, l := range f.labels[from+"/"+to] {
		if l.TypeID == typeID {
			return l
		}
	}
	return nil
}

func (f *fakeHubSpot) typesWire(from, to string, set map[int64]bool) []map[string]any {
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if id == defaultTypeID(from, to) {
			out = append(out, map[string]any{"category": "HUBSPOT_DEFINED", "typeId": id, "label": nil})
			continue
		}
		l := f.labelFor(from, to, id)
		if l == nil {
			continue // label definition deleted
		}
		out = append(out, map[string]any{"category": l.Category, "typeId": id, "label": l.Label})
	}
	return out
}

// recordAssociationsRoute serves crm/v4/objects/{from}/{fromId}/associations/…
// (rest starts after "associations"). The caller holds f.mu.
func (f *fakeHubSpot) recordAssociationsRoute(w http.ResponseWriter, r *http.Request, from, fromID string, rest []string) {
	s := f.assocStore()
	if !f.recordLive(from, fromID) {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", from+" "+fromID+" not found")
		return
	}
	switch {
	case len(rest) == 1 && r.Method == http.MethodGet:
		f.listRecordAssociations(w, r, from, fromID, rest[0])
	case len(rest) == 3 && rest[0] == "default" && r.Method == http.MethodPut:
		to, toID := rest[1], rest[2]
		if !f.recordLive(to, toID) {
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", to+" "+toID+" not found")
			return
		}
		key := edgeKey(from, fromID, to, toID)
		if s.edges[key] == nil {
			s.edges[key] = map[int64]bool{}
		}
		s.edges[key][defaultTypeID(from, to)] = true
		s.defaultPuts++
		writeJSON(w, http.StatusOK, map[string]any{"status": "COMPLETE", "results": []any{}})
	case len(rest) == 2 && r.Method == http.MethodPut:
		to, toID := rest[0], rest[1]
		if !f.recordLive(to, toID) {
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", to+" "+toID+" not found")
			return
		}
		var specs []fakeAssocTypeSpec
		if err := json.NewDecoder(r.Body).Decode(&specs); err != nil || len(specs) == 0 {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "a non-empty array of association types is required")
			return
		}
		next := map[int64]bool{defaultTypeID(from, to): true}
		key := edgeKey(from, fromID, to, toID)
		if s.putAppends {
			for id := range s.edges[key] {
				next[id] = true
			}
		}
		names := []string{}
		for _, sp := range specs {
			if sp.AssociationTypeID == defaultTypeID(from, to) {
				continue
			}
			l := f.labelFor(from, to, sp.AssociationTypeID)
			if l == nil || l.Category != sp.AssociationCategory {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
					"association type "+strconv.FormatInt(sp.AssociationTypeID, 10)+" ("+sp.AssociationCategory+") is not valid for "+from+" to "+to)
				return
			}
			next[sp.AssociationTypeID] = true
			names = append(names, l.Label)
		}
		s.putRequests++
		s.edges[key] = next
		writeJSON(w, http.StatusCreated, map[string]any{
			"fromObjectTypeId": from, "fromObjectId": fromID, "toObjectTypeId": to, "toObjectId": toID, "labels": names,
		})
	case len(rest) == 2 && r.Method == http.MethodDelete:
		delete(s.edges, edgeKey(from, fromID, rest[0], rest[1]))
		w.WriteHeader(http.StatusNoContent)
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "unhandled associations route "+r.Method+" "+r.URL.Path)
	}
}

func (f *fakeHubSpot) listRecordAssociations(w http.ResponseWriter, r *http.Request, from, fromID, to string) {
	s := f.assocStore()
	prefix := from + "/" + fromID + "/" + to + "/"
	for key, pending := range s.restoreAfter {
		if !strings.HasPrefix(key, prefix) || s.edges[key] == nil {
			continue
		}
		for typeID, left := range pending {
			if left <= 1 {
				s.edges[key][typeID] = true
				delete(pending, typeID)
			} else {
				pending[typeID] = left - 1
			}
		}
	}
	var toIDs []string
	for key := range s.edges {
		if strings.HasPrefix(key, prefix) {
			toIDs = append(toIDs, strings.TrimPrefix(key, prefix))
		}
	}
	sort.Strings(toIDs)
	limit := 500
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l < 500 {
		limit = l
	}
	start := 0
	if a := r.URL.Query().Get("after"); a != "" {
		start, _ = strconv.Atoi(a)
	}
	end := min(start+limit, len(toIDs))
	results := []map[string]any{}
	for _, toID := range toIDs[min(start, len(toIDs)):end] {
		id, _ := strconv.ParseInt(toID, 10, 64)
		results = append(results, map[string]any{
			"toObjectId":       id,
			"associationTypes": f.typesWire(from, to, s.edges[prefix+toID]),
		})
	}
	out := map[string]any{"results": results}
	if end < len(toIDs) {
		out["paging"] = map[string]any{"next": map[string]any{"after": strconv.Itoa(end)}}
	}
	writeJSON(w, http.StatusOK, out)
}

// associationBatchLabelsArchive serves
// POST crm/v4/associations/{from}/{to}/batch/labels/archive. The caller holds
// f.mu.
func (f *fakeHubSpot) associationBatchLabelsArchive(w http.ResponseWriter, r *http.Request, from, to string) {
	var body struct {
		Inputs []struct {
			From  struct{ ID string } `json:"from"`
			To    struct{ ID string } `json:"to"`
			Types []fakeAssocTypeSpec `json:"types"`
		} `json:"inputs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid JSON")
		return
	}
	s := f.assocStore()
	for _, in := range body.Inputs {
		key := edgeKey(from, in.From.ID, to, in.To.ID)
		for _, t := range in.Types {
			if t.AssociationTypeID == defaultTypeID(from, to) {
				delete(s.edges, key)
				break
			}
			delete(s.edges[key], t.AssociationTypeID)
			if s.labelReappears[t.AssociationTypeID] > 0 {
				s.labelReappears[t.AssociationTypeID]--
				if s.restoreAfter[key] == nil {
					s.restoreAfter[key] = map[int64]int{}
				}
				s.restoreAfter[key][t.AssociationTypeID] = 2
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
