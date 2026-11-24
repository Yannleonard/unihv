package hyperv

// Hardware options, labels and templates of a Hyper-V VM — the part that needs no COM.
//
// The contract's VMSpec / VMReconfigureSpec carry a Labels map. For Hyper-V it is
// used for two things:
//
//   - keys starting with "hyperv." are HARDWARE OPTIONS (dynamic memory, CPU
//     reservation, nested virtualization, Secure Boot template, per-NIC VLAN / MAC
//     spoofing / guards / bandwidth, boot order, automatic start / stop actions,
//     checkpoint type, notes...). They are applied to the VM through WMI and read
//     back from the VM's real settings on every GetVM / ListVMs: they are never
//     stored as text. An unknown or malformed "hyperv." key is an error, not a
//     silently ignored label.
//   - every other key is a plain UniHV label. Labels (and the template marker) are
//     persisted on the VM itself, in a trailing "unihv-meta:{json}" line of the VM's
//     Notes field, so they survive a restart of UniHV and follow the VM.
//
// This file carries no build tag and is unit-tested on Linux.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

const (
	// labelTemplate is the label every provider surfaces for a template VM.
	labelTemplate = "unihv.template"
	// optPrefix starts every hardware-option key.
	optPrefix = "hyperv."
	// notesMetaPrefix starts the Notes line that holds the labels and the template
	// marker.
	notesMetaPrefix = "unihv-meta:"
)

// --- notes / labels / template marker ------------------------------------------------

// vmMeta is what UniHV stores with the VM (in its Notes).
type vmMeta struct {
	Labels   map[string]string `json:"labels,omitempty"`
	Template bool              `json:"template,omitempty"`
}

func (m vmMeta) empty() bool { return len(m.Labels) == 0 && !m.Template }

// decodeNotes splits a VM's Notes into the administrator's own text and the UniHV
// metadata. Notes without a (valid) metadata line are returned untouched as text.
func decodeNotes(notes string) (text string, m vmMeta) {
	notes = strings.ReplaceAll(notes, "\r\n", "\n")
	lines := strings.Split(notes, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, notesMetaPrefix) {
			continue
		}
		var got vmMeta
		if err := json.Unmarshal([]byte(strings.TrimPrefix(l, notesMetaPrefix)), &got); err != nil {
			return notes, vmMeta{} // not ours: keep the text as it is
		}
		rest := append(append([]string(nil), lines[:i]...), lines[i+1:]...)
		return strings.TrimRight(strings.Join(rest, "\n"), "\n"), got
	}
	return notes, vmMeta{}
}

// encodeNotes renders the Notes value for a text and metadata. With no metadata the
// notes are just the text.
func encodeNotes(text string, m vmMeta) (string, error) {
	text = strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), notesMetaPrefix) {
			return "", fmt.Errorf("%w: the notes must not contain a line starting with %q", vp.ErrInvalidSpec, notesMetaPrefix)
		}
	}
	if m.empty() {
		return text, nil
	}
	b, err := json.Marshal(m) // map keys are sorted: the output is deterministic
	if err != nil {
		return "", err
	}
	if text != "" {
		text += "\n"
	}
	return text + notesMetaPrefix + string(b), nil
}

// validateUserLabel checks one plain label.
func validateUserLabel(k, v string) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: label %q %s", vp.ErrInvalidSpec, k, why)
	}
	if strings.TrimSpace(k) == "" || strings.TrimSpace(k) != k {
		return bad("has an empty key or surrounding spaces")
	}
	if len(k) > 128 || len(v) > 1024 {
		return bad("is too long (key 128, value 1024 characters)")
	}
	for _, r := range k + v {
		if r < 0x20 || r == 0x7f {
			return bad("contains control characters")
		}
	}
	if k == labelTemplate {
		return bad("is reserved: use the template operations")
	}
	return nil
}

// mergeLabels applies set (and then remove) to the stored labels and returns the new
// map. A key set to "" is removed, as are the keys listed in remove.
func mergeLabels(cur, set map[string]string, remove []string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range cur {
		out[k] = v
	}
	for k, v := range set {
		if v == "" {
			delete(out, k)
			continue
		}
		if err := validateUserLabel(k, v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	for _, k := range remove {
		delete(out, k)
	}
	if len(out) > 64 {
		return nil, fmt.Errorf("%w: a VM can carry at most 64 labels", vp.ErrInvalidSpec)
	}
	return out, nil
}

// --- hardware options ----------------------------------------------------------------

// nicOptions are the per-adapter options. nil = not asked for / not read.
type nicOptions struct {
	VLAN             *int   // access VLAN id; 0 = untagged
	MacSpoofing      *bool  // AllowMacSpoofing
	DHCPGuard        *bool  // EnableDhcpGuard
	RouterGuard      *bool  // EnableRouterGuard
	BandwidthMaxMbps *int64 // egress limit; 0 = unlimited
}

func (n nicOptions) empty() bool {
	return n.VLAN == nil && n.MacSpoofing == nil && n.DHCPGuard == nil && n.RouterGuard == nil && n.BandwidthMaxMbps == nil
}

// hwOptions is a set of hardware options: what a request asks for (nil = leave
// unchanged) or what was read back from a VM.
type hwOptions struct {
	Notes              *string
	SecureBoot         *bool
	SecureBootTemplate *string // MicrosoftWindows | MicrosoftUEFICertificateAuthority | OpenSourceShieldedVM | a template GUID
	TPM                *bool

	DynamicMemory    *bool
	MemMinMB         *int64
	MemMaxMB         *int64
	MemBufferPercent *int // 0..2000
	MemPriority      *int // 0..100

	CPUReservePercent *int // 0..100 of the VM's own vCPUs
	CPULimitPercent   *int // 0..100
	CPUWeight         *int // 0..10000 (default 100)
	NestedVirt        *bool

	NumaMaxProcs          *int
	NumaMaxNodesPerSocket *int
	NumaMaxMemMB          *int64

	AutoStart         *string // nothing | startIfRunning | start
	AutoStartDelaySec *int
	AutoStop          *string // turnOff | save | shutdown
	CheckpointType    *string // disabled | production | productionOnly | standard
	BootOrder         []string

	NICs map[int]*nicOptions
}

func (o hwOptions) nic(i int) *nicOptions {
	if o.NICs == nil {
		return nil
	}
	return o.NICs[i]
}

// empty reports whether no option is set.
func (o hwOptions) empty() bool {
	for _, n := range o.NICs {
		if n != nil && !n.empty() {
			return false
		}
	}
	return o.Notes == nil && o.SecureBoot == nil && o.SecureBootTemplate == nil && o.TPM == nil &&
		o.DynamicMemory == nil && o.MemMinMB == nil && o.MemMaxMB == nil && o.MemBufferPercent == nil &&
		o.MemPriority == nil && o.CPUReservePercent == nil && o.CPULimitPercent == nil && o.CPUWeight == nil &&
		o.NestedVirt == nil && o.NumaMaxProcs == nil && o.NumaMaxNodesPerSocket == nil && o.NumaMaxMemMB == nil &&
		o.AutoStart == nil && o.AutoStartDelaySec == nil && o.AutoStop == nil && o.CheckpointType == nil &&
		len(o.BootOrder) == 0
}

// Option keys.
const (
	optNotes            = "hyperv.notes"
	optSecureBoot       = "hyperv.secureBoot"
	optSecureBootTmpl   = "hyperv.secureBootTemplate"
	optTPM              = "hyperv.tpm"
	optMemDynamic       = "hyperv.memory.dynamic"
	optMemMin           = "hyperv.memory.minMb"
	optMemMax           = "hyperv.memory.maxMb"
	optMemBuffer        = "hyperv.memory.bufferPercent"
	optMemPriority      = "hyperv.memory.priority"
	optCPUReserve       = "hyperv.cpu.reservationPercent"
	optCPULimit         = "hyperv.cpu.limitPercent"
	optCPUWeight        = "hyperv.cpu.weight"
	optNested           = "hyperv.cpu.nestedVirtualization"
	optNumaProcs        = "hyperv.numa.maxProcessorsPerNode"
	optNumaNodes        = "hyperv.numa.maxNodesPerSocket"
	optNumaMem          = "hyperv.numa.maxMemoryMbPerNode"
	optAutoStart        = "hyperv.autoStart"
	optAutoStartDelay   = "hyperv.autoStartDelaySec"
	optAutoStop         = "hyperv.autoStop"
	optCheckpointType   = "hyperv.checkpointType"
	optBootOrder        = "hyperv.bootOrder"
	optGeneration       = "hyperv.generation" // read-only
	optNICPrefix        = "hyperv.nic."
	optNICVLAN          = "vlan"
	optNICMacSpoofing   = "macSpoofing"
	optNICDHCPGuard     = "dhcpGuard"
	optNICRouterGuard   = "routerGuard"
	optNICBandwidth     = "bandwidthMaxMbps"
	optNICStaticMAC     = "staticMac" // read-only
	secureBootWindows   = "MicrosoftWindows"
	secureBootUEFICA    = "MicrosoftUEFICertificateAuthority"
	secureBootShielded  = "OpenSourceShieldedVM"
	secureBootWindowsID = "1734C6E8-3154-4DDA-BA5F-A874CC483422"
	secureBootUEFICAID  = "272E7447-90A4-4563-A4B9-8E4AB00526CE"
	secureBootShieldID  = "4292AE2B-EE2E-42B5-A969-DD8F8689F6F3"
)

// isOptionKey reports whether a label key is a hardware option.
func isOptionKey(k string) bool { return strings.HasPrefix(k, optPrefix) }

// splitLabels separates the hardware options from the plain labels of a request.
func splitLabels(labels map[string]string) (hwOptions, map[string]string, error) {
	var o hwOptions
	user := map[string]string{}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := labels[k]
		if !isOptionKey(k) {
			user[k] = v
			continue
		}
		if err := o.set(k, v); err != nil {
			return hwOptions{}, nil, err
		}
	}
	if len(user) == 0 {
		user = nil
	}
	return o, user, nil
}

func optErr(k, v, why string) error {
	return fmt.Errorf("%w: option %s=%q %s", vp.ErrInvalidSpec, k, v, why)
}

func parseOptBool(k, v string) (*bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "on", "yes", "1":
		b := true
		return &b, nil
	case "false", "off", "no", "0":
		b := false
		return &b, nil
	}
	return nil, optErr(k, v, "must be true or false")
}

func parseOptInt(k, v string, min, max int64) (*int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return nil, optErr(k, v, "must be a whole number")
	}
	if n < min || n > max {
		return nil, optErr(k, v, fmt.Sprintf("must be between %d and %d", min, max))
	}
	return &n, nil
}

func intPtr(p *int64) *int {
	if p == nil {
		return nil
	}
	n := int(*p)
	return &n
}

func parseOptEnum(k, v string, allowed ...string) (*string, error) {
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(v), a) {
			s := a
			return &s, nil
		}
	}
	return nil, optErr(k, v, "must be one of "+strings.Join(allowed, ", "))
}

// set parses one "hyperv." option into o.
func (o *hwOptions) set(k, v string) error {
	var err error
	var n *int64
	switch k {
	case optNotes:
		if _, err = encodeNotes(v, vmMeta{}); err != nil {
			return err
		}
		if len(v) > 4096 {
			return optErr(k, "...", "is longer than 4096 characters")
		}
		s := v
		o.Notes = &s
	case optSecureBoot:
		o.SecureBoot, err = parseOptBool(k, v)
	case optSecureBootTmpl:
		if _, ok := secureBootTemplateID(v); !ok {
			return optErr(k, v, "must be MicrosoftWindows, MicrosoftUEFICertificateAuthority, OpenSourceShieldedVM or a template GUID")
		}
		s := strings.TrimSpace(v)
		o.SecureBootTemplate = &s
	case optTPM:
		o.TPM, err = parseOptBool(k, v)
	case optMemDynamic:
		o.DynamicMemory, err = parseOptBool(k, v)
	case optMemMin:
		o.MemMinMB, err = parseOptInt(k, v, 32, 12<<20)
	case optMemMax:
		o.MemMaxMB, err = parseOptInt(k, v, 32, 12<<20)
	case optMemBuffer:
		n, err = parseOptInt(k, v, 0, 2000)
		o.MemBufferPercent = intPtr(n)
	case optMemPriority:
		n, err = parseOptInt(k, v, 0, 100)
		o.MemPriority = intPtr(n)
	case optCPUReserve:
		n, err = parseOptInt(k, v, 0, 100)
		o.CPUReservePercent = intPtr(n)
	case optCPULimit:
		n, err = parseOptInt(k, v, 0, 100)
		o.CPULimitPercent = intPtr(n)
	case optCPUWeight:
		n, err = parseOptInt(k, v, 0, 10000)
		o.CPUWeight = intPtr(n)
	case optNested:
		o.NestedVirt, err = parseOptBool(k, v)
	case optNumaProcs:
		n, err = parseOptInt(k, v, 1, 2048)
		o.NumaMaxProcs = intPtr(n)
	case optNumaNodes:
		n, err = parseOptInt(k, v, 1, 64)
		o.NumaMaxNodesPerSocket = intPtr(n)
	case optNumaMem:
		o.NumaMaxMemMB, err = parseOptInt(k, v, 8, 256<<20)
	case optAutoStart:
		o.AutoStart, err = parseOptEnum(k, v, "nothing", "startIfRunning", "start")
	case optAutoStartDelay:
		n, err = parseOptInt(k, v, 0, 86400)
		o.AutoStartDelaySec = intPtr(n)
	case optAutoStop:
		o.AutoStop, err = parseOptEnum(k, v, "turnOff", "save", "shutdown")
	case optCheckpointType:
		o.CheckpointType, err = parseOptEnum(k, v, "disabled", "production", "productionOnly", "standard")
	case optBootOrder:
		o.BootOrder, err = parseBootOrder(v)
		if err == nil && len(o.BootOrder) == 0 {
			err = optErr(k, v, "is empty")
		}
	case optGeneration:
		return optErr(k, v, "is read-only: the generation is chosen with the firmware at creation and cannot be changed")
	default:
		if strings.HasPrefix(k, optNICPrefix) {
			return o.setNIC(k, v)
		}
		return fmt.Errorf("%w: unknown Hyper-V option %q", vp.ErrInvalidSpec, k)
	}
	return err
}

func (o *hwOptions) setNIC(k, v string) error {
	rest := strings.TrimPrefix(k, optNICPrefix)
	dot := strings.Index(rest, ".")
	if dot <= 0 {
		return fmt.Errorf("%w: unknown Hyper-V option %q", vp.ErrInvalidSpec, k)
	}
	idx, err := strconv.Atoi(rest[:dot])
	if err != nil || idx < 0 || idx > 63 {
		return optErr(k, v, "does not name a network adapter index")
	}
	if o.NICs == nil {
		o.NICs = map[int]*nicOptions{}
	}
	n := o.NICs[idx]
	if n == nil {
		n = &nicOptions{}
	}
	var num *int64
	switch rest[dot+1:] {
	case optNICVLAN:
		num, err = parseOptInt(k, v, 0, 4094)
		n.VLAN = intPtr(num)
	case optNICMacSpoofing:
		n.MacSpoofing, err = parseOptBool(k, v)
	case optNICDHCPGuard:
		n.DHCPGuard, err = parseOptBool(k, v)
	case optNICRouterGuard:
		n.RouterGuard, err = parseOptBool(k, v)
	case optNICBandwidth:
		n.BandwidthMaxMbps, err = parseOptInt(k, v, 0, 1000000)
	case optNICStaticMAC:
		return optErr(k, v, "is read-only: give the adapter a MAC address to make it static")
	default:
		return fmt.Errorf("%w: unknown Hyper-V option %q", vp.ErrInvalidSpec, k)
	}
	if err != nil {
		return err
	}
	o.NICs[idx] = n
	return nil
}

// labels renders the options as "hyperv." labels (the read-back view of a VM).
func (o hwOptions) labels() map[string]string {
	out := map[string]string{}
	b := func(k string, p *bool) {
		if p != nil {
			out[k] = strconv.FormatBool(*p)
		}
	}
	i := func(k string, p *int) {
		if p != nil {
			out[k] = strconv.Itoa(*p)
		}
	}
	i64 := func(k string, p *int64) {
		if p != nil {
			out[k] = strconv.FormatInt(*p, 10)
		}
	}
	s := func(k string, p *string) {
		if p != nil && *p != "" {
			out[k] = *p
		}
	}
	s(optNotes, o.Notes)
	b(optSecureBoot, o.SecureBoot)
	s(optSecureBootTmpl, o.SecureBootTemplate)
	b(optTPM, o.TPM)
	b(optMemDynamic, o.DynamicMemory)
	i64(optMemMin, o.MemMinMB)
	i64(optMemMax, o.MemMaxMB)
	i(optMemBuffer, o.MemBufferPercent)
	i(optMemPriority, o.MemPriority)
	i(optCPUReserve, o.CPUReservePercent)
	i(optCPULimit, o.CPULimitPercent)
	i(optCPUWeight, o.CPUWeight)
	b(optNested, o.NestedVirt)
	i(optNumaProcs, o.NumaMaxProcs)
	i(optNumaNodes, o.NumaMaxNodesPerSocket)
	i64(optNumaMem, o.NumaMaxMemMB)
	s(optAutoStart, o.AutoStart)
	i(optAutoStartDelay, o.AutoStartDelaySec)
	s(optAutoStop, o.AutoStop)
	s(optCheckpointType, o.CheckpointType)
	if len(o.BootOrder) > 0 {
		out[optBootOrder] = strings.Join(o.BootOrder, ",")
	}
	for idx, n := range o.NICs {
		if n == nil {
			continue
		}
		p := optNICPrefix + strconv.Itoa(idx) + "."
		i(p+optNICVLAN, n.VLAN)
		b(p+optNICMacSpoofing, n.MacSpoofing)
		b(p+optNICDHCPGuard, n.DHCPGuard)
		b(p+optNICRouterGuard, n.RouterGuard)
		i64(p+optNICBandwidth, n.BandwidthMaxMbps)
	}
	return out
}

// verifyOptions checks that every option asked for (want) reads back as asked (got).
// It is what keeps a reconfigure from reporting success for a setting Hyper-V did not
// take.
func verifyOptions(want, got hwOptions) error {
	w, g := want.labels(), got.labels()
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		wv, gv := w[k], g[k]
		if k == optBootOrder {
			// The requested kinds must come first; other devices follow them.
			if gv == wv || strings.HasPrefix(gv, wv+",") {
				continue
			}
		}
		if k == optSecureBootTmpl {
			wid, _ := secureBootTemplateID(wv)
			gid, _ := secureBootTemplateID(gv)
			if strings.EqualFold(wid, gid) {
				continue
			}
		}
		if wv != gv {
			return fmt.Errorf("hyperv: option %s reads back as %q after the change, wanted %q", k, gv, wv)
		}
	}
	if want.Notes != nil && *want.Notes == "" && got.Notes != nil && *got.Notes != "" {
		return fmt.Errorf("hyperv: the notes were not cleared")
	}
	return nil
}

// secureBootTemplateID resolves a Secure Boot template name (or GUID) to its id.
func secureBootTemplateID(name string) (string, bool) {
	n := strings.Trim(strings.TrimSpace(name), "{}")
	switch strings.ToLower(n) {
	case strings.ToLower(secureBootWindows):
		return secureBootWindowsID, true
	case strings.ToLower(secureBootUEFICA):
		return secureBootUEFICAID, true
	case strings.ToLower(secureBootShielded):
		return secureBootShieldID, true
	}
	if isGUID(n) {
		return strings.ToUpper(n), true
	}
	return "", false
}

// secureBootTemplateName names a Secure Boot template id (the id itself when it is
// not one of the built-in templates).
func secureBootTemplateName(id string) string {
	switch strings.ToUpper(strings.Trim(strings.TrimSpace(id), "{}")) {
	case secureBootWindowsID:
		return secureBootWindows
	case secureBootUEFICAID:
		return secureBootUEFICA
	case secureBootShieldID:
		return secureBootShielded
	case "", "00000000-0000-0000-0000-000000000000":
		return ""
	}
	return strings.ToUpper(strings.Trim(strings.TrimSpace(id), "{}"))
}

// --- enumerations ----------------------------------------------------------------------

func autoStartCode(name string) (int, bool) {
	switch name {
	case "nothing":
		return 2, true
	case "startIfRunning":
		return 3, true
	case "start":
		return 4, true
	}
	return 0, false
}

func autoStartName(code int) string {
	switch code {
	case 2:
		return "nothing"
	case 3:
		return "startIfRunning"
	case 4:
		return "start"
	}
	return ""
}

func autoStopCode(name string) (int, bool) {
	switch name {
	case "turnOff":
		return 2, true
	case "save":
		return 3, true
	case "shutdown":
		return 4, true
	}
	return 0, false
}

func autoStopName(code int) string {
	switch code {
	case 2:
		return "turnOff"
	case 3:
		return "save"
	case 4:
		return "shutdown"
	}
	return ""
}

func checkpointTypeCode(name string) (int, bool) {
	switch name {
	case "disabled":
		return userSnapDisabled, true
	case "production":
		return userSnapProduction, true
	case "productionOnly":
		return userSnapProductionOnly, true
	case "standard":
		return userSnapStandard, true
	}
	return 0, false
}

func checkpointTypeName(code int) string {
	switch code {
	case userSnapDisabled:
		return "disabled"
	case userSnapProduction:
		return "production"
	case userSnapProductionOnly:
		return "productionOnly"
	case userSnapStandard:
		return "standard"
	}
	return ""
}

// cimInterval renders a number of seconds as a CIM interval (ddddddddHHMMSS.mmmmmm:000).
func cimInterval(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	d := seconds / 86400
	h := seconds % 86400 / 3600
	m := seconds % 3600 / 60
	s := seconds % 60
	return fmt.Sprintf("%08d%02d%02d%02d.000000:000", d, h, m, s)
}

// parseCIMInterval reads a CIM interval back as seconds (ok false when it is not one).
func parseCIMInterval(v string) (int, bool) {
	v = strings.TrimSpace(v)
	if len(v) < 14 {
		return 0, false
	}
	num := func(s string) (int, bool) {
		n, err := strconv.Atoi(s)
		return n, err == nil
	}
	d, ok1 := num(v[0:8])
	h, ok2 := num(v[8:10])
	m, ok3 := num(v[10:12])
	s, ok4 := num(v[12:14])
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return 0, false
	}
	return d*86400 + h*3600 + m*60 + s, true
}

// --- memory ------------------------------------------------------------------------------

// memConfig is the memory configuration of a VM (Msvm_MemorySettingData).
type memConfig struct {
	Dynamic   bool
	StartupMB int64 // VirtualQuantity
	MinMB     int64 // Reservation
	MaxMB     int64 // Limit
	Buffer    int   // TargetMemoryBuffer, percent
	Weight    int   // 0..10000
}

// planMemory merges a requested startup size and memory options into the current
// configuration. changed is false when nothing differs.
//
// Static memory: minimum = maximum = startup. Dynamic memory: minimum <= startup <=
// maximum; when the request does not give them, the minimum stays what it was (at
// most the startup size) and the maximum stays what it was (at least the startup).
func planMemory(cur memConfig, startupMB *int64, o hwOptions) (memConfig, bool, error) {
	next := cur
	if startupMB != nil {
		next.StartupMB = alignMemoryMB(*startupMB)
	}
	if o.DynamicMemory != nil {
		next.Dynamic = *o.DynamicMemory
	}
	if !next.Dynamic {
		if o.MemMinMB != nil || o.MemMaxMB != nil || o.MemBufferPercent != nil {
			return cur, false, fmt.Errorf("%w: minimum / maximum memory and the memory buffer need dynamic memory (%s=true)",
				vp.ErrInvalidSpec, optMemDynamic)
		}
		next.MinMB, next.MaxMB = next.StartupMB, next.StartupMB
	} else {
		if o.MemMinMB != nil {
			next.MinMB = alignMemoryMB(*o.MemMinMB)
		} else if next.MinMB > next.StartupMB || next.MinMB <= 0 {
			next.MinMB = next.StartupMB
		}
		if o.MemMaxMB != nil {
			next.MaxMB = alignMemoryMB(*o.MemMaxMB)
		} else if next.MaxMB < next.StartupMB {
			next.MaxMB = next.StartupMB
		}
		if next.MinMB > next.StartupMB || next.StartupMB > next.MaxMB {
			return cur, false, fmt.Errorf("%w: dynamic memory needs minimum (%d MB) <= startup (%d MB) <= maximum (%d MB)",
				vp.ErrInvalidSpec, next.MinMB, next.StartupMB, next.MaxMB)
		}
		if o.MemBufferPercent != nil {
			next.Buffer = *o.MemBufferPercent
		}
	}
	if o.MemPriority != nil {
		next.Weight = *o.MemPriority * 100
	}
	if next.StartupMB <= 0 {
		return cur, false, fmt.Errorf("%w: memory must be positive", vp.ErrInvalidSpec)
	}
	return next, next != cur, nil
}

// props are the Msvm_MemorySettingData properties of the configuration.
func (m memConfig) props() []wmiProp {
	p := []wmiProp{
		{"DynamicMemoryEnabled", m.Dynamic},
		{"VirtualQuantity", strconv.FormatInt(m.StartupMB, 10)},
		{"Reservation", strconv.FormatInt(m.MinMB, 10)},
		{"Limit", strconv.FormatInt(m.MaxMB, 10)},
		{"Weight", m.Weight},
	}
	if m.Dynamic {
		p = append(p, wmiProp{"TargetMemoryBuffer", m.Buffer})
	}
	return p
}

// --- processor -----------------------------------------------------------------------------

// procProps are the Msvm_ProcessorSettingData properties for the CPU options asked
// for. Reservation and Limit are stored in thousandths of a percent.
func procProps(o hwOptions) []wmiProp {
	var p []wmiProp
	if o.CPUReservePercent != nil {
		p = append(p, wmiProp{"Reservation", strconv.Itoa(*o.CPUReservePercent * 1000)})
	}
	if o.CPULimitPercent != nil {
		p = append(p, wmiProp{"Limit", strconv.Itoa(*o.CPULimitPercent * 1000)})
	}
	if o.CPUWeight != nil {
		p = append(p, wmiProp{"Weight", *o.CPUWeight})
	}
	if o.NestedVirt != nil {
		p = append(p, wmiProp{"ExposeVirtualizationExtensions", *o.NestedVirt})
	}
	if o.NumaMaxProcs != nil {
		p = append(p, wmiProp{"MaxProcessorsPerNumaNode", strconv.Itoa(*o.NumaMaxProcs)})
	}
	if o.NumaMaxNodesPerSocket != nil {
		p = append(p, wmiProp{"MaxNumaNodesPerSocket", strconv.Itoa(*o.NumaMaxNodesPerSocket)})
	}
	return p
}

// resourceOptions converts the contract's vSphere-style resource allocation into
// Hyper-V options. Hyper-V expresses the CPU reservation and limit as a percentage of
// the VM's own vCPUs, so MHz figures are converted with the host's clock speed; the
// memory reservation and limit are the dynamic-memory minimum and maximum. Zero
// fields are left unchanged.
func resourceOptions(spec vp.ResourceSpec, vcpus, hostMHz int, dynamicMemory bool) (hwOptions, error) {
	var o hwOptions
	bad := func(format string, a ...any) (hwOptions, error) {
		return hwOptions{}, fmt.Errorf("%w: "+format, append([]any{vp.ErrInvalidSpec}, a...)...)
	}
	if spec.CPUShares < 0 || spec.CPUReservationMHz < 0 || spec.CPULimitMHz < 0 ||
		spec.MemoryShares < 0 || spec.MemoryReservationMB < 0 || spec.MemoryLimitMB < 0 {
		return bad("resource values must not be negative")
	}
	if spec.CPUShares > 0 {
		if spec.CPUShares > 10000 {
			return bad("CPU shares (Hyper-V relative weight) must be between 1 and 10000, got %d", spec.CPUShares)
		}
		w := int(spec.CPUShares)
		o.CPUWeight = &w
	}
	if spec.CPUReservationMHz > 0 || spec.CPULimitMHz > 0 {
		capacity := int64(vcpus) * int64(hostMHz)
		if capacity <= 0 {
			return hwOptions{}, fmt.Errorf("%w: the host clock speed is unknown, so MHz cannot be converted to a Hyper-V percentage", vp.ErrUnsupported)
		}
		pct := func(mhz int64, what string) (*int, error) {
			if mhz > capacity {
				return nil, fmt.Errorf("%w: CPU %s of %d MHz exceeds the VM's %d vCPU x %d MHz", vp.ErrInvalidSpec, what, mhz, vcpus, hostMHz)
			}
			p := int((mhz*100 + capacity/2) / capacity)
			if p == 0 {
				p = 1
			}
			return &p, nil
		}
		var err error
		if spec.CPUReservationMHz > 0 {
			if o.CPUReservePercent, err = pct(spec.CPUReservationMHz, "reservation"); err != nil {
				return hwOptions{}, err
			}
		}
		if spec.CPULimitMHz > 0 {
			if o.CPULimitPercent, err = pct(spec.CPULimitMHz, "limit"); err != nil {
				return hwOptions{}, err
			}
		}
		if o.CPUReservePercent != nil && o.CPULimitPercent != nil && *o.CPUReservePercent > *o.CPULimitPercent {
			return bad("the CPU reservation exceeds the CPU limit")
		}
	}
	if spec.MemoryShares > 0 {
		if spec.MemoryShares > 10000 {
			return bad("memory shares (Hyper-V memory weight) must be between 1 and 10000, got %d", spec.MemoryShares)
		}
		p := int(spec.MemoryShares / 100)
		o.MemPriority = &p
	}
	if spec.MemoryReservationMB > 0 || spec.MemoryLimitMB > 0 {
		if !dynamicMemory {
			return bad("a memory reservation / limit needs dynamic memory on Hyper-V (set %s=true first); with static memory the VM always holds its full startup memory", optMemDynamic)
		}
		if spec.MemoryReservationMB > 0 {
			v := spec.MemoryReservationMB
			o.MemMinMB = &v
		}
		if spec.MemoryLimitMB > 0 {
			v := spec.MemoryLimitMB
			o.MemMaxMB = &v
		}
	}
	return o, nil
}

// --- boot order ------------------------------------------------------------------------------

// Boot device kinds. Generation 2 boot entries are disk, dvd, network and file (a
// firmware boot-manager entry); generation 1 boots from floppy, dvd, disk (IDE) or
// network.
var bootKinds = map[string]string{
	"disk": "disk", "hd": "disk", "ide": "disk", "harddisk": "disk",
	"dvd": "dvd", "cd": "dvd", "cdrom": "dvd",
	"network": "network", "net": "network", "pxe": "network",
	"file":   "file",
	"floppy": "floppy", "fd": "floppy",
}

// parseBootOrder parses "disk,dvd,network" into canonical kinds without duplicates.
func parseBootOrder(v string) ([]string, error) {
	return canonBootOrder(strings.Split(v, ","))
}

func canonBootOrder(in []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range in {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		k, ok := bootKinds[p]
		if !ok {
			return nil, fmt.Errorf("%w: unknown boot device %q (disk, dvd, network, file, floppy)", vp.ErrInvalidSpec, part)
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}

// bootEntry is one generation-2 boot source (Msvm_BootSourceSettingData).
type bootEntry struct {
	Path string // WMI path, as listed in BootSourceOrder
	Kind string // disk | dvd | network | file
}

// bootEntryDevice derives, from a boot source's InstanceID, what it boots from:
// "network", "file" or "drive", and for a drive / network entry the InstanceID of the
// device setting it belongs to (the boot entry id minus its trailing "\B").
func bootEntryDevice(instanceID string) (class, deviceID string) {
	id := instanceID
	switch {
	case strings.HasSuffix(id, `\D\B`):
		return "drive", strings.TrimSuffix(id, `\B`)
	case strings.HasSuffix(id, `\B`):
		return "network", strings.TrimSuffix(id, `\B`)
	}
	if i := strings.LastIndex(id, `\`); i >= 0 && strings.HasPrefix(strings.ToUpper(id[i+1:]), "BOOT") {
		return "file", ""
	}
	return "", ""
}

// orderBootEntries reorders the existing boot entries so the kinds in want come
// first, in that order; the entries of other kinds keep their relative order after
// them. A kind that no entry has is an error: the VM cannot boot from a device it
// does not have.
func orderBootEntries(entries []bootEntry, want []string) ([]string, error) {
	var out []string
	used := make([]bool, len(entries))
	for _, k := range want {
		found := false
		for i, e := range entries {
			if e.Kind == k && !used[i] {
				used[i], found = true, true
				out = append(out, e.Path)
			}
		}
		if !found {
			return nil, fmt.Errorf("%w: the VM has no %s boot device", vp.ErrInvalidSpec, k)
		}
	}
	for i, e := range entries {
		if !used[i] {
			out = append(out, e.Path)
		}
	}
	return out, nil
}

// bootKindOrder summarizes boot entries as the order of their kinds.
func bootKindOrder(entries []bootEntry) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Kind != "" && !seen[e.Kind] {
			seen[e.Kind] = true
			out = append(out, e.Kind)
		}
	}
	return out
}

// Generation-1 BootOrder device codes.
var gen1BootCodes = map[string]int{"floppy": 0, "dvd": 1, "disk": 2, "network": 3}

// gen1BootOrder builds the generation-1 BootOrder array: the requested kinds first,
// then the remaining devices in their current order.
func gen1BootOrder(current []int, want []string) ([]int, error) {
	var out []int
	seen := map[int]bool{}
	for _, k := range want {
		c, ok := gen1BootCodes[k]
		if !ok {
			return nil, fmt.Errorf("%w: a generation-1 VM cannot boot from %q (floppy, dvd, disk, network)", vp.ErrInvalidSpec, k)
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, c := range append(append([]int(nil), current...), 0, 1, 2, 3) {
		if c >= 0 && c <= 3 && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, nil
}

func gen1BootKinds(codes []int) []string {
	var out []string
	for _, c := range codes {
		for k, v := range gen1BootCodes {
			if v == c {
				out = append(out, k)
			}
		}
	}
	return out
}

// --- CIM-XML editing ---------------------------------------------------------------------------

// cimXMLEscape escapes a value for CIM-XML text.
func cimXMLEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

// cimXMLSetArray replaces (or adds) an array property of a CIM-XML embedded instance.
// Numeric arrays cannot be set through the scripting API from Go, so they are written
// into the instance text that the Hyper-V methods take anyway.
func cimXMLSetArray(text, name, cimType string, values []string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, `<PROPERTY.ARRAY NAME="%s" TYPE="%s"><VALUE.ARRAY>`, name, cimType)
	for _, v := range values {
		b.WriteString("<VALUE>" + cimXMLEscape(v) + "</VALUE>")
	}
	b.WriteString("</VALUE.ARRAY></PROPERTY.ARRAY>")
	open := `<PROPERTY.ARRAY NAME="` + name + `"`
	if i := strings.Index(text, open); i >= 0 {
		rest := text[i:]
		// An empty array is serialized either self-closed or with a closing tag.
		gt := strings.Index(rest, ">")
		if gt < 0 {
			return "", fmt.Errorf("malformed CIM-XML around %s", name)
		}
		end := gt + 1
		if !strings.HasSuffix(rest[:gt+1], "/>") {
			c := strings.Index(rest, "</PROPERTY.ARRAY>")
			if c < 0 {
				return "", fmt.Errorf("malformed CIM-XML around %s", name)
			}
			end = c + len("</PROPERTY.ARRAY>")
		}
		return text[:i] + b.String() + rest[end:], nil
	}
	i := strings.LastIndex(text, "</INSTANCE>")
	if i < 0 {
		return "", fmt.Errorf("not a CIM-XML instance")
	}
	return text[:i] + b.String() + text[i:], nil
}

// --- device ids ----------------------------------------------------------------------------------

// deviceIndex resolves a contract device id ("<vmID>-disk-<n>" / "<vmID>-nic-<n>",
// or the bare index) to its index, bounded by count.
func deviceIndex(vmID, id, kind string, count int) (int, error) {
	s := strings.TrimSpace(id)
	if s == "" {
		return 0, fmt.Errorf("%w: empty %s id", vp.ErrInvalidSpec, kind)
	}
	prefix := strings.ToLower(vmID) + "-" + kind + "-"
	if strings.HasPrefix(strings.ToLower(s), prefix) {
		s = s[len(prefix):]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: %q is not a %s id of this VM", vp.ErrNotFound, id, kind)
	}
	if n >= count {
		return 0, fmt.Errorf("%w: the VM has no %s %q", vp.ErrNotFound, kind, id)
	}
	return n, nil
}

// resizeTarget validates a disk resize: the new size in bytes, or an error when it
// would shrink the disk. grow is false when the disk already has that size.
func resizeTarget(currentBytes int64, newCapacityGB float64) (target int64, grow bool, err error) {
	if newCapacityGB <= 0 {
		return 0, false, fmt.Errorf("%w: the new disk size must be positive", vp.ErrInvalidSpec)
	}
	target = diskSizeBytes(newCapacityGB)
	if currentBytes <= 0 {
		return 0, false, fmt.Errorf("hyperv: the current size of the disk could not be read; refusing to resize it")
	}
	if target < currentBytes {
		return 0, false, fmt.Errorf("%w: shrinking a disk is not allowed (%d bytes -> %d bytes)", vp.ErrInvalidSpec, currentBytes, target)
	}
	return target, target > currentBytes, nil
}

// --- typed contract fields -------------------------------------------------------------------------

// nicBandwidthMbps converts the contract's per-NIC shaping into Hyper-V's single
// egress limit (megabits per second). Hyper-V shapes what the VM sends only and has
// no peak / burst knobs here, so anything else is refused rather than dropped.
func nicBandwidthMbps(b *vp.NICBandwidth) (*int64, error) {
	if b == nil {
		return nil, nil
	}
	if b.InboundAverageKBps != 0 || b.InboundPeakKBps != 0 || b.InboundBurstKB != 0 ||
		b.OutboundPeakKBps != 0 || b.OutboundBurstKB != 0 {
		return nil, fmt.Errorf("%w: Hyper-V limits only the average outbound rate of an adapter (no inbound, peak or burst shaping)", vp.ErrUnsupported)
	}
	if b.OutboundAverageKBps < 0 {
		return nil, fmt.Errorf("%w: negative bandwidth", vp.ErrInvalidSpec)
	}
	// kilobytes per second -> megabits per second, rounded up to a whole megabit.
	bits := b.OutboundAverageKBps * 1000 * 8
	mbps := (bits + 999999) / 1000000
	return &mbps, nil
}

// --- what GetVM surfaces ---------------------------------------------------------------------------

// optionDefaults are the option values a VM has when nobody changed them. They are
// left out of the surfaced labels so a plain VM is not buried under them; anything
// else is shown as it really is.
var optionDefaults = map[string]string{
	optTPM: "false", optMemDynamic: "false", optMemBuffer: "20", optMemPriority: "50",
	optCPUReserve: "0", optCPULimit: "100", optCPUWeight: "100", optNested: "false",
	optAutoStartDelay: "0",
	optNICVLAN:        "0", optNICMacSpoofing: "false", optNICDHCPGuard: "false", optNICRouterGuard: "false",
	optNICBandwidth: "0", optNICStaticMAC: "false",
}

func optionIsDefault(k, v string) bool {
	if strings.HasPrefix(k, optNICPrefix) {
		if i := strings.LastIndex(k, "."); i >= 0 {
			k = k[i+1:]
		}
	}
	d, ok := optionDefaults[k]
	return ok && d == v
}

// surfacedLabels is the Labels map of a live VM: its stored labels, the template
// marker, and its non-default hardware options as "hyperv." keys.
func surfacedLabels(vm *hypervVM) map[string]string {
	out := map[string]string{}
	for k, v := range vm.Meta.Labels {
		out[k] = v
	}
	opt := vm.Opts.labels()
	for _, n := range vm.NICs {
		opt[optNICPrefix+strconv.Itoa(n.Index)+"."+optNICStaticMAC] = strconv.FormatBool(n.StaticMAC)
	}
	for k, v := range opt {
		if !optionIsDefault(k, v) {
			out[k] = v
		}
	}
	if vm.Generation > 0 {
		out[optGeneration] = strconv.Itoa(vm.Generation)
	}
	if vm.Meta.Template {
		out[labelTemplate] = "true"
	}
	return out
}

// nonZeroFieldsExcept lists the exported fields of a struct value that are set (not
// their zero value) and are not in supported. It is how a spec carrying an option
// this provider does not implement is refused instead of being silently ignored —
// including options added to the contract after this code was written.
func nonZeroFieldsExcept(v any, supported ...string) []string {
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return nil
	}
	ok := map[string]bool{}
	for _, s := range supported {
		ok[s] = true
	}
	var out []string
	for i := 0; i < rv.NumField(); i++ {
		f := rv.Type().Field(i)
		if !f.IsExported() || ok[f.Name] {
			continue
		}
		if !rv.Field(i).IsZero() {
			out = append(out, f.Name)
		}
	}
	sort.Strings(out)
	return out
}

// refuseUnsupportedFields returns ErrUnsupported naming the set fields of a spec that
// are not supported.
func refuseUnsupportedFields(what string, v any, supported ...string) error {
	if f := nonZeroFieldsExcept(v, supported...); len(f) > 0 {
		return fmt.Errorf("%w: %s option(s) %s are not implemented for Hyper-V", vp.ErrUnsupported, what, strings.Join(f, ", "))
	}
	return nil
}

// createOptions gathers what a create request asks for beyond the basic hardware:
// the hardware options (from "hyperv." labels and the typed contract fields) and the
// metadata to store with the VM (plain labels, template marker).
func createOptions(spec vp.VMSpec) (hwOptions, vmMeta, error) {
	o, user, err := splitLabels(spec.Labels)
	if err != nil {
		return hwOptions{}, vmMeta{}, err
	}
	labels, err := mergeLabels(nil, user, nil)
	if err != nil {
		return hwOptions{}, vmMeta{}, err
	}
	if len(labels) == 0 {
		labels = nil
	}
	if h := spec.Hardware; h != nil {
		if err := o.mergeTyped(h.BootOrder, h.Autostart); err != nil {
			return hwOptions{}, vmMeta{}, err
		}
	}
	for i, n := range spec.NICs {
		if err := o.mergeNICSpec(i, n); err != nil {
			return hwOptions{}, vmMeta{}, fmt.Errorf("nic %d: %w", i, err)
		}
	}
	for idx := range o.NICs {
		if idx >= len(spec.NICs) {
			return hwOptions{}, vmMeta{}, fmt.Errorf("%w: option %s%d.* names a network adapter the request does not have", vp.ErrInvalidSpec, optNICPrefix, idx)
		}
	}
	if o.SecureBoot != nil && *o.SecureBoot != spec.SecureBoot && spec.SecureBoot {
		return hwOptions{}, vmMeta{}, fmt.Errorf("%w: secureBoot is requested and %s=false", vp.ErrInvalidSpec, optSecureBoot)
	}
	if o.TPM != nil && *o.TPM {
		return hwOptions{}, vmMeta{}, fmt.Errorf("%w: a virtual TPM is not implemented for Hyper-V VMs", vp.ErrUnsupported)
	}
	if o.memoryOptions() {
		start := alignMemoryMB(spec.MemoryMB)
		if _, _, err := planMemory(memConfig{StartupMB: start, MinMB: start, MaxMB: start}, nil, o); err != nil {
			return hwOptions{}, vmMeta{}, err
		}
	}
	return o, vmMeta{Labels: labels, Template: spec.IsTemplate}, nil
}

// mergeTyped folds the contract's typed boot order / autostart into the options; an
// explicit "hyperv." option wins.
func (o *hwOptions) mergeTyped(bootOrder []string, autostart bool) error {
	if len(bootOrder) > 0 && len(o.BootOrder) == 0 {
		b, err := canonBootOrder(bootOrder)
		if err != nil {
			return err
		}
		o.BootOrder = b
	}
	if autostart && o.AutoStart == nil {
		s := "start"
		o.AutoStart = &s
	}
	return nil
}

// mergeNICSpec folds the typed per-adapter fields (VLAN, bandwidth) of adapter idx
// into the options; an explicit "hyperv.nic." option wins.
func (o *hwOptions) mergeNICSpec(idx int, n vp.NICSpec) error {
	bw, err := nicBandwidthMbps(n.Bandwidth)
	if err != nil {
		return err
	}
	if n.VLAN == 0 && bw == nil {
		return nil
	}
	if o.NICs == nil {
		o.NICs = map[int]*nicOptions{}
	}
	cur := o.NICs[idx]
	if cur == nil {
		cur = &nicOptions{}
		o.NICs[idx] = cur
	}
	if n.VLAN != 0 && cur.VLAN == nil {
		v := n.VLAN
		cur.VLAN = &v
	}
	if bw != nil && cur.BandwidthMaxMbps == nil {
		cur.BandwidthMaxMbps = bw
	}
	return nil
}

// fillFrom copies into o the CPU / memory allocation options of src that o does not
// set itself.
func (o *hwOptions) fillFrom(src hwOptions) {
	if o.CPUWeight == nil {
		o.CPUWeight = src.CPUWeight
	}
	if o.CPUReservePercent == nil {
		o.CPUReservePercent = src.CPUReservePercent
	}
	if o.CPULimitPercent == nil {
		o.CPULimitPercent = src.CPULimitPercent
	}
	if o.MemPriority == nil {
		o.MemPriority = src.MemPriority
	}
	if o.MemMinMB == nil {
		o.MemMinMB = src.MemMinMB
	}
	if o.MemMaxMB == nil {
		o.MemMaxMB = src.MemMaxMB
	}
}

// memoryOptions reports whether o changes the memory configuration.
func (o hwOptions) memoryOptions() bool {
	return o.DynamicMemory != nil || o.MemMinMB != nil || o.MemMaxMB != nil || o.MemBufferPercent != nil ||
		o.MemPriority != nil || o.NumaMaxMemMB != nil
}

// cloneRequestLabels builds the labels of the create request for a clone of src: the
// source's plain labels and its hardware options, without what must not be copied
// (the template marker, the boot order — the clone's firmware entries are its own —
// and the options of adapters that have no switch port to carry them).
func cloneRequestLabels(src *hypervVM) map[string]string {
	o := src.Opts
	o.BootOrder, o.TPM = nil, nil
	// The NUMA limits are derived by Hyper-V from the host; the clone gets its own.
	o.NumaMaxProcs, o.NumaMaxNodesPerSocket, o.NumaMaxMemMB = nil, nil, nil
	if o.Notes != nil && *o.Notes == "" {
		o.Notes = nil
	}
	if !src.Mem.Dynamic {
		o.DynamicMemory, o.MemMinMB, o.MemMaxMB, o.MemBufferPercent = nil, nil, nil, nil
	}
	nics := map[int]*nicOptions{}
	for _, n := range src.NICs {
		if n.SwitchID != "" && src.Opts.NICs[n.Index] != nil {
			nics[n.Index] = src.Opts.NICs[n.Index]
		}
	}
	o.NICs = nics
	if src.Generation != 2 {
		o.SecureBoot, o.SecureBootTemplate = nil, nil
	}
	out := o.labels()
	for k, v := range src.Meta.Labels {
		out[k] = v
	}
	return out
}
