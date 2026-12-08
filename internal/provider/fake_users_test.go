// Copyright (c) terraform-provider-hubspot authors
// SPDX-License-Identifier: MPL-2.0

package provider_test

// Stateful fake of the User Provisioning API (/settings/v3/users, plus the
// read-only /roles and /teams collections) for hubspot_user and the
// hubspot_team / hubspot_role data sources, modeled on HubSpot's published
// 2026-03 spec (settings-user-provisioning). It emulates:
//   - POST requires `email` and `sendWelcomeEmail`; the created user echoes
//     sendWelcomeEmail, while every later read returns false (spec: "only
//     populated in response to a provisioning request"),
//   - a second user with the same email is rejected (409),
//   - roleId / team IDs must exist (400 otherwise),
//   - `roleIds` mirrors the primary `roleId`,
//   - `?idProperty=EMAIL` addresses a user by email on GET/PUT/DELETE,
//   - PUT cannot change the email; fields absent from the PUT body are left
//     unchanged and a present `secondaryTeamIds` replaces the whole set. The
//     spec does not define omission semantics; the provider never relies on
//     them (it always sends every field it knows), so this choice is benign,
//   - Super Admins cannot be removed (400),
//   - a user provisioned through the API is pending until they accept the
//     invitation, and HubSpot rejects ANY firstName/lastName in a PUT for a
//     pending user (even unchanged) with 400 "Unable to update name: …
//     USER_NOT_ON_ANY_HUBS" — observed on a real portal (2026-12-07,
//     correlationId 01a2528a-…). Seeded users are active unless Pending is set;
//     activateUser simulates accepting the invitation,
//   - teams report their members (userIds = primary, secondaryUserIds).
//   - a PUT with fewer secondaryTeamIds does NOT remove the missing teams;
//     only additions take effect (verified on a real portal 2026-12-08, run
//     48040861795: wanted [413], HubSpot kept [412 413]). Removal goes
//     through the Teams API (DELETE /settings/teams/2026-09/{team}/members/
//     {user}?type=EXTRA, fake_teams_test.go). setUserPutKeepsTeams(false)
//     restores replace semantics for tests that need it.
// A knob rather than a default: a removed user staying readable for a while
// (userDeleteLag; a real portal answered 404 at once, 2026-12-07).

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type fakeUser struct {
	ID               string   `json:"id"`
	Email            string   `json:"email"`
	FirstName        string   `json:"firstName,omitempty"`
	LastName         string   `json:"lastName,omitempty"`
	RoleID           string   `json:"roleId,omitempty"`
	RoleIDs          []string `json:"roleIds"`
	PrimaryTeamID    string   `json:"primaryTeamId,omitempty"`
	SecondaryTeamIDs []string `json:"secondaryTeamIds,omitempty"`
	SuperAdmin       bool     `json:"superAdmin"`
	// Pending: invited but not yet accepted (not serialized; HubSpot does
	// not expose it).
	Pending          bool `json:"-"`
	SendWelcomeEmail bool `json:"sendWelcomeEmail"`
}

type fakeTeam struct {
	ID       string
	Name     string
	ParentID string // Teams API (2026-09) parentTeamId
}

type fakeRole struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	RequiresBillingWrite bool   `json:"requiresBillingWrite"`
}

// fakeUserRequest records a user write for wire assertions.
type fakeUserRequest struct {
	Method string
	UserID string
	Body   map[string]any
}

// fakeUsers is the user-provisioning state, created lazily (caller holds f.mu).
type fakeUsers struct {
	users    map[string]*fakeUser // id -> user
	teams    []fakeTeam
	roles    []fakeRole
	counter  int
	requests []fakeUserRequest
	// Teams API (fake_teams_test.go)
	teamCounter int
	teamReqs    []fakeTeamRequest

	// putKeepsTeams makes PUT ignore removals from secondaryTeamIds — the
	// real API's behaviour, on by default.
	putKeepsTeams bool
	// teamMemberDeleteNoop makes the Teams API's member DELETE answer 204
	// without removing anything (to test the "did not apply" path).
	teamMemberDeleteNoop bool
	// deleteLag is how many GETs a removed user is still served for.
	deleteLag int
	removed   map[string]*fakeUser // id -> removed user still served
	lagLeft   map[string]int
}

func (f *fakeHubSpot) userStore() *fakeUsers {
	if f.usersState == nil {
		f.usersState = &fakeUsers{
			users:   map[string]*fakeUser{},
			removed: map[string]*fakeUser{},
			lagLeft: map[string]int{},
			counter: 7000000,
			// The real PUT never removes secondary teams (2026-12-08).
			putKeepsTeams: true,
		}
	}
	return f.usersState
}

func (f *fakeHubSpot) seedTeam(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.userStore()
	s.teams = append(s.teams, fakeTeam{ID: id, Name: name})
}

func (f *fakeHubSpot) seedRole(id, name string, billing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.userStore()
	s.roles = append(s.roles, fakeRole{ID: id, Name: name, RequiresBillingWrite: billing})
}

// seedUser creates a user directly (e.g. one provisioned by SCIM or the UI)
// and returns its ID.
func (f *fakeHubSpot) seedUser(u fakeUser) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.userStore()
	s.counter++
	c := u
	c.ID = strconv.Itoa(s.counter)
	c.RoleIDs = roleIDsOf(c.RoleID)
	s.users[c.ID] = &c
	return c.ID
}

// user returns a copy of a user, or nil.
func (f *fakeHubSpot) user(id string) *fakeUser {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.userStore().users[id]
	if u == nil {
		return nil
	}
	c := *u
	c.SecondaryTeamIDs = append([]string(nil), u.SecondaryTeamIDs...)
	return &c
}

// userByEmail returns a copy of the user with this email, or nil.
func (f *fakeHubSpot) userByEmail(email string) *fakeUser {
	f.mu.Lock()
	id := ""
	if u := f.userStore().findEmail(email); u != nil {
		id = u.ID
	}
	f.mu.Unlock()
	if id == "" {
		return nil
	}
	return f.user(id)
}

// editUserOOB mutates a user out of band (a UI or SCIM edit).
func (f *fakeHubSpot) editUserOOB(id string, edit func(u *fakeUser)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.userStore().users[id]; u != nil {
		edit(u)
		u.RoleIDs = roleIDsOf(u.RoleID)
	}
}

// activateUser simulates the user accepting their invitation.
func (f *fakeHubSpot) activateUser(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u := f.userStore().users[id]; u != nil {
		u.Pending = false
	}
}

// deleteUserOOB removes a user out of band (for _disappears tests).
func (f *fakeHubSpot) deleteUserOOB(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.userStore().users, id)
}

// setTeamMemberDeleteNoop makes Teams API member removals silently do nothing.
func (f *fakeHubSpot) setTeamMemberDeleteNoop(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userStore().teamMemberDeleteNoop = on
}

// setUserPutKeepsTeams makes PUT silently ignore secondary-team removals
// (the default, as on a real portal); false restores replace semantics.
func (f *fakeHubSpot) setUserPutKeepsTeams(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userStore().putKeepsTeams = on
}

// setUserDeleteLag keeps a removed user readable for n more GETs.
func (f *fakeHubSpot) setUserDeleteLag(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userStore().deleteLag = n
}

// userRequests returns every user write received so far.
func (f *fakeHubSpot) userRequests() []fakeUserRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeUserRequest(nil), f.userStore().requests...)
}

func roleIDsOf(roleID string) []string {
	if roleID == "" {
		return []string{}
	}
	return []string{roleID}
}

func (s *fakeUsers) findEmail(email string) *fakeUser {
	for _, u := range s.users {
		if strings.EqualFold(u.Email, email) {
			return u
		}
	}
	return nil
}

func (s *fakeUsers) hasRole(id string) bool {
	for _, r := range s.roles {
		if r.ID == id {
			return true
		}
	}
	return false
}

func (s *fakeUsers) hasTeam(id string) bool {
	for _, t := range s.teams {
		if t.ID == id {
			return true
		}
	}
	return false
}

// validateRefs checks role and team references (400 on unknown IDs).
func (s *fakeUsers) validateRefs(w http.ResponseWriter, roleID, primary string, secondary []string) bool {
	if roleID != "" && !s.hasRole(roleID) {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "role "+roleID+" does not exist")
		return false
	}
	for _, t := range append([]string{primary}, secondary...) {
		if t != "" && !s.hasTeam(t) {
			writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "team "+t+" does not exist")
			return false
		}
	}
	return true
}

// usersRoute serves settings/v3/users[/...]. The caller holds f.mu.
func (f *fakeHubSpot) usersRoute(w http.ResponseWriter, r *http.Request, rest []string) {
	s := f.userStore()
	switch {
	case len(rest) == 1 && rest[0] == "roles" && r.Method == http.MethodGet:
		roles := append([]fakeRole{}, s.roles...)
		writeJSON(w, http.StatusOK, map[string]any{"results": roles})
	case len(rest) == 1 && rest[0] == "teams" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"results": s.teamsWire()})
	case len(rest) == 0 && r.Method == http.MethodPost:
		s.create(w, r)
	case len(rest) == 0 && r.Method == http.MethodGet:
		s.list(w, r)
	case len(rest) == 1:
		id := rest[0]
		if strings.EqualFold(r.URL.Query().Get("idProperty"), "EMAIL") {
			email, _ := url.PathUnescape(id)
			u := s.findEmail(email)
			if u == nil {
				writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "user not found")
				return
			}
			id = u.ID
		}
		switch r.Method {
		case http.MethodGet:
			s.get(w, id)
		case http.MethodPut:
			s.update(w, r, id)
		case http.MethodDelete:
			s.remove(w, id)
		default:
			writeHubSpotError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method)
		}
	default:
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "unhandled users route "+r.Method+" "+r.URL.Path)
	}
}

func (s *fakeUsers) teamsWire() []map[string]any {
	out := make([]map[string]any, 0, len(s.teams))
	for _, t := range s.teams {
		primary, secondary := []string{}, []string{}
		for _, u := range s.users {
			if u.PrimaryTeamID == t.ID {
				primary = append(primary, u.ID)
			}
			for _, st := range u.SecondaryTeamIDs {
				if st == t.ID {
					secondary = append(secondary, u.ID)
				}
			}
		}
		sort.Strings(primary)
		sort.Strings(secondary)
		out = append(out, map[string]any{"id": t.ID, "name": t.Name, "userIds": primary, "secondaryUserIds": secondary})
	}
	return out
}

func decodeBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid JSON: "+err.Error())
		return nil, false
	}
	return body, true
}

func strField(body map[string]any, key string) (string, bool) {
	v, ok := body[key]
	if !ok || v == nil {
		return "", ok
	}
	s, _ := v.(string)
	return s, true
}

func strSliceField(body map[string]any, key string) ([]string, bool) {
	v, ok := body[key]
	if !ok || v == nil {
		return nil, ok
	}
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

func (s *fakeUsers) create(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r)
	if !ok {
		return
	}
	s.requests = append(s.requests, fakeUserRequest{Method: http.MethodPost, Body: body})
	email, _ := strField(body, "email")
	welcome, hasWelcome := body["sendWelcomeEmail"].(bool)
	if email == "" || !hasWelcome {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "email and sendWelcomeEmail are required")
		return
	}
	if s.findEmail(email) != nil {
		writeHubSpotError(w, http.StatusConflict, "CONFLICT", "A user with email "+email+" already exists in this account")
		return
	}
	u := &fakeUser{Email: email}
	u.FirstName, _ = strField(body, "firstName")
	u.LastName, _ = strField(body, "lastName")
	u.RoleID, _ = strField(body, "roleId")
	u.PrimaryTeamID, _ = strField(body, "primaryTeamId")
	u.SecondaryTeamIDs, _ = strSliceField(body, "secondaryTeamIds")
	if !s.validateRefs(w, u.RoleID, u.PrimaryTeamID, u.SecondaryTeamIDs) {
		return
	}
	s.counter++
	u.ID = strconv.Itoa(s.counter)
	u.RoleIDs = roleIDsOf(u.RoleID)
	u.Pending = true // API-provisioned users must accept their invitation first
	s.users[u.ID] = u
	resp := *u
	resp.SendWelcomeEmail = welcome
	writeJSON(w, http.StatusCreated, resp)
}

func (s *fakeUsers) list(w http.ResponseWriter, r *http.Request) {
	ids := make([]string, 0, len(s.users))
	for id := range s.users {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	limit := 100
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 && l < 100 {
		limit = l
	}
	start := 0
	if a := r.URL.Query().Get("after"); a != "" {
		start, _ = strconv.Atoi(a)
	}
	end := min(start+limit, len(ids))
	results := []fakeUser{}
	for _, id := range ids[min(start, len(ids)):end] {
		results = append(results, *s.users[id])
	}
	out := map[string]any{"results": results}
	if end < len(ids) {
		out["paging"] = map[string]any{"next": map[string]any{"after": strconv.Itoa(end)}}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *fakeUsers) get(w http.ResponseWriter, id string) {
	if u := s.users[id]; u != nil {
		writeJSON(w, http.StatusOK, u)
		return
	}
	if u := s.removed[id]; u != nil && s.lagLeft[id] > 0 {
		s.lagLeft[id]--
		writeJSON(w, http.StatusOK, u)
		return
	}
	writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "user "+id+" not found")
}

func (s *fakeUsers) update(w http.ResponseWriter, r *http.Request, id string) {
	body, ok := decodeBody(w, r)
	if !ok {
		return
	}
	s.requests = append(s.requests, fakeUserRequest{Method: http.MethodPut, UserID: id, Body: body})
	u := s.users[id]
	if u == nil {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "user "+id+" not found")
		return
	}
	_, hasFirst := body["firstName"]
	_, hasLast := body["lastName"]
	if u.Pending && (hasFirst || hasLast) {
		writeHubSpotError(w, http.StatusBadRequest, "", "Unable to update name: java.util.concurrent.ExecutionException: "+
			"com.hubspot.apicaller.exceptions.ApiFailure: Api[name=user-preferences-client, httpMethod=PUT, "+
			"subPath=profile/update-name-for-user] Failed to process your request. Error code was '400'. Error message was: "+
			`{"status":"error","message":"USER_NOT_ON_ANY_HUBS"}`)
		return
	}
	next := *u
	if v, ok := strField(body, "firstName"); ok {
		next.FirstName = v
	}
	if v, ok := strField(body, "lastName"); ok {
		next.LastName = v
	}
	if v, ok := strField(body, "roleId"); ok {
		next.RoleID = v
	}
	if v, ok := strField(body, "primaryTeamId"); ok {
		next.PrimaryTeamID = v
	}
	if v, ok := strSliceField(body, "secondaryTeamIds"); ok {
		if s.putKeepsTeams {
			// Only additions take effect.
			have := map[string]bool{}
			for _, t := range u.SecondaryTeamIDs {
				have[t] = true
			}
			merged := append([]string(nil), u.SecondaryTeamIDs...)
			for _, t := range v {
				if !have[t] {
					merged = append(merged, t)
				}
			}
			v = merged
		}
		next.SecondaryTeamIDs = v
	}
	if !s.validateRefs(w, next.RoleID, next.PrimaryTeamID, next.SecondaryTeamIDs) {
		return
	}
	next.RoleIDs = roleIDsOf(next.RoleID)
	next.SendWelcomeEmail = false
	*u = next
	writeJSON(w, http.StatusOK, u)
}

func (s *fakeUsers) remove(w http.ResponseWriter, id string) {
	s.requests = append(s.requests, fakeUserRequest{Method: http.MethodDelete, UserID: id})
	u := s.users[id]
	if u == nil {
		writeHubSpotError(w, http.StatusNotFound, "OBJECT_NOT_FOUND", "user "+id+" not found")
		return
	}
	if u.SuperAdmin {
		writeHubSpotError(w, http.StatusBadRequest, "VALIDATION_ERROR", "super admins cannot be removed")
		return
	}
	delete(s.users, id)
	if s.deleteLag > 0 {
		s.removed[id] = u
		s.lagLeft[id] = s.deleteLag
	}
	w.WriteHeader(http.StatusNoContent)
}
