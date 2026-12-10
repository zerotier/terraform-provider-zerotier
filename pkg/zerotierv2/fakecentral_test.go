package zerotierv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const testAPIKey = "test-key"

// fakeCentral is an in-memory Central V2 covering the operations the provider
// uses. It mirrors the server behaviors the provider depends on, as observed
// against a local Central V2: request bodies are decoded strictly, a create
// takes all config or none, updates merge over the current config, making a
// network public needs the publicNetworks entitlement (402 otherwise), reading
// a deleted object returns 403 (its permission tuples are gone), and reading a
// removed member returns 400 "unknown network member" (code 4101).
//
// It also assigns an authorized member an address straight away. The real
// controller does that once the device joins; doing it at once checks that the
// provider copes with addresses Central assigns.
type fakeCentral struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	nextID   int
	groups   map[string]*fakeGroup
	networks map[string]*fakeNetwork
	members  map[string]map[string]*fakeMember // network ID -> device ID
	accounts map[string]*fakeAccount
	keys     map[string]*fakeKey

	// publicNetworks is the org's entitlement to make a network public
	// (private = false). Central answers 402 without it.
	publicNetworks bool

	// Switches that model production behavior. The defaults match a calm,
	// healthy server. A test turns one on to reproduce a production fault.
	//
	// errorWindow: a GET or DELETE of an object deleted less than this long
	// ago returns 500, if a GET read the object before the delete.
	errorWindow time.Duration
	// statusRace: a status call that overlaps with another member write on
	// the same network returns 200 with the old status. It is on by
	// default, because production behaves like this.
	statusRace bool
	// holdWrite, if set, runs in place of the 5 ms pause of a member write
	// when statusRace is on. A test uses it to hold a write open.
	holdWrite func()
	// stuckStatus: every status call returns 200 with the old status.
	stuckStatus bool
	// failStatus: if set, every status call returns this HTTP status.
	failStatus int
	// failUpserts: the next N member upserts return 400 with a Central
	// error body and change nothing.
	failUpserts int
	// failCreates: the next N non-idempotent creates store the object and
	// then return 500.
	failCreates int
	// permCheckFail: check-permissions returns 500.
	permCheckFail bool
	// forbidKeyRead: GET api-key/{id} returns 403 for every key. The
	// service account still lists its keys.
	forbidKeyRead bool
	// route404: a gateway in front of Central answers each object route
	// with a JSON 404, as for an unknown route. GET /api/v2/org and the
	// permission check still reach Central, so an admin key gets "allowed".
	route404 bool
	// memberOutage: the next N member writes (upsert, status call and
	// member delete) return 503 and change nothing.
	memberOutage int

	// Records for tests. Read them inside f.lock.
	requests     []string // "METHOD path" for each request
	windowErrors []string // "METHOD path" for each 500 in the error window
	unauthorized int      // requests answered with 401
	// onRequest runs when a request arrives, before the handler and before
	// the fake takes its lock.
	onRequest func(method, path string)

	roles    map[string]fakeRole  // API key secret -> role
	deleted  map[string]time.Time // object ID -> delete time
	wasRead  map[string]bool      // object ID -> a GET read it
	inflight map[string]int       // network ID -> member writes in progress
	writeSeq map[string]int       // network ID -> member writes started
}

// fakeRole is what an API key may do.
type fakeRole int

const (
	roleAdmin fakeRole = iota
	roleReadOnly
	roleNone
)

type roleCtxKey struct{}

type fakeGroup struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	OrgID       string `json:"orgId"`
}

type fakeNetwork struct {
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	Description    string        `json:"description"`
	NetworkGroupID string        `json:"networkGroupId"`
	Kind           string        `json:"kind"`
	CreationTime   string        `json:"creationTime"`
	LastModified   string        `json:"lastModified"`
	Config         fakeNetConfig `json:"config"`
}

type fakeNetConfig struct {
	DNS                 fakeDNS         `json:"dns"`
	EnableBroadcast     bool            `json:"enableBroadcast"`
	V4Subnet            string          `json:"v4Subnet"`
	V6Subnet            string          `json:"v6Subnet"`
	V4IpAssignmentPools []fakeRange     `json:"v4IpAssignmentPools"`
	V6IpAssignmentPools []fakeRange     `json:"v6IpAssignmentPools"`
	MTU                 int             `json:"mtu"`
	MulticastLimit      int             `json:"multicastLimit"`
	Private             bool            `json:"private"`
	Routes              []fakeRoute     `json:"routes"`
	V4AssignmentMode    map[string]bool `json:"v4AssignmentMode"`
	V6AssignmentMode    map[string]bool `json:"v6AssignmentMode"`
}

type fakeDNS struct {
	Domain  string   `json:"domain"`
	Servers []string `json:"servers"`
}

type fakeRange struct {
	Start string `json:"ipRangeStart"`
	End   string `json:"ipRangeEnd"`
}

type fakeRoute struct {
	Target string `json:"target"`
	Via    string `json:"via"`
}

type fakeMember struct {
	DeviceID        string   `json:"deviceId"`
	NetworkID       string   `json:"networkId"`
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	Status          string   `json:"status"`
	ActiveBridge    bool     `json:"activeBridge"`
	NoAutoAssignIPs bool     `json:"noAutoAssignIps"`
	IPv4            []string `json:"ipv4Assignments"`
	IPv6            []string `json:"ipv6Assignments"`
	Identity        string   `json:"identity"`
	CreationTime    string   `json:"creationTime"`
	LastModified    string   `json:"lastModified"`
}

type fakeAccount struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	OrgID        string `json:"orgId"`
	APIKeys      []any  `json:"apiKeys"`
	CreationTime string `json:"creationTime"`
	LastModified string `json:"lastModified"`
}

type fakeKey struct {
	ID               string `json:"id"`
	ServiceAccountID string `json:"serviceAccountId"`
	Description      string `json:"description"`
	Expires          string `json:"expires"`
	CreationTime     string `json:"creationTime"`
	LastModified     string `json:"lastModified"`
	Key              string `json:"key,omitempty"`
}

// keyTimeLayout is how Central writes an API key expiry: UTC, up to six
// fraction digits, no trailing zeros.
const keyTimeLayout = "2006-01-02T15:04:05.999999Z"

const fakeTime = "2026-11-03T12:00:00Z"

func newFakeCentral(t *testing.T) *fakeCentral {
	// The outage marks are global. Clear them, so that one test cannot
	// change another.
	resetOutages(t)
	f := &fakeCentral{
		t:        t,
		groups:   map[string]*fakeGroup{},
		networks: map[string]*fakeNetwork{},
		members:  map[string]map[string]*fakeMember{},
		accounts: map[string]*fakeAccount{},
		keys:     map[string]*fakeKey{},

		publicNetworks: true,
		errorWindow:    150 * time.Millisecond,
		statusRace:     true,

		roles:    map[string]fakeRole{testAPIKey: roleAdmin},
		deleted:  map[string]time.Time{},
		wasRead:  map[string]bool{},
		inflight: map[string]int{},
		writeSeq: map[string]int{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/org", f.listOrgs)
	mux.HandleFunc("GET /api/v2/network", f.listNetworks)
	mux.HandleFunc("POST /api/v2/user/check-permissions", f.checkPermissions)
	mux.HandleFunc("POST /api/v2/org/{org}/network-group", f.createGroup)
	mux.HandleFunc("GET /api/v2/network-group/{id}", f.getGroup)
	mux.HandleFunc("POST /api/v2/network-group/{id}", f.updateGroup)
	mux.HandleFunc("DELETE /api/v2/network-group/{id}", f.deleteGroup)
	mux.HandleFunc("POST /api/v2/network-group/{id}/network", f.createNetwork)
	mux.HandleFunc("GET /api/v2/network/{id}", f.getNetwork)
	mux.HandleFunc("POST /api/v2/network/{id}", f.updateNetwork)
	mux.HandleFunc("DELETE /api/v2/network/{id}", f.deleteNetwork)
	mux.HandleFunc("GET /api/v2/network/{id}/member/{dev}", f.getMember)
	mux.HandleFunc("POST /api/v2/network/{id}/member/{dev}", f.upsertMember)
	mux.HandleFunc("POST /api/v2/network/{id}/member/{dev}/{action}", f.memberStatus)
	mux.HandleFunc("DELETE /api/v2/network/{id}/member", f.deleteMembers)
	mux.HandleFunc("POST /api/v2/org/{org}/service-account", f.createAccount)
	mux.HandleFunc("GET /api/v2/service-account/{id}", f.getAccount)
	mux.HandleFunc("POST /api/v2/service-account/{id}", f.updateAccount)
	mux.HandleFunc("DELETE /api/v2/service-account/{id}", f.deleteAccount)
	mux.HandleFunc("POST /api/v2/service-account/{id}/api-key", f.createKey)
	mux.HandleFunc("GET /api/v2/api-key/{id}", f.getKey)
	mux.HandleFunc("POST /api/v2/api-key/{id}", f.updateKey)
	mux.HandleFunc("DELETE /api/v2/api-key/{id}", f.deleteKey)
	mux.HandleFunc("GET /api/v2/org/{org}/subscription", f.getSubscription)

	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cb := f.onRequest; cb != nil {
			cb(r.Method, r.URL.Path)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)

		if f.route404 && r.URL.Path != "/api/v2/org" && r.URL.Path != checkPermissionsPath {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "no Route matched with those values"})
			return
		}
		role, ok := f.roleOf(r.Header.Get("Authorization"))
		if !ok {
			f.unauthorized++
			writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "invalid or revoked api key"})
			return
		}
		if !roleAllows(role, r) {
			forbidden(w)
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), roleCtxKey{}, role)))
	}))
	t.Cleanup(f.srv.Close)

	return f
}

// addKey registers an API key secret with a role.
func (f *fakeCentral) addKey(secret string, role fakeRole) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roles[secret] = role
}

// roleOf finds the role of the key in an Authorization header. Keys made
// through the API belong to service accounts with no roles.
func (f *fakeCentral) roleOf(auth string) (fakeRole, bool) {
	secret, found := strings.CutPrefix(auth, "Bearer ")
	if !found {
		return 0, false
	}
	if role, ok := f.roles[secret]; ok {
		return role, true
	}
	if f.issuedKey(secret) {
		return roleNone, true
	}
	return 0, false
}

func (f *fakeCentral) issuedKey(secret string) bool {
	_, ok := f.keys[strings.TrimPrefix(secret, "secret-")]
	return ok && strings.HasPrefix(secret, "secret-")
}

const checkPermissionsPath = "/api/v2/user/check-permissions"

// roleAllows applies the role before the router runs. A key with no role
// may only list (the lists are empty) and check its permissions. A read-only
// key may not write.
func roleAllows(role fakeRole, r *http.Request) bool {
	if r.URL.Path == checkPermissionsPath {
		return true
	}
	switch role {
	case roleNone:
		return r.Method == http.MethodGet && (r.URL.Path == "/api/v2/org" || r.URL.Path == "/api/v2/network")
	case roleReadOnly:
		return r.Method != http.MethodPost && r.Method != http.MethodDelete
	}
	return true
}

func roleFrom(r *http.Request) fakeRole {
	role, _ := r.Context().Value(roleCtxKey{}).(fakeRole)
	return role
}

func (f *fakeCentral) listOrgs(w http.ResponseWriter, r *http.Request) {
	items := []map[string]string{}
	if roleFrom(r) != roleNone {
		items = append(items, map[string]string{"id": testOrgID, "name": "test"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (f *fakeCentral) listNetworks(w http.ResponseWriter, r *http.Request) {
	items := []*fakeNetwork{}
	if roleFrom(r) != roleNone {
		for _, n := range f.networks {
			items = append(items, n)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// permissionNames lists, for each resource type, the permission names that
// Central accepts. Any other name makes the whole call fail with 500.
var permissionNames = map[string][]string{
	"org":           {"createNetworkGroup", "listNetworkGroups", "createServiceAccount", "listServiceAccounts"},
	"network_group": {"createNetwork", "listNetworks"},
}

func (f *fakeCentral) checkPermissions(w http.ResponseWriter, r *http.Request) {
	var req []struct {
		ResourceID   string `json:"resourceId"`
		ResourceType string `json:"resourceType"`
		Permission   string `json:"permission"`
	}
	if !decode(w, r, &req) {
		return
	}
	if f.permCheckFail {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "500 Internal error"})
		return
	}
	role := roleFrom(r)
	out := make([]map[string]any, 0, len(req))
	for _, c := range req {
		if !slices.Contains(permissionNames[c.ResourceType], c.Permission) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "500 Internal error"})
			return
		}
		exists := c.ResourceType == "org" && c.ResourceID == testOrgID
		if c.ResourceType == "network_group" {
			_, exists = f.groups[c.ResourceID]
		}
		allowed := exists && role != roleNone && !(role == roleReadOnly && strings.HasPrefix(c.Permission, "create"))
		out = append(out, map[string]any{
			"resourceId": c.ResourceID, "resourceType": c.ResourceType, "permission": c.Permission, "allowed": allowed,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// missing answers a request for an object that does not exist. Production
// returns 403 for that. For a short time after a delete, it returns 500
// instead if a GET read the object before the delete.
func (f *fakeCentral) missing(w http.ResponseWriter, id string) {
	if at, ok := f.deleted[id]; ok && f.wasRead[id] && time.Since(at) < f.errorWindow {
		f.windowErrors = append(f.windowErrors, f.requests[len(f.requests)-1])
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "500 Internal error"})
		return
	}
	forbidden(w)
}

// memberDown answers 503 and returns true while memberOutage is on. Each
// member write calls it first.
func (f *fakeCentral) memberDown(w http.ResponseWriter) bool {
	if f.memberOutage <= 0 {
		return false
	}
	f.memberOutage--
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": "503 Service Unavailable"})
	return true
}

// markDeleted records the delete time of an object for the error window.
func (f *fakeCentral) markDeleted(id string) {
	f.deleted[id] = time.Now()
}

// failCreate returns true after it answers 500 for a create that Central
// completed. The caller stores the object first.
func (f *fakeCentral) failCreate(w http.ResponseWriter) bool {
	if f.failCreates <= 0 {
		return false
	}
	f.failCreates--
	writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "500 Internal error"})
	return true
}

// memberWrite marks a member write on a network. When statusRace is on, it
// releases the lock for a short time so other writes can overlap. It says
// whether another write on the same network overlapped this one.
//
// The result marks only the earlier of two overlapping writes for sure: a
// write that starts while this one is open always marks this one. The later
// write is marked only if the earlier one is still open when it ends.
func (f *fakeCentral) memberWrite(netID string) bool {
	if !f.statusRace {
		return false
	}
	f.writeSeq[netID]++
	seq := f.writeSeq[netID]
	f.inflight[netID]++
	hold := f.holdWrite
	f.mu.Unlock()
	if hold != nil {
		hold()
	} else {
		time.Sleep(5 * time.Millisecond)
	}
	f.mu.Lock()
	f.inflight[netID]--
	return f.writeSeq[netID] != seq || f.inflight[netID] > 0
}

func (f *fakeCentral) id(n int) string {
	f.nextID++
	return fmt.Sprintf("%0*x", n, f.nextID)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func forbidden(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{"message": "403 Forbidden"})
}

func badRequest(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "message": msg})
}

// decode reads the body strictly, like central-v2's httputils.NewStrictDecoder.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		badRequest(w, "invalid request body: "+err.Error())
		return false
	}
	return true
}

func (f *fakeCentral) createGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string  `json:"name"`
		Description *string `json:"description"`
	}
	if !decode(w, r, &req) {
		return
	}
	g := &fakeGroup{ID: f.id(22), Name: req.Name, Description: deref(req.Description), OrgID: r.PathValue("org")}
	f.groups[g.ID] = g
	if f.failCreate(w) {
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (f *fakeCentral) getGroup(w http.ResponseWriter, r *http.Request) {
	g, ok := f.groups[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	f.wasRead[g.ID] = true
	writeJSON(w, http.StatusOK, g)
}

func (f *fakeCentral) updateGroup(w http.ResponseWriter, r *http.Request) {
	g, ok := f.groups[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Name != nil {
		g.Name = *req.Name
	}
	if req.Description != nil {
		g.Description = *req.Description
	}
	writeJSON(w, http.StatusOK, g)
}

func (f *fakeCentral) deleteGroup(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := f.groups[id]; !ok {
		f.missing(w, id)
		return
	}
	delete(f.groups, id)
	f.markDeleted(id)
	for nid, n := range f.networks {
		if n.NetworkGroupID == id {
			delete(f.networks, nid)
			delete(f.members, nid)
			f.markDeleted(nid)
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "network group deleted"})
}

func (f *fakeCentral) createNetwork(w http.ResponseWriter, r *http.Request) {
	groupID := r.PathValue("id")
	if _, ok := f.groups[groupID]; !ok {
		f.missing(w, groupID)
		return
	}
	var req struct {
		Name        string          `json:"name"`
		Description *string         `json:"description"`
		Config      json.RawMessage `json:"config"`
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.Config) > 0 {
		// The provider never sends a create config: Central requires every
		// field when one is present.
		badRequest(w, "fake: config on create is not supported")
		return
	}
	n := &fakeNetwork{
		ID: f.id(16), Name: req.Name, Description: deref(req.Description), NetworkGroupID: groupID,
		Kind: "v1", CreationTime: fakeTime, LastModified: fakeTime,
		Config: fakeNetConfig{
			DNS:                 fakeDNS{Servers: []string{}},
			EnableBroadcast:     true,
			V4Subnet:            "10.147.20.0/24",
			V4IpAssignmentPools: []fakeRange{{Start: "10.147.20.1", End: "10.147.20.254"}},
			V6IpAssignmentPools: []fakeRange{},
			MTU:                 2800,
			MulticastLimit:      32,
			Private:             true,
			Routes:              []fakeRoute{},
			V4AssignmentMode:    map[string]bool{"zt": true},
			V6AssignmentMode:    map[string]bool{"zt": false, "6plane": false, "rfc4193": false},
		},
	}
	f.networks[n.ID] = n
	f.members[n.ID] = map[string]*fakeMember{}
	if f.failCreate(w) {
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (f *fakeCentral) getNetwork(w http.ResponseWriter, r *http.Request) {
	n, ok := f.networks[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	f.wasRead[n.ID] = true
	writeJSON(w, http.StatusOK, n)
}

func (f *fakeCentral) updateNetwork(w http.ResponseWriter, r *http.Request) {
	n, ok := f.networks[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	body, _ := readAll(r)

	var req struct {
		Name        *string         `json:"name"`
		Description *string         `json:"description"`
		Config      json.RawMessage `json:"config"`
	}
	if err := strictUnmarshal(body, &req); err != nil {
		badRequest(w, err.Error())
		return
	}

	if len(req.Config) > 0 {
		// Validate the shape Central's validator enforces before merging.
		var check struct {
			DNS *struct {
				Domain  string    `json:"domain"`
				Servers *[]string `json:"servers"`
			} `json:"dns"`
			Routes []fakeRoute `json:"routes"`
		}
		_ = json.Unmarshal(req.Config, &check)
		if check.DNS != nil && check.DNS.Servers == nil {
			badRequest(w, "dns.servers is required")
			return
		}
		for _, rt := range check.Routes {
			if rt.Via == "" {
				badRequest(w, "routes.via is required")
				return
			}
		}

		merged := n.Config
		if err := strictUnmarshal(req.Config, &merged); err != nil {
			badRequest(w, err.Error())
			return
		}
		if !merged.EnableBroadcast && merged.MulticastLimit != 0 {
			badRequest(w, "multicastLimit must be 0 when enableBroadcast is false")
			return
		}
		if n.Config.Private && !merged.Private && !f.publicNetworks {
			writeJSON(w, http.StatusPaymentRequired, map[string]string{"message": "402 Payment Required"})
			return
		}
		n.Config = merged
	}
	if req.Name != nil {
		n.Name = *req.Name
	}
	if req.Description != nil {
		n.Description = *req.Description
	}
	writeJSON(w, http.StatusOK, n)
}

func (f *fakeCentral) deleteNetwork(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := f.networks[id]; !ok {
		f.missing(w, id)
		return
	}
	delete(f.networks, id)
	delete(f.members, id)
	f.markDeleted(id)
	writeJSON(w, http.StatusOK, map[string]string{"message": "network deleted"})
}

func (f *fakeCentral) member(w http.ResponseWriter, r *http.Request) (*fakeNetwork, *fakeMember, bool) {
	n, ok := f.networks[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return nil, nil, false
	}
	return n, f.members[n.ID][r.PathValue("dev")], true
}

func (f *fakeCentral) getMember(w http.ResponseWriter, r *http.Request) {
	_, m, ok := f.member(w, r)
	if !ok {
		return
	}
	if m == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 4101, "message": "unknown network member"})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (f *fakeCentral) upsertMember(w http.ResponseWriter, r *http.Request) {
	if f.memberDown(w) {
		return
	}
	f.memberWrite(r.PathValue("id"))
	if f.failUpserts > 0 {
		f.failUpserts--
		badRequest(w, "fake: member upsert failed")
		return
	}
	n, m, ok := f.member(w, r)
	if !ok {
		return
	}
	var req struct {
		Name            *string   `json:"name"`
		Description     *string   `json:"description"`
		ActiveBridge    *bool     `json:"activeBridge"`
		NoAutoAssignIPs *bool     `json:"noAutoAssignIps"`
		IPv4            *[]string `json:"ipv4Assignments"`
		IPv6            *[]string `json:"ipv6Assignments"`
	}
	if !decode(w, r, &req) {
		return
	}
	if m == nil {
		m = &fakeMember{
			DeviceID: r.PathValue("dev"), NetworkID: n.ID, Status: "not_authorized",
			IPv4: []string{}, IPv6: []string{}, CreationTime: fakeTime, LastModified: fakeTime,
		}
		f.members[n.ID][m.DeviceID] = m
	}
	if req.Name != nil {
		m.Name = *req.Name
	}
	if req.Description != nil {
		m.Description = *req.Description
	}
	if req.ActiveBridge != nil {
		m.ActiveBridge = *req.ActiveBridge
	}
	if req.NoAutoAssignIPs != nil {
		m.NoAutoAssignIPs = *req.NoAutoAssignIPs
	}
	if req.IPv4 != nil {
		m.IPv4 = *req.IPv4
	}
	if req.IPv6 != nil {
		m.IPv6 = *req.IPv6
	}
	f.autoAssign(n, m)
	writeJSON(w, http.StatusOK, m)
}

// autoAssign gives an authorized member with no address the first pool
// address, the way the controller does.
func (f *fakeCentral) autoAssign(n *fakeNetwork, m *fakeMember) {
	if m.Status == "authorized" && !m.NoAutoAssignIPs && len(m.IPv4) == 0 && len(n.Config.V4IpAssignmentPools) > 0 {
		m.IPv4 = []string{n.Config.V4IpAssignmentPools[0].Start}
	}
}

func (f *fakeCentral) memberStatus(w http.ResponseWriter, r *http.Request) {
	if f.memberDown(w) {
		return
	}
	overlapped := f.memberWrite(r.PathValue("id"))
	if f.failStatus != 0 {
		writeJSON(w, f.failStatus, map[string]string{"message": http.StatusText(f.failStatus)})
		return
	}
	n, m, ok := f.member(w, r)
	if !ok {
		return
	}
	if m == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 4101, "message": "unknown network member"})
		return
	}
	if f.stuckStatus || overlapped {
		writeJSON(w, http.StatusOK, m)
		return
	}
	switch r.PathValue("action") {
	case "authorize":
		m.Status = "authorized"
	case "de-authorize":
		m.Status = "not_authorized"
	case "reject":
		m.Status = "rejected"
	default:
		http.NotFound(w, r)
		return
	}
	f.autoAssign(n, m)
	writeJSON(w, http.StatusOK, m)
}

func (f *fakeCentral) deleteMembers(w http.ResponseWriter, r *http.Request) {
	if f.memberDown(w) {
		return
	}
	n, ok := f.networks[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	var req []struct {
		DeviceID string `json:"deviceId"`
	}
	if !decode(w, r, &req) {
		return
	}
	for _, d := range req {
		delete(f.members[n.ID], d.DeviceID)
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "members deleted"})
}

func (f *fakeCentral) createAccount(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("org")
	var req struct {
		ID          string  `json:"id"`
		Name        string  `json:"name"`
		Description *string `json:"description"`
	}
	if !decode(w, r, &req) {
		return
	}
	suffix := "@org-" + org + ".ztsa"
	slug, found := strings.CutSuffix(req.ID, suffix)
	if !found {
		badRequest(w, "id must be <slug>"+suffix)
		return
	}
	if n := utf8.RuneCountInString(slug); n < 2 || n > 32 {
		badRequest(w, "slug must have 2 to 32 characters")
		return
	}
	// Central stores the slug in lower case.
	id := strings.ToLower(slug) + suffix
	a := &fakeAccount{ID: id, Name: req.Name, Description: deref(req.Description), OrgID: org,
		APIKeys: []any{}, CreationTime: fakeTime, LastModified: fakeTime}
	f.accounts[a.ID] = a
	if f.failCreate(w) {
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (f *fakeCentral) getAccount(w http.ResponseWriter, r *http.Request) {
	a, ok := f.accounts[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	writeJSON(w, http.StatusOK, f.withKeys(a))
}

// withKeys returns a copy of the account that lists its API keys, as
// Central does in GET service-account/{id}. The list does not show secrets.
func (f *fakeCentral) withKeys(a *fakeAccount) *fakeAccount {
	out := *a
	out.APIKeys = []any{}
	ids := make([]string, 0, len(f.keys))
	for id, k := range f.keys {
		if k.ServiceAccountID == a.ID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		out.APIKeys = append(out.APIKeys, f.keys[id])
	}
	return &out
}

func (f *fakeCentral) updateAccount(w http.ResponseWriter, r *http.Request) {
	a, ok := f.accounts[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Name != nil {
		a.Name = *req.Name
	}
	if req.Description != nil {
		a.Description = *req.Description
	}
	writeJSON(w, http.StatusOK, a)
}

func (f *fakeCentral) deleteAccount(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := f.accounts[id]; !ok {
		f.missing(w, id)
		return
	}
	delete(f.accounts, id)
	f.markDeleted(id)
	for kid, k := range f.keys {
		if k.ServiceAccountID == id {
			delete(f.keys, kid)
			f.markDeleted(kid)
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "service account deleted"})
}

func (f *fakeCentral) createKey(w http.ResponseWriter, r *http.Request) {
	sa := r.PathValue("id")
	if _, ok := f.accounts[sa]; !ok {
		f.missing(w, sa)
		return
	}
	var req struct {
		Description *string `json:"description"`
		Expires     string  `json:"expires"`
	}
	if !decode(w, r, &req) {
		return
	}
	exp, err := time.Parse(time.RFC3339, req.Expires)
	if err != nil {
		badRequest(w, "expires: "+err.Error())
		return
	}
	k := &fakeKey{ID: f.id(22), ServiceAccountID: sa, Description: deref(req.Description),
		Expires: exp.UTC().Truncate(time.Microsecond).Format(keyTimeLayout), CreationTime: fakeTime, LastModified: fakeTime}
	f.keys[k.ID] = k
	if f.failCreate(w) {
		return
	}
	created := *k
	created.Key = "secret-" + k.ID
	writeJSON(w, http.StatusOK, created)
}

func (f *fakeCentral) getKey(w http.ResponseWriter, r *http.Request) {
	if f.forbidKeyRead {
		forbidden(w)
		return
	}
	k, ok := f.keys[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	f.wasRead[k.ID] = true
	writeJSON(w, http.StatusOK, k)
}

func (f *fakeCentral) updateKey(w http.ResponseWriter, r *http.Request) {
	k, ok := f.keys[r.PathValue("id")]
	if !ok {
		f.missing(w, r.PathValue("id"))
		return
	}
	var req struct {
		Description *string `json:"description"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Description != nil {
		k.Description = *req.Description
	}
	writeJSON(w, http.StatusOK, k)
}

func (f *fakeCentral) deleteKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := f.keys[id]; !ok {
		f.missing(w, id)
		return
	}
	delete(f.keys, id)
	f.markDeleted(id)
	writeJSON(w, http.StatusOK, map[string]string{"message": "api key deleted"})
}

func (f *fakeCentral) getSubscription(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"entitlements": map[string]any{
			"publicNetworks": map[string]any{"value": f.publicNetworks, "kind": "boolean"},
		},
	})
}

func readAll(r *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(r.Body)
	return buf.Bytes(), err
}

func strictUnmarshal(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// lock runs fn with the fake's state locked, for tests that change it
// behind Terraform's back.
func (f *fakeCentral) lock(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}
