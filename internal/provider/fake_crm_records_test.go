// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the CRM objects v3 record endpoints
// (/crm/v3/objects/{objectType}[...]) for hubspot_crm_record, modeled on
// HubSpot's 2026-03 objects spec and the contacts guide. It emulates:
//   - per-object-type property definitions: writing an unknown property is a
//     400 PROPERTY_DOESNT_EXIST; reading one leaves it out of the response,
//     and a defined property without a value reads back as null,
//   - unique-value properties (contacts: email): a plain create that
//     duplicates one is a 409; batch/upsert requires idProperty to be unique
//     (400 otherwise) and updates the matching record or creates one,
//     answering `new` accordingly,
//   - value normalization: email and domain are lowercased, numeric
//     properties lose leading zeros and trailing ".0",
//   - an empty string clears a value,
//   - DELETE archives (404 on GET unless ?archived=true; archived records do
//     not hold their unique values),
//   - POST /crm/v3/objects/contacts/gdpr-delete {objectId} purges a contact.
// recordDeleteLag (a knob) keeps an archived record readable for n GETs.

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type fakeRecord struct {
	ID       string
	Props    map[string]string
	Archived bool
	Purged   bool
}

// fakeRecordRequest records a record write for wire assertions.
type fakeRecordRequest struct {
	Method     string
	ObjectType string
	Path       string
	Body       map[string]any
}

type fakeRecords struct {
	defined   map[string]map[string]bool // objectType -> defined property names
	unique    map[string]map[string]bool // objectType -> unique-value property names
	numeric   map[string]bool            // property names normalized as numbers
	records   map[string]map[string]*fakeRecord
	counter   int
	requests  []fakeRecordRequest
	deleteLag int
	lagLeft   map[string]int // "type/id" -> stale reads left
}

func (f *fakeHubSpot) recordStore() *fakeRecords {
	if f.crmRecords == nil {
		s := &fakeRecords{
			defined: map[string]map[string]bool{},
			unique:  map[string]map[string]bool{},
			numeric: map[string]bool{"numberofemployees": true, "seats": true, "amount": true},
			records: map[string]map[string]*fakeRecord{},
			counter: 50000,
			lagLeft: map[string]int{},
		}
		for _, p := range []string{"email", "firstname", "lastname", "phone", "lifecyclestage", "city", "hs_object_id"} {
			s.define("contacts", p, p == "email")
		}
		for _, p := range []string{"name", "domain", "city", "numberofemployees", "description", "hs_object_id"} {
			s.define("companies", p, false)
		}
		for _, p := range []string{"dealname", "amount", "dealstage", "pipeline", "hs_object_id"} {
			s.define("deals", p, false)
		}
		f.crmRecords = s
	}
	return f.crmRecords
}

func (s *fakeRecords) define(objectType, prop string, unique bool) {
	if s.defined[objectType] == nil {
		s.defined[objectType] = map[string]bool{}
		s.unique[objectType] = map[string]bool{}
	}
	s.defined[objectType][prop] = true
	if unique {
		s.unique[objectType][prop] = true
	}
}

// defineRecordProperty adds a property definition (e.g. a custom unique ID).
func (f *fakeHubSpot) defineRecordProperty(objectType, prop string, unique bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordStore().define(objectType, prop, unique)
}

// seedRecord creates a record directly (outside Terraform) and returns its ID.
func (f *fakeHubSpot) seedRecord(objectType string, props map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.recordStore()
	return s.insert(objectType, props).ID
}

// record returns a copy of a live (unarchived) record's properties, or nil.
func (f *fakeHubSpot) record(objectType, id string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.recordStore().records[objectType][id]
	if r == nil || r.Archived {
		return nil
	}
	out := map[string]string{}
	for k, v := range r.Props {
		out[k] = v
	}
	return out
}

// recordState reports whether a record exists, is archived, or was purged.
func (f *fakeHubSpot) recordState(objectType, id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.recordStore().records[objectType][id]
	switch {
	case r == nil:
		return "missing"
	case r.Purged:
		return "purged"
	case r.Archived:
		return "archived"
	default:
		return "live"
	}
}

// editRecordOOB sets properties out of band (a UI or workflow edit).
func (f *fakeHubSpot) editRecordOOB(objectType, id string, props map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.recordStore()
	if r := s.records[objectType][id]; r != nil {
		for k, v := range props {
			s.set(objectType, r, k, v)
		}
	}
}

// archiveRecordOOB archives a record out of band (for _disappears tests).
func (f *fakeHubSpot) archiveRecordOOB(objectType, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.recordStore().records[objectType][id]; r != nil {
		r.Archived = true
	}
}

func (f *fakeHubSpot) setRecordDeleteLag(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordStore().deleteLag = n
}

func (f *fakeHubSpot) recordRequests() []fakeRecordRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRecordRequest(nil), f.recordStore().requests...)
}

func (s *fakeRecords) normalize(prop, v string) string {
	switch {
	case prop == "email" || prop == "domain":
		return strings.ToLower(v)
	case s.numeric[prop]:
		if fl, err := strconv.ParseFloat(v, 64); err == nil {
			return strconv.FormatFloat(fl, 'f', -1, 64)
		}
	}
	return v
}

func (s *fakeRecords) set(objectType string, r *fakeRecord, prop, v string) {
	if v == "" {
		delete(r.Props, prop)
		return
	}
	r.Props[prop] = s.normalize(prop, v)
}

func (s *fakeRecords) insert(objectType string, props map[string]string) *fakeRecord {
	s.counter++
	r := &fakeRecord{ID: strconv.Itoa(s.counter), Props: map[string]string{}}
	for k, v := range props {
		s.set(objectType, r, k, v)
	}
	r.Props["hs_object_id"] = r.ID
	if s.records[objectType] == nil {
		s.records[objectType] = map[string]*fakeRecord{}
	}
	s.records[objectType][r.ID] = r
	return r
}

// findUnique returns the live record whose prop equals value.
func (s *fakeRecords) findUnique(objectType, prop, value string) *fakeRecord {
	want := s.normalize(prop, value)
	for _, r := range s.records[objectType] {
		if !r.Archived && r.Props[prop] == want {
			return r
		}
	}
	return nil
}

// validateProps rejects undefined properties and unique-value collisions.
func (s *fakeRecords) validateProps(w http.ResponseWriter, objectType string, props map[string]string, self *fakeRecord) bool {
	for k, v := range props {
		if !s.defined[objectType][k] {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
				"Property values were not valid: PROPERTY_DOESNT_EXIST "+k)
			return false
		}
		if s.unique[objectType][k] && v != "" {
			if other := s.findUnique(objectType, k, v); other != nil && other != self {
				writeHubSpotError(w, http.StatusConflict, "CONFLICT",
					"A record with "+k+" "+v+" already exists. Existing ID: "+other.ID)
				return false
			}
		}
	}
	return true
}

func (s *fakeRecords) wire(objectType string, r *fakeRecord, requested []string) map[string]any {
	props := map[string]any{}
	for _, k := range requested {
		if !s.defined[objectType][k] {
			continue
		}
		if v, ok := r.Props[k]; ok {
			props[k] = v
		} else {
			props[k] = nil
		}
	}
	return map[string]any{"id": r.ID, "properties": props, "archived": r.Archived,
		"createdAt": "2026-12-01T00:00:00Z", "updatedAt": "2026-12-01T00:00:00Z"}
}

func propsFrom(body map[string]any) map[string]string {
	out := map[string]string{}
	raw, _ := body["properties"].(map[string]any)
	for k, v := range raw {
		s, _ := v.(string)
		out[k] = s
	}
	return out
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// requestedRecordProperties reads ?properties= (comma-separated or repeated).
func requestedRecordProperties(r *http.Request) []string {
	var out []string
	for _, v := range r.URL.Query()["properties"] {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// crmObjectsRoute serves crm/v3/objects/{objectType}[/...]. The caller holds
// f.mu.
func (f *fakeHubSpot) crmObjectsRoute(w http.ResponseWriter, r *http.Request, rest []string) {
	s := f.recordStore()
	if len(rest) == 0 {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "missing object type")
		return
	}
	objectType := rest[0]
	rest = rest[1:]
	if s.defined[objectType] == nil {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "Unable to infer object type from: "+objectType)
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodPost:
		s.createRecord(w, r, objectType)
	case len(rest) == 2 && rest[0] == "batch" && rest[1] == "upsert" && r.Method == http.MethodPost:
		s.upsertRecord(w, r, objectType)
	case len(rest) == 1 && rest[0] == "gdpr-delete" && r.Method == http.MethodPost && objectType == "contacts":
		s.gdprDelete(w, r)
	case len(rest) == 1:
		s.recordByID(w, r, objectType, rest[0])
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "unhandled objects route "+r.Method+" "+r.URL.Path)
	}
}

func (s *fakeRecords) createRecord(w http.ResponseWriter, r *http.Request, objectType string) {
	body, ok := decodeBody(w, r)
	if !ok {
		return
	}
	s.requests = append(s.requests, fakeRecordRequest{Method: http.MethodPost, ObjectType: objectType, Path: r.URL.Path, Body: body})
	props := propsFrom(body)
	if !s.validateProps(w, objectType, props, nil) {
		return
	}
	rec := s.insert(objectType, props)
	writeJSON(w, http.StatusCreated, s.wire(objectType, rec, keysOf(props)))
}

func (s *fakeRecords) upsertRecord(w http.ResponseWriter, r *http.Request, objectType string) {
	body, ok := decodeBody(w, r)
	if !ok {
		return
	}
	s.requests = append(s.requests, fakeRecordRequest{Method: http.MethodPost, ObjectType: objectType, Path: r.URL.Path, Body: body})
	inputs, _ := body["inputs"].([]any)
	if len(inputs) != 1 {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "the fake supports exactly one upsert input")
		return
	}
	in, _ := inputs[0].(map[string]any)
	idProp, _ := in["idProperty"].(string)
	idValue, _ := in["id"].(string)
	if !s.unique[objectType][idProp] {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR",
			"idProperty "+idProp+" is not a unique-value property of "+objectType)
		return
	}
	props := propsFrom(in)
	if props[idProp] == "" {
		props[idProp] = idValue
	}
	existing := s.findUnique(objectType, idProp, idValue)
	if !s.validateProps(w, objectType, props, existing) {
		return
	}
	isNew := existing == nil
	rec := existing
	if isNew {
		rec = s.insert(objectType, props)
	} else {
		for k, v := range props {
			s.set(objectType, rec, k, v)
		}
	}
	res := s.wire(objectType, rec, keysOf(props))
	res["new"] = isNew
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "COMPLETE", "results": []any{res},
		"startedAt": "2026-12-01T00:00:00Z", "completedAt": "2026-12-01T00:00:00Z",
	})
}

func (s *fakeRecords) gdprDelete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r)
	if !ok {
		return
	}
	s.requests = append(s.requests, fakeRecordRequest{Method: http.MethodPost, ObjectType: "contacts", Path: r.URL.Path, Body: body})
	id, _ := body["objectId"].(string)
	rec := s.records["contacts"][id]
	if rec == nil || rec.Purged {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "contact "+id+" not found")
		return
	}
	rec.Archived, rec.Purged = true, true
	rec.Props = map[string]string{}
	w.WriteHeader(http.StatusNoContent)
}

func (s *fakeRecords) recordByID(w http.ResponseWriter, r *http.Request, objectType, id string) {
	if idProp := r.URL.Query().Get("idProperty"); idProp != "" {
		rec := s.findUnique(objectType, idProp, id)
		if rec == nil || !s.unique[objectType][idProp] {
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "no "+objectType+" with "+idProp+" "+id)
			return
		}
		id = rec.ID
	}
	rec := s.records[objectType][id]
	key := objectType + "/" + id
	switch r.Method {
	case http.MethodGet:
		switch {
		case rec == nil || rec.Purged:
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "record "+id+" not found")
		case rec.Archived && r.URL.Query().Get("archived") != "true" && s.lagLeft[key] <= 0:
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "record "+id+" not found")
		default:
			if rec.Archived && s.lagLeft[key] > 0 {
				s.lagLeft[key]--
			}
			writeJSON(w, http.StatusOK, s.wire(objectType, rec, requestedRecordProperties(r)))
		}
	case http.MethodPatch:
		body, ok := decodeBody(w, r)
		if !ok {
			return
		}
		s.requests = append(s.requests, fakeRecordRequest{Method: http.MethodPatch, ObjectType: objectType, Path: r.URL.Path, Body: body})
		if rec == nil || rec.Archived {
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "record "+id+" not found")
			return
		}
		props := propsFrom(body)
		if !s.validateProps(w, objectType, props, rec) {
			return
		}
		for k, v := range props {
			s.set(objectType, rec, k, v)
		}
		writeJSON(w, http.StatusOK, s.wire(objectType, rec, keysOf(props)))
	case http.MethodDelete:
		s.requests = append(s.requests, fakeRecordRequest{Method: http.MethodDelete, ObjectType: objectType, Path: r.URL.Path})
		if rec == nil || rec.Archived {
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "record "+id+" not found")
			return
		}
		rec.Archived = true
		if s.deleteLag > 0 {
			s.lagLeft[key] = s.deleteLag
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeHubSpotError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method)
	}
}
