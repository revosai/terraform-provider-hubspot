// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the Teams API (/settings/teams/2026-09) for the
// hubspot_team resource, modeled on HubSpot's 2026-09 spec and guide. Teams
// and memberships share their state with the User Provisioning fake
// (fake_users_test.go), as they do in HubSpot: a DEFAULT member is a user's
// primaryTeamId, an EXTRA member is in their secondaryTeamIds. It emulates:
//   - POST requires `name` and `members` (may be empty); parentTeamId and
//     member user IDs must exist (400 otherwise); 201 {id, name, parentTeamId},
//   - PATCH name / parentTeamId (null removes the parent; a parent must exist
//     and must not be the team itself),
//   - DELETE removes the team and its memberships (204), 404 when missing,
//   - members: paged GET, POST single and /batch, DELETE …/{userId}?type=
//     (default DEFAULT; 404 when the user has no such membership),
//   - one primary team per user: adding a DEFAULT member moves the user off
//     their previous primary team (unverified on a real portal).
// Unverified and therefore not modeled as fact: deleting a team that still
// has sub-teams is rejected here (400), and duplicate names are allowed.

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
)

// fakeTeamRequest records a Teams API write for wire assertions.
type fakeTeamRequest struct {
	Method string
	Path   string
	Body   map[string]any
}

func (s *fakeUsers) team(id string) *fakeTeam {
	for i := range s.teams {
		if s.teams[i].ID == id {
			return &s.teams[i]
		}
	}
	return nil
}

// teamOf returns a copy of a team, or nil.
func (f *fakeHubSpot) teamOf(id string) *fakeTeam {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.userStore().team(id); t != nil {
		c := *t
		return &c
	}
	return nil
}

// teamMembersOf returns a team's primary and secondary member user IDs.
func (f *fakeHubSpot) teamMembersOf(id string) (primary, secondary []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.userStore().members(id)
}

// deleteTeamOOB removes a team out of band (for _disappears tests).
func (f *fakeHubSpot) deleteTeamOOB(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userStore().dropTeam(id)
}

// renameTeamOOB renames a team out of band.
func (f *fakeHubSpot) renameTeamOOB(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.userStore().team(id); t != nil {
		t.Name = name
	}
}

// teamRequests returns every Teams API write received so far.
func (f *fakeHubSpot) teamRequests() []fakeTeamRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTeamRequest(nil), f.userStore().teamReqs...)
}

func (s *fakeUsers) members(teamID string) (primary, secondary []string) {
	primary, secondary = []string{}, []string{}
	for _, u := range s.users {
		if u.PrimaryTeamID == teamID {
			primary = append(primary, u.ID)
		}
		if slices.Contains(u.SecondaryTeamIDs, teamID) {
			secondary = append(secondary, u.ID)
		}
	}
	sort.Strings(primary)
	sort.Strings(secondary)
	return primary, secondary
}

func (s *fakeUsers) dropTeam(id string) {
	for i := range s.teams {
		if s.teams[i].ID == id {
			s.teams = append(s.teams[:i], s.teams[i+1:]...)
			break
		}
	}
	for _, u := range s.users {
		if u.PrimaryTeamID == id {
			u.PrimaryTeamID = ""
		}
		u.SecondaryTeamIDs = slices.DeleteFunc(u.SecondaryTeamIDs, func(t string) bool { return t == id })
	}
}

func teamWire(t *fakeTeam) map[string]any {
	out := map[string]any{"id": t.ID, "name": t.Name}
	if t.ParentID != "" {
		out["parentTeamId"] = t.ParentID
	}
	return out
}

// addMember applies one {userId, type} assignment; it reports an error
// message for an invalid one.
func (s *fakeUsers) addMember(teamID string, m map[string]any) string {
	userID, _ := m["userId"].(string)
	typ, _ := m["type"].(string)
	u := s.users[userID]
	if u == nil {
		return "user " + userID + " does not exist"
	}
	switch typ {
	case "DEFAULT":
		u.PrimaryTeamID = teamID // one primary team per user
	case "EXTRA":
		if !slices.Contains(u.SecondaryTeamIDs, teamID) {
			u.SecondaryTeamIDs = append(u.SecondaryTeamIDs, teamID)
		}
	default:
		return "type must be DEFAULT or EXTRA"
	}
	return ""
}

// teamsRoute serves settings/teams/2026-09[/...]. The caller holds f.mu.
func (f *fakeHubSpot) teamsRoute(w http.ResponseWriter, r *http.Request, rest []string) {
	s := f.userStore()
	switch {
	case len(rest) == 0 && r.Method == http.MethodPost:
		s.createTeam(w, r)
	case len(rest) == 0 && r.Method == http.MethodGet:
		items := make([]map[string]any, 0, len(s.teams))
		for i := range s.teams {
			items = append(items, teamWire(&s.teams[i]))
		}
		writePaged(w, r, items, 100)
	case len(rest) == 1:
		s.teamByID(w, r, rest[0])
	case len(rest) >= 2 && rest[1] == "members":
		s.teamMembersRoute(w, r, rest[0], rest[2:])
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "unhandled teams route "+r.Method+" "+r.URL.Path)
	}
}

// writePaged writes {results, paging} with an index cursor.
func writePaged(w http.ResponseWriter, r *http.Request, items []map[string]any, maxLimit int) {
	limit := maxLimit
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l < maxLimit {
		limit = l
	}
	start := 0
	if a := r.URL.Query().Get("after"); a != "" {
		start, _ = strconv.Atoi(a)
	}
	start = min(start, len(items))
	end := min(start+limit, len(items))
	out := map[string]any{"results": items[start:end]}
	if end < len(items) {
		out["paging"] = map[string]any{"next": map[string]any{"after": strconv.Itoa(end)}}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *fakeUsers) createTeam(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r)
	if !ok {
		return
	}
	s.teamReqs = append(s.teamReqs, fakeTeamRequest{Method: http.MethodPost, Path: r.URL.Path, Body: body})
	name, _ := strField(body, "name")
	members, hasMembers := body["members"].([]any)
	if name == "" || !hasMembers {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "name and members are required")
		return
	}
	parent, _ := strField(body, "parentTeamId")
	if parent != "" && s.team(parent) == nil {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "parent team "+parent+" does not exist")
		return
	}
	for _, m := range members {
		mm, _ := m.(map[string]any)
		if id, _ := mm["userId"].(string); s.users[id] == nil {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "user "+id+" does not exist")
			return
		}
	}
	s.teamCounter++
	t := fakeTeam{ID: strconv.Itoa(5000 + s.teamCounter), Name: name, ParentID: parent}
	s.teams = append(s.teams, t)
	for _, m := range members {
		mm, _ := m.(map[string]any)
		if msg := s.addMember(t.ID, mm); msg != "" {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
			return
		}
	}
	writeJSON(w, http.StatusCreated, teamWire(&t))
}

func (s *fakeUsers) teamByID(w http.ResponseWriter, r *http.Request, id string) {
	t := s.team(id)
	if t == nil {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "team "+id+" not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, teamWire(t))
	case http.MethodPatch:
		body, ok := decodeBody(w, r)
		if !ok {
			return
		}
		s.teamReqs = append(s.teamReqs, fakeTeamRequest{Method: http.MethodPatch, Path: r.URL.Path, Body: body})
		if v, ok := strField(body, "name"); ok && v != "" {
			t.Name = v
		}
		if v, present := body["parentTeamId"]; present {
			parent, _ := v.(string)
			if parent != "" && (parent == id || s.team(parent) == nil) {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid parent team "+parent)
				return
			}
			t.ParentID = parent
		}
		writeJSON(w, http.StatusOK, teamWire(t))
	case http.MethodDelete:
		s.teamReqs = append(s.teamReqs, fakeTeamRequest{Method: http.MethodDelete, Path: r.URL.Path})
		for i := range s.teams {
			if s.teams[i].ParentID == id {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "team "+id+" has sub-teams")
				return
			}
		}
		s.dropTeam(id)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeHubSpotError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method)
	}
}

func (s *fakeUsers) teamMembersRoute(w http.ResponseWriter, r *http.Request, teamID string, rest []string) {
	if s.team(teamID) == nil {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "team "+teamID+" not found")
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		primary, secondary := s.members(teamID)
		items := []map[string]any{}
		for _, id := range primary {
			items = append(items, map[string]any{"userId": id, "type": "DEFAULT"})
		}
		for _, id := range secondary {
			items = append(items, map[string]any{"userId": id, "type": "EXTRA"})
		}
		writePaged(w, r, items, 100)
	case len(rest) == 0 && r.Method == http.MethodPost:
		body, ok := decodeBody(w, r)
		if !ok {
			return
		}
		s.teamReqs = append(s.teamReqs, fakeTeamRequest{Method: http.MethodPost, Path: r.URL.Path, Body: body})
		if msg := s.addMember(teamID, body); msg != "" {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
			return
		}
		writeJSON(w, http.StatusCreated, body)
	case len(rest) == 1 && rest[0] == "batch" && r.Method == http.MethodPost:
		body, ok := decodeBody(w, r)
		if !ok {
			return
		}
		s.teamReqs = append(s.teamReqs, fakeTeamRequest{Method: http.MethodPost, Path: r.URL.Path, Body: body})
		inputs, _ := body["inputs"].([]any)
		for _, in := range inputs {
			m, _ := in.(map[string]any)
			if msg := s.addMember(teamID, m); msg != "" {
				writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "COMPLETE", "results": inputs})
	case len(rest) == 1 && r.Method == http.MethodDelete:
		s.teamReqs = append(s.teamReqs, fakeTeamRequest{Method: http.MethodDelete, Path: r.URL.Path + "?" + r.URL.RawQuery})
		if s.teamMemberDeleteNoop {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		u := s.users[rest[0]]
		typ := r.URL.Query().Get("type")
		if typ == "" {
			typ = "DEFAULT"
		}
		switch {
		case u != nil && typ == "DEFAULT" && u.PrimaryTeamID == teamID:
			u.PrimaryTeamID = ""
		case u != nil && typ == "EXTRA" && slices.Contains(u.SecondaryTeamIDs, teamID):
			u.SecondaryTeamIDs = slices.DeleteFunc(u.SecondaryTeamIDs, func(t string) bool { return t == teamID })
		default:
			writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "user "+rest[0]+" is not a "+typ+" member of team "+teamID)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "unhandled team members route "+r.Method+" "+r.URL.Path)
	}
}
