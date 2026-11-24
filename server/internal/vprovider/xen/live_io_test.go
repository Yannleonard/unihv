package xen

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

func (f *fakeXAPI) setPassword(pw string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.password = pw
}

func (f *fakeXAPI) configure(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// --- metrics (RRD) ---

// seedRRD loads three samples for the running VM and for host-1 into the fake RRD.
func seedRRD(f *fakeXAPI) (base int64) {
	base = time.Now().Add(-10*time.Minute).Unix() / 60 * 60
	vm, host := "AVERAGE:vm:vm-uuid-run:", "AVERAGE:host:host-uuid-1:"
	f.configure(func() {
		f.rrdStep = 60
		f.rrdLegend = []string{
			vm + "cpu0", vm + "cpu1", vm + "memory", vm + "memory_internal_free",
			vm + "vif_0_rx", vm + "vif_0_tx", vm + "vbd_xvda_read", vm + "vbd_xvda_write",
			vm + "vbd_xvda_read_latency", // must be ignored
			host + "cpu_avg", host + "memory_total_kib", host + "memory_free_kib",
			host + "pif_aggr_rx", host + "pif_aggr_tx",
			host + "pif_eth0_rx",               // ignored: the aggregate is present
			host + "cpu0",                      // ignored: cpu_avg is present
			"AVERAGE:vm:vm-uuid-halt:cpu0",     // a halted VM has no RRD
			"AVERAGE:host:host-uuid-2:cpu_avg", // another host
		}
		f.rrdRows = []fakeRRDRow{
			{base, []string{"0.10", "0.30", "4294967296", "1048576", "100", "50", "1000", "2000", "999",
				"0.5", "67108864", "50331648", "10", "20", "7", "0.9", "0.99", "0.25"}},
			{base + 60, []string{"NaN", "NaN", "NaN", "NaN", "NaN", "NaN", "NaN", "NaN", "NaN",
				"0.75", "67108864", "33554432", "0", "0", "7", "0.9", "0.99", "0.25"}},
			{base + 120, []string{"1.0", "0.0", "4294967296", "2097152", "0", "0", "0", "4096", "999",
				"NaN", "NaN", "NaN", "NaN", "NaN", "NaN", "NaN", "0.99", "0.25"}},
		}
	})
	return base
}

func TestLive_GetMetrics_RealRRD(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	base := seedRRD(f)
	since := time.Unix(base-1, 0)

	// --- running VM ---
	f.resetCalls()
	ms, err := p.GetMetrics(ctx, fkVMRun, vp.MetricWindow{Since: since, StepSecond: 60})
	if err != nil {
		t.Fatal(err)
	}
	want := []vp.MetricSample{
		{Timestamp: time.Unix(base, 0).UTC(), CPUPercent: 20, MemLimitBytes: 4 << 30, MemUsageBytes: 3 << 30,
			NetRxBytes: 6000, NetTxBytes: 3000, DiskReadBytes: 60000, DiskWriteBytes: 120000},
		// the all-NaN row is dropped, not turned into zeros
		{Timestamp: time.Unix(base+120, 0).UTC(), CPUPercent: 50, MemLimitBytes: 4 << 30, MemUsageBytes: 2 << 30,
			DiskWriteBytes: 4096 * 60},
	}
	if ms.EntityID != fkVMRun || len(ms.Samples) != len(want) {
		t.Fatalf("VM series = %+v", ms)
	}
	for i := range want {
		got := ms.Samples[i]
		if !got.Timestamp.Equal(want[i].Timestamp) || !floatEq(got.CPUPercent, want[i].CPUPercent) {
			t.Errorf("sample %d: ts/cpu = %v / %v, want %v / %v", i, got.Timestamp, got.CPUPercent, want[i].Timestamp, want[i].CPUPercent)
		}
		got.Timestamp, got.CPUPercent = time.Time{}, 0
		w := want[i]
		w.Timestamp, w.CPUPercent = time.Time{}, 0
		if got != w {
			t.Errorf("sample %d = %+v, want %+v", i, got, w)
		}
	}
	// the request: documented parameters, session in a COOKIE and NOT in the URL
	reqs := f.httpRequests("/rrd_updates")
	if len(reqs) != 1 {
		t.Fatalf("%d /rrd_updates requests", len(reqs))
	}
	r := reqs[0]
	if !r.viaCookie || r.viaQuery {
		t.Errorf("session must travel as a cookie, not in the query: %+v", r)
	}
	if r.query["start"] != strconv.FormatInt(base-1, 10) || r.query["cf"] != "AVERAGE" ||
		r.query["interval"] != "60" || r.query["vm_uuid"] != "vm-uuid-run" || r.query["host"] != "" {
		t.Errorf("rrd query = %+v", r.query)
	}
	if u, _ := url.Parse(f.url()); r.host != u.Host {
		t.Errorf("a VM on the pool master is read from the endpoint, got Host %q", r.host)
	}

	// window.Until trims newer samples
	ms, err = p.GetMetrics(ctx, fkVMRun, vp.MetricWindow{Since: since, Until: time.Unix(base+60, 0)})
	if err != nil || len(ms.Samples) != 1 {
		t.Errorf("Until filter: %+v, %v", ms, err)
	}

	// --- host ---
	ms, err = p.GetMetrics(ctx, fkHost1, vp.MetricWindow{Since: since})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms.Samples) != 2 {
		t.Fatalf("host series = %+v", ms.Samples)
	}
	h0, h1 := ms.Samples[0], ms.Samples[1]
	if !floatEq(h0.CPUPercent, 50) || h0.MemLimitBytes != 64<<30 || h0.MemUsageBytes != 16<<30 ||
		h0.NetRxBytes != 600 || h0.NetTxBytes != 1200 {
		t.Errorf("host sample 0 = %+v", h0)
	}
	if !floatEq(h1.CPUPercent, 75) || h1.MemUsageBytes != 32<<30 {
		t.Errorf("host sample 1 = %+v", h1)
	}
	reqs = f.httpRequests("/rrd_updates")
	if last := reqs[len(reqs)-1]; last.query["host"] != "true" {
		t.Errorf("host metrics need host=true: %+v", last.query)
	}

	// --- halted VM: empty series, nothing invented, no request needed ---
	f.resetCalls()
	ms, err = p.GetMetrics(ctx, fkVMHalt, vp.MetricWindow{Since: since})
	if err != nil || ms == nil || len(ms.Samples) != 0 {
		t.Fatalf("halted VM metrics = %+v, %v; want an empty series", ms, err)
	}
	// --- running VM that XAPI has not sampled yet: still empty ---
	ok(t, nil2(p.PowerOp(ctx, fkVMHalt, vp.PowerStart)))
	f.configure(func() { f.rrdLegend[16] = "AVERAGE:vm:some-other-uuid:cpu0" })
	ms, err = p.GetMetrics(ctx, fkVMHalt, vp.MetricWindow{Since: since})
	if err != nil || len(ms.Samples) != 0 {
		t.Fatalf("unsampled VM metrics = %+v, %v; want an empty series", ms, err)
	}

	// --- a VM on a pool MEMBER is read from that member's own address ---
	ok(t, nil2(p.MigrateVM(ctx, fkVMRun, fkHost2, vp.MigrateOptions{Live: true})))
	f.resetCalls()
	if _, err = p.GetMetrics(ctx, fkVMRun, vp.MetricWindow{Since: since}); err != nil {
		t.Fatal(err)
	}
	reqs = f.httpRequests("/rrd_updates")
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0].host, "localhost:") {
		t.Errorf("metrics of a VM on host-2 must be requested from host-2's address, got %+v", reqs)
	}

	if _, err := p.GetMetrics(ctx, "OpaqueRef:nope", vp.MetricWindow{}); !isNotFound(err) {
		t.Errorf("GetMetrics(unknown) = %v, want ErrNotFound", err)
	}
}

func floatEq(a, b float64) bool { d := a - b; return d < 1e-9 && d > -1e-9 }

func TestLive_HTTPHandlerSessionHandling(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	base := seedRRD(f)
	win := vp.MetricWindow{Since: time.Unix(base-1, 0)}

	// expired session: the handler answers 403, the client re-logs in and retries
	f.expireSessions()
	ms, err := p.GetMetrics(ctx, fkHost1, win)
	if err != nil || len(ms.Samples) != 2 {
		t.Fatalf("metrics after session expiry: %+v, %v", ms, err)
	}
	if f.loginCount() != 2 {
		t.Errorf("expected exactly one re-login, logins = %d", f.loginCount())
	}
	// same on the HTTP handler itself (403): one re-login, then the retry succeeds
	f.expireSessions()
	resp, err := p.live.httpGet(ctx, "/rrd_updates", url.Values{"start": {"0"}})
	if err != nil {
		t.Fatalf("HTTP handler after session expiry: %v", err)
	}
	resp.Body.Close()
	if f.loginCount() != 3 {
		t.Errorf("HTTP 403 must trigger exactly one re-login, logins = %d", f.loginCount())
	}

	// a XAPI that refuses the cookie form: fall back to ?session_id= (and remember it)
	f.configure(func() { f.rejectCookie = true })
	f.resetCalls()
	if ms, err = p.GetMetrics(ctx, fkHost1, win); err != nil || len(ms.Samples) != 2 {
		t.Fatalf("metrics with cookie refused: %+v, %v", ms, err)
	}
	reqs := f.httpRequests("/rrd_updates")
	if last := reqs[len(reqs)-1]; !last.viaQuery {
		t.Errorf("fallback must use the query form: %+v", reqs)
	}
	f.resetCalls()
	if _, err = p.GetMetrics(ctx, fkHost1, win); err != nil {
		t.Fatal(err)
	}
	if reqs = f.httpRequests("/rrd_updates"); len(reqs) != 1 || !reqs[0].viaQuery {
		t.Errorf("the working form must be remembered: %+v", reqs)
	}

	// credentials no longer valid: a clear error, never an empty "success"
	f.setPassword("changed")
	f.expireSessions()
	ms, err = p.GetMetrics(ctx, fkHost1, win)
	if err == nil {
		t.Fatalf("metrics with a dead session must fail, got %+v", ms)
	}
}

// --- export ---

func TestLive_ExportVM_RealDiskImage(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	vdi := f.vmDisks(fkVMHalt)[0][1]
	uuid := f.str("VDI", vdi, "uuid")
	image := bytes.Repeat([]byte("conectix-VHD-bytes-"), 4096)
	f.configure(func() { f.exportData[uuid] = image })

	rc, info, err := p.ExportVM(ctx, fkVMHalt, vp.DiskVHD)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || rc.Close() != nil {
		t.Fatalf("read/close: %v", err)
	}
	if !bytes.Equal(got, image) {
		t.Fatalf("exported %d bytes, want the %d bytes of the VDI image", len(got), len(image))
	}
	if info.Format != vp.DiskVHD || info.SizeBytes != int64(len(image)) || info.DiskCount != 1 || info.SourceVMID != fkVMHalt {
		t.Errorf("ExportInfo = %+v", info)
	}
	reqs := f.httpRequests("/export_raw_vdi")
	if len(reqs) != 1 || reqs[0].query["vdi"] != uuid || reqs[0].query["format"] != "vhd" {
		t.Fatalf("export request = %+v", reqs)
	}
	if !reqs[0].viaCookie || reqs[0].viaQuery {
		t.Errorf("session must travel as a cookie, not in the URL: %+v", reqs[0])
	}

	// raw is asked as raw and labelled raw
	rc, info, err = p.ExportVM(ctx, fkVMHalt, vp.DiskRaw)
	if err != nil {
		t.Fatal(err)
	}
	rc.Close()
	reqs = f.httpRequests("/export_raw_vdi")
	if info.Format != vp.DiskRaw || reqs[len(reqs)-1].query["format"] != "raw" {
		t.Errorf("raw export: info=%+v req=%+v", info, reqs[len(reqs)-1])
	}

	// formats XAPI cannot produce are refused, never mislabelled
	n := len(f.httpRequests("/export_raw_vdi"))
	for _, format := range []vp.DiskFormat{vp.DiskQcow2, vp.DiskVMDK, vp.DiskVHDX} {
		rc, info, err := p.ExportVM(ctx, fkVMHalt, format)
		if !errors.Is(err, vp.ErrUnsupported) || rc != nil || info != nil {
			t.Errorf("ExportVM(%s) = %v, %+v, %v; want ErrUnsupported", format, rc, info, err)
		}
	}
	if _, _, err := p.ExportVM(ctx, fkVMHalt, vp.DiskFormat("bogus")); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("bogus format = %v", err)
	}
	if len(f.httpRequests("/export_raw_vdi")) != n {
		t.Error("refused formats must not hit the export handler")
	}

	// multi-disk VM: refused (one stream carries one disk)
	ok(t, nil2(p.ReconfigureVM(ctx, fkVMHalt, vp.VMReconfigureSpec{AddDisks: []vp.DiskSpec{{CapacityGB: 1}}})))
	if _, _, err := p.ExportVM(ctx, fkVMHalt, vp.DiskVHD); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("multi-disk export = %v, want ErrUnsupported", err)
	}
	if _, _, err := p.ExportVM(ctx, "OpaqueRef:nope", vp.DiskVHD); !isNotFound(err) {
		t.Errorf("export of an unknown VM = %v", err)
	}
	if _, _, err := p.ExportVM(ctx, fkDom0, vp.DiskVHD); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("export of a diskless VM = %v, want ErrConflict", err)
	}
}

func TestLive_ExportVM_RunningVMUsesTemporarySnapshot(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	vmsBefore, vdisBefore := f.refs("VM"), f.refs("VDI")
	liveVDI := f.str("VDI", f.vmDisks(fkVMRun)[0][1], "uuid")

	rc, info, err := p.ExportVM(ctx, fkVMRun, vp.DiskVHD)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.refs("VM")) != len(vmsBefore)+1 {
		t.Fatalf("a running VM must be exported from a snapshot; VM objects: %v", f.refs("VM"))
	}
	reqs := f.httpRequests("/export_raw_vdi")
	if len(reqs) != 1 || reqs[0].query["vdi"] == liveVDI {
		t.Fatalf("the snapshot disk (not the in-use disk) must be exported: %+v", reqs)
	}
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != "vhd-image-of-"+reqs[0].query["vdi"] || info.DiskCount != 1 {
		t.Fatalf("export body = %q, %v", got, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	// closing the stream removed the temporary snapshot and its disk
	if !reflect.DeepEqual(f.refs("VM"), vmsBefore) || !reflect.DeepEqual(f.refs("VDI"), vdisBefore) {
		t.Errorf("temporary export snapshot not cleaned up: VMs=%v VDIs=%v", f.refs("VM"), f.refs("VDI"))
	}
	if snaps, _ := p.ListSnapshots(ctx, fkVMRun); len(snaps) != 0 {
		t.Errorf("leftover snapshots: %+v", snaps)
	}
	if f.str("VM", fkVMRun, "power_state") != "Running" {
		t.Error("export must not stop the VM")
	}

	// the export handler failing: clear error AND the snapshot is cleaned up
	f.configure(func() { f.exportData["FAIL"] = nil })
	rc, _, err = p.ExportVM(ctx, fkVMRun, vp.DiskVHD)
	if err == nil {
		rc.Close()
		t.Fatal("a failing export handler must fail the export")
	}
	if !strings.Contains(err.Error(), "HTTP 500") || !strings.Contains(err.Error(), "sparse_dd") {
		t.Errorf("export error must carry the HTTP status and body: %v", err)
	}
	if !reflect.DeepEqual(f.refs("VM"), vmsBefore) || !reflect.DeepEqual(f.refs("VDI"), vdisBefore) {
		t.Errorf("failed export leaked its snapshot: VMs=%v", f.refs("VM"))
	}
	f.configure(func() { delete(f.exportData, "FAIL") })
	// dead session: clear error
	f.configure(func() { f.sessions = map[string]bool{}; f.password = "changed" })
	rc, _, err = p.ExportVM(ctx, fkVMRun, vp.DiskVHD)
	if err == nil {
		rc.Close()
		t.Fatal("export with a dead session must fail")
	}
	f.setPassword("pass")
	f.failNext("VM.snapshot", "SR_FULL", "1", "0")
	if _, _, err = p.ExportVM(ctx, fkVMRun, vp.DiskVHD); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("export when the snapshot fails = %v, want ErrConflict", err)
	}
	if !reflect.DeepEqual(f.refs("VM"), vmsBefore) {
		t.Errorf("failed exports leaked snapshots: %v", f.refs("VM"))
	}
}

// The export stream must not be subject to a total request timeout (the old client
// used http.Client{Timeout: 60s}, cutting any export longer than a minute).
func TestLive_ExportVM_StreamIsNotTimeBoxed(t *testing.T) {
	f, p := newLiveTest(t)
	be := p.live
	if be.stream.Timeout != 0 || be.rpc.Timeout != 0 {
		t.Fatalf("no http.Client total timeout may apply (stream=%v rpc=%v)", be.stream.Timeout, be.rpc.Timeout)
	}
	tr, isTr := be.stream.Transport.(*http.Transport)
	if !isTr || tr.ResponseHeaderTimeout <= 0 || tr.TLSHandshakeTimeout <= 0 || tr.DialContext == nil {
		t.Fatalf("the streaming transport needs dial/TLS/response-header timeouts: %+v", be.stream.Transport)
	}

	// a chunked body that keeps arriving after the headers is read to the end
	vdi := f.vmDisks(fkVMHalt)[0][1]
	image := bytes.Repeat([]byte{0xAB}, 64<<10)
	f.configure(func() { f.exportData[f.objs["VDI"][vdi]["uuid"].(string)] = image; f.exportChunks = 8 })
	rc, info, err := p.ExportVM(context.Background(), fkVMHalt, vp.DiskRaw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, image) {
		t.Fatalf("chunked export: %d bytes, err=%v", len(got), err)
	}
	if info.SizeBytes != 0 {
		t.Errorf("unknown length must be reported as 0, got %d", info.SizeBytes)
	}

	// the caller's context DOES end the stream
	ctx, cancel := context.WithCancel(context.Background())
	rc, _, err = p.ExportVM(ctx, fkVMHalt, vp.DiskRaw)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err = io.ReadAll(rc); err == nil {
		t.Error("a cancelled context must abort the export stream")
	}
	rc.Close()
}

// --- session expiry / context ---

func TestLive_SessionExpiry_ReloginOnceAndRetry(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	if f.loginCount() != 1 {
		t.Fatalf("logins = %d", f.loginCount())
	}

	// read after expiry
	f.expireSessions()
	vms, err := p.ListVMs(ctx, vp.ListOptions{})
	if err != nil || len(vms) != 3 {
		t.Fatalf("ListVMs after SESSION_INVALID: %d, %v", len(vms), err)
	}
	if f.loginCount() != 2 {
		t.Errorf("expected ONE re-login, logins = %d", f.loginCount())
	}

	// mutation after expiry: executed exactly once
	f.expireSessions()
	ok(t, nil2(p.PowerOp(ctx, fkVMHalt, vp.PowerStart)))
	if f.str("VM", fkVMHalt, "power_state") != "Running" || f.counter(fkVMHalt, "_starts") != 1 {
		t.Errorf("start after re-login: state=%s starts=%d", f.str("VM", fkVMHalt, "power_state"), f.counter(fkVMHalt, "_starts"))
	}
	if f.loginCount() != 3 {
		t.Errorf("logins = %d, want 3", f.loginCount())
	}

	// credentials revoked: the call fails with a clear error (no retry loop)
	f.setPassword("changed")
	f.expireSessions()
	vms, err = p.ListVMs(ctx, vp.ListOptions{})
	if err == nil || vms != nil {
		t.Fatalf("ListVMs with revoked credentials = %v, %v", vms, err)
	}
	if !strings.Contains(err.Error(), "re-login failed") || !strings.Contains(err.Error(), "SESSION_AUTHENTICATION_FAILED") {
		t.Errorf("error must explain the re-login failure: %v", err)
	}
	if f.loginCount() != 3 {
		t.Errorf("a failed login must not count as a session: %d", f.loginCount())
	}
	hs, err := p.HealthCheck(ctx)
	if err != nil || hs.Healthy || hs.Message == "" {
		t.Errorf("HealthCheck with a dead session = %+v, %v", hs, err)
	}

	// and it heals when the credentials work again
	f.setPassword("pass")
	if hs, _ = p.HealthCheck(ctx); !hs.Healthy {
		t.Errorf("HealthCheck must recover: %+v", hs)
	}

	// closed provider: unhealthy, operations fail
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if hs, _ = p.HealthCheck(ctx); hs.Healthy {
		t.Error("a closed provider must be unhealthy")
	}
	if _, err := p.ListVMs(ctx, vp.ListOptions{}); err == nil {
		t.Error("a closed provider must not serve inventory")
	}
}

func TestLive_NewLive_Failures(t *testing.T) {
	f := newFakeXAPI(t)
	if _, err := NewLive("x", f.url(), "root", "wrong", true); err == nil ||
		!strings.Contains(err.Error(), "SESSION_AUTHENTICATION_FAILED") {
		t.Errorf("bad password = %v", err)
	}
	if _, err := NewLive("x", "  ", "root", "pass", true); err == nil {
		t.Error("empty endpoint must fail")
	}
	if _, err := NewLive("x", "http://127.0.0.1:1", "root", "pass", true); err == nil {
		t.Error("unreachable endpoint must fail")
	}
}

func TestLive_ContextIsPropagated(t *testing.T) {
	f, p := newLiveTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if vms, err := p.ListVMs(ctx, vp.ListOptions{}); !errors.Is(err, context.Canceled) || vms != nil {
		t.Errorf("ListVMs(cancelled ctx) = %v, %v; want context.Canceled", vms, err)
	}
	f.resetCalls()
	task, err := p.PowerOp(ctx, fkVMHalt, vp.PowerStart)
	if !errors.Is(err, context.Canceled) || task != nil {
		t.Errorf("PowerOp(cancelled ctx) = %+v, %v", task, err)
	}
	if _, err := p.CreateVM(ctx, vp.VMSpec{Name: "x", VCPUs: 1, MemoryMB: 256}); !errors.Is(err, context.Canceled) {
		t.Errorf("CreateVM(cancelled ctx) = %v", err)
	}
	if _, _, err := p.ExportVM(ctx, fkVMHalt, vp.DiskVHD); !errors.Is(err, context.Canceled) {
		t.Errorf("ExportVM(cancelled ctx) = %v", err)
	}
	if got := f.methods(); len(got) != 0 || f.str("VM", fkVMHalt, "power_state") != "Halted" {
		t.Errorf("a cancelled context must not reach XAPI: %v", got)
	}

	// a deadline shorter than a slow XAPI answer cuts the call
	dctx, dcancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer dcancel()
	start := time.Now()
	ch, err := p.StreamEvents(dctx)
	if err != nil {
		t.Fatal(err)
	}
	for range ch { // the long-poll (2 s in the fake) is cut by the 150 ms deadline
	}
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Errorf("event long-poll ignored the context deadline (%v)", el)
	}
}

// --- events ---

func TestLive_StreamEvents_RealEventFrom(t *testing.T) {
	f, p := newLiveTest(t)
	old := eventRetryDelay
	eventRetryDelay = 10 * time.Millisecond
	defer func() { eventRetryDelay = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := p.StreamEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// wait until the seed batch (token "") has been consumed
	waitFor(t, func() bool { return len(f.callsOf("event.from")) >= 2 })
	first := f.callsOf("event.from")[0]
	if !reflect.DeepEqual(first.args[0], []any{"vm", "host"}) || first.args[1] != "" || first.args[2] != float64(eventPollSeconds) {
		t.Errorf("event.from(classes, token, timeout) args = %+v", first.args)
	}
	if second := f.callsOf("event.from")[1]; second.args[1] == "" {
		t.Error("the token returned by XAPI must be passed to the next poll")
	}
	select {
	case ev := <-ch:
		t.Fatalf("the initial inventory batch must not be reported as changes, got %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}

	next := func(kind vp.EventKind, entity string) vp.Event {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev, open := <-ch:
				if !open {
					t.Fatalf("stream closed while waiting for %s on %s", kind, entity)
				}
				if ev.Kind == kind && ev.EntityID == entity {
					if ev.ProviderID != "xen-live" || ev.Timestamp.IsZero() || ev.Message == "" {
						t.Errorf("event fields incomplete: %+v", ev)
					}
					return ev
				}
				if ev.Kind == kind {
					t.Fatalf("unexpected %s event for %s: %+v", kind, ev.EntityID, ev)
				}
			case <-deadline:
				t.Fatalf("no %s event for %s", kind, entity)
			}
		}
	}

	bg := context.Background()
	ok(t, nil2(p.PowerOp(bg, fkVMHalt, vp.PowerStart)))
	if ev := next(vp.EventVMStateChanged, fkVMHalt); !strings.Contains(ev.Message, "running") {
		t.Errorf("state event message = %q", ev.Message)
	}
	ref := ok(t, nil2(p.CreateVM(bg, vp.VMSpec{Name: "evt-vm", VCPUs: 1, MemoryMB: 256}))).EntityID
	next(vp.EventVMCreated, ref)
	var mp vp.MaintenanceProvider = p
	ok(t, nil2(mp.EnterMaintenance(bg, fkHost2, false)))
	if ev := next(vp.EventHostStateChanged, fkHost2); !strings.Contains(ev.Message, "maintenance") {
		t.Errorf("host event message = %q", ev.Message)
	}
	ok(t, nil2(p.DeleteVM(bg, ref, vp.DeleteOptions{})))
	next(vp.EventVMDeleted, ref)

	// a failing poll is reported as an alert, then the stream resubscribes and keeps working
	f.failNext("event.from", "EVENTS_LOST")
	deadline := time.After(10 * time.Second)
	for sawAlert := false; !sawAlert; {
		select {
		case ev := <-ch:
			sawAlert = ev.Kind == vp.EventAlert && strings.Contains(ev.Message, "EVENTS_LOST")
		case <-deadline:
			t.Fatal("the interrupted poll must be reported as an alert event")
		}
	}
	ok(t, nil2(p.PowerOp(bg, fkVMHalt, vp.PowerStop)))
	if ev := next(vp.EventVMStateChanged, fkVMHalt); !strings.Contains(ev.Message, "stopped") {
		t.Errorf("state event after resubscription = %q", ev.Message)
	}

	cancel()
	closed := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-ch:
			if !open {
				return
			}
		case <-closed:
			t.Fatal("stream not closed after context cancellation")
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}
