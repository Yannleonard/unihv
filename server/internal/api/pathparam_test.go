package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/gtek-it/castor/server/internal/authz"
	"github.com/gtek-it/castor/server/internal/vprovider"
)

// TestPathParamDecoding pins down what a handler reads from a URL parameter for
// every way a client can write an id on the wire, through a real chi router and
// a real HTTP request line (so net/url decides RawPath exactly as in production).
func TestPathParamDecoding(t *testing.T) {
	var got map[string]string
	r := chi.NewRouter()
	r.Route("/api/v1", func(api chi.Router) {
		api.Get("/vm/providers/{providerID}/vms/{vmID}/snapshots/{snapID}", func(w http.ResponseWriter, req *http.Request) {
			got = map[string]string{
				"providerID": pathParam(req, "providerID"),
				"vmID":       pathParam(req, "vmID"),
				"snapID":     pathParam(req, "snapID"),
				"missing":    pathParam(req, "missing"),
			}
		})
	})
	ts := httptest.NewServer(r)
	defer ts.Close()

	for _, tc := range []struct {
		name string
		// the three segments exactly as written on the request line
		pid, vm, snap             string
		wantPID, wantVM, wantSnap string
	}{
		{"plain", "kvm-1", "vm-1", "s1", "kvm-1", "vm-1", "s1"},
		{"xen opaque ref, colon encoded", "xen", "OpaqueRef%3A8f2c-1a54", "OpaqueRef%3Asnap", "xen", "OpaqueRef:8f2c-1a54", "OpaqueRef:snap"},
		{"xen opaque ref, colon literal", "xen", "OpaqueRef:8f2c-1a54", "s", "xen", "OpaqueRef:8f2c-1a54", "s"},
		{"file path id, slashes encoded", "kvm", "%2Fvar%2Flib%2Flibvirt%2Fimages%2Fa.qcow2", "s", "kvm", "/var/lib/libvirt/images/a.qcow2", "s"},
		{"space encoded", "kvm", "my%20vm", "snap%20one", "kvm", "my vm", "snap one"},
		{"hyper-v path", "hv", "C%3A%5CVMs%5Cweb%2001%5Cdisk.vhdx", "s", "hv", `C:\VMs\web 01\disk.vhdx`, "s"},
		{"literal percent, canonical encoding", "kvm", "100%25", "s", "kvm", "100%", "s"},
		{"literal percent next to an encoded colon", "kvm", "a%3Ab%2525", "s", "kvm", "a:b%25", "s"},
		{"plus is not a space in a path", "kvm", "a+b", "s", "kvm", "a+b", "s"},
		{"unicode", "kvm", "caf%C3%A9", "s", "kvm", "café", "s"},
		{"provider id encoded too", "xen%3Apool%2F1", "vm%201", "s", "xen:pool/1", "vm 1", "s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got = nil
			req, err := http.NewRequest(http.MethodGet, ts.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			// Opaque keeps the request line byte for byte as the client wrote it.
			req.URL.Opaque = "/api/v1/vm/providers/" + tc.pid + "/vms/" + tc.vm + "/snapshots/" + tc.snap
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != 200 || got == nil {
				t.Fatalf("route not matched: status %d", resp.StatusCode)
			}
			if got["providerID"] != tc.wantPID || got["vmID"] != tc.wantVM || got["snapID"] != tc.wantSnap {
				t.Errorf("params = %q / %q / %q, want %q / %q / %q",
					got["providerID"], got["vmID"], got["snapID"], tc.wantPID, tc.wantVM, tc.wantSnap)
			}
			if got["missing"] != "" {
				t.Errorf("missing param = %q", got["missing"])
			}
		})
	}

	// An id round-trips whatever characters it holds when the client encodes it
	// the way browsers (encodeURIComponent) and Go (url.PathEscape) do.
	for _, id := range []string{"OpaqueRef:abc", "/a/b c.qcow2", "50%", "a%2Fb", "x y:z/w%", `C:\VMs\a b.vhdx`, "é/ü"} {
		got = nil
		req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
		req.URL.Opaque = "/api/v1/vm/providers/p/vms/" + url.PathEscape(id) + "/snapshots/s"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got == nil || got["vmID"] != id {
			t.Errorf("round trip of %q (wire %q) = %q", id, url.PathEscape(id), got["vmID"])
		}
	}
}

// TestVMRoutesDecodeIDs drives the real router: ids holding ':' '/' and spaces,
// percent-encoded by the client, reach the provider decoded instead of 404ing.
func TestVMRoutesDecodeIDs(t *testing.T) {
	e := newRFBTestEnv(t)
	cookies, csrf := adminLogin(t, e.testEnv)
	hv := &idRecorderHV{consoleHV: newKVMConsoleHV("xen:pool/1", newFakeRFB(t, ""), "")}
	e.srv.vreg.Register(hv)

	const vmID = "OpaqueRef:vm/one two"
	base := "http://" + e.ts.Listener.Addr().String() + "/api/v1/vm/providers/" + url.PathEscape("xen:pool/1") + "/vms/" + url.PathEscape(vmID)

	do := func(method, rawURL string) int {
		req, _ := http.NewRequest(method, rawURL, nil)
		u, _ := url.Parse(rawURL)
		req.URL.Opaque = u.EscapedPath()
		req.Host = e.host
		req.Header.Set("Origin", e.origin)
		req.Header.Set("Cookie", cookieHeader(cookies))
		if method != http.MethodGet {
			req.Header.Set(authz.CSRFHeaderName, csrf)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := do(http.MethodGet, base); code != 200 {
		t.Errorf("GET vm = %d", code)
	}
	if code := do(http.MethodGet, base+"/snapshots"); code != 200 {
		t.Errorf("GET snapshots = %d", code)
	}
	if code := do(http.MethodPost, base+"/power/stop"); code != 200 && code != 202 {
		t.Errorf("POST power/stop = %d", code)
	}
	if code := do(http.MethodGet, base+"/console"); code != 200 {
		t.Errorf("GET console = %d", code)
	}
	hv.mu.Lock()
	defer hv.mu.Unlock()
	for _, id := range hv.gotVMs {
		if id != vmID {
			t.Errorf("provider received VM id %q, want %q", id, vmID)
		}
	}
	if len(hv.gotVMs) != 4 {
		t.Errorf("provider calls = %q, want GetVM, ListSnapshots, PowerOp and Console", hv.gotVMs)
	}
}

// idRecorderHV records the VM id each provider call received.
type idRecorderHV struct{ *consoleHV }

func (h *idRecorderHV) record(id string) {
	h.mu.Lock()
	h.gotVMs = append(h.gotVMs, id)
	h.mu.Unlock()
}

func (h *idRecorderHV) GetVM(_ context.Context, id string) (*vprovider.VMDetail, error) {
	h.record(id)
	return &vprovider.VMDetail{VM: vprovider.VM{ID: id, Name: "recorded"}}, nil
}

func (h *idRecorderHV) ListSnapshots(_ context.Context, id string) ([]vprovider.Snapshot, error) {
	h.record(id)
	return []vprovider.Snapshot{}, nil
}

func (h *idRecorderHV) PowerOp(_ context.Context, id string, _ vprovider.PowerOp) (*vprovider.Task, error) {
	h.record(id)
	return &vprovider.Task{ID: "t1", Kind: "powerOp", EntityID: id, State: vprovider.TaskSucceeded}, nil
}
