package hyperv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// --- ReturnValue / job interpretation ---

func TestMethodOutcome(t *testing.T) {
	if wait, err := methodOutcome("DefineSystem", 0, ""); wait || err != nil {
		t.Fatalf("rv 0: wait=%v err=%v, want done without error", wait, err)
	}
	if wait, err := methodOutcome("DefineSystem", 4096, `\\H\root\virtualization\v2:Msvm_ConcreteJob.InstanceID="x"`); !wait || err != nil {
		t.Fatalf("rv 4096 with job: wait=%v err=%v, want wait", wait, err)
	}
	// A started job without a reference cannot be verified: must NOT be a success.
	if wait, err := methodOutcome("DefineSystem", 4096, "  "); wait || err == nil {
		t.Fatalf("rv 4096 without job: wait=%v err=%v, want an error", wait, err)
	}
	cases := []struct {
		rv   int
		want error
	}{
		{32775, vp.ErrConflict},    // invalid state
		{32774, vp.ErrConflict},    // in use
		{32773, vp.ErrInvalidSpec}, // invalid parameter
		{32770, vp.ErrUnsupported}, // not supported
		{32768, nil},               // failed
		{32769, nil},               // access denied
		{1, vp.ErrUnsupported},
		{7, nil}, // unknown code
	}
	for _, c := range cases {
		wait, err := methodOutcome("RequestStateChange", c.rv, "")
		if wait || err == nil {
			t.Fatalf("rv %d: wait=%v err=%v, want an error", c.rv, wait, err)
		}
		if c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("rv %d: err=%v, want it to wrap %v", c.rv, err, c.want)
		}
		if !strings.Contains(err.Error(), "RequestStateChange") {
			t.Errorf("rv %d: error %q does not name the method", c.rv, err)
		}
	}
}

func TestJobOutcome(t *testing.T) {
	running := []int{jobStateNew, jobStateStarting, jobStateRunning, jobStateSuspended, jobStateShuttingDown, jobStateService}
	for _, s := range running {
		if done, err := (jobStatus{State: s}).outcome(); done || err != nil {
			t.Errorf("state %d: done=%v err=%v, want still running", s, done, err)
		}
	}
	for _, s := range []int{jobStateCompleted, jobStateCompletedWithWarnings} {
		if done, err := (jobStatus{State: s}).outcome(); !done || err != nil {
			t.Errorf("state %d: done=%v err=%v, want success", s, done, err)
		}
	}
	for _, s := range []int{jobStateTerminated, jobStateKilled, jobStateException, 0, 99} {
		done, err := jobStatus{State: s, ErrorCode: 32768, ErrorDescription: "disk is full"}.outcome()
		if !done || err == nil {
			t.Fatalf("state %d: done=%v err=%v, want a failure", s, done, err)
		}
		if !strings.Contains(err.Error(), "disk is full") {
			t.Errorf("state %d: error %q lost the job's ErrorDescription", s, err)
		}
	}
	// "Completed" with a non-zero ErrorCode is still a failure.
	if done, err := (jobStatus{State: jobStateCompleted, ErrorCode: 32773}).outcome(); !done || !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("completed with error code: done=%v err=%v, want ErrInvalidSpec", done, err)
	}
	// The job's error code maps onto the contract sentinels.
	if _, err := (jobStatus{State: jobStateException, ErrorCode: 32775}).outcome(); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("job error 32775: err=%v, want ErrConflict", err)
	}
	// Without a description the summary, then the code text, is used.
	if _, err := (jobStatus{State: jobStateException, ErrorCode: 32769, ErrorSummary: "summary text"}).outcome(); !strings.Contains(err.Error(), "summary text") {
		t.Errorf("error %q should carry the summary", err)
	}
	if _, err := (jobStatus{State: jobStateException, ErrorCode: 32769}).outcome(); !strings.Contains(err.Error(), "access denied") {
		t.Errorf("error %q should carry the code text", err)
	}
}

func TestWaitForJob(t *testing.T) {
	ctx := context.Background()
	seq := func(states ...jobStatus) func() (jobStatus, error) {
		i := 0
		return func() (jobStatus, error) {
			s := states[i]
			if i < len(states)-1 {
				i++
			}
			return s, nil
		}
	}

	t.Run("completes", func(t *testing.T) {
		poll := seq(jobStatus{State: jobStateStarting}, jobStatus{State: jobStateRunning, Percent: 50}, jobStatus{State: jobStateCompleted})
		if err := waitForJob(ctx, "op", poll, time.Millisecond, time.Second); err != nil {
			t.Fatalf("want success, got %v", err)
		}
	})
	t.Run("job fails", func(t *testing.T) {
		poll := seq(jobStatus{State: jobStateRunning}, jobStatus{State: jobStateException, ErrorCode: 32768, ErrorDescription: "boom"})
		err := waitForJob(ctx, "create VM x", poll, time.Millisecond, time.Second)
		if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "create VM x") {
			t.Fatalf("want a failure naming the operation and the cause, got %v", err)
		}
	})
	t.Run("times out", func(t *testing.T) {
		calls := 0
		poll := func() (jobStatus, error) { calls++; return jobStatus{State: jobStateRunning, Percent: 10}, nil }
		start := time.Now()
		err := waitForJob(ctx, "op", poll, time.Millisecond, 30*time.Millisecond)
		if !errors.Is(err, errJobTimeout) {
			t.Fatalf("want errJobTimeout, got %v", err)
		}
		if time.Since(start) > 2*time.Second || calls < 2 {
			t.Fatalf("wait was not bounded / did not poll: %s, %d polls", time.Since(start), calls)
		}
	})
	t.Run("honours ctx", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		calls := 0
		poll := func() (jobStatus, error) {
			calls++
			if calls == 2 {
				cancel()
			}
			return jobStatus{State: jobStateRunning}, nil
		}
		err := waitForJob(cctx, "op", poll, time.Millisecond, time.Minute)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	})
	t.Run("ctx already done", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		called := false
		err := waitForJob(cctx, "op", func() (jobStatus, error) { called = true; return jobStatus{State: jobStateCompleted}, nil }, time.Millisecond, time.Minute)
		if !errors.Is(err, context.Canceled) || called {
			t.Fatalf("want context.Canceled before polling, got err=%v called=%v", err, called)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		boom := errors.New("rpc server unavailable")
		err := waitForJob(ctx, "op", func() (jobStatus, error) { return jobStatus{}, boom }, time.Millisecond, time.Second)
		if !errors.Is(err, boom) {
			t.Fatalf("want the poll error, got %v", err)
		}
	})
}

func TestWaitUntil(t *testing.T) {
	n := 0
	if err := waitUntil(context.Background(), "x", func() (bool, error) { n++; return n >= 3, nil }, time.Millisecond, time.Second); err != nil {
		t.Fatalf("want success, got %v", err)
	}
	if err := waitUntil(context.Background(), "VM off", func() (bool, error) { return false, nil }, time.Millisecond, 20*time.Millisecond); err == nil || !strings.Contains(err.Error(), "VM off") {
		t.Fatalf("want a timeout naming the condition, got %v", err)
	}
	boom := errors.New("boom")
	if err := waitUntil(context.Background(), "x", func() (bool, error) { return false, boom }, time.Millisecond, time.Second); !errors.Is(err, boom) {
		t.Fatalf("want the condition error, got %v", err)
	}
}

// --- state / power ---

func TestEnabledStateFromV2(t *testing.T) {
	cases := map[int]vp.VMState{
		2:     vp.StateRunning,
		3:     vp.StateStopped,
		4:     vp.StateStopped,   // shutting down
		6:     vp.StateSuspended, // saved (v2 reports 6, not the model's 32769)
		9:     vp.StatePaused,
		10:    vp.StateRunning, // starting
		32776: vp.StatePaused,  // pausing
		32777: vp.StateRunning, // resuming
		32779: vp.StateSuspended,
		32769: vp.StateSuspended, // older numbering: Saved
		32768: vp.StatePaused,    // older numbering: Paused
		32770: vp.StateRunning,   // older numbering: Starting
		32774: vp.StateStopped,   // older numbering: Stopping
		32773: vp.StateUnknown,   // saving: no faithful equivalent
		0:     vp.StateUnknown,
		12345: vp.StateUnknown,
	}
	for code, want := range cases {
		if got := normalizeState(enabledStateFromV2(code)); got != want {
			t.Errorf("EnabledState %d -> %q, want %q", code, got, want)
		}
	}
}

func TestPlanPowerOp(t *testing.T) {
	type tc struct {
		op      vp.PowerOp
		cur     enabledState
		want    powerPlan
		wantErr error
	}
	cases := []tc{
		{vp.PowerStart, enabledStopped, powerPlan{RequestedState: 2, Want: enabledRunning}, nil},
		{vp.PowerStart, enabledSaved, powerPlan{RequestedState: 2, Want: enabledRunning}, nil},
		{vp.PowerStart, enabledRunning, powerPlan{Noop: true, Want: enabledRunning}, nil},
		{vp.PowerResume, enabledPaused, powerPlan{RequestedState: 2, Want: enabledRunning}, nil},
		{vp.PowerResume, enabledStopped, powerPlan{}, vp.ErrConflict},
		// stop: guest shutdown first, power-off (3) only as the fallback
		{vp.PowerStop, enabledRunning, powerPlan{GuestShutdown: true, RequestedState: 3, Want: enabledStopped}, nil},
		{vp.PowerStop, enabledPaused, powerPlan{RequestedState: 3, Want: enabledStopped}, nil},
		{vp.PowerStop, enabledStopped, powerPlan{Noop: true, Want: enabledStopped}, nil},
		{vp.PowerStop, enabledSaved, powerPlan{}, vp.ErrConflict},
		// reset is a real reset (11), never a start
		{vp.PowerReset, enabledRunning, powerPlan{RequestedState: 11, Want: enabledRunning}, nil},
		{vp.PowerReset, enabledStopped, powerPlan{}, vp.ErrConflict},
		{vp.PowerSuspend, enabledRunning, powerPlan{RequestedState: 6, Want: enabledSaved}, nil},
		{vp.PowerSuspend, enabledSaved, powerPlan{Noop: true, Want: enabledSaved}, nil},
		{vp.PowerSuspend, enabledStopped, powerPlan{}, vp.ErrConflict},
		// transitional / unknown states are refused
		{vp.PowerStart, enabledStopping, powerPlan{}, vp.ErrConflict},
		{vp.PowerStop, enabledState(0), powerPlan{}, vp.ErrConflict},
		{vp.PowerOp("bogus"), enabledRunning, powerPlan{}, vp.ErrInvalidSpec},
	}
	for _, c := range cases {
		got, err := planPowerOp(c.op, c.cur)
		if c.wantErr != nil {
			if !errors.Is(err, c.wantErr) {
				t.Errorf("%s from %s: err=%v, want %v", c.op, c.cur.raw(), err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s from %s: got %+v err=%v, want %+v", c.op, c.cur.raw(), got, err, c.want)
		}
	}
}

// --- locality ---

func TestLocalConnectionAndRemoteRefusal(t *testing.T) {
	for _, n := range []string{"", ".", " . ", "localhost", "LOCALHOST", "127.0.0.1", "::1"} {
		if !isLocalConnection(n, "HV01") {
			t.Errorf("%q should be local", n)
		}
	}
	if !isLocalConnection("hv01", "HV01") {
		t.Error("this machine's own name should be local")
	}
	for _, n := range []string{"hv02", "10.0.0.5", "hv01.corp.example"} {
		if isLocalConnection(n, "HV01") {
			t.Errorf("%q should be remote", n)
		}
	}
	if err := localFileOpError(false, "uploading an ISO", ""); err != nil {
		t.Fatalf("local connection must be allowed, got %v", err)
	}
	err := localFileOpError(true, "uploading an ISO", "hv02")
	if !errors.Is(err, vp.ErrUnsupported) {
		t.Fatalf("remote connection must be refused with ErrUnsupported, got %v", err)
	}
	if !strings.Contains(err.Error(), "hv02") || !strings.Contains(err.Error(), "uploading an ISO") {
		t.Errorf("error %q should name the operation and the remote host", err)
	}
}

// --- path validation ---

func TestValidateBareFileNameAndISOName(t *testing.T) {
	good := []string{"debian-12.iso", "win2022", "Ubuntu 24.04 LTS.iso", "a.b.c.iso"}
	for _, n := range good {
		if err := validateBareFileName(n); err != nil {
			t.Errorf("%q should be accepted: %v", n, err)
		}
	}
	bad := []string{
		"", " ", " lead.iso", "trail.iso ",
		`..\evil.iso`, `../evil.iso`, `..`, `a\b.iso`, `a/b.iso`, `sub\..\..\x.iso`,
		`C:\Windows\System32\evil.iso`, `C:evil.iso`, `\\server\share\x.iso`,
		`x.iso:stream`, `file.iso::$DATA`, `a..b.iso`,
		`a*b.iso`, `a?b.iso`, `a"b.iso`, `a<b.iso`, `a>b.iso`, `a|b.iso`,
		"a\x00b.iso", "a\nb.iso", "a\tb.iso",
		`.hidden`, `name.`, `CON`, `nul.iso`, `COM1.iso`, `lpt9`,
		strings.Repeat("a", 300) + ".iso",
	}
	for _, n := range bad {
		if err := validateBareFileName(n); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%q must be rejected with ErrInvalidSpec, got %v", n, err)
		}
		if _, err := isoFileName(n); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("isoFileName(%q) must be rejected, got %v", n, err)
		}
	}
	if n, err := isoFileName("debian"); err != nil || n != "debian.iso" {
		t.Errorf(`isoFileName("debian") = %q, %v; want debian.iso`, n, err)
	}
	if n, err := isoFileName("Debian.ISO"); err != nil || n != "Debian.ISO" {
		t.Errorf(`isoFileName("Debian.ISO") = %q, %v; want unchanged`, n, err)
	}
	if n, err := isoFileName("tool.exe"); err != nil || n != "tool.exe.iso" {
		t.Errorf(`isoFileName("tool.exe") = %q, %v; want tool.exe.iso (never a bare .exe)`, n, err)
	}
	if n, err := volumeFileName("data"); err != nil || n != "data.vhdx" {
		t.Errorf(`volumeFileName("data") = %q, %v`, n, err)
	}
	if n, err := volumeFileName("old.vhd"); err != nil || n != "old.vhd" {
		t.Errorf(`volumeFileName("old.vhd") = %q, %v`, n, err)
	}
	if _, err := volumeFileName(`..\x.vhdx`); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("volumeFileName traversal must be rejected, got %v", err)
	}
}

func TestWinClean(t *testing.T) {
	ok := map[string]string{
		`C:\Hyper-V\Disks`:     `C:\Hyper-V\Disks`,
		`c:/hyper-v//disks/`:   `C:\hyper-v\disks`,
		`D:\`:                  `D:\`,
		`\\fs01\vmstore\a`:     `\\fs01\vmstore\a`,
		`//fs01/vmstore/a/`:    `\\fs01\vmstore\a`,
		`  C:\a\b  `:           `C:\a\b`,
		`C:\Program Files\x y`: `C:\Program Files\x y`,
	}
	for in, want := range ok {
		got, valid := winClean(in)
		if !valid || got != want {
			t.Errorf("winClean(%q) = %q, %v; want %q", in, got, valid, want)
		}
	}
	bad := []string{
		"", `C:\a\..\b`, `C:\a\.\b`, `C:\..`, `..\a`, `C:a`, `\a\b`,
		`\\?\C:\a`, `\\.\PhysicalDrive0`, `\\server`, `C:\a\b.vhdx:stream`, `C:\a\b*`,
		"C:\\a\x00b", `C:\a\b?`,
	}
	for _, in := range bad {
		if got, valid := winClean(in); valid {
			t.Errorf("winClean(%q) = %q, want rejected", in, got)
		}
	}
}

func testRoots() []storageRoot {
	return cleanStorageRoots([]storageRoot{
		{Name: "vhd", Path: `C:\ProgramData\Microsoft\Windows\Virtual Hard Disks\`},
		{Name: "data", Path: `D:\Hyper-V`},
		{Name: "dup", Path: `d:\hyper-v\`}, // duplicate of the previous one
		{Name: "bad", Path: `relative\dir`},
		{Name: "root", Path: `E:\`}, // a bare drive root is never a storage root
		{Name: "empty", Path: ""},
	})
}

func TestCleanStorageRoots(t *testing.T) {
	roots := testRoots()
	if len(roots) != 2 {
		t.Fatalf("want 2 usable roots, got %+v", roots)
	}
	if roots[0].ID != "local-1" || roots[0].Path != `C:\ProgramData\Microsoft\Windows\Virtual Hard Disks` {
		t.Errorf("root 0 = %+v", roots[0])
	}
	if roots[1].ID != "local-2" || roots[1].Path != `D:\Hyper-V` {
		t.Errorf("root 1 = %+v", roots[1])
	}
}

func TestResolveStorageDir(t *testing.T) {
	roots := testRoots()
	ok := map[string]string{
		"local-1":          `C:\ProgramData\Microsoft\Windows\Virtual Hard Disks`,
		"LOCAL-2":          `D:\Hyper-V`,
		`D:\Hyper-V`:       `D:\Hyper-V`,
		`d:/hyper-v/isos/`: `D:\hyper-v\isos`,
		`D:\Hyper-V\a\b`:   `D:\Hyper-V\a\b`,
		`C:\ProgramData\Microsoft\Windows\Virtual Hard Disks\sub`: `C:\ProgramData\Microsoft\Windows\Virtual Hard Disks\sub`,
	}
	for in, want := range ok {
		got, err := resolveStorageDir(in, roots)
		if err != nil || got != want {
			t.Errorf("resolveStorageDir(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "  ", "local-9", "nope",
		`C:\Windows\System32`, `C:\`, `D:\`, `D:\Hyper-V-other`, `D:\Hyper`,
		`D:\Hyper-V\..\Windows`, `D:\Hyper-V\..`, `\\evil\share\x`, `D:Hyper-V`,
		`C:\ProgramData\Microsoft\Windows`,
	}
	for _, in := range bad {
		if got, err := resolveStorageDir(in, roots); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("resolveStorageDir(%q) = %q, %v; want ErrInvalidSpec", in, got, err)
		}
	}
	// With no known root nothing is accepted.
	if _, err := resolveStorageDir(`D:\Hyper-V`, nil); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("no roots: want ErrInvalidSpec, got %v", err)
	}
}

func TestResolveNewFileStaysInsideStorage(t *testing.T) {
	dir := `D:\Hyper-V\isos`
	got, err := resolveNewFile(dir, "debian.iso")
	if err != nil || got != `D:\Hyper-V\isos\debian.iso` {
		t.Fatalf("resolveNewFile = %q, %v", got, err)
	}
	for _, n := range []string{`..\..\Windows\evil.iso`, `..`, `sub\x.iso`, `C:\x.iso`, `x.iso:ads`, ""} {
		if got, err := resolveNewFile(dir, n); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("resolveNewFile(%q) = %q, %v; want ErrInvalidSpec", n, got, err)
		}
	}
}

func TestResolveVolumePath(t *testing.T) {
	dir := `D:\Hyper-V`
	ok := map[string]string{
		"disk1.vhdx":                `D:\Hyper-V\disk1.vhdx`,
		"old.VHD":                   `D:\Hyper-V\old.VHD`,
		"snap.avhdx":                `D:\Hyper-V\snap.avhdx`,
		"debian.iso":                `D:\Hyper-V\debian.iso`,
		`D:\Hyper-V\disk1.vhdx`:     `D:\Hyper-V\disk1.vhdx`,
		`d:/hyper-v/sub/disk2.vhdx`: `D:\hyper-v\sub\disk2.vhdx`,
	}
	for in, want := range ok {
		got, err := resolveVolumePath(dir, in)
		if err != nil || got != want {
			t.Errorf("resolveVolumePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "  ",
		`C:\Windows\System32\config\SAM`,     // arbitrary absolute path
		`C:\Windows\System32\drivers\x.vhdx`, // right extension, outside the storage
		`D:\Hyper-V-other\disk.vhdx`,         // sibling directory sharing the prefix
		`D:\Hyper-V\..\Windows\disk.vhdx`,    // traversal
		`..\disk.vhdx`, `sub\disk.vhdx`,      // relative with separators
		`D:\Hyper-V`,                         // the storage directory itself
		`D:\Hyper-V\notes.txt`, `config.xml`, // unexpected extensions
		`D:\Hyper-V\vm.vmcx`, `disk.vhdx.bak`, //
		`disk.vhdx:stream`, `D:\Hyper-V\a.vhdx:s`, // alternate data streams
		`\\evil\share\disk.vhdx`,
	}
	for _, in := range bad {
		if got, err := resolveVolumePath(dir, in); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("resolveVolumePath(%q) = %q, %v; want ErrInvalidSpec", in, got, err)
		}
	}
}

func TestWinPathWithin(t *testing.T) {
	if !winPathWithin(`D:\Hyper-V`, `d:\hyper-v\A\b.vhdx`) || !winPathWithin(`D:\Hyper-V`, `D:\Hyper-V`) {
		t.Error("containment should be case-insensitive and include the root itself")
	}
	if winPathWithin(`D:\Hyper-V`, `D:\Hyper-V2\x`) || winPathWithin(`D:\Hyper-V`, `D:\`) || winPathWithin("", `D:\x`) {
		t.Error("prefix-sharing siblings, parents and an empty root must not match")
	}
}

func TestFileStemAndDiskName(t *testing.T) {
	cases := map[string]string{
		"web01":            "web01",
		`a\b/c:d*e?f"g<h>`: "a_b_c_d_e_f_g_h_",
		"..":               "_",
		"   ":              "vm",
		"CON":              "vm",
		"name.":            "name",
		"up..dir":          "up_dir",
	}
	for in, want := range cases {
		if got := fileStem(in); got != want {
			t.Errorf("fileStem(%q) = %q, want %q", in, got, want)
		}
	}
	for in := range cases {
		name := vmDiskFileName(in, 3, "")
		if err := validateBareFileName(name); err != nil {
			t.Errorf("vmDiskFileName(%q) = %q is not a valid file name: %v", in, name, err)
		}
	}
	if got := vmDiskFileName("web01", 0, vp.DiskVHDX); got != "web01_disk0.vhdx" {
		t.Errorf("got %q", got)
	}
	if got := vmDiskFileName("web01", 2, vp.DiskVHD); got != "web01_disk2.vhd" {
		t.Errorf("got %q", got)
	}
}

// --- WMI paths / parsing ---

func TestWMIPathParsing(t *testing.T) {
	vm := `\\HV01\root\virtualization\v2:Msvm_ComputerSystem.CreationClassName="Msvm_ComputerSystem",Name="5FD3F32E-1111-4000-8000-000000000001"`
	if got := wmiPathKey(vm, "Name"); got != "5FD3F32E-1111-4000-8000-000000000001" {
		t.Errorf("Name = %q", got)
	}
	if got := wmiPathKey(vm, "CreationClassName"); got != "Msvm_ComputerSystem" {
		t.Errorf("CreationClassName = %q", got)
	}
	if got := wmiPathKey(vm, "Missing"); got != "" {
		t.Errorf("missing key = %q", got)
	}
	if got := wmiPathClass(vm); got != "Msvm_ComputerSystem" {
		t.Errorf("class = %q", got)
	}
	rasd := `\\HV01\root\virtualization\v2:Msvm_ResourceAllocationSettingData.InstanceID="Microsoft:5FD3F32E-1111-4000-8000-000000000001\\B637F346-6A0E-4DEC-AF52-BD70CB80A21D\\0\\0\\D"`
	id := wmiPathKey(rasd, "InstanceID")
	if id != `Microsoft:5FD3F32E-1111-4000-8000-000000000001\B637F346-6A0E-4DEC-AF52-BD70CB80A21D\0\0\D` {
		t.Errorf("InstanceID = %q (escaped backslashes must be unescaped)", id)
	}
	if got := instanceGUID(id); got != "5FD3F32E-1111-4000-8000-000000000001" {
		t.Errorf("instanceGUID = %q", got)
	}
	if got := instanceGUID("Microsoft:ABCDEF00-0000-0000-0000-000000000000"); got != "ABCDEF00-0000-0000-0000-000000000000" {
		t.Errorf("instanceGUID = %q", got)
	}
	// "Name" must match the key, not the tail of "CreationClassName".
	if got := wmiPathKey(`Msvm_X.ClassName="wrong",Name="right"`, "Name"); got != "right" {
		t.Errorf("key boundary: got %q", got)
	}
	if got := wmiPathKey(`Msvm_X.Name="a \"quoted\" name"`, "Name"); got != `a "quoted" name` {
		t.Errorf("escaped quotes: got %q", got)
	}
	if got := wmiPathClass(`Msvm_ExternalEthernetPort.CreationClassName="x"`); got != "Msvm_ExternalEthernetPort" {
		t.Errorf("relative path class = %q", got)
	}
}

func TestIsGUIDAndNewGUID(t *testing.T) {
	if !isGUID("5FD3F32E-0000-4000-8000-000000000001") || !isGUID("5fd3f32e-0000-4000-8000-00000000000a") {
		t.Error("valid GUIDs rejected")
	}
	for _, s := range []string{"", "HV01", "DESKTOP-ABC1234", "5FD3F32E-0000-4000-8000-00000000000", "5FD3F32E_0000-4000-8000-000000000001", "{5FD3F32E-0000-4000-8000-000000000001}", "ZFD3F32E-0000-4000-8000-000000000001"} {
		if isGUID(s) {
			t.Errorf("%q is not a GUID", s)
		}
	}
	a, err := newGUID()
	if err != nil || !isGUID(a) {
		t.Fatalf("newGUID = %q, %v", a, err)
	}
	b, _ := newGUID()
	if a == b {
		t.Error("two GUIDs are identical")
	}
}

func TestCIMXMLProperty(t *testing.T) {
	text := `<INSTANCE CLASSNAME="Msvm_VirtualHardDiskSettingData"><PROPERTY NAME="BlockSize" TYPE="uint32"><VALUE>33554432</VALUE></PROPERTY>` +
		`<PROPERTY NAME="MaxInternalSize" TYPE="uint64"><VALUE>136365211648</VALUE></PROPERTY>` +
		`<PROPERTY NAME="ParentPath" TYPE="string"></PROPERTY>` +
		`<PROPERTY NAME="Path" TYPE="string"><VALUE>C:\VMs\a &amp; b.vhdx</VALUE></PROPERTY></INSTANCE>`
	if v, ok := cimXMLProperty(text, "MaxInternalSize"); !ok || v != "136365211648" {
		t.Errorf("MaxInternalSize = %q, %v", v, ok)
	}
	if v, ok := cimXMLProperty(text, "Path"); !ok || v != `C:\VMs\a & b.vhdx` {
		t.Errorf("Path = %q, %v", v, ok)
	}
	// A null property has no VALUE; it must not pick up the next property's value.
	if v, ok := cimXMLProperty(text, "ParentPath"); ok {
		t.Errorf("ParentPath should be absent, got %q", v)
	}
	if _, ok := cimXMLProperty(text, "Nope"); ok {
		t.Error("unknown property reported present")
	}
}

func TestMAC(t *testing.T) {
	for _, in := range []string{"00:15:5d:aa:bb:cc", "00-15-5D-AA-BB-CC", "00155daabbcc", " 0015.5daa.bbcc "} {
		got, err := macForWMI(in)
		if err != nil || got != "00155DAABBCC" {
			t.Errorf("macForWMI(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "00:15:5d", "zz:15:5d:aa:bb:cc", "00:15:5d:aa:bb:cc:dd"} {
		if _, err := macForWMI(in); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("macForWMI(%q) must be rejected, got %v", in, err)
		}
	}
	if got := macFromWMI("00155daabbcc"); got != "00:15:5D:AA:BB:CC" {
		t.Errorf("macFromWMI = %q", got)
	}
	if got := macFromWMI(""); got != "" {
		t.Errorf("empty MAC = %q", got)
	}
}

func TestParseCIMDate(t *testing.T) {
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Unix()
	if got := parseCIMDate("20260102030405.000000+000"); got != want {
		t.Errorf("UTC: got %d want %d", got, want)
	}
	// +060 means the timestamp is local time one hour ahead of UTC.
	if got := parseCIMDate("20260102040405.123456+060"); got != want {
		t.Errorf("+060: got %d want %d", got, want)
	}
	if got := parseCIMDate("garbage"); got != 0 {
		t.Errorf("garbage: got %d", got)
	}
}

// --- setting-data descriptions ---

func propOf(t *testing.T, w wmiInstance, name string) any {
	t.Helper()
	v, ok := w.prop(name)
	if !ok {
		t.Fatalf("%s/%s: property %s missing (%+v)", w.Class, w.SubType, name, w.Props)
	}
	return v
}

func TestSystemSettingsSpec(t *testing.T) {
	g2 := systemSettingsSpec("web01", 2, true)
	if g2.Class != "Msvm_VirtualSystemSettingData" || propOf(t, g2, "ElementName") != "web01" {
		t.Errorf("gen2 = %+v", g2)
	}
	if propOf(t, g2, "VirtualSystemSubType") != "Microsoft:Hyper-V:SubType:2" || propOf(t, g2, "SecureBootEnabled") != true {
		t.Errorf("gen2 = %+v", g2)
	}
	if propOf(t, systemSettingsSpec("x", 2, false), "SecureBootEnabled") != false {
		t.Error("Secure Boot must be explicitly off when not requested")
	}
	g1 := systemSettingsSpec("old", 1, false)
	if propOf(t, g1, "VirtualSystemSubType") != "Microsoft:Hyper-V:SubType:1" {
		t.Errorf("gen1 = %+v", g1)
	}
	if _, ok := g1.prop("SecureBootEnabled"); ok {
		t.Error("generation 1 has no Secure Boot setting")
	}
}

func TestDiskAndNICSpecs(t *testing.T) {
	ctrl := `\\H\root\virtualization\v2:Msvm_ResourceAllocationSettingData.InstanceID="Microsoft:VM\\CTRL\\0"`
	scsi := scsiControllerSpec("AAAAAAAA-0000-4000-8000-000000000001")
	if scsi.Class != classRASD || scsi.SubType != "Microsoft:Hyper-V:Synthetic SCSI Controller" || scsi.ResourceType != 6 {
		t.Errorf("scsi = %+v", scsi)
	}
	if ids := propOf(t, scsi, "VirtualSystemIdentifiers").([]string); len(ids) != 1 || ids[0] != "{AAAAAAAA-0000-4000-8000-000000000001}" {
		t.Errorf("scsi identifiers = %v", ids)
	}

	drive := driveSpec(ctrl, 3, false)
	if drive.Class != classRASD || drive.SubType != "Microsoft:Hyper-V:Synthetic Disk Drive" || drive.ResourceType != 17 {
		t.Errorf("drive = %+v", drive)
	}
	if propOf(t, drive, "Parent") != ctrl || propOf(t, drive, "AddressOnParent") != "3" {
		t.Errorf("drive = %+v", drive)
	}
	dvd := driveSpec(ctrl, 1, true)
	if dvd.SubType != "Microsoft:Hyper-V:Synthetic DVD Drive" || dvd.ResourceType != 16 {
		t.Errorf("dvd = %+v", dvd)
	}

	media := mediaSpec("DRIVE", `D:\Hyper-V\web01_disk0.vhdx`, false)
	if media.Class != classSASD || media.SubType != "Microsoft:Hyper-V:Virtual Hard Disk" || media.ResourceType != 31 {
		t.Errorf("media = %+v", media)
	}
	if hr := propOf(t, media, "HostResource").([]string); len(hr) != 1 || hr[0] != `D:\Hyper-V\web01_disk0.vhdx` {
		t.Errorf("media HostResource = %v", hr)
	}
	if propOf(t, media, "Parent") != "DRIVE" {
		t.Errorf("media = %+v", media)
	}
	if iso := mediaSpec("DRIVE", `D:\iso\x.iso`, true); iso.SubType != "Microsoft:Hyper-V:Virtual CD/DVD Disk" {
		t.Errorf("iso = %+v", iso)
	}

	nic, err := nicSpec("Network Adapter", "00:15:5d:aa:bb:cc", "BBBBBBBB-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	if nic.Class != classSEPSD || nic.SubType != "Microsoft:Hyper-V:Synthetic Ethernet Port" || nic.ResourceType != 10 {
		t.Errorf("nic = %+v", nic)
	}
	if propOf(t, nic, "StaticMacAddress") != true || propOf(t, nic, "Address") != "00155DAABBCC" {
		t.Errorf("nic = %+v", nic)
	}
	dyn, err := nicSpec("Network Adapter", "", "BBBBBBBB-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	if propOf(t, dyn, "StaticMacAddress") != false {
		t.Errorf("dynamic nic = %+v", dyn)
	}
	if _, ok := dyn.prop("Address"); ok {
		t.Error("a dynamic-MAC adapter must not carry an Address")
	}
	if _, err := nicSpec("x", "not-a-mac", "g"); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("bad MAC must be rejected, got %v", err)
	}

	sw := `\\H\root\virtualization\v2:Msvm_VirtualEthernetSwitch.CreationClassName="Msvm_VirtualEthernetSwitch",Name="SWGUID"`
	conn := nicConnectionSpec("PORT", sw)
	if conn.Class != classEPASD || conn.SubType != "Microsoft:Hyper-V:Ethernet Connection" || conn.ResourceType != 33 {
		t.Errorf("conn = %+v", conn)
	}
	if propOf(t, conn, "Parent") != "PORT" || propOf(t, conn, "EnabledState") != 2 {
		t.Errorf("conn = %+v", conn)
	}
	if hr := propOf(t, conn, "HostResource").([]string); len(hr) != 1 || hr[0] != sw {
		t.Errorf("conn HostResource = %v", hr)
	}
}

func TestVHDSpec(t *testing.T) {
	v, err := vhdSpec(`D:\Hyper-V\a.vhdx`, 20<<30, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if v.Class != classVHDSD || propOf(t, v, "Format") != 3 || propOf(t, v, "Type") != 3 {
		t.Errorf("dynamic vhdx = %+v", v)
	}
	if propOf(t, v, "Path") != `D:\Hyper-V\a.vhdx` || propOf(t, v, "MaxInternalSize") != "21474836480" {
		t.Errorf("dynamic vhdx = %+v (the 64-bit size travels as a decimal string)", v)
	}
	f, err := vhdSpec(`D:\Hyper-V\a.vhd`, 1<<30, vp.DiskVHD, true)
	if err != nil {
		t.Fatal(err)
	}
	if propOf(t, f, "Format") != 2 || propOf(t, f, "Type") != 2 {
		t.Errorf("fixed vhd = %+v", f)
	}
	for _, c := range []struct {
		path   string
		size   int64
		format vp.DiskFormat
	}{
		{`D:\a.vhdx`, 0, ""},
		{`D:\a.vhdx`, -1, ""},
		{`D:\a.vhd`, 1 << 30, vp.DiskVHDX}, // extension / format mismatch
		{`D:\a.vhdx`, 1 << 30, vp.DiskVHD},
		{`D:\a.qcow2`, 1 << 30, vp.DiskQcow2},
		{`D:\a.vmdk`, 1 << 30, vp.DiskVMDK},
	} {
		if _, err := vhdSpec(c.path, c.size, c.format, false); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("vhdSpec(%q, %d, %q) must be rejected, got %v", c.path, c.size, c.format, err)
		}
	}
}

func TestFirstFreeAddressAndSizes(t *testing.T) {
	if n, err := firstFreeAddress(nil, 64); err != nil || n != 0 {
		t.Errorf("empty controller: %d, %v", n, err)
	}
	if n, err := firstFreeAddress([]string{"0", "1", " 3 ", "junk"}, 64); err != nil || n != 2 {
		t.Errorf("want 2, got %d, %v", n, err)
	}
	if _, err := firstFreeAddress([]string{"0", "1"}, 2); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("full controller must be ErrConflict, got %v", err)
	}
	if alignMemoryMB(1023) != 1024 || alignMemoryMB(1024) != 1024 {
		t.Error("memory must be rounded up to 2 MB")
	}
	if diskSizeBytes(1) != 1<<30 {
		t.Errorf("1 GB = %d", diskSizeBytes(1))
	}
	if b := diskSizeBytes(0.0005); b%(1<<20) != 0 || b <= 0 {
		t.Errorf("sizes must be whole MiB, got %d", b)
	}
}

func TestValidateLiveCreateSpec(t *testing.T) {
	base := func() vp.VMSpec {
		return vp.VMSpec{Name: "web01", VCPUs: 2, MemoryMB: 2048,
			Disks: []vp.DiskSpec{{CapacityGB: 20}}, NICs: []vp.NICSpec{{NetworkID: "sw", MAC: "00:15:5d:00:00:01"}}}
	}
	if err := validateLiveCreateSpec(base(), false); err != nil {
		t.Fatalf("a plain spec must be accepted: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*vp.VMSpec)
		want error
	}{
		{"tpm", func(s *vp.VMSpec) { s.TPM = true }, vp.ErrUnsupported},
		{"cloud-init", func(s *vp.VMSpec) { s.CloudInit = &vp.CloudInitSpec{Hostname: "x"} }, vp.ErrUnsupported},
		{"sysprep", func(s *vp.VMSpec) { s.Sysprep = &vp.SysprepSpec{} }, vp.ErrUnsupported},
		{"template", func(s *vp.VMSpec) { s.IsTemplate = true }, vp.ErrUnsupported},
		{"labels", func(s *vp.VMSpec) { s.Labels = map[string]string{"a": "b"} }, vp.ErrUnsupported},
		{"secure boot on BIOS", func(s *vp.VMSpec) { s.SecureBoot, s.Firmware = true, vp.FirmwareBIOS }, vp.ErrInvalidSpec},
		{"topology mismatch", func(s *vp.VMSpec) { s.CPU = &vp.CPUSpec{Sockets: 1, CoresPerSocket: 8} }, vp.ErrInvalidSpec},
		{"cpu model", func(s *vp.VMSpec) { s.CPU = &vp.CPUSpec{Model: "host"} }, vp.ErrUnsupported},
		{"zero disk", func(s *vp.VMSpec) { s.Disks[0].CapacityGB = 0 }, vp.ErrInvalidSpec},
		{"qcow2 disk", func(s *vp.VMSpec) { s.Disks[0].Format = vp.DiskQcow2 }, vp.ErrInvalidSpec},
		{"disk qos", func(s *vp.VMSpec) { s.Disks[0].QoS = &vp.DiskQoS{TotalIOPS: 100} }, vp.ErrUnsupported},
		{"relative source", func(s *vp.VMSpec) { s.Disks[0].SourcePath = `..\x.vhdx` }, vp.ErrInvalidSpec},
		{"non-disk source", func(s *vp.VMSpec) { s.Disks[0].SourcePath = `C:\Windows\notepad.exe` }, vp.ErrInvalidSpec},
		{"bad mac", func(s *vp.VMSpec) { s.NICs[0].MAC = "nope" }, vp.ErrInvalidSpec},
	}
	for _, c := range cases {
		s := base()
		c.mut(&s)
		if err := validateLiveCreateSpec(s, false); !errors.Is(err, c.want) {
			t.Errorf("%s: err=%v, want %v", c.name, err, c.want)
		}
	}
	ok := base()
	ok.CPU = &vp.CPUSpec{Sockets: 1, CoresPerSocket: 2}
	ok.Disks[0] = vp.DiskSpec{SourcePath: `D:\Hyper-V\golden.vhdx`}
	if err := validateLiveCreateSpec(ok, false); err != nil {
		t.Errorf("matching topology + absolute source disk must be accepted: %v", err)
	}
}

func TestCheckpointTypeFor(t *testing.T) {
	type tc struct {
		opts       vp.SnapshotOptions
		current    int
		want       int
		wantChange bool
		wantErr    error
	}
	cases := []tc{
		{vp.SnapshotOptions{}, userSnapProduction, userSnapProduction, false, nil},
		{vp.SnapshotOptions{}, userSnapStandard, userSnapStandard, false, nil},
		// quiesce = production ONLY: never a silent fall back to a standard checkpoint
		{vp.SnapshotOptions{Quiesce: true}, userSnapProduction, userSnapProductionOnly, true, nil},
		{vp.SnapshotOptions{Quiesce: true}, userSnapProductionOnly, userSnapProductionOnly, false, nil},
		{vp.SnapshotOptions{Memory: true}, userSnapProduction, userSnapStandard, true, nil},
		{vp.SnapshotOptions{Memory: true}, userSnapStandard, userSnapStandard, false, nil},
		{vp.SnapshotOptions{Memory: true, Quiesce: true}, userSnapProduction, 0, false, vp.ErrInvalidSpec},
		{vp.SnapshotOptions{}, userSnapDisabled, 0, false, vp.ErrConflict},
		{vp.SnapshotOptions{Quiesce: true}, userSnapDisabled, 0, false, vp.ErrConflict},
	}
	for i, c := range cases {
		want, change, err := checkpointTypeFor(c.opts, c.current)
		if c.wantErr != nil {
			if !errors.Is(err, c.wantErr) {
				t.Errorf("case %d: err=%v, want %v", i, err, c.wantErr)
			}
			continue
		}
		if err != nil || want != c.want || change != c.wantChange {
			t.Errorf("case %d: got (%d, %v, %v), want (%d, %v)", i, want, change, err, c.want, c.wantChange)
		}
	}
}

func TestSwitchClassification(t *testing.T) {
	ext := `\\H\root\virtualization\v2:Msvm_ExternalEthernetPort.CreationClassName="Msvm_ExternalEthernetPort",DeviceID="Microsoft:{X}",SystemName="H"`
	host := `\\H\root\virtualization\v2:Msvm_ComputerSystem.CreationClassName="Msvm_ComputerSystem",Name="H"`
	if got := classifySwitch([]string{host, ext}); got != "external" {
		t.Errorf("external (shared with host) = %q", got)
	}
	if got := classifySwitch([]string{host}); got != "internal" {
		t.Errorf("internal = %q", got)
	}
	if got := classifySwitch(nil); got != "private" {
		t.Errorf("private = %q", got)
	}
	if got := classifySwitch([]string{""}); got != "private" {
		t.Errorf("unbound port = %q", got)
	}
	kinds := map[string]string{"": "internal", "nat": "internal", "Internal": "internal", "isolated": "private",
		"private": "private", "bridge": "external", "external": "external", "vlan": "", "portgroup": "", "weird": ""}
	for in, want := range kinds {
		if got := switchKindFor(in); got != want {
			t.Errorf("switchKindFor(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWQLEscape(t *testing.T) {
	if got := wqlEscape(`x' OR Name LIKE '%`); got != `x\' OR Name LIKE \'%` {
		t.Errorf("got %q", got)
	}
	if got := wqlEscape(`C:\a\b`); got != `C:\\a\\b` {
		t.Errorf("got %q", got)
	}
}
