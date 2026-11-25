// fake_xapi_test.go is a STATEFUL fake XAPI (XenServer / XCP-ng pool master) that
// speaks the XAPI XML-RPC wire protocol over httptest, plus the /export_raw_vdi and
// /rrd_updates HTTP handlers. The REAL client (live_*.go) is run against it and the
// tests assert the effect of each operation on the fake's records.
//
// To avoid a "client and fake agree because they share a bug" trap, the fake does
// NOT reuse the client's XML-RPC codec: it has its own token-based request parser
// and its own response writer, and it is strict the way XAPI is:
//   - unknown message                -> MESSAGE_METHOD_UNKNOWN
//   - wrong number of arguments      -> MESSAGE_PARAMETER_COUNT_MISMATCH
//   - XAPI ints must arrive as XML-RPC strings, bools as <boolean>, floats as
//     <double>, maps as <struct>, sets as <array>   -> FIELD_TYPE_ERROR otherwise
//   - missing / unknown session      -> SESSION_INVALID
//   - power-state, device and storage rules raise the real XAPI error codes
//     (VM_BAD_POWER_STATE, HANDLE_INVALID, SR_FULL, VDI_IN_USE, ...).
//
// HONESTY NOTE: this fake encodes the author's reading of the XenAPI reference. It
// proves the client sends what that reading expects and handles the documented
// answers; it does not prove a real XCP-ng host agrees.
package xen

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type frec = map[string]any

// fakeFault is a XAPI Failure (ErrorDescription).
type fakeFault []string

type fakeCall struct {
	method string
	args   []any // without the session ref
}

type fakeHTTPReq struct {
	path      string
	host      string
	query     map[string]string
	viaCookie bool
	viaQuery  bool
}

type fakeDeleted struct {
	class, ref string
	ver        int
}

type fakeXAPI struct {
	t   testing.TB
	srv *httptest.Server

	mu       sync.Mutex
	notify   chan struct{}
	seq      int
	ver      int
	clock    time.Time
	sessions map[string]bool
	logins   int
	password string
	objs     map[string]map[string]frec
	cver     map[string]int // ref -> version at creation
	mver     map[string]int // ref -> version at last modification
	deleted  []fakeDeleted
	calls    []fakeCall
	failOnce map[string][]fakeFault
	httpReqs []fakeHTTPReq

	rejectCookie bool              // HTTP handlers refuse the session cookie (403)
	exportData   map[string][]byte // VDI uuid -> image bytes
	exportChunks int               // >0: stream the export in N flushed chunks
	rrdStep      int64
	rrdLegend    []string // "AVERAGE:vm:<uuid>:cpu0" ...
	rrdRows      []fakeRRDRow
}

type fakeRRDRow struct {
	t    int64
	vals []string
}

const (
	fkPool    = "OpaqueRef:pool-1"
	fkHost1   = "OpaqueRef:host-1"
	fkHost2   = "OpaqueRef:host-2"
	fkSR      = "OpaqueRef:sr-main"
	fkSRSmall = "OpaqueRef:sr-small"
	fkSRISO   = "OpaqueRef:sr-iso"
	fkSRDVD   = "OpaqueRef:sr-dvd"
	fkDVD     = "OpaqueRef:vdi-dvd"
	fkDVDUUID = "aaaaaaaa-0000-4000-8000-0000000d5d01"
	fkBase    = "OpaqueRef:vdi-base-copy"
	fkNet1    = "OpaqueRef:net-1"
	fkNetVLAN = "OpaqueRef:net-vlan"
	fkVMRun   = "OpaqueRef:vm-run"
	fkVMHalt  = "OpaqueRef:vm-halt"
	fkDom0    = "OpaqueRef:vm-dom0"
	fkTmpl    = "OpaqueRef:vm-builtin-template"
	fkISO     = "OpaqueRef:vdi-iso"
	fkISOUUID = "aaaaaaaa-0000-4000-8000-00000000i501"
	fkGiB     = int64(1) << 30
)

func newFakeXAPI(t testing.TB) *fakeXAPI {
	t.Helper()
	f := &fakeXAPI{
		t:          t,
		notify:     make(chan struct{}),
		clock:      time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
		sessions:   map[string]bool{},
		password:   "pass",
		objs:       map[string]map[string]frec{},
		cver:       map[string]int{},
		mver:       map[string]int{},
		failOnce:   map[string][]fakeFault{},
		exportData: map[string][]byte{},
		rrdStep:    60,
	}
	f.seed()
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.addConsole(fkVMRun) // a console location carries the server URL
	return f
}

// --- seed ---

func (f *fakeXAPI) seed() {
	f.put("pool", fkPool, frec{"uuid": "pool-uuid-1", "name_label": "xcp-pool", "master": fkHost1,
		"ha_enabled": false, "default_SR": fkSR})
	for i, h := range []string{fkHost1, fkHost2} {
		n := strconv.Itoa(i + 1)
		// host-1 (master) is reached at the configured endpoint; host-2 advertises
		// "localhost" so a per-host request is distinguishable by its Host header.
		addr := "127.0.0.1"
		if i == 1 {
			addr = "localhost"
		}
		f.put("host_metrics", "OpaqueRef:hm-"+n, frec{"uuid": "hm-uuid-" + n, "live": true,
			"memory_total": strconv.FormatInt(64*fkGiB, 10), "memory_free": strconv.FormatInt(48*fkGiB, 10)})
		f.put("host", h, frec{"uuid": "host-uuid-" + n, "name_label": "xcp-host-" + n, "enabled": true,
			"address": addr, "metrics": "OpaqueRef:hm-" + n,
			"software_version": frec{"product_version_text": "8.3", "product_brand": "XCP-ng"},
			"cpu_info":         frec{"cpu_count": "16", "speed": "2900.012"}})
	}
	f.put("PBD", "OpaqueRef:pbd-1", frec{"uuid": "pbd-uuid-1", "host": fkHost1, "SR": fkSR, "currently_attached": true})
	f.put("PBD", "OpaqueRef:pbd-2", frec{"uuid": "pbd-uuid-2", "host": fkHost2, "SR": fkSR, "currently_attached": true})
	f.put("PBD", "OpaqueRef:pbd-3", frec{"uuid": "pbd-uuid-3", "host": fkHost1, "SR": fkSRSmall, "currently_attached": false})
	f.put("SR", fkSR, frec{"uuid": "sr-uuid-main", "name_label": "Shared-NFS", "type": "nfs", "content_type": "user",
		"physical_size": strconv.FormatInt(500*fkGiB, 10), "physical_utilisation": "0", "shared": true,
		"PBDs": []any{"OpaqueRef:pbd-1", "OpaqueRef:pbd-2"}})
	f.put("SR", fkSRSmall, frec{"uuid": "sr-uuid-small", "name_label": "Tiny-Local", "type": "ext", "content_type": "user",
		"physical_size": strconv.FormatInt(5*fkGiB, 10), "physical_utilisation": "0", "shared": false,
		"PBDs": []any{"OpaqueRef:pbd-3"}})
	f.put("SR", fkSRISO, frec{"uuid": "sr-uuid-iso", "name_label": "ISO library", "type": "iso", "content_type": "iso",
		"physical_size": strconv.FormatInt(50*fkGiB, 10), "physical_utilisation": "0", "shared": true, "PBDs": []any{}})
	// The physical optical drives of the host: an SR of type udev whose content is "iso".
	f.put("PBD", "OpaqueRef:pbd-dvd", frec{"uuid": "pbd-uuid-dvd", "host": fkHost1, "SR": fkSRDVD, "currently_attached": true})
	f.put("SR", fkSRDVD, frec{"uuid": "sr-uuid-dvd", "name_label": "DVD drives", "type": "udev", "content_type": "iso",
		"physical_size": "0", "physical_utilisation": "0", "shared": false, "PBDs": []any{"OpaqueRef:pbd-dvd"}})
	f.put("VDI", fkDVD, frec{"uuid": fkDVDUUID, "name_label": "SCSI 1:0:0:0", "SR": fkSRDVD,
		"virtual_size": strconv.FormatInt(4<<30, 10), "physical_utilisation": strconv.FormatInt(4<<30, 10),
		"type": "user", "read_only": true, "managed": true, "is_a_snapshot": false, "snapshot_of": nullRef,
		"sm_config": frec{}})
	// The hidden parent of a VHD chain: XAPI lists it with managed=false.
	f.put("VDI", fkBase, frec{"uuid": "aaaaaaaa-0000-4000-8000-0000000ba5e0", "name_label": "base copy", "SR": fkSR,
		"virtual_size": strconv.FormatInt(20*fkGiB, 10), "physical_utilisation": "0", "type": "user",
		"read_only": true, "managed": false, "is_a_snapshot": false, "snapshot_of": nullRef, "sm_config": frec{}})
	f.put("PIF", "OpaqueRef:pif-1", frec{"uuid": "pif-uuid-1", "network": fkNet1, "VLAN": "-1", "device": "eth0"})
	f.put("PIF", "OpaqueRef:pif-2", frec{"uuid": "pif-uuid-2", "network": fkNetVLAN, "VLAN": "42", "device": "eth0"})
	f.put("network", fkNet1, frec{"uuid": "net-uuid-1", "name_label": "Pool-wide network associated with eth0",
		"bridge": "xenbr0", "MTU": "1500", "PIFs": []any{"OpaqueRef:pif-1"}})
	f.put("network", fkNetVLAN, frec{"uuid": "net-uuid-vlan", "name_label": "VLAN 42", "bridge": "xapi1",
		"MTU": "9000", "PIFs": []any{"OpaqueRef:pif-2"}})
	f.put("VDI", fkISO, frec{"uuid": fkISOUUID, "name_label": "debian-12.iso", "SR": fkSRISO,
		"virtual_size": strconv.FormatInt(700<<20, 10), "physical_utilisation": strconv.FormatInt(700<<20, 10),
		"type": "user", "read_only": true, "managed": true, "is_a_snapshot": false, "snapshot_of": nullRef,
		"sm_config": frec{}})

	run := f.seedVM(fkVMRun, "vm-uuid-run", "prod-web-01", 4, 4*fkGiB)
	f.seedDisk(fkVMRun, "0", 20*fkGiB)
	f.seedVIF(fkVMRun, "0", fkNet1, "aa:bb:cc:00:00:01")
	run["power_state"] = "Running"
	run["resident_on"] = fkHost1
	run["HVM_boot_params"] = frec{"order": "cd", "firmware": "uefi"}
	run["other_config"] = frec{"team": "web"}
	run["guest_metrics"] = "OpaqueRef:gm-run"
	f.put("VM_guest_metrics", "OpaqueRef:gm-run", frec{"uuid": "gm-uuid-run",
		"networks":            frec{"0/ip": "10.0.0.11", "0/ipv6/0": "fe80::1"},
		"os_version":          frec{"name": "Debian GNU/Linux 12 (bookworm)", "distro": "debian"},
		"PV_drivers_version":  frec{"major": "8", "minor": "4", "micro": "0", "build": "1"},
		"PV_drivers_detected": true, "netbios_name": frec{"host_name": "prod-web-01"}})
	f.attachAll(fkVMRun, true)

	f.seedVM(fkVMHalt, "vm-uuid-halt", "backup-02", 2, 2*fkGiB)
	f.seedDisk(fkVMHalt, "0", 10*fkGiB)

	dom0 := f.seedVM(fkDom0, "vm-uuid-dom0", "Control domain on host: xcp-host-1", 4, 2*fkGiB)
	dom0["is_control_domain"] = true
	dom0["power_state"] = "Running"
	dom0["resident_on"] = fkHost1

	tmpl := f.seedVM(fkTmpl, "vm-uuid-tmpl", "Debian Bookworm 12", 1, fkGiB)
	tmpl["is_a_template"] = true
	tmpl["is_default_template"] = true
}

func (f *fakeXAPI) seedVM(ref, uuid, name string, vcpus int, mem int64) frec {
	m := strconv.FormatInt(mem, 10)
	rec := frec{
		"uuid": uuid, "name_label": name, "name_description": "", "power_state": "Halted",
		"resident_on": nullRef, "affinity": nullRef,
		"VCPUs_max": strconv.Itoa(vcpus), "VCPUs_at_startup": strconv.Itoa(vcpus),
		"memory_static_min": m, "memory_dynamic_min": m, "memory_dynamic_max": m, "memory_static_max": m,
		"HVM_boot_policy": "BIOS order", "HVM_boot_params": frec{"order": "cd"}, "platform": frec{},
		"other_config": frec{}, "is_control_domain": false, "is_a_snapshot": false, "is_a_template": false,
		"is_default_template": false, "VBDs": []any{}, "VIFs": []any{}, "snapshots": []any{},
		"snapshot_of": nullRef, "parent": nullRef, "guest_metrics": nullRef, "suspend_VDI": nullRef,
		"VCPUs_params": frec{}, "consoles": []any{},
	}
	f.put("VM", ref, rec)
	return rec
}

func (f *fakeXAPI) seedDisk(vm, dev string, size int64) (vbd, vdi string) {
	vdi = f.newRef("VDI")
	f.put("VDI", vdi, frec{"uuid": f.newUUID(), "name_label": "disk-" + dev, "SR": fkSR,
		"virtual_size": strconv.FormatInt(size, 10), "physical_utilisation": strconv.FormatInt(size/4, 10),
		"type": "user", "read_only": false, "managed": true, "is_a_snapshot": false, "snapshot_of": nullRef,
		"sm_config": frec{"vdi_type": "vhd"}})
	f.srUse(fkSR, size)
	vbd = f.newRef("VBD")
	f.put("VBD", vbd, frec{"uuid": f.newUUID(), "VM": vm, "VDI": vdi, "userdevice": dev, "bootable": dev == "0",
		"mode": "RW", "type": "Disk", "unpluggable": true, "empty": false, "currently_attached": false})
	f.appendRef("VM", vm, "VBDs", vbd)
	return vbd, vdi
}

func (f *fakeXAPI) seedVIF(vm, dev, network, mac string) string {
	vif := f.newRef("VIF")
	f.put("VIF", vif, frec{"uuid": f.newUUID(), "VM": vm, "network": network, "device": dev, "MAC": mac,
		"MTU": "1500", "currently_attached": false})
	f.appendRef("VM", vm, "VIFs", vif)
	return vif
}

// --- record store helpers (callers hold f.mu) ---

func (f *fakeXAPI) newRef(kind string) string {
	f.seq++
	return fmt.Sprintf("OpaqueRef:%s-new-%04d", strings.ToLower(kind), f.seq)
}

func (f *fakeXAPI) newUUID() string {
	f.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", f.seq)
}

func (f *fakeXAPI) put(class, ref string, rec frec) {
	if f.objs[class] == nil {
		f.objs[class] = map[string]frec{}
	}
	f.objs[class][ref] = rec
	f.ver++
	f.cver[ref] = f.ver
	f.mver[ref] = f.ver
	f.wake()
}

func (f *fakeXAPI) touch(ref string) {
	f.ver++
	f.mver[ref] = f.ver
	f.wake()
}

func (f *fakeXAPI) del(class, ref string) {
	delete(f.objs[class], ref)
	f.ver++
	f.deleted = append(f.deleted, fakeDeleted{class, ref, f.ver})
	f.wake()
}

func (f *fakeXAPI) wake() {
	close(f.notify)
	f.notify = make(chan struct{})
}

// obj returns a record or raises HANDLE_INVALID.
func (f *fakeXAPI) obj(class, ref string) frec {
	rec, ok := f.objs[class][ref]
	if !ok {
		panic(fakeFault{"HANDLE_INVALID", class, ref})
	}
	return rec
}

func (f *fakeXAPI) appendRef(class, ref, field, item string) {
	rec := f.objs[class][ref]
	list, _ := rec[field].([]any)
	rec[field] = append(append([]any{}, list...), item)
	f.touch(ref)
}

func (f *fakeXAPI) removeRef(class, ref, field, item string) {
	rec, ok := f.objs[class][ref]
	if !ok {
		return
	}
	list, _ := rec[field].([]any)
	out := []any{}
	for _, it := range list {
		if it != item {
			out = append(out, it)
		}
	}
	rec[field] = out
	f.touch(ref)
}

func strList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, it := range list {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func s(v any) string {
	str, _ := v.(string)
	return str
}

func i64(v any) int64 {
	n, _ := strconv.ParseInt(s(v), 10, 64)
	return n
}

func (f *fakeXAPI) srUse(sr string, delta int64) {
	rec := f.objs["SR"][sr]
	rec["physical_utilisation"] = strconv.FormatInt(i64(rec["physical_utilisation"])+delta, 10)
}

func (f *fakeXAPI) srFree(sr string) int64 {
	rec := f.objs["SR"][sr]
	return i64(rec["physical_size"]) - i64(rec["physical_utilisation"])
}

func deepCopy(v any) any {
	switch x := v.(type) {
	case frec:
		out := frec{}
		for k, vv := range x {
			out[k] = deepCopy(vv)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = deepCopy(x[i])
		}
		return out
	}
	return v
}

// --- test-side accessors (take the lock) ---

func (f *fakeXAPI) url() string { return f.srv.URL }

// rec returns a deep copy of a record (nil if absent).
func (f *fakeXAPI) rec(class, ref string) frec {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.objs[class][ref]
	if !ok {
		return nil
	}
	return deepCopy(r).(frec)
}

func (f *fakeXAPI) exists(class, ref string) bool { return f.rec(class, ref) != nil }

func (f *fakeXAPI) str(class, ref, field string) string {
	r := f.rec(class, ref)
	if r == nil {
		f.t.Fatalf("fake: no %s %s", class, ref)
	}
	return s(r[field])
}

func (f *fakeXAPI) refs(class string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.objs[class]))
	for ref := range f.objs[class] {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

// set overwrites one field of a record from a test.
func (f *fakeXAPI) set(class, ref, field string, v any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objs[class][ref][field] = v
	f.touch(ref)
}

// failNext makes the next call to method fail with the given XAPI ErrorDescription.
func (f *fakeXAPI) failNext(method string, codes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failOnce[method] = append(f.failOnce[method], fakeFault(codes))
}

// expireSessions invalidates every session (XAPI restart / session timeout).
func (f *fakeXAPI) expireSessions() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = map[string]bool{}
}

func (f *fakeXAPI) loginCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins
}

// callsOf returns the recorded calls of one method, in order.
func (f *fakeXAPI) callsOf(method string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if c.method == method {
			out = append(out, c)
		}
	}
	return out
}

// methods returns the names of the recorded MUTATING calls (no getters), in order.
func (f *fakeXAPI) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if i := strings.Index(c.method, "."); i >= 0 && strings.HasPrefix(c.method[i+1:], "get_") {
			continue
		}
		if strings.HasPrefix(c.method, "session.") {
			continue
		}
		out = append(out, c.method)
	}
	return out
}

func (f *fakeXAPI) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
	f.httpReqs = nil
}

func (f *fakeXAPI) httpRequests(path string) []fakeHTTPReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeHTTPReq
	for _, r := range f.httpReqs {
		if r.path == path {
			out = append(out, r)
		}
	}
	return out
}

// vmDisks returns (vbd, vdi) pairs of a VM's Disk VBDs.
func (f *fakeXAPI) vmDisks(vm string) [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][2]string
	for _, vbd := range strList(f.objs["VM"][vm]["VBDs"]) {
		r := f.objs["VBD"][vbd]
		if s(r["type"]) == "Disk" {
			out = append(out, [2]string{vbd, s(r["VDI"])})
		}
	}
	return out
}

// --- HTTP entry point ---

func (f *fakeXAPI) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/export_raw_vdi":
		f.serveExport(w, r)
		return
	case "/rrd_updates":
		f.serveRRD(w, r)
		return
	case "/console":
		f.serveConsole(w, r)
		return
	case "/", "":
	default:
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/xml") {
		http.Error(w, "XML-RPC needs POST text/xml", http.StatusBadRequest)
		return
	}
	body, _ := io.ReadAll(r.Body)
	method, params, err := fakeParseCall(body)
	if err != nil {
		http.Error(w, "bad XML-RPC: "+err.Error(), http.StatusBadRequest)
		return
	}
	val, fault := f.dispatch(r, method, params)
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0"?><methodResponse><params><param><value><struct>`)
	if fault != nil {
		sb.WriteString(`<member><name>Status</name><value>Failure</value></member><member><name>ErrorDescription</name><value><array><data>`)
		for _, c := range fault {
			fakeEncode(&sb, c)
		}
		sb.WriteString(`</data></array></value></member>`)
	} else {
		sb.WriteString(`<member><name>Status</name><value>Success</value></member><member><name>Value</name>`)
		fakeEncode(&sb, val)
		sb.WriteString(`</member>`)
	}
	sb.WriteString(`</struct></value></param></params></methodResponse>`)
	w.Header().Set("Content-Type", "text/xml")
	io.WriteString(w, sb.String())
}

// --- independent XML-RPC request parser ---

// fakeInt marks a value that arrived as an XML-RPC <int>/<i4> (XAPI ints must be
// strings, so the fake can reject it).
type fakeInt int64

func fakeParseCall(body []byte) (string, []any, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	method := ""
	var params []any
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "methodName":
			var name string
			if err := d.DecodeElement(&name, &se); err != nil {
				return "", nil, err
			}
			method = strings.TrimSpace(name)
		case "value":
			v, err := fakeParseValue(d)
			if err != nil {
				return "", nil, err
			}
			params = append(params, v)
		}
	}
	if method == "" {
		return "", nil, fmt.Errorf("no methodName")
	}
	return method, params, nil
}

// fakeParseValue parses the content of a <value> whose start tag was just consumed.
func fakeParseValue(d *xml.Decoder) (any, error) {
	var text strings.Builder
	var out any
	typed := false
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.CharData:
			text.Write(t)
		case xml.EndElement: // </value>
			if typed {
				return out, nil
			}
			return text.String(), nil
		case xml.StartElement:
			typed = true
			switch t.Name.Local {
			case "string":
				var v string
				if err := d.DecodeElement(&v, &t); err != nil {
					return nil, err
				}
				out = v
			case "boolean":
				var v string
				if err := d.DecodeElement(&v, &t); err != nil {
					return nil, err
				}
				out = strings.TrimSpace(v) == "1"
			case "int", "i4":
				var v string
				if err := d.DecodeElement(&v, &t); err != nil {
					return nil, err
				}
				n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
				out = fakeInt(n)
			case "double":
				var v string
				if err := d.DecodeElement(&v, &t); err != nil {
					return nil, err
				}
				fl, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil {
					return nil, err
				}
				out = fl
			case "struct":
				m := frec{}
				for {
					tok2, err := d.Token()
					if err != nil {
						return nil, err
					}
					if ee, ok := tok2.(xml.EndElement); ok && ee.Name.Local == "struct" {
						break
					}
					se, ok := tok2.(xml.StartElement)
					if !ok || se.Name.Local != "member" {
						continue
					}
					name := ""
					var val any
					for {
						tok3, err := d.Token()
						if err != nil {
							return nil, err
						}
						if ee, ok := tok3.(xml.EndElement); ok && ee.Name.Local == "member" {
							break
						}
						se3, ok := tok3.(xml.StartElement)
						if !ok {
							continue
						}
						switch se3.Name.Local {
						case "name":
							if err := d.DecodeElement(&name, &se3); err != nil {
								return nil, err
							}
						case "value":
							if val, err = fakeParseValue(d); err != nil {
								return nil, err
							}
						}
					}
					m[name] = val
				}
				out = m
			case "array":
				list := []any{}
				for {
					tok2, err := d.Token()
					if err != nil {
						return nil, err
					}
					if ee, ok := tok2.(xml.EndElement); ok && ee.Name.Local == "array" {
						break
					}
					if se, ok := tok2.(xml.StartElement); ok && se.Name.Local == "value" {
						v, err := fakeParseValue(d)
						if err != nil {
							return nil, err
						}
						list = append(list, v)
					}
				}
				out = list
			default:
				return nil, fmt.Errorf("unsupported XML-RPC type <%s>", t.Name.Local)
			}
		}
	}
}

// fakeEncode writes a value the way XAPI does: strings untyped, ints as strings,
// datetimes as <dateTime.iso8601>.
func fakeEncode(sb *strings.Builder, v any) {
	sb.WriteString("<value>")
	switch x := v.(type) {
	case nil:
	case string:
		xml.EscapeText(sb, []byte(x))
	case bool:
		if x {
			sb.WriteString("<boolean>1</boolean>")
		} else {
			sb.WriteString("<boolean>0</boolean>")
		}
	case float64:
		sb.WriteString("<double>" + strconv.FormatFloat(x, 'f', -1, 64) + "</double>")
	case time.Time:
		sb.WriteString("<dateTime.iso8601>" + x.UTC().Format("20060102T15:04:05Z") + "</dateTime.iso8601>")
	case []string:
		sb.WriteString("<array><data>")
		for _, it := range x {
			fakeEncode(sb, it)
		}
		sb.WriteString("</data></array>")
	case []any:
		sb.WriteString("<array><data>")
		for _, it := range x {
			fakeEncode(sb, it)
		}
		sb.WriteString("</data></array>")
	case frec:
		sb.WriteString("<struct>")
		keys := make([]string, 0, len(x))
		for k := range x {
			if !strings.HasPrefix(k, "_") { // "_xxx" fields are fake-internal markers
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			sb.WriteString("<member><name>")
			xml.EscapeText(sb, []byte(k))
			sb.WriteString("</name>")
			fakeEncode(sb, x[k])
			sb.WriteString("</member>")
		}
		sb.WriteString("</struct>")
	default:
		panic(fmt.Sprintf("fakeEncode: unsupported %T", v))
	}
	sb.WriteString("</value>")
}

// --- typed argument access (raises the XAPI type errors) ---

type fargs struct {
	method string
	a      []any
}

func (x *fargs) n(want int) {
	if len(x.a) != want {
		panic(fakeFault{"MESSAGE_PARAMETER_COUNT_MISMATCH", x.method, strconv.Itoa(want + 1), strconv.Itoa(len(x.a) + 1)})
	}
}

func (x *fargs) str(i int) string {
	v, ok := x.a[i].(string)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: expected string, got %T", x.method, i, x.a[i])})
	}
	return v
}

func (x *fargs) boolean(i int) bool {
	v, ok := x.a[i].(bool)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: expected boolean, got %T", x.method, i, x.a[i])})
	}
	return v
}

// integer: XAPI int64 values travel as XML-RPC strings.
func (x *fargs) integer(i int) int64 {
	str, ok := x.a[i].(string)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: XAPI int must be a string, got %T", x.method, i, x.a[i])})
	}
	n, err := strconv.ParseInt(str, 10, 64)
	if err != nil {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: %q is not an int", x.method, i, str)})
	}
	return n
}

func (x *fargs) float(i int) float64 {
	v, ok := x.a[i].(float64)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: expected double, got %T", x.method, i, x.a[i])})
	}
	return v
}

func (x *fargs) record(i int) frec {
	v, ok := x.a[i].(frec)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: expected struct, got %T", x.method, i, x.a[i])})
	}
	return v
}

func (x *fargs) set(i int) []string {
	v, ok := x.a[i].([]any)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s arg %d: expected array, got %T", x.method, i, x.a[i])})
	}
	return strList(v)
}

// recField helpers validate fields of a create record.
func recStr(method string, rec frec, k string) string {
	v, ok := rec[k]
	if !ok {
		panic(fakeFault{"INTERNAL_ERROR", method + ": record field missing: " + k})
	}
	str, ok := v.(string)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s.%s: expected string, got %T", method, k, v)})
	}
	return str
}

func recInt(method string, rec frec, k string) int64 {
	str := recStr(method, rec, k)
	n, err := strconv.ParseInt(str, 10, 64)
	if err != nil {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s.%s: %q is not an int", method, k, str)})
	}
	return n
}

func recBool(method string, rec frec, k string) bool {
	v, ok := rec[k]
	if !ok {
		panic(fakeFault{"INTERNAL_ERROR", method + ": record field missing: " + k})
	}
	b, ok := v.(bool)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s.%s: expected boolean, got %T", method, k, v)})
	}
	return b
}

func recMap(method string, rec frec, k string) frec {
	v, ok := rec[k]
	if !ok {
		panic(fakeFault{"INTERNAL_ERROR", method + ": record field missing: " + k})
	}
	m, ok := v.(frec)
	if !ok {
		panic(fakeFault{"FIELD_TYPE_ERROR", fmt.Sprintf("%s.%s: expected struct (map), got %T", method, k, v)})
	}
	return m
}

// --- dispatch ---

func (f *fakeXAPI) dispatch(r *http.Request, method string, params []any) (val any, fault fakeFault) {
	if method == "event.from" {
		return f.eventFrom(r, params)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	defer func() {
		if rec := recover(); rec != nil {
			ff, ok := rec.(fakeFault)
			if !ok {
				panic(rec)
			}
			val, fault = nil, ff
		}
	}()
	if method == "session.login_with_password" {
		x := &fargs{method, params}
		if len(params) != 4 {
			panic(fakeFault{"MESSAGE_PARAMETER_COUNT_MISMATCH", method, "4", strconv.Itoa(len(params))})
		}
		if x.str(1) != f.password {
			panic(fakeFault{"SESSION_AUTHENTICATION_FAILED", x.str(0), "Authentication failure"})
		}
		x.str(2)
		x.str(3)
		f.logins++
		sess := fmt.Sprintf("OpaqueRef:session-%04d", f.logins)
		f.sessions[sess] = true
		return sess, nil
	}
	if len(params) == 0 {
		panic(fakeFault{"MESSAGE_PARAMETER_COUNT_MISMATCH", method, "1", "0"})
	}
	sess, _ := params[0].(string)
	if method == "session.logout" {
		delete(f.sessions, sess)
		return "", nil
	}
	if !f.sessions[sess] {
		panic(fakeFault{"SESSION_INVALID", sess})
	}
	x := &fargs{method, params[1:]}
	f.calls = append(f.calls, fakeCall{method, x.a})
	if q := f.failOnce[method]; len(q) > 0 {
		f.failOnce[method] = q[1:]
		panic(q[0])
	}
	return f.call(x), nil
}

var fakeClasses = map[string]bool{"VM": true, "VBD": true, "VDI": true, "VIF": true, "SR": true, "network": true,
	"host": true, "host_metrics": true, "pool": true, "PBD": true, "PIF": true, "VM_guest_metrics": true,
	"console": true}

func (f *fakeXAPI) call(x *fargs) any {
	class, msg, _ := strings.Cut(x.method, ".")
	if h, ok := fakeHandlers[x.method]; ok {
		return h(f, x)
	}
	if !fakeClasses[class] {
		panic(fakeFault{"MESSAGE_METHOD_UNKNOWN", x.method})
	}
	switch {
	case msg == "get_all_records":
		x.n(0)
		out := frec{}
		for ref, rec := range f.objs[class] {
			out[ref] = rec
		}
		return out
	case msg == "get_all":
		x.n(0)
		out := []string{}
		for ref := range f.objs[class] {
			out = append(out, ref)
		}
		sort.Strings(out)
		return out
	case msg == "get_record":
		x.n(1)
		return f.obj(class, x.str(0))
	case msg == "get_by_uuid":
		x.n(1)
		for ref, rec := range f.objs[class] {
			if s(rec["uuid"]) == x.str(0) {
				return ref
			}
		}
		panic(fakeFault{"UUID_INVALID", class, x.str(0)})
	case msg == "get_by_name_label":
		x.n(1)
		out := []string{}
		for ref, rec := range f.objs[class] {
			if s(rec["name_label"]) == x.str(0) {
				out = append(out, ref)
			}
		}
		sort.Strings(out)
		return out
	case strings.HasPrefix(msg, "get_"):
		x.n(1)
		rec := f.obj(class, x.str(0))
		v, ok := rec[strings.TrimPrefix(msg, "get_")]
		if !ok {
			panic(fakeFault{"MESSAGE_METHOD_UNKNOWN", x.method})
		}
		return v
	}
	panic(fakeFault{"MESSAGE_METHOD_UNKNOWN", x.method})
}

func badPower(vm, expected, actual string) fakeFault {
	return fakeFault{"VM_BAD_POWER_STATE", vm, expected, strings.ToLower(actual)}
}

// requireState raises VM_BAD_POWER_STATE unless the VM is in one of the states.
func (f *fakeXAPI) requireState(vm string, states ...string) frec {
	rec := f.obj("VM", vm)
	cur := s(rec["power_state"])
	for _, st := range states {
		if cur == st {
			return rec
		}
	}
	panic(badPower(vm, strings.ToLower(states[0]), cur))
}

func (f *fakeXAPI) attachAll(vm string, attached bool) {
	rec := f.objs["VM"][vm]
	for _, vbd := range strList(rec["VBDs"]) {
		if b := f.objs["VBD"][vbd]; b != nil && !(b["empty"] == true && attached) {
			b["currently_attached"] = attached
		}
	}
	for _, vif := range strList(rec["VIFs"]) {
		if v := f.objs["VIF"][vif]; v != nil {
			v["currently_attached"] = attached
		}
	}
}

func (f *fakeXAPI) pickHost(rec frec) string {
	if aff := s(rec["affinity"]); aff != nullRef && aff != "" {
		if h := f.objs["host"][aff]; h != nil && h["enabled"] == true {
			return aff
		}
	}
	for _, h := range []string{fkHost1, fkHost2} {
		if f.objs["host"][h]["enabled"] == true {
			return h
		}
	}
	panic(fakeFault{"NO_HOSTS_AVAILABLE"})
}

func (f *fakeXAPI) boot(vm, host string, paused bool) {
	rec := f.objs["VM"][vm]
	rec["power_state"] = "Running"
	if paused {
		rec["power_state"] = "Paused"
	}
	rec["resident_on"] = host
	f.attachAll(vm, true)
	f.addConsole(vm)
	f.touch(vm)
}

// addConsole gives a running VM its RFB console object (XAPI creates one per running
// domain; its location is the CONNECT URL on the host).
func (f *fakeXAPI) addConsole(vm string) {
	rec := f.objs["VM"][vm]
	if rec == nil || len(strList(rec["consoles"])) > 0 || f.srv == nil {
		return
	}
	ref, uuid := f.newRef("console"), f.newUUID()
	f.put("console", ref, frec{"uuid": uuid, "protocol": "rfb", "VM": vm,
		"location": f.srv.URL + "/console?uuid=" + uuid})
	f.appendRef("VM", vm, "consoles", ref)
}

func (f *fakeXAPI) dropConsoles(vm string) {
	rec := f.objs["VM"][vm]
	for _, c := range strList(rec["consoles"]) {
		f.del("console", c)
	}
	rec["consoles"] = []any{}
}

func (f *fakeXAPI) halt(vm, state string) {
	rec := f.objs["VM"][vm]
	rec["power_state"] = state
	rec["resident_on"] = nullRef
	f.attachAll(vm, false)
	f.dropConsoles(vm)
	f.touch(vm)
}

func bump(rec frec, key string) {
	n, _ := rec[key].(int)
	rec[key] = n + 1
}

// counter reads a fake-internal "_xxx" counter of a VM.
func (f *fakeXAPI) counter(vm, key string) int {
	r := f.rec("VM", vm)
	n, _ := r[key].(int)
	return n
}

// dupVM copies a VM record into a new VM with its own VBDs/VDIs/VIFs.
func (f *fakeXAPI) dupVM(src, name, targetSR string, snapshot bool) string {
	orig := f.obj("VM", src)
	// space check first (nothing is created when the SR is full)
	need := map[string]int64{}
	for _, vbd := range strList(orig["VBDs"]) {
		b := f.objs["VBD"][vbd]
		if s(b["type"]) != "Disk" {
			continue
		}
		vdi := f.objs["VDI"][s(b["VDI"])]
		sr := s(vdi["SR"])
		if targetSR != "" {
			sr = targetSR
		}
		need[sr] += i64(vdi["virtual_size"])
	}
	for sr, n := range need {
		if free := f.srFree(sr); n > free {
			panic(fakeFault{"SR_FULL", strconv.FormatInt(n, 10), strconv.FormatInt(free, 10)})
		}
	}
	ref := f.newRef("VM")
	rec := deepCopy(orig).(frec)
	for k := range rec {
		if strings.HasPrefix(k, "_") {
			delete(rec, k)
		}
	}
	rec["uuid"] = f.newUUID()
	rec["name_label"] = name
	rec["power_state"] = "Halted"
	rec["resident_on"] = nullRef
	rec["VBDs"] = []any{}
	rec["VIFs"] = []any{}
	rec["snapshots"] = []any{}
	rec["consoles"] = []any{}
	rec["is_control_domain"] = false
	rec["is_a_snapshot"] = snapshot
	rec["snapshot_of"] = nullRef
	rec["suspend_VDI"] = nullRef
	if !snapshot {
		rec["parent"] = nullRef
		rec["is_default_template"] = false
	}
	f.put("VM", ref, rec)
	for _, vbd := range strList(orig["VBDs"]) {
		b := deepCopy(f.objs["VBD"][vbd]).(frec)
		b["uuid"] = f.newUUID()
		b["VM"] = ref
		b["currently_attached"] = false
		if s(b["type"]) == "Disk" {
			ov := s(b["VDI"])
			v := deepCopy(f.objs["VDI"][ov]).(frec)
			v["uuid"] = f.newUUID()
			if targetSR != "" {
				v["SR"] = targetSR
			}
			v["is_a_snapshot"] = snapshot
			v["snapshot_of"] = nullRef
			if snapshot {
				v["snapshot_of"] = ov
			}
			v["_copied_from"] = ov
			nv := f.newRef("VDI")
			f.put("VDI", nv, v)
			f.srUse(s(v["SR"]), i64(v["virtual_size"]))
			b["VDI"] = nv
		}
		nb := f.newRef("VBD")
		f.put("VBD", nb, b)
		f.appendRef("VM", ref, "VBDs", nb)
	}
	for _, vif := range strList(orig["VIFs"]) {
		v := deepCopy(f.objs["VIF"][vif]).(frec)
		v["uuid"] = f.newUUID()
		v["VM"] = ref
		v["currently_attached"] = false
		if !snapshot {
			v["MAC"] = f.genMAC()
		}
		nv := f.newRef("VIF")
		f.put("VIF", nv, v)
		f.appendRef("VM", ref, "VIFs", nv)
	}
	return ref
}

func (f *fakeXAPI) genMAC() string {
	f.seq++
	return fmt.Sprintf("02:00:00:00:%02x:%02x", (f.seq>>8)&0xff, f.seq&0xff)
}

func (f *fakeXAPI) freeDevices(vm, listField, class, devField string) []string {
	used := map[string]bool{}
	for _, ref := range strList(f.obj("VM", vm)[listField]) {
		used[s(f.objs[class][ref][devField])] = true
	}
	out := []string{}
	for i := 0; i < 8; i++ {
		if d := strconv.Itoa(i); !used[d] {
			out = append(out, d)
		}
	}
	return out
}

func (f *fakeXAPI) takeSnapshot(x *fargs, kind string) any {
	x.n(2)
	vm, name := x.str(0), x.str(1)
	rec := f.obj("VM", vm)
	if rec["is_a_snapshot"] == true {
		panic(fakeFault{"OPERATION_NOT_ALLOWED", "cannot snapshot a snapshot"})
	}
	switch kind {
	case "checkpoint":
		f.requireState(vm, "Running")
	case "quiesce":
		if rec["_quiesce_ok"] != true {
			panic(fakeFault{"VM_SNAPSHOT_WITH_QUIESCE_NOT_SUPPORTED", vm})
		}
	}
	snap := f.dupVM(vm, name, "", true)
	sr := f.objs["VM"][snap]
	sr["snapshot_of"] = vm
	f.clock = f.clock.Add(time.Minute)
	sr["snapshot_time"] = f.clock
	sr["parent"] = rec["parent"] // based on what the VM was based on
	sr["_kind"] = kind
	if kind == "checkpoint" {
		sr["power_state"] = "Suspended"
		susp := f.newRef("VDI")
		f.put("VDI", susp, frec{"uuid": f.newUUID(), "name_label": "Suspend image", "SR": fkSR,
			"virtual_size": s(rec["memory_static_max"]), "type": "suspend", "read_only": false,
			"is_a_snapshot": false, "snapshot_of": nullRef})
		sr["suspend_VDI"] = susp
	}
	rec["parent"] = snap
	f.appendRef("VM", vm, "snapshots", snap)
	return snap
}

var reMAC = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)

var fakeHandlers map[string]func(f *fakeXAPI, x *fargs) any

func init() {
	fakeHandlers = map[string]func(f *fakeXAPI, x *fargs) any{
		// ---- VM lifecycle ----
		"VM.create": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			in := x.record(0)
			const m = "VM.create"
			rec := frec{}
			for _, k := range []string{"name_label", "name_description", "actions_after_shutdown", "actions_after_reboot",
				"actions_after_crash", "PV_bootloader", "PV_kernel", "PV_ramdisk", "PV_args", "PV_bootloader_args",
				"PV_legacy_args", "HVM_boot_policy", "PCI_bus", "recommendations", "affinity"} {
				rec[k] = recStr(m, in, k)
			}
			for _, k := range []string{"user_version", "memory_static_min", "memory_dynamic_min", "memory_dynamic_max",
				"memory_static_max", "VCPUs_max", "VCPUs_at_startup"} {
				rec[k] = strconv.FormatInt(recInt(m, in, k), 10)
			}
			for _, k := range []string{"VCPUs_params", "HVM_boot_params", "platform", "other_config"} {
				rec[k] = recMap(m, in, k)
			}
			rec["is_a_template"] = recBool(m, in, "is_a_template")
			if v, ok := in["HVM_shadow_multiplier"]; ok {
				if _, isF := v.(float64); !isF {
					panic(fakeFault{"FIELD_TYPE_ERROR", "VM.create.HVM_shadow_multiplier: expected double"})
				}
			}
			if aff := s(rec["affinity"]); aff != nullRef {
				f.obj("host", aff)
			}
			if !(i64(rec["memory_static_min"]) <= i64(rec["memory_dynamic_min"]) &&
				i64(rec["memory_dynamic_min"]) <= i64(rec["memory_dynamic_max"]) &&
				i64(rec["memory_dynamic_max"]) <= i64(rec["memory_static_max"])) {
				panic(fakeFault{"MEMORY_CONSTRAINT_VIOLATION", "static_min <= dynamic_min <= dynamic_max <= static_max"})
			}
			if n := i64(rec["VCPUs_at_startup"]); n <= 0 || n > i64(rec["VCPUs_max"]) {
				panic(fakeFault{"INVALID_VALUE", "VCPUs_at_startup", s(rec["VCPUs_at_startup"])})
			}
			if a := s(rec["actions_after_shutdown"]); a != "destroy" && a != "restart" {
				panic(fakeFault{"INVALID_VALUE", "actions_after_shutdown", a})
			}
			if a := s(rec["actions_after_reboot"]); a != "destroy" && a != "restart" {
				panic(fakeFault{"INVALID_VALUE", "actions_after_reboot", a})
			}
			switch a := s(rec["actions_after_crash"]); a {
			case "destroy", "coredump_and_destroy", "restart", "coredump_and_restart", "preserve", "rename_restart":
			default:
				panic(fakeFault{"INVALID_VALUE", "actions_after_crash", a})
			}
			for k, v := range (frec{"uuid": f.newUUID(), "power_state": "Halted", "resident_on": nullRef,
				"is_control_domain": false, "is_a_snapshot": false, "is_default_template": false,
				"snapshot_of": nullRef, "parent": nullRef, "guest_metrics": nullRef, "suspend_VDI": nullRef}) {
				rec[k] = v
			}
			rec["VBDs"], rec["VIFs"], rec["snapshots"], rec["consoles"] = []any{}, []any{}, []any{}, []any{}
			ref := f.newRef("VM")
			f.put("VM", ref, rec)
			return ref
		},
		"VM.start": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			vm, paused := x.str(0), x.boolean(1)
			x.boolean(2)
			if f.obj("VM", vm)["is_a_template"] == true {
				panic(fakeFault{"VM_IS_TEMPLATE", vm})
			}
			rec := f.requireState(vm, "Halted")
			f.boot(vm, f.pickHost(rec), paused)
			bump(rec, "_starts")
			return ""
		},
		"VM.start_on": func(f *fakeXAPI, x *fargs) any {
			x.n(4)
			vm, host, paused := x.str(0), x.str(1), x.boolean(2)
			x.boolean(3)
			if f.obj("host", host)["enabled"] != true {
				panic(fakeFault{"HOST_DISABLED", host})
			}
			rec := f.requireState(vm, "Halted")
			f.boot(vm, host, paused)
			bump(rec, "_starts")
			return ""
		},
		"VM.clean_shutdown": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.requireState(x.str(0), "Running")
			if rec["_no_tools"] == true {
				panic(fakeFault{"VM_LACKS_FEATURE", x.str(0)})
			}
			f.halt(x.str(0), "Halted")
			bump(rec, "_clean_shutdowns")
			return ""
		},
		"VM.hard_shutdown": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.requireState(x.str(0), "Running", "Paused", "Suspended")
			f.halt(x.str(0), "Halted")
			bump(rec, "_hard_shutdowns")
			return ""
		},
		"VM.clean_reboot": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			bump(f.requireState(x.str(0), "Running"), "_clean_reboots")
			f.touch(x.str(0))
			return ""
		},
		"VM.hard_reboot": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.requireState(x.str(0), "Running", "Paused")
			rec["power_state"] = "Running"
			bump(rec, "_hard_reboots")
			f.touch(x.str(0))
			return ""
		},
		"VM.suspend": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			if f.requireState(x.str(0), "Running")["_no_tools"] == true {
				// what XCP-ng 8.3 answers for an HVM guest without PV drivers
				panic(fakeFault{"VM_LACKS_FEATURE", x.str(0)})
			}
			f.halt(x.str(0), "Suspended")
			return ""
		},
		"VM.resume": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			vm, paused := x.str(0), x.boolean(1)
			x.boolean(2)
			rec := f.requireState(vm, "Suspended")
			f.boot(vm, f.pickHost(rec), paused)
			bump(rec, "_resumes")
			return ""
		},
		"VM.pause": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			f.requireState(x.str(0), "Running")["power_state"] = "Paused"
			f.touch(x.str(0))
			return ""
		},
		"VM.unpause": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.requireState(x.str(0), "Paused")
			rec["power_state"] = "Running"
			bump(rec, "_unpauses")
			f.touch(x.str(0))
			return ""
		},
		"VM.destroy": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			vm := x.str(0)
			rec := f.obj("VM", vm)
			if rec["is_control_domain"] == true {
				panic(fakeFault{"OPERATION_NOT_ALLOWED", "control domain"})
			}
			if rec["is_a_snapshot"] != true {
				f.requireState(vm, "Halted")
			}
			for _, vbd := range strList(rec["VBDs"]) {
				f.del("VBD", vbd)
			}
			for _, vif := range strList(rec["VIFs"]) {
				f.del("VIF", vif)
			}
			if of := s(rec["snapshot_of"]); of != nullRef && of != "" {
				f.removeRef("VM", of, "snapshots", vm)
			}
			// re-parent whatever was based on this object
			for ref, other := range f.objs["VM"] {
				if s(other["parent"]) == vm {
					other["parent"] = rec["parent"]
					f.touch(ref)
				}
			}
			f.del("VM", vm)
			return ""
		},
		"VM.set_VCPUs_max": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			rec := f.requireState(x.str(0), "Halted")
			n := x.integer(1)
			if n <= 0 || n < i64(rec["VCPUs_at_startup"]) {
				panic(fakeFault{"INVALID_VALUE", "VCPU values must satisfy: 0 < VCPUs_at_startup <= VCPUs_max", strconv.FormatInt(n, 10)})
			}
			rec["VCPUs_max"] = strconv.FormatInt(n, 10)
			f.touch(x.str(0))
			return ""
		},
		"VM.set_VCPUs_at_startup": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			rec := f.requireState(x.str(0), "Halted")
			n := x.integer(1)
			if n <= 0 || n > i64(rec["VCPUs_max"]) {
				panic(fakeFault{"INVALID_VALUE", "VCPU values must satisfy: 0 < VCPUs_at_startup <= VCPUs_max", strconv.FormatInt(n, 10)})
			}
			rec["VCPUs_at_startup"] = strconv.FormatInt(n, 10)
			f.touch(x.str(0))
			return ""
		},
		"VM.set_memory_limits": func(f *fakeXAPI, x *fargs) any {
			x.n(5)
			rec := f.requireState(x.str(0), "Halted")
			smin, smax, dmin, dmax := x.integer(1), x.integer(2), x.integer(3), x.integer(4)
			if !(smin <= dmin && dmin <= dmax && dmax <= smax) {
				panic(fakeFault{"MEMORY_CONSTRAINT_VIOLATION", "static_min <= dynamic_min <= dynamic_max <= static_max"})
			}
			rec["memory_static_min"] = strconv.FormatInt(smin, 10)
			rec["memory_static_max"] = strconv.FormatInt(smax, 10)
			rec["memory_dynamic_min"] = strconv.FormatInt(dmin, 10)
			rec["memory_dynamic_max"] = strconv.FormatInt(dmax, 10)
			f.touch(x.str(0))
			return ""
		},
		"VM.set_is_a_template": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			f.requireState(x.str(0), "Halted")["is_a_template"] = x.boolean(1)
			f.touch(x.str(0))
			return ""
		},
		"VM.set_name_description": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			f.obj("VM", x.str(0))["name_description"] = x.str(1)
			return ""
		},
		"VM.set_affinity": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			if x.str(1) != nullRef {
				f.obj("host", x.str(1))
			}
			f.obj("VM", x.str(0))["affinity"] = x.str(1)
			return ""
		},
		"VM.add_to_other_config": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			oc := f.obj("VM", x.str(0))["other_config"].(frec)
			if _, dup := oc[x.str(1)]; dup {
				panic(fakeFault{"MAP_DUPLICATE_KEY", "VM", "other_config", x.str(0), x.str(1)})
			}
			oc[x.str(1)] = x.str(2)
			return ""
		},
		"VM.remove_from_other_config": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			delete(f.obj("VM", x.str(0))["other_config"].(frec), x.str(1))
			return ""
		},
		"VM.add_to_VCPUs_params": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			params := f.obj("VM", x.str(0))["VCPUs_params"].(frec)
			if _, dup := params[x.str(1)]; dup {
				panic(fakeFault{"MAP_DUPLICATE_KEY", "VM", "VCPUs_params", x.str(0), x.str(1)})
			}
			params[x.str(1)] = x.str(2)
			f.touch(x.str(0))
			return ""
		},
		"VM.remove_from_VCPUs_params": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			delete(f.obj("VM", x.str(0))["VCPUs_params"].(frec), x.str(1))
			f.touch(x.str(0))
			return ""
		},
		"VM.set_memory_dynamic_range": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			rec := f.obj("VM", x.str(0)) // allowed in any power state
			dmin, dmax := x.integer(1), x.integer(2)
			if !(i64(rec["memory_static_min"]) <= dmin && dmin <= dmax && dmax <= i64(rec["memory_static_max"])) {
				panic(fakeFault{"MEMORY_CONSTRAINT_VIOLATION", "static_min <= dynamic_min <= dynamic_max <= static_max"})
			}
			rec["memory_dynamic_min"] = strconv.FormatInt(dmin, 10)
			rec["memory_dynamic_max"] = strconv.FormatInt(dmax, 10)
			f.touch(x.str(0))
			return ""
		},
		"VM.get_allowed_VBD_devices": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			return f.freeDevices(x.str(0), "VBDs", "VBD", "userdevice")
		},
		"VM.get_allowed_VIF_devices": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			return f.freeDevices(x.str(0), "VIFs", "VIF", "device")
		},
		// ---- snapshots / clone / migrate ----
		"VM.snapshot":              func(f *fakeXAPI, x *fargs) any { return f.takeSnapshot(x, "snapshot") },
		"VM.snapshot_with_quiesce": func(f *fakeXAPI, x *fargs) any { return f.takeSnapshot(x, "quiesce") },
		"VM.checkpoint":            func(f *fakeXAPI, x *fargs) any { return f.takeSnapshot(x, "checkpoint") },
		"VM.revert": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			snap := x.str(0)
			srec := f.obj("VM", snap)
			if srec["is_a_snapshot"] != true {
				panic(fakeFault{"OPERATION_NOT_ALLOWED", "VM.revert needs a snapshot"})
			}
			vm := s(srec["snapshot_of"])
			rec := f.obj("VM", vm)
			for _, k := range []string{"VCPUs_max", "VCPUs_at_startup", "memory_static_min", "memory_static_max",
				"memory_dynamic_min", "memory_dynamic_max"} {
				rec[k] = srec[k]
			}
			state := "Halted"
			if s(srec["power_state"]) == "Suspended" {
				state = "Suspended"
			}
			f.halt(vm, state)
			rec["parent"] = snap
			rec["_reverted_to"] = snap
			return ""
		},
		"VM.clone": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			if f.obj("VM", x.str(0))["is_a_snapshot"] != true {
				f.requireState(x.str(0), "Halted")
			}
			ref := f.dupVM(x.str(0), x.str(1), "", false)
			f.objs["VM"][ref]["_origin"] = "clone:" + x.str(0)
			return ref
		},
		"VM.copy": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			if f.obj("VM", x.str(0))["is_a_snapshot"] != true {
				f.requireState(x.str(0), "Halted")
			}
			sr := x.str(2)
			if _, ok := f.objs["SR"][sr]; !ok {
				sr = "" // "an invalid reference => use the existing SRs"
			}
			ref := f.dupVM(x.str(0), x.str(1), sr, false)
			f.objs["VM"][ref]["_origin"] = "copy:" + x.str(0)
			return ref
		},
		"VM.provision": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			f.obj("VM", x.str(0))["_provisioned"] = true
			return ""
		},
		"VM.pool_migrate": func(f *fakeXAPI, x *fargs) any {
			x.n(3)
			vm, host := x.str(0), x.str(1)
			opts := x.record(2)
			h := f.obj("host", host)
			rec := f.requireState(vm, "Running")
			if h["enabled"] != true {
				panic(fakeFault{"HOST_DISABLED", host})
			}
			rec["resident_on"] = host
			rec["_migrate_live"] = s(opts["live"])
			bump(rec, "_migrations")
			f.touch(vm)
			return ""
		},
		// ---- VDI ----
		"VDI.create": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			in := x.record(0)
			const m = "VDI.create"
			sr := recStr(m, in, "SR")
			if s(f.obj("SR", sr)["type"]) == "udev" {
				panic(fakeFault{"SR_OPERATION_NOT_SUPPORTED", sr})
			}
			size := recInt(m, in, "virtual_size")
			typ := recStr(m, in, "type")
			if typ != "user" && typ != "system" && typ != "ephemeral" {
				panic(fakeFault{"INVALID_VALUE", "type", typ})
			}
			recMap(m, in, "other_config")
			if free := f.srFree(sr); size > free {
				panic(fakeFault{"SR_FULL", strconv.FormatInt(size, 10), strconv.FormatInt(free, 10)})
			}
			ref := f.newRef("VDI")
			f.put("VDI", ref, frec{"uuid": f.newUUID(), "name_label": recStr(m, in, "name_label"),
				"name_description": recStr(m, in, "name_description"), "SR": sr,
				"virtual_size": strconv.FormatInt(size, 10), "type": typ,
				"sharable": recBool(m, in, "sharable"), "read_only": recBool(m, in, "read_only"),
				"physical_utilisation": "0", "managed": true, "sm_config": frec{"vdi_type": "vhd"},
				"is_a_snapshot": false, "snapshot_of": nullRef})
			f.srUse(sr, size)
			return ref
		},
		"VDI.destroy": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			vdi := x.str(0)
			rec := f.obj("VDI", vdi)
			if s(f.objs["SR"][s(rec["SR"])]["type"]) == "udev" {
				panic(fakeFault{"SR_OPERATION_NOT_SUPPORTED", s(rec["SR"])})
			}
			for _, b := range f.objs["VBD"] {
				if s(b["VDI"]) == vdi && b["currently_attached"] == true {
					panic(fakeFault{"VDI_IN_USE", vdi, "destroy"})
				}
			}
			// Like XAPI, the VBDs still pointing at the VDI go with it: a disk VBD is
			// destroyed, a CD drive is left empty. (This is why the provider refuses to
			// delete a volume that has a VBD.)
			for ref, b := range f.objs["VBD"] {
				if s(b["VDI"]) != vdi {
					continue
				}
				if s(b["type"]) == "CD" {
					b["VDI"], b["empty"] = nullRef, true
					continue
				}
				f.removeRef("VM", s(b["VM"]), "VBDs", ref)
				f.del("VBD", ref)
			}
			f.srUse(s(rec["SR"]), -i64(rec["virtual_size"]))
			f.del("VDI", vdi)
			return ""
		},
		"VDI.resize": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			rec := f.obj("VDI", x.str(0))
			size, cur := x.integer(1), i64(rec["virtual_size"])
			if size < cur {
				panic(fakeFault{"SR_BACKEND_FAILURE_79", "", "VDI Invalid size [opterr=shrinking not allowed]", ""})
			}
			if free := f.srFree(s(rec["SR"])); size-cur > free {
				panic(fakeFault{"SR_FULL", strconv.FormatInt(size-cur, 10), strconv.FormatInt(free, 10)})
			}
			f.srUse(s(rec["SR"]), size-cur)
			rec["virtual_size"] = strconv.FormatInt(size, 10)
			return ""
		},
		// ---- VBD ----
		"VBD.create": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			in := x.record(0)
			const m = "VBD.create"
			vm := recStr(m, in, "VM")
			f.obj("VM", vm)
			empty := recBool(m, in, "empty")
			vdi := recStr(m, in, "VDI")
			if !empty {
				f.obj("VDI", vdi)
			} else if vdi != nullRef {
				panic(fakeFault{"INVALID_VALUE", "VDI", "an empty VBD must have a null VDI"})
			}
			mode, typ := recStr(m, in, "mode"), recStr(m, in, "type")
			if mode != "RW" && mode != "RO" {
				panic(fakeFault{"INVALID_VALUE", "mode", mode})
			}
			if typ != "Disk" && typ != "CD" {
				panic(fakeFault{"INVALID_VALUE", "type", typ})
			}
			if empty && typ != "CD" {
				panic(fakeFault{"VBD_NOT_REMOVABLE_MEDIA", "empty Disk"})
			}
			dev := recStr(m, in, "userdevice")
			free := false
			for _, d := range f.freeDevices(vm, "VBDs", "VBD", "userdevice") {
				free = free || d == dev
			}
			if !free {
				panic(fakeFault{"DEVICE_ALREADY_EXISTS", dev})
			}
			recMap(m, in, "other_config")
			recStr(m, in, "qos_algorithm_type")
			recMap(m, in, "qos_algorithm_params")
			ref := f.newRef("VBD")
			f.put("VBD", ref, frec{"uuid": f.newUUID(), "VM": vm, "VDI": vdi, "userdevice": dev,
				"bootable": recBool(m, in, "bootable"), "mode": mode, "type": typ,
				"unpluggable": recBool(m, in, "unpluggable"), "empty": empty, "currently_attached": false})
			f.appendRef("VM", vm, "VBDs", ref)
			return ref
		},
		"VBD.plug": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VBD", x.str(0))
			f.requireState(s(rec["VM"]), "Running")
			if rec["currently_attached"] == true {
				panic(fakeFault{"DEVICE_ALREADY_ATTACHED", x.str(0)})
			}
			rec["currently_attached"] = true
			return ""
		},
		"VBD.unplug": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VBD", x.str(0))
			if rec["currently_attached"] != true {
				panic(fakeFault{"DEVICE_ALREADY_DETACHED", x.str(0)})
			}
			rec["currently_attached"] = false
			return ""
		},
		"VBD.destroy": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VBD", x.str(0))
			if rec["currently_attached"] == true {
				panic(fakeFault{"OPERATION_NOT_ALLOWED", "VBD '" + x.str(0) + "' still attached to '" + s(rec["VM"]) + "'"})
			}
			f.removeRef("VM", s(rec["VM"]), "VBDs", x.str(0))
			f.del("VBD", x.str(0))
			return ""
		},
		"VBD.insert": func(f *fakeXAPI, x *fargs) any {
			x.n(2)
			rec := f.obj("VBD", x.str(0))
			if s(rec["type"]) != "CD" {
				panic(fakeFault{"VBD_NOT_REMOVABLE_MEDIA", x.str(0)})
			}
			if rec["empty"] != true {
				panic(fakeFault{"VBD_NOT_EMPTY", x.str(0)})
			}
			f.obj("VDI", x.str(1))
			rec["VDI"], rec["empty"] = x.str(1), false
			return ""
		},
		"VBD.eject": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VBD", x.str(0))
			if s(rec["type"]) != "CD" {
				panic(fakeFault{"VBD_NOT_REMOVABLE_MEDIA", x.str(0)})
			}
			if rec["empty"] == true {
				panic(fakeFault{"VBD_IS_EMPTY", x.str(0)})
			}
			rec["VDI"], rec["empty"] = nullRef, true
			return ""
		},
		// ---- VIF ----
		"VIF.create": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			in := x.record(0)
			const m = "VIF.create"
			vm, network := recStr(m, in, "VM"), recStr(m, in, "network")
			f.obj("VM", vm)
			f.obj("network", network)
			dev := recStr(m, in, "device")
			free := false
			for _, d := range f.freeDevices(vm, "VIFs", "VIF", "device") {
				free = free || d == dev
			}
			if !free {
				panic(fakeFault{"DEVICE_ALREADY_EXISTS", dev})
			}
			mac := recStr(m, in, "MAC")
			if mac == "" {
				mac = f.genMAC()
			} else if !reMAC.MatchString(mac) {
				panic(fakeFault{"MAC_INVALID", mac})
			}
			mtu := recInt(m, in, "MTU")
			recMap(m, in, "other_config")
			recStr(m, in, "qos_algorithm_type")
			recMap(m, in, "qos_algorithm_params")
			ref := f.newRef("VIF")
			f.put("VIF", ref, frec{"uuid": f.newUUID(), "VM": vm, "network": network, "device": dev, "MAC": mac,
				"MTU": strconv.FormatInt(mtu, 10), "currently_attached": false})
			f.appendRef("VM", vm, "VIFs", ref)
			return ref
		},
		"VIF.plug": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VIF", x.str(0))
			f.requireState(s(rec["VM"]), "Running")
			if rec["currently_attached"] == true {
				panic(fakeFault{"DEVICE_ALREADY_ATTACHED", x.str(0)})
			}
			rec["currently_attached"] = true
			return ""
		},
		"VIF.unplug": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VIF", x.str(0))
			if rec["currently_attached"] != true {
				panic(fakeFault{"DEVICE_ALREADY_DETACHED", x.str(0)})
			}
			rec["currently_attached"] = false
			return ""
		},
		"VIF.destroy": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			rec := f.obj("VIF", x.str(0))
			if rec["currently_attached"] == true {
				panic(fakeFault{"OPERATION_NOT_ALLOWED", "VIF still attached"})
			}
			f.removeRef("VM", s(rec["VM"]), "VIFs", x.str(0))
			f.del("VIF", x.str(0))
			return ""
		},
		// ---- host ----
		"host.disable": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			f.obj("host", x.str(0))["enabled"] = false
			f.touch(x.str(0))
			return ""
		},
		"host.enable": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			f.obj("host", x.str(0))["enabled"] = true
			f.touch(x.str(0))
			return ""
		},
		"host.evacuate": func(f *fakeXAPI, x *fargs) any {
			x.n(1)
			host := x.str(0)
			f.obj("host", host)
			target := ""
			for _, h := range []string{fkHost1, fkHost2} {
				if h != host && f.objs["host"][h]["enabled"] == true {
					target = h
				}
			}
			for ref, vm := range f.objs["VM"] {
				if s(vm["resident_on"]) != host || vm["is_control_domain"] == true {
					continue
				}
				if target == "" {
					panic(fakeFault{"NO_HOSTS_AVAILABLE"})
				}
				vm["resident_on"] = target
				bump(vm, "_migrations")
				f.touch(ref)
			}
			return ""
		},
	}
}

// --- event.from ---

func (f *fakeXAPI) eventFrom(r *http.Request, params []any) (any, fakeFault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(params) != 4 {
		return nil, fakeFault{"MESSAGE_PARAMETER_COUNT_MISMATCH", "event.from", "4", strconv.Itoa(len(params))}
	}
	sess, _ := params[0].(string)
	if !f.sessions[sess] {
		return nil, fakeFault{"SESSION_INVALID", sess}
	}
	classList, okC := params[1].([]any)
	token, okT := params[2].(string)
	timeout, okF := params[3].(float64)
	if !okC || !okT || !okF {
		return nil, fakeFault{"FIELD_TYPE_ERROR", "event.from(classes : string set, token : string, timeout : float)"}
	}
	f.calls = append(f.calls, fakeCall{"event.from", params[1:]})
	if q := f.failOnce["event.from"]; len(q) > 0 {
		f.failOnce["event.from"] = q[1:]
		return nil, q[0]
	}
	classes := map[string]string{} // lower-case -> store class
	for _, c := range strList(classList) {
		for known := range fakeClasses {
			if strings.EqualFold(c, known) || c == "*" {
				classes[strings.ToLower(known)] = known
			}
		}
	}
	since := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil {
			return nil, fakeFault{"EVENT_FROM_TOKEN_PARSE_FAILURE", token}
		}
		since = n
	}
	if timeout > 2 {
		timeout = 2 // keep the test suite fast; the client asked for a real long-poll
	}
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for {
		events := []any{}
		for lower, class := range classes {
			for ref, rec := range f.objs[class] {
				if f.mver[ref] <= since {
					continue
				}
				op := "mod"
				if f.cver[ref] > since {
					op = "add"
				}
				events = append(events, frec{"id": strconv.Itoa(f.mver[ref]), "timestamp": "0", "class": lower,
					"operation": op, "ref": ref, "snapshot": rec})
			}
		}
		for _, d := range f.deleted {
			if d.ver > since && classes[strings.ToLower(d.class)] != "" {
				events = append(events, frec{"id": strconv.Itoa(d.ver), "timestamp": "0",
					"class": strings.ToLower(d.class), "operation": "del", "ref": d.ref})
			}
		}
		if len(events) > 0 || !time.Now().Before(deadline) {
			sort.Slice(events, func(i, j int) bool {
				return i64(events[i].(frec)["id"]) < i64(events[j].(frec)["id"])
			})
			return frec{"events": events, "valid_ref_counts": frec{}, "token": strconv.Itoa(f.ver)}, nil
		}
		ch := f.notify
		f.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
		case <-r.Context().Done():
		}
		f.mu.Lock()
		if r.Context().Err() != nil {
			return frec{"events": []any{}, "valid_ref_counts": frec{}, "token": strconv.Itoa(f.ver)}, nil
		}
	}
}

// --- HTTP handlers ---

// httpAuth validates the session of an HTTP-handler request (cookie or query) and
// records the request. It answers 403 itself and returns false when refused.
func (f *fakeXAPI) httpAuth(w http.ResponseWriter, r *http.Request) bool {
	req := fakeHTTPReq{path: r.URL.Path, host: r.Host, query: map[string]string{}}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			req.query[k] = v[0]
		}
	}
	sess := ""
	if c, err := r.Cookie("session_id"); err == nil {
		req.viaCookie = true
		if !f.rejectCookie {
			sess = c.Value
		}
	}
	if q := r.URL.Query().Get("session_id"); q != "" {
		req.viaQuery = true
		sess = q
	}
	f.httpReqs = append(f.httpReqs, req)
	if !f.sessions[sess] {
		http.Error(w, "Authentication failed", http.StatusForbidden)
		return false
	}
	return true
}

func (f *fakeXAPI) serveExport(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if !f.httpAuth(w, r) {
		f.mu.Unlock()
		return
	}
	q := r.URL.Query()
	format := q.Get("format")
	if format != "vhd" && format != "raw" {
		f.mu.Unlock()
		http.Error(w, "unsupported format", http.StatusBadRequest)
		return
	}
	vdiRef, uuid := "", ""
	for ref, rec := range f.objs["VDI"] {
		if ref == q.Get("vdi") || s(rec["uuid"]) == q.Get("vdi") {
			vdiRef, uuid = ref, s(rec["uuid"])
		}
	}
	if vdiRef == "" {
		f.mu.Unlock()
		http.Error(w, "VDI not found", http.StatusNotFound)
		return
	}
	for _, b := range f.objs["VBD"] {
		if s(b["VDI"]) == vdiRef && b["currently_attached"] == true && s(b["mode"]) == "RW" {
			f.mu.Unlock()
			http.Error(w, "VDI_IN_USE", http.StatusInternalServerError)
			return
		}
	}
	if _, broken := f.exportData["FAIL"]; broken { // test knob: the handler itself fails
		f.mu.Unlock()
		http.Error(w, "INTERNAL_ERROR: sparse_dd failed", http.StatusInternalServerError)
		return
	}
	data := f.exportData[uuid]
	if data == nil {
		data = []byte(format + "-image-of-" + uuid)
	}
	chunks := f.exportChunks
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/octet-stream")
	if chunks <= 0 {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Write(data)
		return
	}
	// chunked: no Content-Length, flushed piece by piece with pauses
	fl, _ := w.(http.Flusher)
	size := (len(data) + chunks - 1) / chunks
	for off := 0; off < len(data); off += size {
		end := off + size
		if end > len(data) {
			end = len(data)
		}
		w.Write(data[off:end])
		if fl != nil {
			fl.Flush()
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fakeXAPI) serveRRD(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.httpAuth(w, r) {
		return
	}
	q := r.URL.Query()
	start, err := strconv.ParseInt(q.Get("start"), 10, 64)
	if err != nil {
		http.Error(w, "start is required", http.StatusBadRequest)
		return
	}
	withHost := q.Get("host") == "true"
	vmFilter := q.Get("vm_uuid")
	running := map[string]bool{}
	for _, vm := range f.objs["VM"] {
		if s(vm["power_state"]) == "Running" {
			running[s(vm["uuid"])] = true
		}
	}
	var cols []int
	for i, entry := range f.rrdLegend {
		parts := strings.SplitN(entry, ":", 4)
		switch parts[1] {
		case "host":
			if withHost {
				cols = append(cols, i)
			}
		case "vm":
			// an RRD only exists for a VM that is running on the host
			if running[parts[2]] && (vmFilter == "" || vmFilter == parts[2]) {
				cols = append(cols, i)
			}
		}
	}
	var sb strings.Builder
	sb.WriteString("<xport><meta>")
	fmt.Fprintf(&sb, "<start>%d</start><step>%d</step><end>%d</end>", start, f.rrdStep, start+f.rrdStep*int64(len(f.rrdRows)))
	var rows []fakeRRDRow
	for _, row := range f.rrdRows {
		if row.t >= start {
			rows = append(rows, row)
		}
	}
	// XAPI lists the newest row first
	sort.Slice(rows, func(i, j int) bool { return rows[i].t > rows[j].t })
	fmt.Fprintf(&sb, "<rows>%d</rows><columns>%d</columns><legend>", len(rows), len(cols))
	for _, c := range cols {
		sb.WriteString("<entry>" + f.rrdLegend[c] + "</entry>")
	}
	sb.WriteString("</legend></meta><data>")
	for _, row := range rows {
		fmt.Fprintf(&sb, "<row><t>%d</t>", row.t)
		for _, c := range cols {
			sb.WriteString("<v>" + row.vals[c] + "</v>")
		}
		sb.WriteString("</row>")
	}
	sb.WriteString("</data></xport>")
	w.Header().Set("Content-Type", "text/xml")
	io.WriteString(w, sb.String())
}

// fakeRFBBanner is what the fake console sends first, like a real RFB server.
const fakeRFBBanner = "RFB 003.008\n"

// serveConsole is the XAPI console tunnel: "CONNECT /console?uuid=<console uuid>"
// authenticated by the session, answered with "200 OK" and then the raw RFB stream
// of the VM (here: the RFB banner, then an echo of whatever the client sends).
func (f *fakeXAPI) serveConsole(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if !f.httpAuth(w, r) {
		f.mu.Unlock()
		return
	}
	if r.Method != http.MethodConnect {
		f.mu.Unlock()
		http.Error(w, "the console handler needs CONNECT", http.StatusMethodNotAllowed)
		return
	}
	found := false
	for _, c := range f.objs["console"] {
		if s(c["uuid"]) == r.URL.Query().Get("uuid") {
			found = true
		}
	}
	f.mu.Unlock()
	if !found {
		http.Error(w, "Console not found", http.StatusNotFound)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	go func() {
		defer conn.Close()
		rw.WriteString("HTTP/1.1 200 OK\r\nConnection: keep-alive\r\nCache-Control: no-cache, no-store\r\n\r\n" + fakeRFBBanner)
		rw.Flush()
		buf := make([]byte, 4096)
		for {
			n, err := rw.Read(buf)
			if n > 0 {
				rw.Write(buf[:n])
				rw.Flush()
			}
			if err != nil {
				return
			}
		}
	}()
}
