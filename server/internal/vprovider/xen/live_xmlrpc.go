// modeled on server/internal/vprovider/kvm/live_libvirt.go (see CASTOR-REUSE.md)
//
// live_xmlrpc.go is a tiny, dependency-free XML-RPC codec for the XAPI wire protocol
// (stdlib encoding/xml only). It encodes <methodCall> requests and decodes
// <methodResponse> bodies into a generic xmlrpcValue tree, then unwraps the XAPI
// envelope ({"Status": "Success"|"Failure", "Value"|"ErrorDescription": ...}).
package xen

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// xmlrpcValue is a decoded XML-RPC <value> (string|int|boolean|double|struct|array).
// It is also used to build request params.
type xmlrpcValue struct {
	kind   xmlrpcKind
	str    string
	fields map[string]*xmlrpcValue // struct
	items  []*xmlrpcValue          // array
}

type xmlrpcKind int

const (
	kindString xmlrpcKind = iota
	kindInt
	kindBool
	kindDouble
	kindStruct
	kindArray
)

// nullRef is XAPI's null object reference.
const nullRef = "OpaqueRef:NULL"

// --- value constructors (for request params) ---

func xmlrpcString(s string) xmlrpcValue { return xmlrpcValue{kind: kindString, str: s} }

// xmlrpcInt64 encodes a XAPI "int" parameter. XAPI ints are 64-bit and travel as
// XML-RPC STRINGS (the XML-RPC <int> is only 32-bit), per the XenAPI wire protocol.
func xmlrpcInt64(n int64) xmlrpcValue { return xmlrpcString(strconv.FormatInt(n, 10)) }

func xmlrpcBool(v bool) xmlrpcValue {
	s := "0"
	if v {
		s = "1"
	}
	return xmlrpcValue{kind: kindBool, str: s}
}

// xmlrpcDouble encodes a XAPI "float" parameter.
func xmlrpcDouble(f float64) xmlrpcValue {
	return xmlrpcValue{kind: kindDouble, str: strconv.FormatFloat(f, 'f', -1, 64)}
}

func xmlrpcStruct(m map[string]xmlrpcValue) xmlrpcValue {
	fields := make(map[string]*xmlrpcValue, len(m))
	for k, v := range m {
		vc := v
		fields[k] = &vc
	}
	return xmlrpcValue{kind: kindStruct, fields: fields}
}

// xmlrpcStringMap encodes a XAPI (string -> string) map.
func xmlrpcStringMap(m map[string]string) xmlrpcValue {
	fields := make(map[string]*xmlrpcValue, len(m))
	for k, v := range m {
		vc := xmlrpcString(v)
		fields[k] = &vc
	}
	return xmlrpcValue{kind: kindStruct, fields: fields}
}

// xmlrpcStringSet encodes a XAPI string set (an XML-RPC array of strings).
func xmlrpcStringSet(items ...string) xmlrpcValue {
	out := xmlrpcValue{kind: kindArray, items: make([]*xmlrpcValue, 0, len(items))}
	for _, s := range items {
		vc := xmlrpcString(s)
		out.items = append(out.items, &vc)
	}
	return out
}

// --- accessors (for decoded responses) ---

// text returns the scalar string form of a value ("" for non-scalars).
func (v *xmlrpcValue) text() string {
	if v == nil {
		return ""
	}
	switch v.kind {
	case kindString, kindInt, kindBool, kindDouble:
		return v.str
	}
	return ""
}

// structMap returns a struct value's fields as ref->record(value). XAPI
// *.get_all_records returns a struct keyed by opaque ref, each value a record struct.
func (v *xmlrpcValue) structMap() map[string]*xmlrpcValue {
	if v == nil || v.kind != kindStruct {
		return nil
	}
	return v.fields
}

// stringMap flattens a (string -> string) map value.
func (v *xmlrpcValue) stringMap() map[string]string {
	out := map[string]string{}
	if v == nil || v.kind != kindStruct {
		return out
	}
	for k, fv := range v.fields {
		out[k] = fv.text()
	}
	return out
}

// field returns a named struct field (nil if absent / not a struct).
func (v *xmlrpcValue) field(name string) *xmlrpcValue {
	if v == nil || v.kind != kindStruct {
		return nil
	}
	return v.fields[name]
}

// arrayValues returns an array value's items.
func (v *xmlrpcValue) arrayValues() []*xmlrpcValue {
	if v == nil || v.kind != kindArray {
		return nil
	}
	return v.items
}

// --- request encoding ---

func encodeMethodCall(method string, params []xmlrpcValue) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0"?>`)
	b.WriteString("<methodCall><methodName>")
	if err := xml.EscapeText(&b, []byte(method)); err != nil {
		return nil, err
	}
	b.WriteString("</methodName><params>")
	for i := range params {
		b.WriteString("<param>")
		if err := encodeValue(&b, &params[i]); err != nil {
			return nil, err
		}
		b.WriteString("</param>")
	}
	b.WriteString("</params></methodCall>")
	return b.Bytes(), nil
}

func encodeValue(b *bytes.Buffer, v *xmlrpcValue) error {
	b.WriteString("<value>")
	switch v.kind {
	case kindString:
		b.WriteString("<string>")
		if err := xml.EscapeText(b, []byte(v.str)); err != nil {
			return err
		}
		b.WriteString("</string>")
	case kindBool:
		b.WriteString("<boolean>" + v.str + "</boolean>")
	case kindInt:
		b.WriteString("<int>" + v.str + "</int>")
	case kindDouble:
		b.WriteString("<double>" + v.str + "</double>")
	case kindStruct:
		b.WriteString("<struct>")
		names := make([]string, 0, len(v.fields))
		for name := range v.fields {
			names = append(names, name)
		}
		sort.Strings(names) // deterministic wire bytes
		for _, name := range names {
			b.WriteString("<member><name>")
			if err := xml.EscapeText(b, []byte(name)); err != nil {
				return err
			}
			b.WriteString("</name>")
			if err := encodeValue(b, v.fields[name]); err != nil {
				return err
			}
			b.WriteString("</member>")
		}
		b.WriteString("</struct>")
	case kindArray:
		b.WriteString("<array><data>")
		for _, iv := range v.items {
			if err := encodeValue(b, iv); err != nil {
				return err
			}
		}
		b.WriteString("</data></array>")
	}
	b.WriteString("</value>")
	return nil
}

// --- response decoding ---

// xMethodResponse mirrors an XML-RPC <methodResponse> for decoding.
type xMethodResponse struct {
	XMLName xml.Name `xml:"methodResponse"`
	Params  []xParam `xml:"params>param"`
	Fault   *xRawVal `xml:"fault>value"`
}

type xParam struct {
	Value xRawVal `xml:"value"`
}

// xRawVal is a raw XML-RPC <value> decoded into typed sub-elements. Exactly one of
// the scalar/struct/array fields is populated. CharData captures the untyped-string
// case (<value>text</value> with no type tag, valid in XML-RPC and what XAPI emits
// for strings). DateTime is the <dateTime.iso8601> element XAPI uses for every
// datetime field (snapshot_time, last_updated, ...).
type xRawVal struct {
	Str      *string  `xml:"string"`
	Int      *string  `xml:"int"`
	I4       *string  `xml:"i4"`
	Bool     *string  `xml:"boolean"`
	Double   *string  `xml:"double"`
	DateTime *string  `xml:"dateTime.iso8601"`
	Struct   *xStruct `xml:"struct"`
	Array    *xArray  `xml:"array"`
	CharData string   `xml:",chardata"`
}

type xStruct struct {
	Members []xMember `xml:"member"`
}

type xMember struct {
	Name  string  `xml:"name"`
	Value xRawVal `xml:"value"`
}

type xArray struct {
	Values []xRawVal `xml:"data>value"`
}

// decodeMethodResponse parses a <methodResponse> body and unwraps the XAPI envelope.
func decodeMethodResponse(raw []byte) (*xmlrpcValue, error) {
	var mr xMethodResponse
	if err := xml.Unmarshal(raw, &mr); err != nil {
		return nil, fmt.Errorf("xen: decode XML-RPC response: %w", err)
	}
	if mr.Fault != nil {
		// XML-RPC transport-level fault (e.g. malformed call).
		fv := convertRawVal(mr.Fault)
		code := fv.field("faultString").text()
		if code == "" {
			code = "XMLRPC_FAULT"
		}
		return nil, &xapiFault{code: code}
	}
	if len(mr.Params) == 0 {
		return nil, fmt.Errorf("xen: XML-RPC response has no params")
	}
	top := convertRawVal(&mr.Params[0].Value)
	// XAPI wraps the real result in a struct {"Status": ..., "Value"/"ErrorDescription"}.
	status := top.field("Status")
	if status == nil {
		// Not an XAPI envelope: refuse it rather than guess what it means.
		return nil, fmt.Errorf("xen: XML-RPC response is not a XAPI {Status,Value} envelope")
	}
	if status.text() == "Success" {
		if val := top.field("Value"); val != nil {
			return val, nil
		}
		return &xmlrpcValue{kind: kindString}, nil
	}
	// Failure: ErrorDescription is an array whose [0] is the XAPI error code.
	ed := top.field("ErrorDescription")
	f := &xapiFault{}
	for i, item := range ed.arrayValues() {
		if i == 0 {
			f.code = item.text()
		}
		f.params = append(f.params, item.text())
	}
	if f.code == "" {
		f.code = "UNKNOWN"
	}
	return nil, f
}

// convertRawVal turns a decoded xRawVal into the generic xmlrpcValue tree.
func convertRawVal(r *xRawVal) *xmlrpcValue {
	switch {
	case r == nil:
		return &xmlrpcValue{kind: kindString}
	case r.Str != nil:
		return &xmlrpcValue{kind: kindString, str: *r.Str}
	case r.Int != nil:
		return &xmlrpcValue{kind: kindInt, str: strings.TrimSpace(*r.Int)}
	case r.I4 != nil:
		return &xmlrpcValue{kind: kindInt, str: strings.TrimSpace(*r.I4)}
	case r.Bool != nil:
		return &xmlrpcValue{kind: kindBool, str: strings.TrimSpace(*r.Bool)}
	case r.Double != nil:
		return &xmlrpcValue{kind: kindDouble, str: strings.TrimSpace(*r.Double)}
	case r.DateTime != nil:
		return &xmlrpcValue{kind: kindString, str: strings.TrimSpace(*r.DateTime)}
	case r.Struct != nil:
		fields := make(map[string]*xmlrpcValue, len(r.Struct.Members))
		for i := range r.Struct.Members {
			m := &r.Struct.Members[i]
			fields[m.Name] = convertRawVal(&m.Value)
		}
		return &xmlrpcValue{kind: kindStruct, fields: fields}
	case r.Array != nil:
		items := make([]*xmlrpcValue, 0, len(r.Array.Values))
		for i := range r.Array.Values {
			items = append(items, convertRawVal(&r.Array.Values[i]))
		}
		return &xmlrpcValue{kind: kindArray, items: items}
	default:
		// untyped <value>text</value>
		return &xmlrpcValue{kind: kindString, str: strings.TrimSpace(r.CharData)}
	}
}

// --- XAPI fault -> contract sentinel mapping ---

// xapiFault is a logical XAPI Failure carrying the error code + params.
type xapiFault struct {
	code   string
	params []string
}

func (e *xapiFault) Error() string {
	if len(e.params) > 1 {
		return "xapi: " + e.code + ": " + strings.Join(e.params[1:], ", ")
	}
	return "xapi: " + e.code
}

// faultCode returns the XAPI error code carried by err ("" when err is not a XAPI
// Failure).
func faultCode(err error) string {
	var f *xapiFault
	if errors.As(err, &f) {
		return f.code
	}
	return ""
}

// xapiSentinel maps a XAPI error code to the contract sentinel (nil = no mapping).
// Codes per the XenAPI error reference (xapi/ocaml/xapi-consts/api_errors.ml).
func xapiSentinel(code string) error {
	switch code {
	case "HANDLE_INVALID", "UUID_INVALID", "VM_SNAPSHOT_WITH_QUIESCE_NOT_FOUND",
		"HOST_OFFLINE":
		return vp.ErrNotFound
	case "VM_BAD_POWER_STATE", "OPERATION_NOT_ALLOWED", "OTHER_OPERATION_IN_PROGRESS",
		"VM_IS_TEMPLATE", "HOST_NOT_ENOUGH_FREE_MEMORY", "VM_REQUIRES_SR",
		"OBJECT_NOLONGER_EXISTS", "VM_MISSING_PV_DRIVERS", "VM_LACKS_FEATURE",
		"VM_LACKS_FEATURE_SHUTDOWN", "VM_LACKS_FEATURE_SUSPEND", "VDI_IN_USE",
		"VBD_NOT_EMPTY", "VBD_IS_EMPTY", "DEVICE_ALREADY_ATTACHED",
		"DEVICE_ALREADY_DETACHED", "DEVICE_ALREADY_EXISTS", "NO_HOSTS_AVAILABLE",
		"HOST_DISABLED", "SR_FULL", "MAP_DUPLICATE_KEY", "VM_NO_SUSPEND_SR",
		"VM_NO_CRASHDUMP_SR", "SR_HAS_NO_PBDS", "SR_NOT_ATTACHED", "VDI_NOT_MANAGED",
		"VDI_IS_A_PHYSICAL_DEVICE", "VDI_READONLY", "VDI_NOT_AVAILABLE", "VM_HVM_REQUIRED",
		"CANNOT_EVACUATE_HOST", "HOST_IN_USE", "VM_UNSAFE_BOOT", "VBD_NOT_UNPLUGGABLE",
		"HA_OPERATION_WOULD_BREAK_FAILOVER_PLAN", "VM_MEMORY_SIZE_TOO_LOW":
		return vp.ErrConflict
	case "INVALID_VALUE", "FIELD_TYPE_ERROR", "VALUE_NOT_SUPPORTED",
		"MESSAGE_PARAMETER_COUNT_MISMATCH", "INVALID_DEVICE", "MAC_INVALID",
		"MAC_DUPLICATE", "MEMORY_CONSTRAINT_VIOLATION", "VBD_NOT_REMOVABLE_MEDIA",
		"VBD_CDS_MUST_BE_READONLY", "VDI_INCOMPATIBLE_TYPE":
		return vp.ErrInvalidSpec
	case "MESSAGE_METHOD_UNKNOWN", "MESSAGE_REMOVED", "NOT_IMPLEMENTED",
		"FEATURE_RESTRICTED", "LICENCE_RESTRICTION",
		"VM_SNAPSHOT_WITH_QUIESCE_NOT_SUPPORTED", "SR_OPERATION_NOT_SUPPORTED":
		return vp.ErrUnsupported
	}
	return nil
}

// xapiHint returns a sentence a human can act on for the common XAPI error codes
// ("" when there is nothing better to say than the code itself). It only rephrases
// what XAPI reported: the raw code and parameters always stay in the error.
func xapiHint(f *xapiFault) string {
	arg := func(i int) string {
		if i < len(f.params) {
			return f.params[i]
		}
		return "?"
	}
	switch f.code {
	case "VM_BAD_POWER_STATE": // vm, expected, actual
		return fmt.Sprintf("the VM is %s but this operation needs it %s", arg(3), arg(2))
	case "VM_LACKS_FEATURE", "VM_LACKS_FEATURE_SUSPEND", "VM_LACKS_FEATURE_SHUTDOWN", "VM_MISSING_PV_DRIVERS":
		return "the guest cannot do this: it needs the Xen guest tools (PV drivers) installed and running"
	case "HANDLE_INVALID": // class, ref
		return fmt.Sprintf("the %s object does not exist (any more)", arg(1))
	case "UUID_INVALID":
		return fmt.Sprintf("no %s has that uuid", arg(1))
	case "SR_FULL": // requested, maximum
		return fmt.Sprintf("the storage repository is full (%s bytes requested, %s available)", arg(1), arg(2))
	case "VDI_IN_USE":
		return "the virtual disk is in use (attached to a running VM, or busy with another operation)"
	case "OPERATION_NOT_ALLOWED":
		return "XAPI does not allow this operation on the object in its current state"
	case "OTHER_OPERATION_IN_PROGRESS":
		return "another operation is in progress on this object; retry when it has finished"
	case "VM_REQUIRES_SR": // vm, sr
		return "the VM uses a storage repository the target host cannot see"
	case "HOST_NOT_ENOUGH_FREE_MEMORY": // needed, available
		return fmt.Sprintf("the host does not have enough free memory (%s bytes needed, %s free)", arg(1), arg(2))
	case "NO_HOSTS_AVAILABLE":
		return "no host can run this VM (not enough free memory or CPU, or every host is disabled)"
	case "HOST_DISABLED":
		return "the host is disabled (in maintenance)"
	case "HOST_OFFLINE":
		return "the host is offline"
	case "CANNOT_EVACUATE_HOST":
		return "the host cannot be evacuated: some of its VMs cannot move to another host"
	case "SESSION_INVALID":
		return "the XAPI session is no longer valid"
	case "SESSION_AUTHENTICATION_FAILED":
		return "XAPI rejected the user name or password"
	case "VM_IS_TEMPLATE":
		return "the VM is a template; convert it back to a VM first"
	case "VM_NO_SUSPEND_SR":
		return "the pool has no suspend-image storage repository configured"
	case "VM_HVM_REQUIRED":
		return "the operation needs an HVM guest"
	case "VBD_NOT_EMPTY":
		return "the CD drive already holds a medium"
	case "VBD_IS_EMPTY":
		return "the CD drive is empty"
	case "VBD_NOT_REMOVABLE_MEDIA":
		return "the device is not a removable (CD) drive"
	case "VBD_NOT_UNPLUGGABLE":
		return "the disk cannot be unplugged while the VM runs"
	case "DEVICE_ALREADY_ATTACHED":
		return "the device is already attached"
	case "DEVICE_ALREADY_DETACHED":
		return "the device is already detached"
	case "VDI_READONLY":
		return "the virtual disk is read-only"
	case "VDI_IS_A_PHYSICAL_DEVICE":
		return "the volume is a physical device (e.g. a host DVD drive), not a virtual disk"
	case "SR_OPERATION_NOT_SUPPORTED":
		return "this type of storage repository does not support the operation"
	case "SR_HAS_NO_PBDS", "SR_NOT_ATTACHED":
		return "the storage repository is not attached to any host"
	case "MEMORY_CONSTRAINT_VIOLATION":
		return "memory limits must satisfy static_min <= dynamic_min <= dynamic_max <= static_max"
	case "MESSAGE_REMOVED", "MESSAGE_METHOD_UNKNOWN", "NOT_IMPLEMENTED":
		return "this XAPI version does not provide the operation"
	case "VM_SNAPSHOT_WITH_QUIESCE_NOT_SUPPORTED":
		return "a quiesced snapshot is not available for this guest"
	case "LICENCE_RESTRICTION", "FEATURE_RESTRICTED":
		return "the host's licence does not include this feature"
	case "MAC_INVALID":
		return "the MAC address is not valid"
	case "MAC_DUPLICATE":
		return "the MAC address is already in use"
	}
	return ""
}

// mapXapiErr wraps a XAPI Failure with the matching contract sentinel and a readable
// hint while keeping the XAPI code + parameters in the message (errors.Is finds the
// sentinel, errors.As finds the *xapiFault). Transport errors are returned unchanged
// and unmapped codes keep no sentinel: they are still errors, never a success.
func mapXapiErr(err error) error {
	var f *xapiFault
	if err == nil || !errors.As(err, &f) {
		return err
	}
	hint := xapiHint(f)
	s := xapiSentinel(f.code)
	if s != nil && errors.Is(err, s) {
		return err
	}
	switch {
	case s != nil && hint != "":
		return fmt.Errorf("%w: %s (%w)", s, hint, err)
	case s != nil:
		return fmt.Errorf("%w: %w", s, err)
	case hint != "":
		return fmt.Errorf("%s (%w)", hint, err)
	}
	return err
}

// parseXapiTime parses an XAPI dateTime.iso8601 ("20240115T13:45:00Z" or RFC3339).
func parseXapiTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{"20060102T15:04:05Z", "20060102T15:04:05", time.RFC3339, "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func atoi64Safe(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func xapiBool(s string) bool {
	s = strings.TrimSpace(strings.ToLower(s))
	return s == "1" || s == "true"
}
