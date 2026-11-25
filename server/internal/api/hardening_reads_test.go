package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gtek-it/castor/server/internal/vprovider"
)

// TestVMReadsAnswer200WhenInformationIsUnavailable: the reads the VM pages poll
// during normal browsing must not answer 405/409/422 just because the
// information does not exist for that VM/hypervisor. They answer 200 with an
// empty body explicitly flagged unavailable — and never invent data. Real
// failures (unknown VM, unreachable hypervisor) keep their error status.
func TestVMReadsAnswer200WhenInformationIsUnavailable(t *testing.T) {
	e := newTestEnv(t)
	cookies, _ := adminLogin(t, e)

	// "bare": a hypervisor with no optional capability and no optional interface.
	bare := &fakeHV{id: "hv-bare"}
	e.srv.vreg.Register(bare)
	// "guest": implements the guest-agent contract and advertises it.
	guest := &fakeHVGuest{fakeHV: &fakeHV{id: "hv-guest", caps: vprovider.CapGuestAgent | vprovider.CapTemplates}}
	e.srv.vreg.Register(guest)

	get := func(path string) (int, string, http.Header) {
		rec := e.do(t, http.MethodGet, "/api/v1/vm/providers/"+path, nil, cookies, "")
		return rec.Code, strings.TrimSpace(rec.Body.String()), rec.Header()
	}

	t.Run("guest info", func(t *testing.T) {
		cases := []struct {
			name       string
			path       string
			gi         *vprovider.GuestInfo
			err        error
			status     int
			available  bool
			connected  bool
			reasonHas  string
			hostname   string
			bodyHasNot string
		}{
			{name: "provider without guest-agent support", path: "hv-bare/vms/v1/guest", status: 200, reasonHas: "does not expose guest-agent"},
			{name: "stopped VM (conflict)", path: "hv-guest/vms/v1/guest", err: fmt.Errorf("%w: the VM is powered off", vprovider.ErrConflict),
				status: 200, reasonHas: "the VM is powered off"},
			{name: "not applicable (invalid spec)", path: "hv-guest/vms/v1/guest", err: vprovider.ErrInvalidSpec, status: 200, reasonHas: "Not available for this VM."},
			{name: "unsupported at runtime", path: "hv-guest/vms/v1/guest", err: vprovider.ErrUnsupported, status: 200, reasonHas: "Not supported"},
			{name: "agent not running (soft state from the provider)", path: "hv-guest/vms/v1/guest",
				gi: &vprovider.GuestInfo{AgentConnected: false, Note: "qemu-guest-agent not connected"}, status: 200, available: true},
			{name: "agent answering", path: "hv-guest/vms/v1/guest",
				gi: &vprovider.GuestInfo{AgentConnected: true, Hostname: "web01", IPAddresses: []string{"10.0.0.9"}}, status: 200, available: true, connected: true, hostname: "web01"},
			{name: "unknown VM stays 404", path: "hv-guest/vms/nope/guest", err: vprovider.ErrNotFound, status: 404},
			{name: "unreachable hypervisor stays 503", path: "hv-guest/vms/v1/guest", err: fmt.Errorf("dial: %w", syscall.ECONNREFUSED), status: 503},
			{name: "hypervisor failure stays 502", path: "hv-guest/vms/v1/guest", err: errors.New("libvirt: internal error"), status: 502},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				guest.gi, guest.giErr = tc.gi, tc.err
				rec := e.do(t, http.MethodGet, "/api/v1/vm/providers/"+tc.path, nil, cookies, "")
				if rec.Code != tc.status {
					t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.status, rec.Body.String())
				}
				if tc.status != 200 {
					return
				}
				body := decodeBody(t, rec)
				if body["available"] != tc.available || body["agentConnected"] != tc.connected {
					t.Errorf("available=%v agentConnected=%v, want %v/%v (%s)", body["available"], body["agentConnected"], tc.available, tc.connected, rec.Body.String())
				}
				reason, _ := body["unavailableReason"].(string)
				if tc.reasonHas != "" && !strings.Contains(reason, tc.reasonHas) {
					t.Errorf("unavailableReason = %q, want it to contain %q", reason, tc.reasonHas)
				}
				if tc.available && reason != "" {
					t.Errorf("available answer must not carry a reason: %q", reason)
				}
				if h, _ := body["hostname"].(string); h != tc.hostname {
					t.Errorf("hostname = %q, want %q", h, tc.hostname)
				}
				if !tc.available {
					// Nothing may be invented for an unavailable guest.
					for _, k := range []string{"hostname", "os", "ipAddresses"} {
						if _, present := body[k]; present {
							t.Errorf("unavailable guest answer carries %q: %s", k, rec.Body.String())
						}
					}
				}
			})
		}
	})

	t.Run("metrics", func(t *testing.T) {
		sample := vprovider.MetricSample{Timestamp: time.Unix(1700000000, 0).UTC(), CPUPercent: 12.5}
		cases := []struct {
			name      string
			series    *vprovider.MetricSeries
			err       error
			status    int
			available bool
			samples   int
			reasonHas string
		}{
			{name: "no metrics source on this hypervisor", err: fmt.Errorf("%w: performance metrics are not available on this Hyper-V connection", vprovider.ErrUnsupported),
				status: 200, reasonHas: "performance metrics are not available"},
			{name: "stopped VM", err: vprovider.ErrConflict, status: 200, reasonHas: "current state"},
			{name: "no samples yet is an empty available series", series: &vprovider.MetricSeries{EntityID: "v1"}, status: 200, available: true},
			{name: "nil series is an empty available series", status: 200, available: true},
			{name: "samples are passed through untouched", series: &vprovider.MetricSeries{EntityID: "v1", Samples: []vprovider.MetricSample{sample}},
				status: 200, available: true, samples: 1},
			{name: "unknown VM stays 404", err: vprovider.ErrNotFound, status: 404},
			{name: "unreachable stays 503", err: syscall.ETIMEDOUT, status: 503},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				bare.metrics, bare.metErr = tc.series, tc.err
				rec := e.do(t, http.MethodGet, "/api/v1/vm/providers/hv-bare/vms/v1/metrics", nil, cookies, "")
				if rec.Code != tc.status {
					t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.status, rec.Body.String())
				}
				if tc.status != 200 {
					return
				}
				body := decodeBody(t, rec)
				samples, isArr := body["samples"].([]any)
				if !isArr {
					t.Fatalf("samples must be a JSON array (never null): %s", rec.Body.String())
				}
				if len(samples) != tc.samples {
					t.Errorf("%d samples, want %d — samples must come from the hypervisor only", len(samples), tc.samples)
				}
				if body["available"] != tc.available || body["entityId"] != "v1" {
					t.Errorf("available=%v entityId=%v (%s)", body["available"], body["entityId"], rec.Body.String())
				}
				if reason, _ := body["unavailableReason"].(string); !strings.Contains(reason, tc.reasonHas) {
					t.Errorf("unavailableReason = %q, want %q", reason, tc.reasonHas)
				}
				if tc.samples == 1 && samples[0].(map[string]any)["cpuPercent"] != 12.5 {
					t.Errorf("sample altered: %v", samples[0])
				}
			})
		}
	})

	t.Run("list reads", func(t *testing.T) {
		cases := []struct {
			name      string
			path      string
			setup     func()
			status    int
			reasonHas string // "" = no X-UniHV-Unavailable header expected
		}{
			{name: "snapshots unsupported", path: "hv-bare/vms/v1/snapshots", setup: func() { bare.snapsErr = vprovider.ErrUnsupported }, status: 200, reasonHas: "Not supported"},
			{name: "snapshots none", path: "hv-bare/vms/v1/snapshots", setup: func() { bare.snapsErr = nil }, status: 200},
			{name: "snapshots unknown VM", path: "hv-bare/vms/v1/snapshots", setup: func() { bare.snapsErr = vprovider.ErrNotFound }, status: 404},
			{name: "snapshots unreachable", path: "hv-bare/vms/v1/snapshots", setup: func() { bare.snapsErr = syscall.ECONNRESET }, status: 503},
			{name: "clusters unsupported", path: "hv-bare/clusters", setup: func() { bare.clusErr = vprovider.ErrUnsupported }, status: 200, reasonHas: "Not supported"},
			{name: "clusters none", path: "hv-bare/clusters", setup: func() { bare.clusErr = nil }, status: 200},
			{name: "volumes without storage support", path: "hv-bare/storage/pool1/volumes", status: 200, reasonHas: "does not expose storage volumes"},
			{name: "templates without template support", path: "hv-bare/templates", status: 200, reasonHas: "does not support VM templates"},
			{name: "templates supported and empty", path: "hv-guest/templates", status: 200},
			{name: "vms empty", path: "hv-bare/vms", status: 200},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.setup != nil {
					tc.setup()
				}
				code, body, hdr := get(tc.path)
				if code != tc.status {
					t.Fatalf("status = %d, want %d (%s)", code, tc.status, body)
				}
				if tc.status != 200 {
					return
				}
				if body != "[]" {
					t.Errorf("body = %s, want [] (an empty array, not null, nothing invented)", body)
				}
				reason := hdr.Get(unavailableHeader)
				if tc.reasonHas == "" && reason != "" {
					t.Errorf("unexpected %s header %q", unavailableHeader, reason)
				}
				if tc.reasonHas != "" && !strings.Contains(reason, tc.reasonHas) {
					t.Errorf("%s = %q, want it to contain %q", unavailableHeader, reason, tc.reasonHas)
				}
			})
		}
	})
}

// TestVMProvidersCarryConnectionName: each provider of GET /vm/providers has
// `name` = the display name of the hypervisor connection that registered it
// (provider id == connection id), falling back to the id when no connection row
// exists; the existing fields are unchanged.
func TestVMProvidersCarryConnectionName(t *testing.T) {
	e := newTestEnv(t)
	cookies, _ := adminLogin(t, e)

	conn := seedConn(t, e, "Lab XCP-ng pool", true)
	e.srv.vreg.Register(&fakeHV{id: conn.ID, caps: vprovider.CapGuestAgent})

	rec := e.do(t, http.MethodGet, "/api/v1/vm/providers", nil, cookies, "")
	if rec.Code != 200 {
		t.Fatalf("vm/providers = %d %s", rec.Code, rec.Body.String())
	}
	provs, _ := decodeAny(t, rec).([]any)
	byID := map[string]map[string]any{}
	for _, p := range provs {
		m := p.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if len(byID) != 2 {
		t.Fatalf("expected 2 providers, got %v", provs)
	}
	named := byID[conn.ID]
	if named["name"] != "Lab XCP-ng pool" || named["kind"] != "kvm" {
		t.Errorf("connection-backed provider: %+v", named)
	}
	if caps, _ := named["capabilities"].([]any); len(caps) == 0 {
		t.Errorf("capabilities must be kept: %+v", named)
	}
	// The sim provider registered by the test env has no connection row.
	if byID["test-kvm"]["name"] != "test-kvm" {
		t.Errorf("provider without a connection must fall back to its id: %+v", byID["test-kvm"])
	}
}
