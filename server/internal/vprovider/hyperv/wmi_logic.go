package hyperv

// This file holds every decision the live (WMI/COM) backend takes that does NOT need
// COM: WMI ReturnValue / Msvm_ConcreteJob interpretation, the bounded job-wait loop,
// EnabledState and power-operation mapping, Windows path validation for the storage
// operations, WMI object-path parsing and the setting-data descriptions used to build
// the embedded instances. It carries no build tag so it is unit-tested on Linux; the
// windows-tagged files only move these values across COM.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- WMI method return values -------------------------------------------------

const (
	wmiCompleted  = 0    // method completed synchronously
	wmiJobStarted = 4096 // method started an Msvm_ConcreteJob that must be waited for
)

// wmiCodeText names the documented Hyper-V WMI v2 return / job error codes.
func wmiCodeText(code int) string {
	switch code {
	case 1:
		return "not supported"
	case 2:
		return "failed"
	case 3:
		return "timeout"
	case 4:
		return "invalid parameter"
	case 5:
		return "invalid state"
	case 6:
		return "incompatible parameters"
	case 32768:
		return "failed"
	case 32769:
		return "access denied"
	case 32770:
		return "not supported"
	case 32771:
		return "status is unknown"
	case 32772:
		return "timeout"
	case 32773:
		return "invalid parameter"
	case 32774:
		return "system is in use"
	case 32775:
		return "invalid state for this operation"
	case 32776:
		return "incorrect data type"
	case 32777:
		return "system is not available"
	case 32778:
		return "out of memory"
	case 32779:
		return "file not found"
	}
	return "unknown error"
}

// wmiCodeSentinel maps a return / job error code onto a contract sentinel (nil when
// the code has no contract equivalent).
func wmiCodeSentinel(code int) error {
	switch code {
	case 1, 32770:
		return vp.ErrUnsupported
	case 4, 6, 32773, 32776:
		return vp.ErrInvalidSpec
	case 5, 32774, 32775:
		return vp.ErrConflict
	}
	return nil
}

// wmiReturnError turns a non-success ReturnValue into an error. It must not be called
// with wmiCompleted / wmiJobStarted.
func wmiReturnError(method string, rv int) error {
	if s := wmiCodeSentinel(rv); s != nil {
		return fmt.Errorf("%w: %s returned %d (%s)", s, method, rv, wmiCodeText(rv))
	}
	return fmt.Errorf("%s returned %d (%s)", method, rv, wmiCodeText(rv))
}

// methodOutcome interprets a WMI method ReturnValue. wait is true when the method
// started a job that the caller has to wait for. A started job without a job
// reference cannot be verified, so it is an error rather than an assumed success.
func methodOutcome(method string, rv int, jobPath string) (wait bool, err error) {
	switch rv {
	case wmiCompleted:
		return false, nil
	case wmiJobStarted:
		if strings.TrimSpace(jobPath) == "" {
			return false, fmt.Errorf("%s started a job but returned no job reference; its result cannot be verified", method)
		}
		return true, nil
	}
	return false, wmiReturnError(method, rv)
}

// --- Msvm_ConcreteJob ---------------------------------------------------------

// Msvm_ConcreteJob.JobState values.
const (
	jobStateNew                   = 2
	jobStateStarting              = 3
	jobStateRunning               = 4
	jobStateSuspended             = 5
	jobStateShuttingDown          = 6
	jobStateCompleted             = 7
	jobStateTerminated            = 8
	jobStateKilled                = 9
	jobStateException             = 10
	jobStateService               = 11
	jobStateCompletedWithWarnings = 32768
)

// jobStatus is the subset of Msvm_ConcreteJob the backend reads while waiting.
type jobStatus struct {
	State            int
	ErrorCode        int
	ErrorDescription string
	ErrorSummary     string
	Percent          int
}

func jobStateName(s int) string {
	switch s {
	case jobStateNew:
		return "New"
	case jobStateStarting:
		return "Starting"
	case jobStateRunning:
		return "Running"
	case jobStateSuspended:
		return "Suspended"
	case jobStateShuttingDown:
		return "ShuttingDown"
	case jobStateCompleted:
		return "Completed"
	case jobStateTerminated:
		return "Terminated"
	case jobStateKilled:
		return "Killed"
	case jobStateException:
		return "Exception"
	case jobStateService:
		return "Service"
	case jobStateCompletedWithWarnings:
		return "CompletedWithWarnings"
	}
	return "state " + strconv.Itoa(s)
}

// outcome reports whether the job is finished and, if it failed, why.
func (j jobStatus) outcome() (done bool, err error) {
	switch j.State {
	case jobStateCompleted, jobStateCompletedWithWarnings:
		if j.ErrorCode != 0 {
			return true, j.failure()
		}
		return true, nil
	case jobStateNew, jobStateStarting, jobStateRunning, jobStateSuspended, jobStateShuttingDown, jobStateService:
		return false, nil
	}
	// Terminated, Killed, Exception or a state this code does not know: never success.
	return true, j.failure()
}

func (j jobStatus) failure() error {
	desc := strings.TrimSpace(j.ErrorDescription)
	if desc == "" {
		desc = strings.TrimSpace(j.ErrorSummary)
	}
	if desc == "" {
		desc = wmiCodeText(j.ErrorCode)
	}
	msg := fmt.Sprintf("job %s (error code %d): %s", jobStateName(j.State), j.ErrorCode, desc)
	if s := wmiCodeSentinel(j.ErrorCode); s != nil {
		return fmt.Errorf("%w: %s", s, msg)
	}
	return errors.New(msg)
}

// errJobTimeout is returned when a job does not finish within its bound.
var errJobTimeout = errors.New("timed out waiting for the Hyper-V job")

// waitForJob polls a job until it finishes, the bound elapses or ctx is done. poll
// reads the job's current status. A job that is still running when the wait gives up
// is reported as an error: the caller must not report the operation as done.
func waitForJob(ctx context.Context, what string, poll func() (jobStatus, error), interval, timeout time.Duration) error {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("hyperv: %s: %w (the Hyper-V job may still be running on the host)", what, err)
		}
		js, err := poll()
		if err != nil {
			return fmt.Errorf("hyperv: %s: reading the job status: %w", what, err)
		}
		done, jerr := js.outcome()
		if jerr != nil {
			return fmt.Errorf("hyperv: %s: %w", what, jerr)
		}
		if done {
			return nil
		}
		if timeout > 0 && !time.Now().Before(deadline) {
			return fmt.Errorf("hyperv: %s: %w after %s (job is %s at %d%%)",
				what, errJobTimeout, timeout, jobStateName(js.State), js.Percent)
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

// waitUntil polls cond until it reports true, the bound elapses or ctx is done.
func waitUntil(ctx context.Context, what string, cond func() (bool, error), interval, timeout time.Duration) error {
	if interval <= 0 {
		interval = 200 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("hyperv: %s: %w", what, err)
		}
		ok, err := cond()
		if err != nil {
			return fmt.Errorf("hyperv: %s: %w", what, err)
		}
		if ok {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("hyperv: %s: not reached after %s", what, timeout)
		}
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

// --- EnabledState (root\virtualization\v2) ---------------------------------------

// enabledStateFromV2 maps the EnabledState a live root\virtualization\v2 host reports
// onto the model's enabledState. The v2 namespace documents Saved as 6 and Paused as
// 9 (the CIM values) with 32773+ for the transitional states; the older numbering
// (32768 Paused, 32769 Saved, 32770 Starting, 32771 Snapshotting, 32774 Stopping) is
// accepted too, so either convention is read correctly. The raw number is kept
// separately in hypervVM.StateRaw. Codes without a faithful equivalent (e.g. 32773
// Saving) map to 0, which normalizes to "unknown".
func enabledStateFromV2(code int) enabledState {
	switch code {
	case 2, 32771: // Enabled; Snapshotting (the VM keeps running)
		return enabledRunning
	case 3:
		return enabledStopped
	case 4, 32774: // ShuttingDown / Stopping
		return enabledStopping
	case 6, 32769, 32779: // Saved (EnabledButOffline), Suspended, FastSaved
		return enabledSaved
	case 9, 32768: // Quiesce / Paused
		return enabledPaused
	case 10, 32770:
		return enabledStarting
	case 32776:
		return enabledPausing
	case 32777:
		return enabledResuming
	}
	return 0
}

// --- power operations -----------------------------------------------------------

// Msvm_ComputerSystem.RequestStateChange RequestedState values (v2).
const (
	reqStateRunning = 2
	reqStateOff     = 3
	reqStateSaved   = 6
	reqStateReset   = 11
)

// powerPlan is what a power operation has to do given the VM's current state.
type powerPlan struct {
	Noop           bool         // the VM is already in the requested state
	GuestShutdown  bool         // try Msvm_ShutdownComponent.InitiateShutdown first
	RequestedState int          // RequestStateChange argument (also the fallback of GuestShutdown)
	Want           enabledState // state the VM must be read back in afterwards
}

// planPowerOp decides how to carry out op on a VM currently in state cur.
func planPowerOp(op vp.PowerOp, cur enabledState) (powerPlan, error) {
	conflict := func(why string) (powerPlan, error) {
		return powerPlan{}, fmt.Errorf("%w: cannot %s a VM that is %s", vp.ErrConflict, op, why)
	}
	switch cur {
	case enabledRunning, enabledStopped, enabledSaved, enabledPaused:
	default:
		return conflict("changing state (EnabledState " + cur.raw() + ")")
	}
	switch op {
	case vp.PowerStart:
		if cur == enabledRunning {
			return powerPlan{Noop: true, Want: enabledRunning}, nil
		}
		return powerPlan{RequestedState: reqStateRunning, Want: enabledRunning}, nil
	case vp.PowerResume:
		switch cur {
		case enabledRunning:
			return powerPlan{Noop: true, Want: enabledRunning}, nil
		case enabledStopped:
			return conflict("stopped")
		}
		return powerPlan{RequestedState: reqStateRunning, Want: enabledRunning}, nil
	case vp.PowerStop:
		switch cur {
		case enabledStopped:
			return powerPlan{Noop: true, Want: enabledStopped}, nil
		case enabledSaved:
			// Turning a saved VM off discards its saved memory state.
			return conflict("saved (start it first; turning it off would discard the saved state)")
		case enabledPaused:
			// A paused guest cannot run its shutdown; only a power-off is possible.
			return powerPlan{RequestedState: reqStateOff, Want: enabledStopped}, nil
		}
		return powerPlan{GuestShutdown: true, RequestedState: reqStateOff, Want: enabledStopped}, nil
	case vp.PowerOff:
		// Hard power-off: no guest shutdown is attempted.
		switch cur {
		case enabledStopped:
			return powerPlan{Noop: true, Want: enabledStopped}, nil
		case enabledSaved:
			return conflict("saved (start it first; turning it off would discard the saved state)")
		}
		return powerPlan{RequestedState: reqStateOff, Want: enabledStopped}, nil
	case vp.PowerReset:
		if cur != enabledRunning {
			return conflict("not running")
		}
		return powerPlan{RequestedState: reqStateReset, Want: enabledRunning}, nil
	case vp.PowerSuspend:
		switch cur {
		case enabledSaved:
			return powerPlan{Noop: true, Want: enabledSaved}, nil
		case enabledStopped:
			return conflict("stopped")
		}
		return powerPlan{RequestedState: reqStateSaved, Want: enabledSaved}, nil
	}
	return powerPlan{}, vp.ErrInvalidSpec
}

// --- connection locality ----------------------------------------------------------

// isLocalServer reports whether a computerName denotes the local host for WMI.
func isLocalServer(computerName string) bool {
	c := strings.TrimSpace(computerName)
	return c == "" || c == "." || strings.EqualFold(c, "localhost") || c == "127.0.0.1" || c == "::1"
}

// isLocalConnection also treats this machine's own name as local.
func isLocalConnection(computerName, localHostname string) bool {
	if isLocalServer(computerName) {
		return true
	}
	c := strings.TrimSpace(computerName)
	return localHostname != "" && strings.EqualFold(c, strings.TrimSpace(localHostname))
}

// localFileOpError refuses an operation that reads or writes files through the LOCAL
// filesystem when the provider is connected to a REMOTE Hyper-V host: the files live
// on the remote machine, so acting locally would touch the wrong computer.
func localFileOpError(remote bool, op, host string) error {
	if !remote {
		return nil
	}
	return fmt.Errorf("%w: %s works on the local filesystem and this provider is connected to the remote host %q",
		vp.ErrUnsupported, op, host)
}

// --- Windows path validation --------------------------------------------------------
//
// These helpers are lexical and OS-independent on purpose (path/filepath follows the
// build OS): they apply Windows rules whatever platform the tests run on.

// winClean normalizes a Windows path: forward slashes become backslashes, repeated
// separators collapse (a leading UNC "\\" is kept) and a trailing separator is
// dropped (except for a drive root). It refuses, rather than resolves, any "." or
// ".." segment, device paths (\\?\, \\.\), control characters and any ':' other than
// the drive-letter colon (alternate data streams).
func winClean(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	for _, r := range p {
		if r < 0x20 {
			return "", false
		}
	}
	p = strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return "", false
	}
	prefix := ""
	rest := p
	switch {
	case strings.HasPrefix(p, `\\`):
		prefix = `\\`
		rest = strings.TrimLeft(p, `\`)
	case len(p) >= 2 && p[1] == ':' && isDriveLetter(p[0]):
		prefix = strings.ToUpper(p[:1]) + `:`
		rest = p[2:]
		if !strings.HasPrefix(rest, `\`) {
			return "", false // drive-relative ("C:foo") is ambiguous
		}
		prefix += `\`
		rest = strings.TrimLeft(rest, `\`)
	default:
		rest = strings.TrimLeft(p, `\`)
		if len(rest) != len(p) {
			return "", false // rooted without a drive ("\foo") depends on the current drive
		}
	}
	if strings.ContainsAny(rest, `:*?"<>|`) {
		return "", false
	}
	var segs []string
	for _, s := range strings.Split(rest, `\`) {
		if s == "" {
			continue
		}
		if s == "." || s == ".." {
			return "", false
		}
		segs = append(segs, s)
	}
	if prefix == `\\` && len(segs) < 2 {
		return "", false // a UNC path needs \\server\share
	}
	return prefix + strings.Join(segs, `\`), true
}

func isDriveLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// winIsAbs reports whether a path is a drive-rooted ("C:\...") or UNC path.
func winIsAbs(p string) bool {
	p = strings.ReplaceAll(strings.TrimSpace(p), "/", `\`)
	if strings.HasPrefix(p, `\\`) {
		return true
	}
	return len(p) >= 3 && isDriveLetter(p[0]) && p[1] == ':' && p[2] == '\\'
}

// winPathWithin reports whether p is root itself or lies under it. Both must already
// be winClean'ed. The comparison is case-insensitive and segment-aware.
func winPathWithin(root, p string) bool {
	r := strings.ToLower(strings.TrimRight(root, `\`))
	q := strings.ToLower(strings.TrimRight(p, `\`))
	if r == "" || q == "" {
		return false
	}
	return q == r || strings.HasPrefix(q, r+`\`)
}

func winJoin(dir, name string) string {
	return strings.TrimRight(dir, `\`) + `\` + name
}

func winBase(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func winDir(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[:i]
	}
	return ""
}

// winExt returns the lower-cased extension (with the dot) of a path's last element.
func winExt(p string) string {
	b := winBase(p)
	if i := strings.LastIndex(b, "."); i > 0 {
		return strings.ToLower(b[i:])
	}
	return ""
}

var winReservedNames = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// validateBareFileName accepts only a plain file name: no separators, no "..", no
// drive letter or alternate data stream (':'), no wildcard / reserved characters, no
// control characters, no trailing dot or space, no reserved device name.
func validateBareFileName(name string) error {
	bad := func(why string) error {
		return fmt.Errorf("%w: file name %q %s", vp.ErrInvalidSpec, name, why)
	}
	if name == "" || strings.TrimSpace(name) != name {
		return bad("is empty or has leading/trailing spaces")
	}
	if len(name) > 200 {
		return bad("is too long")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return bad("contains control characters")
		}
	}
	if strings.ContainsAny(name, `\/`) {
		return bad("contains a path separator")
	}
	if strings.Contains(name, "..") {
		return bad(`contains ".."`)
	}
	if strings.ContainsAny(name, `:*?"<>|`) {
		return bad("contains a reserved character")
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return bad("starts or ends with a dot")
	}
	stem := name
	if i := strings.Index(stem, "."); i >= 0 {
		stem = stem[:i]
	}
	if winReservedNames[strings.ToLower(strings.TrimSpace(stem))] {
		return bad("is a reserved device name")
	}
	return nil
}

// isoFileName validates an uploaded ISO's name and returns it with an .iso extension.
func isoFileName(name string) (string, error) {
	if err := validateBareFileName(name); err != nil {
		return "", err
	}
	if winExt(name) != ".iso" {
		name += ".iso"
	}
	return name, nil
}

// volumeFileName validates a new virtual disk's name; a name without a virtual-disk
// extension gets .vhdx.
func volumeFileName(name string) (string, error) {
	if err := validateBareFileName(name); err != nil {
		return "", err
	}
	if e := winExt(name); e != ".vhdx" && e != ".vhd" {
		name += ".vhdx"
	}
	return name, nil
}

// storageRoot is a directory the provider is allowed to manage files in.
type storageRoot struct {
	ID   string // pool id surfaced by ListStorage
	Name string
	Path string // absolute Windows directory
}

// cleanStorageRoots normalizes and de-duplicates candidate storage directories,
// dropping anything that is not an absolute path or is a bare drive root.
func cleanStorageRoots(cands []storageRoot) []storageRoot {
	var out []storageRoot
	seen := map[string]bool{}
	for _, c := range cands {
		p, ok := winClean(c.Path)
		if !ok || !winIsAbs(p) || len(strings.TrimRight(p, `\`)) <= 2 {
			continue
		}
		k := strings.ToLower(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		c.Path = p
		c.ID = fmt.Sprintf("local-%d", len(out)+1)
		out = append(out, c)
	}
	return out
}

// resolveStorageDir turns a storageID (a pool id from ListStorage, or a directory
// path) into a directory that is one of the known storage roots or lies inside one.
func resolveStorageDir(storageID string, roots []storageRoot) (string, error) {
	id := strings.TrimSpace(storageID)
	if id == "" {
		return "", fmt.Errorf("%w: storage id is empty", vp.ErrInvalidSpec)
	}
	for _, r := range roots {
		if strings.EqualFold(r.ID, id) {
			return r.Path, nil
		}
	}
	p, ok := winClean(id)
	if !ok || !winIsAbs(p) {
		return "", fmt.Errorf("%w: storage %q is neither a known storage id nor a valid absolute path", vp.ErrInvalidSpec, storageID)
	}
	for _, r := range roots {
		if winPathWithin(r.Path, p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: storage path %q is outside the storage locations of this Hyper-V host", vp.ErrInvalidSpec, storageID)
}

// resolveNewFile joins a validated bare file name onto a storage directory.
func resolveNewFile(dir, name string) (string, error) {
	if err := validateBareFileName(name); err != nil {
		return "", err
	}
	full := winJoin(dir, name)
	c, ok := winClean(full)
	if !ok || !winPathWithin(dir, c) || strings.EqualFold(c, strings.TrimRight(dir, `\`)) {
		return "", fmt.Errorf("%w: file name %q escapes the storage directory", vp.ErrInvalidSpec, name)
	}
	return c, nil
}

// volumeExtensions are the only file types DeleteVolume may remove.
var volumeExtensions = map[string]bool{".vhdx": true, ".vhd": true, ".avhdx": true, ".iso": true}

// diskExtensions are the file types a VM delete may remove with the VM.
var diskExtensions = map[string]bool{".vhdx": true, ".vhd": true, ".avhdx": true}

// resolveVolumePath resolves the file DeleteVolume is asked to remove. volumeID is
// either a bare file name inside dir or an absolute path that must lie inside dir;
// the file must carry a virtual-disk / ISO extension.
func resolveVolumePath(dir, volumeID string) (string, error) {
	v := strings.TrimSpace(volumeID)
	if v == "" {
		return "", fmt.Errorf("%w: volume id is empty", vp.ErrInvalidSpec)
	}
	var full string
	if winIsAbs(v) {
		c, ok := winClean(v)
		if !ok {
			return "", fmt.Errorf("%w: volume path %q is not a plain absolute path", vp.ErrInvalidSpec, volumeID)
		}
		if !winPathWithin(dir, c) || strings.EqualFold(c, strings.TrimRight(dir, `\`)) {
			return "", fmt.Errorf("%w: volume %q is outside storage %q", vp.ErrInvalidSpec, volumeID, dir)
		}
		if err := validateBareFileName(winBase(c)); err != nil {
			return "", err
		}
		full = c
	} else {
		f, err := resolveNewFile(dir, v)
		if err != nil {
			return "", err
		}
		full = f
	}
	if !volumeExtensions[winExt(full)] {
		return "", fmt.Errorf("%w: %q is not a virtual disk or ISO (.vhdx, .vhd, .avhdx, .iso)", vp.ErrInvalidSpec, winBase(full))
	}
	return full, nil
}

// fileStem derives a file-name-safe stem from a VM name.
func fileStem(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		switch {
		case r < 0x20, r == 0x7f, strings.ContainsRune(`\/:*?"<>|`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	s := strings.Trim(strings.ReplaceAll(b.String(), "..", "_"), ". ")
	if s == "" || winReservedNames[strings.ToLower(s)] {
		s = "vm"
	}
	if r := []rune(s); len(r) > 100 {
		s = strings.Trim(string(r[:100]), ". ")
	}
	return s
}

// vmDiskFileName names the index-th new disk of a VM.
func vmDiskFileName(vmName string, index int, format vp.DiskFormat) string {
	ext := ".vhdx"
	if format == vp.DiskVHD {
		ext = ".vhd"
	}
	return fmt.Sprintf("%s_disk%d%s", fileStem(vmName), index, ext)
}

// --- WMI object paths ---------------------------------------------------------------

// wmiPathKey extracts the value of a key property from a WMI object path such as
// \\HOST\root\virtualization\v2:Msvm_ComputerSystem.CreationClassName="x",Name="GUID".
// Escaped quotes and backslashes inside the value are unescaped.
func wmiPathKey(path, key string) string {
	needle := key + `="`
	from := 0
	for {
		i := strings.Index(path[from:], needle)
		if i < 0 {
			return ""
		}
		i += from
		if i > 0 && path[i-1] != '.' && path[i-1] != ',' {
			from = i + len(needle)
			continue
		}
		var b strings.Builder
		rest := path[i+len(needle):]
		for j := 0; j < len(rest); j++ {
			switch c := rest[j]; c {
			case '\\':
				if j+1 < len(rest) {
					j++
					b.WriteByte(rest[j])
				}
			case '"':
				return b.String()
			default:
				b.WriteByte(c)
			}
		}
		return ""
	}
}

// wmiPathClass returns the class name of a WMI object path.
func wmiPathClass(path string) string {
	p := path
	if i := strings.Index(p, ":"); i >= 0 && strings.HasPrefix(p, `\\`) {
		p = p[i+1:]
	}
	if i := strings.IndexAny(p, ".="); i >= 0 {
		p = p[:i]
	}
	return p
}

// instanceGUID strips the "Microsoft:" prefix (and anything after the GUID) from a
// setting-data InstanceID such as "Microsoft:GUID" or "Microsoft:GUID\sub".
func instanceGUID(instanceID string) string {
	s := strings.TrimPrefix(instanceID, "Microsoft:")
	if i := strings.Index(s, `\`); i >= 0 {
		s = s[:i]
	}
	return s
}

// isGUID reports whether s is a bare 8-4-4-4-12 GUID. VM Msvm_ComputerSystem objects
// are named by a GUID; the host's own object is named after the computer.
func isGUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// newGUID returns a random version-4 GUID in upper case.
func newGUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return strings.ToUpper(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])), nil
}

// cimXMLProperty reads a scalar property out of a CIM-XML (DTD 2.0) embedded
// instance, as returned by WMI out-parameters such as
// GetVirtualHardDiskSettingData.SettingData.
func cimXMLProperty(text, name string) (string, bool) {
	i := strings.Index(text, `<PROPERTY NAME="`+name+`"`)
	if i < 0 {
		return "", false
	}
	rest := text[i:]
	end := strings.Index(rest, "</PROPERTY>")
	if end < 0 {
		return "", false
	}
	rest = rest[:end]
	vs := strings.Index(rest, "<VALUE>")
	ve := strings.Index(rest, "</VALUE>")
	if vs < 0 || ve < vs {
		return "", false
	}
	v := rest[vs+len("<VALUE>") : ve]
	r := strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&apos;", "'", "&amp;", "&")
	return r.Replace(v), true
}

// --- MAC addresses ----------------------------------------------------------------

// macForWMI converts a MAC address to the 12 upper-case hex digits Hyper-V stores.
func macForWMI(mac string) (string, error) {
	s := strings.ToUpper(strings.NewReplacer(":", "", "-", "", ".", "").Replace(strings.TrimSpace(mac)))
	if len(s) != 12 {
		return "", fmt.Errorf("%w: MAC address %q is not 6 bytes", vp.ErrInvalidSpec, mac)
	}
	for i := 0; i < len(s); i++ {
		if !((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'A' && s[i] <= 'F')) {
			return "", fmt.Errorf("%w: MAC address %q is not hexadecimal", vp.ErrInvalidSpec, mac)
		}
	}
	return s, nil
}

// macFromWMI renders Hyper-V's 12-hex-digit MAC as colon-separated bytes; anything
// else is returned unchanged.
func macFromWMI(addr string) string {
	s := strings.TrimSpace(addr)
	if len(s) != 12 {
		return s
	}
	parts := make([]string, 0, 6)
	for i := 0; i < 12; i += 2 {
		parts = append(parts, strings.ToUpper(s[i:i+2]))
	}
	return strings.Join(parts, ":")
}

// --- setting-data descriptions -----------------------------------------------------

// Hyper-V resource sub-types and their CIM ResourceType numbers.
const (
	subTypeSCSIController = "Microsoft:Hyper-V:Synthetic SCSI Controller"
	subTypeIDEController  = "Microsoft:Hyper-V:Emulated IDE Controller"
	subTypeDiskDrive      = "Microsoft:Hyper-V:Synthetic Disk Drive"
	subTypeDVDDrive       = "Microsoft:Hyper-V:Synthetic DVD Drive"
	subTypeVHD            = "Microsoft:Hyper-V:Virtual Hard Disk"
	subTypeISO            = "Microsoft:Hyper-V:Virtual CD/DVD Disk"
	subTypeSyntheticNIC   = "Microsoft:Hyper-V:Synthetic Ethernet Port"
	subTypeEthernetConn   = "Microsoft:Hyper-V:Ethernet Connection"

	classRASD  = "Msvm_ResourceAllocationSettingData"
	classSASD  = "Msvm_StorageAllocationSettingData"
	classSEPSD = "Msvm_SyntheticEthernetPortSettingData"
	classEPASD = "Msvm_EthernetPortAllocationSettingData"
	classVSSD  = "Msvm_VirtualSystemSettingData"
	classVHDSD = "Msvm_VirtualHardDiskSettingData"
)

// wmiProp is one property to set on a WMI instance. Value is a string, int, bool or
// []string (64-bit integers are carried as decimal strings, as WMI scripting expects).
type wmiProp struct {
	Name  string
	Value any
}

// wmiInstance describes a setting-data instance to hand to a Hyper-V method. When
// SubType is set the windows backend starts from the host's default instance for
// that resource sub-type (falling back to a blank instance carrying ResourceType and
// ResourceSubType); Props are then applied on top.
type wmiInstance struct {
	Class        string
	SubType      string
	ResourceType int
	// FromDefault starts from the class's own "...Default" instance (the feature
	// setting classes, which have no resource sub-type).
	FromDefault bool
	Props        []wmiProp
}

func (w wmiInstance) prop(name string) (any, bool) {
	for _, p := range w.Props {
		if p.Name == name {
			return p.Value, true
		}
	}
	return nil, false
}

// systemSettingsSpec describes the Msvm_VirtualSystemSettingData of a new VM.
func systemSettingsSpec(name string, generation int, secureBoot bool) wmiInstance {
	w := wmiInstance{Class: classVSSD}
	w.Props = append(w.Props, wmiProp{"ElementName", name})
	if generation == 1 {
		w.Props = append(w.Props, wmiProp{"VirtualSystemSubType", "Microsoft:Hyper-V:SubType:1"})
	} else {
		w.Props = append(w.Props,
			wmiProp{"VirtualSystemSubType", "Microsoft:Hyper-V:SubType:2"},
			wmiProp{"SecureBootEnabled", secureBoot})
	}
	return w
}

func scsiControllerSpec(guid string) wmiInstance {
	return wmiInstance{Class: classRASD, SubType: subTypeSCSIController, ResourceType: 6,
		Props: []wmiProp{{"ElementName", "SCSI Controller"}, {"VirtualSystemIdentifiers", []string{"{" + guid + "}"}}}}
}

// driveSpec describes a disk (or DVD) drive slot at address lun of a controller.
func driveSpec(controllerPath string, lun int, dvd bool) wmiInstance {
	w := wmiInstance{Class: classRASD, SubType: subTypeDiskDrive, ResourceType: 17}
	if dvd {
		w.SubType, w.ResourceType = subTypeDVDDrive, 16
	}
	w.Props = []wmiProp{{"Parent", controllerPath}, {"AddressOnParent", strconv.Itoa(lun)}}
	return w
}

// mediaSpec describes the image (VHD/VHDX or ISO) inserted in a drive.
func mediaSpec(drivePath, imagePath string, iso bool) wmiInstance {
	w := wmiInstance{Class: classSASD, SubType: subTypeVHD, ResourceType: 31}
	if iso {
		w.SubType = subTypeISO
	}
	w.Props = []wmiProp{{"Parent", drivePath}, {"HostResource", []string{imagePath}}}
	return w
}

// nicSpec describes a synthetic network adapter. An empty mac asks Hyper-V for a
// dynamic address.
func nicSpec(name, mac, guid string) (wmiInstance, error) {
	w := wmiInstance{Class: classSEPSD, SubType: subTypeSyntheticNIC, ResourceType: 10}
	w.Props = []wmiProp{{"ElementName", name}, {"VirtualSystemIdentifiers", []string{"{" + guid + "}"}}}
	if strings.TrimSpace(mac) == "" {
		w.Props = append(w.Props, wmiProp{"StaticMacAddress", false})
		return w, nil
	}
	m, err := macForWMI(mac)
	if err != nil {
		return wmiInstance{}, err
	}
	w.Props = append(w.Props, wmiProp{"StaticMacAddress", true}, wmiProp{"Address", m})
	return w, nil
}

// nicConnectionSpec describes the connection of an adapter to a virtual switch.
func nicConnectionSpec(portPath, switchPath string) wmiInstance {
	return wmiInstance{Class: classEPASD, SubType: subTypeEthernetConn, ResourceType: 33,
		Props: []wmiProp{{"Parent", portPath}, {"HostResource", []string{switchPath}}, {"EnabledState", 2}}}
}

// vhdSpec describes a new virtual hard disk file (Msvm_VirtualHardDiskSettingData).
func vhdSpec(path string, sizeBytes int64, format vp.DiskFormat, fixed bool) (wmiInstance, error) {
	if sizeBytes <= 0 {
		return wmiInstance{}, fmt.Errorf("%w: disk size must be positive", vp.ErrInvalidSpec)
	}
	f := 3 // VHDX
	switch format {
	case "", vp.DiskVHDX:
		if winExt(path) != ".vhdx" {
			return wmiInstance{}, fmt.Errorf("%w: a VHDX disk needs a .vhdx file name, got %q", vp.ErrInvalidSpec, winBase(path))
		}
	case vp.DiskVHD:
		f = 2
		if winExt(path) != ".vhd" {
			return wmiInstance{}, fmt.Errorf("%w: a VHD disk needs a .vhd file name, got %q", vp.ErrInvalidSpec, winBase(path))
		}
	default:
		return wmiInstance{}, fmt.Errorf("%w: Hyper-V cannot create %q disks (vhdx or vhd only)", vp.ErrInvalidSpec, format)
	}
	t := 3 // dynamic
	if fixed {
		t = 2
	}
	return wmiInstance{Class: classVHDSD, Props: []wmiProp{
		{"Type", t}, {"Format", f}, {"Path", path},
		{"MaxInternalSize", strconv.FormatInt(sizeBytes, 10)},
		{"BlockSize", 0}, {"LogicalSectorSize", 0}, {"PhysicalSectorSize", 0},
	}}, nil
}

// firstFreeAddress returns the lowest controller address in [0,max) that is not used.
func firstFreeAddress(used []string, max int) (int, error) {
	taken := map[int]bool{}
	for _, u := range used {
		if n, err := strconv.Atoi(strings.TrimSpace(u)); err == nil {
			taken[n] = true
		}
	}
	for i := 0; i < max; i++ {
		if !taken[i] {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%w: the controller has no free slot", vp.ErrConflict)
}

// alignMemoryMB rounds a memory size up to Hyper-V's 2 MB granularity.
func alignMemoryMB(mb int64) int64 {
	if mb%2 != 0 {
		return mb + 1
	}
	return mb
}

// diskSizeBytes converts a DiskSpec capacity to bytes, rounded up to a whole MiB.
func diskSizeBytes(capacityGB float64) int64 {
	const mib = 1 << 20
	b := int64(capacityGB * bytesPerGB)
	if r := b % mib; r != 0 {
		b += mib - r
	}
	return b
}

// validateLiveCreateSpec rejects, before anything is created, the parts of a VMSpec
// the live backend cannot honour, so a VM is never reported created without them.
// unproven is true when the provider was built with WithUnprovenWrites: labels,
// hardware options and the template marker are then accepted (and applied).
func validateLiveCreateSpec(spec vp.VMSpec, unproven bool) error {
	unsupported := func(what string) error {
		return fmt.Errorf("%w: %s is not implemented for Hyper-V VMs", vp.ErrUnsupported, what)
	}
	switch {
	case spec.TPM:
		return unsupported("a virtual TPM")
	case spec.CloudInit != nil:
		return unsupported("cloud-init seeding")
	case spec.Sysprep != nil:
		return unsupported("sysprep customization")
	case spec.IsTemplate && !unproven:
		return unsupported("template marking")
	case len(spec.Labels) > 0 && !unproven:
		return unsupported("storing labels")
	case spec.SecureBoot && spec.Firmware == vp.FirmwareBIOS:
		return fmt.Errorf("%w: Secure Boot needs UEFI firmware (generation 2)", vp.ErrInvalidSpec)
	}
	// Everything else of the spec that is set and not handled here is refused by
	// name, rather than dropped.
	if err := refuseUnsupportedFields("VM", spec, "Name", "HostID", "ClusterID", "VCPUs", "MemoryMB", "GuestOS", "Firmware",
		"Disks", "NICs", "Labels", "BootISO", "TPM", "SecureBoot", "CloudInit", "CPU", "IsTemplate", "Sysprep", "Hardware"); err != nil {
		return err
	}
	if spec.Hardware != nil {
		var ok []string
		if unproven {
			ok = []string{"BootOrder", "Autostart"}
		}
		if err := refuseUnsupportedFields("hardware", *spec.Hardware, ok...); err != nil {
			return err
		}
	}
	if unproven {
		if _, _, err := createOptions(spec); err != nil {
			return err
		}
	}
	if c := spec.CPU; c != nil {
		if n := c.Sockets * c.CoresPerSocket * maxInt(c.ThreadsPerCore, 1); n != 0 && n != spec.VCPUs {
			return fmt.Errorf("%w: CPU topology (%d) does not match vcpus (%d)", vp.ErrInvalidSpec, n, spec.VCPUs)
		}
		if c.Model != "" {
			return unsupported("a CPU model")
		}
	}
	for i, d := range spec.Disks {
		if err := validateLiveDiskSpec(d); err != nil {
			return fmt.Errorf("disk %d: %w", i, err)
		}
	}
	for i, n := range spec.NICs {
		if err := validateLiveNICSpec(n, unproven); err != nil {
			return fmt.Errorf("nic %d: %w", i, err)
		}
	}
	return nil
}

// validateLiveNICSpec checks one adapter request.
func validateLiveNICSpec(n vp.NICSpec, unproven bool) error {
	ok := []string{"NetworkID", "MAC"}
	if unproven {
		ok = append(ok, "VLAN", "Bandwidth")
	}
	switch strings.ToLower(n.Model) {
	case "", "synthetic":
		ok = append(ok, "Model")
	}
	if err := refuseUnsupportedFields("network adapter", n, ok...); err != nil {
		return err
	}
	if n.MAC != "" {
		if _, err := macForWMI(n.MAC); err != nil {
			return err
		}
	}
	if unproven {
		if n.VLAN < 0 || n.VLAN > 4094 {
			return fmt.Errorf("%w: VLAN id %d is not between 0 and 4094", vp.ErrInvalidSpec, n.VLAN)
		}
		if _, err := nicBandwidthMbps(n.Bandwidth); err != nil {
			return err
		}
	}
	return nil
}

func validateLiveDiskSpec(d vp.DiskSpec) error {
	if d.QoS != nil {
		return fmt.Errorf("%w: disk QoS is not implemented for Hyper-V", vp.ErrUnsupported)
	}
	if err := refuseUnsupportedFields("disk", d, "CapacityGB", "Format", "StorageID", "SourcePath", "QoS", "Provisioning", "Discard"); err != nil {
		return err
	}
	switch strings.ToLower(d.Provisioning) {
	case "", "thin", "thick":
	default:
		return fmt.Errorf("%w: disk provisioning %q (thin or thick)", vp.ErrInvalidSpec, d.Provisioning)
	}
	switch d.Format {
	case "", vp.DiskVHDX, vp.DiskVHD:
	default:
		return fmt.Errorf("%w: Hyper-V disks are vhdx or vhd, not %q", vp.ErrInvalidSpec, d.Format)
	}
	if d.SourcePath != "" {
		p, ok := winClean(d.SourcePath)
		if !ok || !winIsAbs(p) || !diskExtensions[winExt(p)] {
			return fmt.Errorf("%w: source disk %q must be an absolute .vhdx/.vhd path", vp.ErrInvalidSpec, d.SourcePath)
		}
		return nil
	}
	if d.CapacityGB <= 0 {
		return fmt.Errorf("%w: disk capacity must be positive", vp.ErrInvalidSpec)
	}
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// --- checkpoints --------------------------------------------------------------------

// Msvm_VirtualSystemSettingData.UserSnapshotType values.
const (
	userSnapDisabled       = 2
	userSnapProduction     = 3 // production, falling back to standard
	userSnapProductionOnly = 4
	userSnapStandard       = 5
)

// checkpointTypeFor decides which UserSnapshotType a checkpoint request needs. Hyper-V
// takes the checkpoint kind from the VM's configuration, so a request that asks for a
// specific kind may need the VM switched to it for the duration of the call (change).
//   - Quiesce -> production only (VSS / fsfreeze in the guest, no memory); it fails
//     rather than silently fall back to a standard checkpoint.
//   - Memory  -> standard (includes the running VM's memory).
//   - neither -> whatever the VM is configured for.
func checkpointTypeFor(opts vp.SnapshotOptions, current int) (want int, change bool, err error) {
	if current == userSnapDisabled {
		return 0, false, fmt.Errorf("%w: checkpoints are disabled for this VM", vp.ErrConflict)
	}
	switch {
	case opts.Quiesce && opts.Memory:
		return 0, false, fmt.Errorf("%w: a quiesced (production) checkpoint cannot include memory", vp.ErrInvalidSpec)
	case opts.Quiesce:
		want = userSnapProductionOnly
	case opts.Memory:
		want = userSnapStandard
	default:
		return current, false, nil
	}
	return want, want != current, nil
}

// --- virtual switches ---------------------------------------------------------------

// classifySwitch derives a switch's kind from the HostResource paths of its own
// ports: a port bound to a physical adapter makes it external, a port bound to the
// host computer system makes it internal, otherwise it is private.
func classifySwitch(portHostResources []string) string {
	internal := false
	for _, hr := range portHostResources {
		switch wmiPathClass(hr) {
		case "Msvm_ExternalEthernetPort", "Msvm_WiFiPort":
			return "external"
		case "Msvm_ComputerSystem":
			internal = true
		}
	}
	if internal {
		return "internal"
	}
	return "private"
}

// switchKindFor maps a contract network type onto a Hyper-V switch kind.
func switchKindFor(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "bridge", "external":
		return "external"
	case "isolated", "private":
		return "private"
	case "", "nat", "internal":
		return "internal"
	}
	return ""
}

// wqlEscape escapes a string for inclusion inside a single-quoted WQL string literal.
// WQL treats backslash as an escape character and single quote as the delimiter, so
// both are escaped to prevent WQL injection through caller-supplied identifiers.
func wqlEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}

// parseCIMDate parses a WMI CIM_DATETIME ("yyyymmddHHMMSS.mmmmmm+UUU") to unix seconds.
func parseCIMDate(s string) int64 {
	if len(s) < 14 {
		return 0
	}
	t, err := time.Parse("20060102150405", s[:14])
	if err != nil {
		return 0
	}
	if len(s) >= 25 {
		if off, err := strconv.Atoi(s[21:25]); err == nil {
			t = t.Add(-time.Duration(off) * time.Minute)
		}
	}
	return t.Unix()
}
