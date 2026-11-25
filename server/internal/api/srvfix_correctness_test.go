package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/cache"
	"github.com/gtek-it/castor/server/internal/store"
	"github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// TestStoreNotFoundIs404: a missing row must be a 404, never a generic 500, on
// the pool / VM-backup / replication / alarm / storage-backend surfaces.
func TestStoreNotFoundIs404(t *testing.T) {
	e := newTestEnv(t)
	cookies, csrf := adminLogin(t, e)
	for _, c := range []struct{ method, path string }{
		{http.MethodPut, "/api/v1/vm/pools/nope"},
		{http.MethodDelete, "/api/v1/vm/pools/nope"},
		{http.MethodDelete, "/api/v1/vm-backups/nope"},
		{http.MethodPost, "/api/v1/vm-backups/nope/restore"},
		{http.MethodDelete, "/api/v1/vm-backup-policies/nope"},
		{http.MethodPost, "/api/v1/vm-backup-policies/nope/run"},
		{http.MethodGet, "/api/v1/replication/policies/nope"},
		{http.MethodDelete, "/api/v1/replication/policies/nope"},
		{http.MethodPost, "/api/v1/replication/policies/nope/run"},
		{http.MethodPost, "/api/v1/replication/policies/nope/failover"},
		{http.MethodDelete, "/api/v1/alarms/definitions/nope"},
		{http.MethodDelete, "/api/v1/alarms/channels/nope"},
		{http.MethodDelete, "/api/v1/storage/backends/nope"},
	} {
		var body any
		if c.method == http.MethodPut || c.method == http.MethodPost {
			body = map[string]any{"targetProviderId": "test-kvm"}
		}
		rec := e.do(t, c.method, c.path, body, cookies, csrf)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d want 404 (%s)", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

// TestWriteErrorMapsRawStoreNotFound pins the root fix: authz.WriteError turns a
// raw (or wrapped) store.ErrNotFound into the 404 envelope.
func TestWriteErrorMapsRawStoreNotFound(t *testing.T) {
	e := newTestEnv(t)
	_ = e
	if got := mapError(fmt.Errorf("lookup: %w", store.ErrNotFound)); got != authz.ErrNotFound {
		t.Errorf("mapError(wrapped not found) = %v", got)
	}
}

func TestResourcePoolUpdateAndMembers(t *testing.T) {
	e := newTestEnv(t)
	e.srv.vreg.Register(sim.New("tmp-kvm"))
	cookies, csrf := adminLogin(t, e)

	rec := e.do(t, http.MethodPost, "/api/v1/vm/pools", map[string]any{"name": "gold", "providerId": "tmp-kvm", "cpuShares": 100}, cookies, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pool = %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"memberVmIds":[`) {
		t.Errorf("memberVmIds must be an array: %s", rec.Body.String())
	}
	id, _ := decodeBody(t, rec)["id"].(string)

	// A rename is refused explicitly (it used to answer 200 and ignore the name).
	rec = e.do(t, http.MethodPut, "/api/v1/vm/pools/"+id, map[string]any{"name": "platinum", "cpuShares": 200}, cookies, csrf)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "renamed") {
		t.Fatalf("rename = %d want 422 (%s)", rec.Code, rec.Body.String())
	}
	// Same name (or none) + new budget is applied.
	rec = e.do(t, http.MethodPut, "/api/v1/vm/pools/"+id, map[string]any{"name": "gold", "cpuShares": 200}, cookies, csrf)
	if rec.Code != http.StatusOK || decodeBody(t, rec)["cpuShares"].(float64) != 200 {
		t.Fatalf("update = %d (%s)", rec.Code, rec.Body.String())
	}

	// Provider gone: members are UNKNOWN -> [] plus an explicit membersError.
	e.srv.vreg.Deregister("tmp-kvm")
	rec = e.do(t, http.MethodGet, "/api/v1/vm/pools", nil, cookies, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list pools = %d (%s)", rec.Code, rec.Body.String())
	}
	pools := decodeAny(t, rec).([]any)
	p0 := pools[0].(map[string]any)
	if ids, ok := p0["memberVmIds"].([]any); !ok || len(ids) != 0 {
		t.Errorf("memberVmIds = %#v want []", p0["memberVmIds"])
	}
	if msg, _ := p0["membersError"].(string); !strings.Contains(msg, "not connected") {
		t.Errorf("membersError = %q", msg)
	}
}

func TestV2VStartValidatesAndJobsShape(t *testing.T) {
	e := newTestEnv(t)
	e.srv.vreg.Register(sim.New("test-kvm2")) // same family: no disk conversion needed
	cookies, csrf := adminLogin(t, e)

	// Empty job list is [] (never null).
	rec := e.do(t, http.MethodGet, "/api/v1/v2v/jobs", nil, cookies, "")
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty /v2v/jobs = %q want []", rec.Body.String())
	}

	// Missing fields, unknown provider -> 422, no job created.
	for _, body := range []map[string]any{
		{},
		{"sourceProviderId": "ghost", "sourceVmId": "vm-1", "targetProviderId": "test-kvm2"},
		{"sourceProviderId": "test-kvm", "sourceVmId": "vm-1", "targetProviderId": "ghost"},
	} {
		rec = e.do(t, http.MethodPost, "/api/v1/v2v/migrate", body, cookies, csrf)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("start %v = %d want 422 (%s)", body, rec.Code, rec.Body.String())
		}
	}
	// Blocking pre-flight issues -> 422 carrying them.
	rec = e.do(t, http.MethodPost, "/api/v1/v2v/migrate", map[string]any{
		"sourceProviderId": "test-kvm", "sourceVmId": "no-such-vm", "targetProviderId": "test-kvm2",
	}, cookies, csrf)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("start with unknown VM = %d want 422 (%s)", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	issues, _ := body["issues"].([]any)
	if len(issues) == 0 || !strings.Contains(fmt.Sprint(issues), "source VM not found") {
		t.Fatalf("issues = %v (%s)", issues, rec.Body.String())
	}
	if errCode(t, body) != "validation_failed" {
		t.Errorf("code = %q", errCode(t, body))
	}
	if got := e.srv.migEng.List(); len(got) != 0 {
		t.Fatalf("a job was created by a refused start: %+v", got)
	}

	// Pre-flight of a valid request: issues is [] and the converter flag is present.
	valid := map[string]any{"sourceProviderId": "test-kvm", "sourceVmId": "vm-3", "targetProviderId": "test-kvm2"}
	rec = e.do(t, http.MethodPost, "/api/v1/v2v/preflight", valid, cookies, csrf)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"issues":[]`) ||
		!strings.Contains(rec.Body.String(), `"converterAvailable":true`) {
		t.Fatalf("preflight = %d (%s)", rec.Code, rec.Body.String())
	}

	// A valid start creates a job that lists both provider ids.
	rec = e.do(t, http.MethodPost, "/api/v1/v2v/migrate", valid, cookies, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid start = %d (%s)", rec.Code, rec.Body.String())
	}
	id, _ := decodeBody(t, rec)["id"].(string)
	deadline := time.Now().Add(10 * time.Second)
	for {
		rec = e.do(t, http.MethodGet, "/api/v1/v2v/jobs/"+id, nil, cookies, "")
		j := decodeBody(t, rec)
		if j["phase"] == "done" {
			if j["sourceProviderId"] != "test-kvm" || j["targetProviderId"] != "test-kvm2" || j["targetVmId"] == nil {
				t.Fatalf("job = %v", j)
			}
			break
		}
		if j["phase"] == "failed" || time.Now().After(deadline) {
			t.Fatalf("job did not complete: %v", j)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReplicationRetainAndRestore(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	e.srv.vreg.Register(sim.New("test-kvm2"))
	cookies, csrf := adminLogin(t, e)

	// Empty list is [].
	if rec := e.do(t, http.MethodGet, "/api/v1/replication/policies", nil, cookies, ""); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty policies = %q", rec.Body.String())
	}
	base := map[string]any{
		"name": "dr", "sourceProviderId": "test-kvm", "sourceVmId": "vm-1",
		"targetProviderId": "test-kvm2", "intervalSeconds": 600, "enabled": false,
	}
	// retain > 1 is refused explicitly (it was stored and never honoured).
	withRetain := map[string]any{}
	for k, v := range base {
		withRetain[k] = v
	}
	withRetain["retain"] = 5
	rec := e.do(t, http.MethodPost, "/api/v1/replication/policies", withRetain, cookies, csrf)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "retain is not supported") {
		t.Fatalf("retain=5 = %d want 422 (%s)", rec.Code, rec.Body.String())
	}
	rec = e.do(t, http.MethodPost, "/api/v1/replication/policies", base, cookies, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", rec.Code, rec.Body.String())
	}
	created := decodeBody(t, rec)
	id, _ := created["id"].(string)
	if created["retain"].(float64) != 1 {
		t.Errorf("retain = %v want 1", created["retain"])
	}
	if strings.Contains(rec.Body.String(), "0001-01-01") {
		t.Errorf("zero time serialized: %s", rec.Body.String())
	}

	// Simulate a restart after a successful cycle: the engine forgets the policy,
	// the store still has the summary, and the boot loader must restore it.
	if err := e.st.UpdateReplicationPolicyState(ctx, id, "idle", "", "replica-42", 1_700_000_000); err != nil {
		t.Fatalf("UpdateReplicationPolicyState: %v", err)
	}
	e.srv.replEng.Remove(id)
	e.srv.LoadReplicationPolicies(ctx)
	t.Cleanup(e.srv.replEng.Stop)

	rec = e.do(t, http.MethodGet, "/api/v1/replication/policies/"+id, nil, cookies, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d (%s)", rec.Code, rec.Body.String())
	}
	state, _ := decodeBody(t, rec)["state"].(map[string]any)
	if state == nil || state["replicaVmId"] != "replica-42" || state["lastSyncAt"] != "2023-11-14T22:13:20Z" {
		t.Fatalf("state after restart = %v", state)
	}
}

func TestProvidersHideCapabilitiesWithoutEngine(t *testing.T) {
	e := newTestEnv(t)
	e.srv.reg.Register(&roProvider{}) // swarm kind, advertises "readonly"
	cookies, _ := adminLogin(t, e)

	get := func() providerView {
		t.Helper()
		rec := e.do(t, http.MethodGet, "/api/v1/providers", nil, cookies, "")
		var provs []providerView
		if err := json.Unmarshal(rec.Body.Bytes(), &provs); err != nil || len(provs) != 1 {
			t.Fatalf("providers: %v (%s)", err, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"capabilities":[`) {
			t.Fatalf("capabilities must be an array: %s", rec.Body.String())
		}
		return provs[0]
	}
	if p := get(); !p.Available || len(p.Capabilities) == 0 {
		t.Fatalf("engine connected: %+v", p)
	}
	e.srv.manager.Store().SetEngineStateForTest(cache.HostID, cache.EngineState{Connected: false})
	p := get()
	if p.Available || len(p.Capabilities) != 0 || p.Message == "" {
		t.Fatalf("engine not connected: %+v (want available=false, no capabilities, a message)", p)
	}
}

func TestEngineUnreachableIs503(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
	for _, err := range []error{dial, fmt.Errorf("list containers: %w", dial)} {
		ae, ok := mapError(err).(*authz.APIError)
		if !ok || ae.Status != http.StatusServiceUnavailable || ae.Code != "container_engine_unreachable" {
			t.Fatalf("mapError(%v) = %#v want 503 container_engine_unreachable", err, mapError(err))
		}
	}
	if ae := mapError(errors.New("boom")).(*authz.APIError); ae.Status != http.StatusInternalServerError {
		t.Errorf("unrelated error must stay a 500, got %d", ae.Status)
	}
	// Logged once per outage: the flag flips on the first error and resets when the
	// engine is seen connected again.
	noteEngineReachable()
	_ = mapError(dial)
	if !engineReach.down {
		t.Fatal("outage not recorded")
	}
	noteEngineReachable()
	if engineReach.down {
		t.Fatal("outage not cleared")
	}
}

func TestSANBackendFailsClearlyOnWrongProvider(t *testing.T) {
	e := newTestEnv(t)
	e.srv.vreg.Register(sim.New("test-hv", sim.WithKind(vprovider.KindHyperV)))
	cookies, csrf := adminLogin(t, e)
	for providerID, want := range map[string]string{
		"ghost":    "is not connected",
		"test-hv":  "needs a KVM provider",
		"test-kvm": "does not", // KVM, but this provider exposes no libvirt endpoint
	} {
		rec := e.do(t, http.MethodPost, "/api/v1/storage/backends/test", map[string]any{
			"name": "nas", "type": "nfs", "endpoint": "nas.lab.local", "target": "/export/vm", "providerId": providerID,
		}, cookies, csrf)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), want) ||
			!strings.Contains(rec.Body.String(), providerID) {
			t.Errorf("providerId=%s: %d %s (want 422 mentioning %q)", providerID, rec.Code, rec.Body.String(), want)
		}
	}
}

func TestTaskJSONOmitsZeroFinishedAt(t *testing.T) {
	running := &vprovider.Task{ID: "t1", State: vprovider.TaskRunning, StartedAt: time.Unix(1_700_000_000, 0).UTC()}
	b, _ := json.Marshal(jsonView(running))
	if strings.Contains(string(b), "finishedAt") || !strings.Contains(string(b), `"id":"t1"`) {
		t.Errorf("running task JSON = %s", b)
	}
	done := *running
	done.FinishedAt = time.Unix(1_700_000_100, 0).UTC()
	b, _ = json.Marshal(jsonView(&done))
	if !strings.Contains(string(b), `"finishedAt":"2023-11-14T22:15:00Z"`) {
		t.Errorf("finished task JSON = %s", b)
	}
	if v := jsonView(map[string]int{"a": 1}); fmt.Sprint(v) != "map[a:1]" {
		t.Errorf("non-task values must pass through: %v", v)
	}
}
