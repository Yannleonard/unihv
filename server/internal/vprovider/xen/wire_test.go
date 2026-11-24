// wire_test.go covers the XML-RPC codec at the WIRE level, independently of the
// stateful fake: response decoding against literal XAPI <methodResponse> bodies
// (the shapes a XenServer / XCP-ng pool master emits) and request encoding against
// a literal <methodCall>.
package xen

import (
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const respSessionLogin = `<?xml version="1.0"?>
<methodResponse><params><param><value><struct>
  <member><name>Status</name><value>Success</value></member>
  <member><name>Value</name><value>OpaqueRef:b7e5c0a1-1111-2222-3333-444455556666</value></member>
</struct></value></param></params></methodResponse>`

// VM.get_all_records: a struct keyed by VM opaque ref (one running UEFI VM, the dom0
// control domain, a built-in template and a snapshot carrying a dateTime).
const respVMGetAllRecords = `<?xml version="1.0"?>
<methodResponse><params><param><value><struct>
 <member><name>Status</name><value>Success</value></member>
 <member><name>Value</name><value><struct>
  <member><name>OpaqueRef:vm-running-aaaa</name><value><struct>
    <member><name>uuid</name><value>11111111-aaaa-bbbb-cccc-000000000001</value></member>
    <member><name>name_label</name><value>prod-web-01</value></member>
    <member><name>power_state</name><value>Running</value></member>
    <member><name>resident_on</name><value>OpaqueRef:host-aaaa</value></member>
    <member><name>affinity</name><value>OpaqueRef:NULL</value></member>
    <member><name>VCPUs_max</name><value>4</value></member>
    <member><name>memory_static_max</name><value>4294967296</value></member>
    <member><name>HVM_boot_policy</name><value>BIOS order</value></member>
    <member><name>is_control_domain</name><value><boolean>0</boolean></value></member>
    <member><name>is_a_snapshot</name><value><boolean>0</boolean></value></member>
    <member><name>is_a_template</name><value><boolean>0</boolean></value></member>
    <member><name>HVM_boot_params</name><value><struct>
       <member><name>firmware</name><value>uefi</value></member>
    </struct></value></member>
    <member><name>other_config</name><value><struct>
       <member><name>base_template_name</name><value>Debian Bookworm 12</value></member>
    </struct></value></member>
    <member><name>VBDs</name><value><array><data>
       <value>OpaqueRef:vbd-1</value>
    </data></array></value></member>
    <member><name>VIFs</name><value><array><data>
       <value>OpaqueRef:vif-1</value>
    </data></array></value></member>
    <member><name>snapshots</name><value><array><data>
       <value>OpaqueRef:snap-1</value>
    </data></array></value></member>
  </struct></value></member>
  <member><name>OpaqueRef:vm-dom0-cccc</name><value><struct>
    <member><name>uuid</name><value>33333333-aaaa-bbbb-cccc-000000000003</value></member>
    <member><name>name_label</name><value>Control domain on host: xcp-host-1</value></member>
    <member><name>power_state</name><value>Running</value></member>
    <member><name>is_control_domain</name><value><boolean>1</boolean></value></member>
    <member><name>is_a_snapshot</name><value><boolean>0</boolean></value></member>
    <member><name>is_a_template</name><value><boolean>0</boolean></value></member>
  </struct></value></member>
  <member><name>OpaqueRef:vm-template-dddd</name><value><struct>
    <member><name>uuid</name><value>44444444-aaaa-bbbb-cccc-000000000004</value></member>
    <member><name>name_label</name><value>Debian Bookworm 12 template</value></member>
    <member><name>power_state</name><value>Halted</value></member>
    <member><name>is_control_domain</name><value><boolean>0</boolean></value></member>
    <member><name>is_a_snapshot</name><value><boolean>0</boolean></value></member>
    <member><name>is_a_template</name><value><boolean>1</boolean></value></member>
    <member><name>is_default_template</name><value><boolean>1</boolean></value></member>
  </struct></value></member>
  <member><name>OpaqueRef:snap-1</name><value><struct>
    <member><name>uuid</name><value>55555555-aaaa-bbbb-cccc-000000000005</value></member>
    <member><name>name_label</name><value>pre-upgrade</value></member>
    <member><name>power_state</name><value>Halted</value></member>
    <member><name>is_a_snapshot</name><value><boolean>1</boolean></value></member>
    <member><name>is_a_template</name><value><boolean>1</boolean></value></member>
    <member><name>snapshot_time</name><value><dateTime.iso8601>20240115T13:45:00Z</dateTime.iso8601></value></member>
  </struct></value></member>
 </struct></value></member>
</struct></value></param></params></methodResponse>`

// A XAPI Failure: VM_BAD_POWER_STATE (e.g. starting an already-running VM).
const respBadPowerState = `<?xml version="1.0"?>
<methodResponse><params><param><value><struct>
  <member><name>Status</name><value>Failure</value></member>
  <member><name>ErrorDescription</name><value><array><data>
    <value>VM_BAD_POWER_STATE</value>
    <value>OpaqueRef:vm-running-aaaa</value>
    <value>halted</value>
    <value>running</value>
  </data></array></value></member>
</struct></value></param></params></methodResponse>`

func TestWire_DecodeSuccessScalar(t *testing.T) {
	v, err := decodeMethodResponse([]byte(respSessionLogin))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.text(); got != "OpaqueRef:b7e5c0a1-1111-2222-3333-444455556666" {
		t.Fatalf("session ref = %q", got)
	}
}

func TestWire_DecodeVMRecords(t *testing.T) {
	v, err := decodeMethodResponse([]byte(respVMGetAllRecords))
	if err != nil {
		t.Fatal(err)
	}
	recs := v.structMap()
	if len(recs) != 4 {
		t.Fatalf("decoded %d records, want 4", len(recs))
	}
	run := parseVMRecord("OpaqueRef:vm-running-aaaa", recs["OpaqueRef:vm-running-aaaa"])
	if run == nil {
		t.Fatal("running VM filtered out")
	}
	if run.NameLabel != "prod-web-01" || run.PowerState != psRunning || run.VCPUsMax != 4 ||
		run.MemoryB != 4294967296 || !run.UEFI || !run.HVM || run.ResidentOn != "OpaqueRef:host-aaaa" ||
		run.Affinity != "" || len(run.VBDs) != 1 || len(run.VIFs) != 1 || len(run.Snapshots) != 1 {
		t.Errorf("running VM decoded wrong: %+v", run)
	}
	if run.Labels["base_template_name"] != "Debian Bookworm 12" {
		t.Errorf("other_config not decoded into labels: %+v", run.Labels)
	}
	if d := parseVMRecord("OpaqueRef:vm-dom0-cccc", recs["OpaqueRef:vm-dom0-cccc"]); d == nil || !d.IsControl {
		t.Errorf("control domain must be kept and flagged: %+v", d)
	}
	if tm := parseVMRecord("OpaqueRef:vm-template-dddd", recs["OpaqueRef:vm-template-dddd"]); tm != nil {
		t.Errorf("built-in template must be hidden, got %+v", tm)
	}
	if sn := parseVMRecord("OpaqueRef:snap-1", recs["OpaqueRef:snap-1"]); sn != nil {
		t.Errorf("snapshot VM object must be hidden, got %+v", sn)
	}
	// XAPI datetimes are <dateTime.iso8601> elements, not plain strings.
	ts := parseXapiTime(recs["OpaqueRef:snap-1"].field("snapshot_time").text())
	if ts.IsZero() || ts.Year() != 2024 || ts.Hour() != 13 {
		t.Errorf("dateTime.iso8601 not decoded: %v", ts)
	}
}

func TestWire_DecodeFailure(t *testing.T) {
	_, err := decodeMethodResponse([]byte(respBadPowerState))
	var f *xapiFault
	if !errors.As(err, &f) || f.code != "VM_BAD_POWER_STATE" || len(f.params) != 4 {
		t.Fatalf("expected *xapiFault VM_BAD_POWER_STATE with 4 params, got %T %v", err, err)
	}
	mapped := mapXapiErr(err)
	if !errors.Is(mapped, vp.ErrConflict) {
		t.Errorf("VM_BAD_POWER_STATE mapped to %v, want ErrConflict", mapped)
	}
	if !errors.As(mapped, &f) {
		t.Error("the mapped error must still carry the *xapiFault")
	}
}

func TestWire_NonEnvelopeIsAnError(t *testing.T) {
	for name, body := range map[string]string{
		"not xml":     "<html>502 Bad Gateway</html>",
		"no envelope": `<?xml version="1.0"?><methodResponse><params><param><value>ok</value></param></params></methodResponse>`,
		"no params":   `<?xml version="1.0"?><methodResponse></methodResponse>`,
	} {
		if v, err := decodeMethodResponse([]byte(body)); err == nil {
			t.Errorf("%s: decoded to %+v, want an error", name, v)
		}
	}
	fault := `<?xml version="1.0"?><methodResponse><fault><value><struct>
	  <member><name>faultCode</name><value><int>-1</int></value></member>
	  <member><name>faultString</name><value><string>malformed call</string></value></member>
	</struct></value></fault></methodResponse>`
	if _, err := decodeMethodResponse([]byte(fault)); err == nil || faultCode(err) != "malformed call" {
		t.Errorf("XML-RPC <fault> must be an error, got %v", err)
	}
}

// The exact bytes sent for VM.start(session, vm, start_paused, force) and for a
// record-taking call: ints as strings, bools as <boolean>, maps as <struct>, sets
// as <array>, floats as <double>.
func TestWire_EncodeMethodCall(t *testing.T) {
	got, err := encodeMethodCall("VM.start", []xmlrpcValue{
		xmlrpcString("OpaqueRef:s"), xmlrpcString("OpaqueRef:vm<&>"), xmlrpcBool(false), xmlrpcBool(true)})
	if err != nil {
		t.Fatal(err)
	}
	want := `<?xml version="1.0"?><methodCall><methodName>VM.start</methodName><params>` +
		`<param><value><string>OpaqueRef:s</string></value></param>` +
		`<param><value><string>OpaqueRef:vm&lt;&amp;&gt;</string></value></param>` +
		`<param><value><boolean>0</boolean></value></param>` +
		`<param><value><boolean>1</boolean></value></param>` +
		`</params></methodCall>`
	if string(got) != want {
		t.Errorf("VM.start wire bytes:\n got %s\nwant %s", got, want)
	}
	got, err = encodeMethodCall("X.create", []xmlrpcValue{xmlrpcStruct(map[string]xmlrpcValue{
		"virtual_size": xmlrpcInt64(5 << 30),
		"tags":         xmlrpcStringSet("a"),
		"other_config": xmlrpcStringMap(map[string]string{"k": "v"}),
		"timeout":      xmlrpcDouble(30),
	})})
	if err != nil {
		t.Fatal(err)
	}
	want = `<?xml version="1.0"?><methodCall><methodName>X.create</methodName><params><param><value><struct>` +
		`<member><name>other_config</name><value><struct><member><name>k</name><value><string>v</string></value></member></struct></value></member>` +
		`<member><name>tags</name><value><array><data><value><string>a</string></value></data></array></value></member>` +
		`<member><name>timeout</name><value><double>30</double></value></member>` +
		`<member><name>virtual_size</name><value><string>5368709120</string></value></member>` +
		`</struct></value></param></params></methodCall>`
	if string(got) != want {
		t.Errorf("record wire bytes:\n got %s\nwant %s", got, want)
	}
}

func TestWire_FaultToSentinel(t *testing.T) {
	cases := map[string]error{
		"HANDLE_INVALID": vp.ErrNotFound, "UUID_INVALID": vp.ErrNotFound,
		"VM_BAD_POWER_STATE": vp.ErrConflict, "SR_FULL": vp.ErrConflict, "VDI_IN_USE": vp.ErrConflict,
		"OTHER_OPERATION_IN_PROGRESS": vp.ErrConflict, "NO_HOSTS_AVAILABLE": vp.ErrConflict,
		"HOST_NOT_ENOUGH_FREE_MEMORY": vp.ErrConflict, "VBD_IS_EMPTY": vp.ErrConflict,
		"INVALID_VALUE": vp.ErrInvalidSpec, "MAC_INVALID": vp.ErrInvalidSpec,
		"MEMORY_CONSTRAINT_VIOLATION": vp.ErrInvalidSpec, "FIELD_TYPE_ERROR": vp.ErrInvalidSpec,
		"MESSAGE_METHOD_UNKNOWN": vp.ErrUnsupported, "VM_SNAPSHOT_WITH_QUIESCE_NOT_SUPPORTED": vp.ErrUnsupported,
		"LICENCE_RESTRICTION": vp.ErrUnsupported,
	}
	for code, want := range cases {
		got := mapXapiErr(&xapiFault{code: code, params: []string{code, "detail"}})
		if !errors.Is(got, want) {
			t.Errorf("%s -> %v, want %v", code, got, want)
		}
	}
	// An unmapped code is still an error (never swallowed), with its code visible.
	got := mapXapiErr(&xapiFault{code: "INTERNAL_ERROR", params: []string{"INTERNAL_ERROR", "boom"}})
	if got == nil || faultCode(got) != "INTERNAL_ERROR" {
		t.Errorf("unmapped fault lost: %v", got)
	}
	for _, s := range []error{vp.ErrNotFound, vp.ErrConflict, vp.ErrInvalidSpec, vp.ErrUnsupported} {
		if errors.Is(got, s) {
			t.Errorf("unmapped fault must not match %v", s)
		}
	}
}
