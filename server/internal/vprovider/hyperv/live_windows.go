//go:build windows

// This file is compiled ONLY on Windows (`//go:build windows`) — per D-005/D-007 it
// is the REAL Hyper-V transport. It talks to the OFFICIAL Microsoft Virtualization
// management API: the WMI/CIM namespace root\virtualization\v2 (the Msvm_* classes —
// exactly what the Hyper-V PowerShell module wraps), accessed DIRECTLY via COM from
// Go using github.com/go-ole/go-ole. No PowerShell, no os/exec.
//
// The default cross-platform build (CGO_ENABLED=0, Linux/alpine) NEVER compiles this
// file; it uses New(...) with the in-memory WMI fake (sim_backend.go). go-ole is
// CGO-free (it uses syscall), so the windows/amd64 build stays CGO-free too.
//
// Layout of the live backend:
//
//	live_windows.go      connection, the COM worker thread, WMI helpers, inventory
//	live_ops_windows.go  VM lifecycle, power, reconfigure, checkpoints
//	live_ext_windows.go  console, virtual switches, storage (VHD/ISO), export
//	live_obs_windows.go  metrics, guest information, WMI event stream, maintenance state
//	live_hw_windows.go   hardware options: read-back and apply (labels, templates)
//	live_devices_windows.go   hot-plug, disk resize, storage migration, clone (unproven)
//	live_transfer_windows.go  disk export / import
//	wmi_logic.go, hw_logic.go, obs_logic.go
//	                     every decision that needs no COM (no build tag, unit-tested)
//
// Rules the code follows:
//   - Every WMI method is invoked through ExecMethod_ so its ReturnValue and out
//     parameters (Job, Resulting*) are read; 0 is success, 4096 means "wait for the
//     Msvm_ConcreteJob", anything else is an error. Nothing is assumed to have worked.
//   - Job waits are bounded (jobTimeout) and honour the caller's context.
//   - All COM work runs on ONE dedicated OS thread (comWorker) that initialized COM.
package hyperv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveFullCaps is the live (Windows) capability set: what the real WMI backend
// implements AND a test has proven against a real Hyper-V host. Beyond the core set
// that is the console endpoint, virtual-switch and storage writes, real metrics, guest
// information through the integration services and the recorded maintenance state.
// Migration to another host is not implemented (CapMigrate is never advertised).
const liveFullCaps = (FullCaps &^ (vp.CapClone | vp.CapMigrate)) | vp.CapConsole | vp.CapNetworkWrite | vp.CapStorageWrite |
	vp.CapGuestAgent | vp.CapMaintenance

// liveUnprovenCaps are the capabilities whose code is written and unit-tested but
// whose on-host test (TestHyperVLiveWRITE_*) has NOT been run on a real host yet.
// They are not advertised by default: a provider gets them, together with label /
// hardware-option writes, only when built with WithUnprovenWrites. Move a bit to
// liveFullCaps once its on-host test has passed.
const liveUnprovenCaps = vp.CapClone | vp.CapHotPlug | vp.CapDiskResize | vp.CapTemplates | vp.CapResourceControl |
	vp.CapStorageMigrate | vp.CapDiskImport | vp.CapDiskExport

// virtNamespace is the official Hyper-V management WMI namespace; cimNamespace is the
// general Windows one (host CPU / memory / disk capacity, file existence checks).
const (
	virtNamespace = `root\virtualization\v2`
	cimNamespace  = `root\cimv2`
)

// vmTypeRealized is the VirtualSystemType of a real VM's active settings (as opposed
// to snapshots and planned VMs).
const vmTypeRealized = "Microsoft:Hyper-V:System:Realized"

// Bounds for waits. Variables so tests can shorten them.
var (
	jobPollInterval  = 250 * time.Millisecond
	jobTimeout       = 10 * time.Minute // any single Hyper-V job
	shutdownTimeout  = 5 * time.Minute  // guest shutdown after InitiateShutdown
	stateWaitTimeout = 30 * time.Second // state read-back after a completed job
)

var errBackendClosed = errors.New("hyperv: the WMI connection is closed")

// --- COM worker ----------------------------------------------------------------

// comWorker owns ONE OS thread for the lifetime of a connection. COM apartments are
// per thread: CoInitializeEx, every call on the WMI interface pointers and
// CoUninitialize all happen on that same locked thread. Calls are serialized, which
// is also what makes the backend safe for concurrent use.
type comWorker struct {
	calls chan func()
	quit  chan struct{}
	done  chan struct{}
	once  sync.Once
}

func startCOMWorker() (*comWorker, error) {
	w := &comWorker{calls: make(chan func()), quit: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		// Never unlocked: the thread is COM-initialized and must not be reused by the
		// Go scheduler for other goroutines; it ends with this goroutine.
		runtime.LockOSThread()
		defer close(w.done)
		if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
			// S_FALSE (already initialized on this thread) still needs CoUninitialize.
			if oe, ok := err.(*ole.OleError); !ok || oe.Code() != 0x00000001 {
				ready <- fmt.Errorf("hyperv: CoInitializeEx: %w", err)
				return
			}
		}
		defer ole.CoUninitialize()
		ready <- nil
		for {
			select {
			case fn := <-w.calls:
				fn()
			case <-w.quit:
				return
			}
		}
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return w, nil
}

// do runs fn on the COM thread and waits for it. A panic in fn (go-ole panics on an
// unsupported argument type) is returned as an error instead of killing the thread.
func (w *comWorker) do(fn func() error) (err error) {
	finished := make(chan struct{})
	wrapped := func() {
		defer close(finished)
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("hyperv: COM call panicked: %v", r)
			}
		}()
		err = fn()
	}
	select {
	case w.calls <- wrapped:
	case <-w.quit:
		return errBackendClosed
	}
	<-finished
	return err
}

// stop runs final on the COM thread (releasing the interface pointers there), then
// ends the thread, which uninitializes COM on it.
func (w *comWorker) stop(final func()) {
	w.once.Do(func() {
		_ = w.do(func() error { final(); return nil })
		close(w.quit)
		<-w.done
	})
}

// --- connection ------------------------------------------------------------------

// wmiConn holds the COM interface pointers. Its methods must ONLY be called on the
// COM worker thread, i.e. from inside liveBackend.run; they never call run themselves.
type wmiConn struct {
	svc *ole.IDispatch // SWbemServices for root\virtualization\v2
	cim *ole.IDispatch // SWbemServices for root\cimv2 (nil if unavailable)
	loc *ole.IUnknown  // SWbemLocator (kept alive)
	uni *ole.IDispatch // SWbemLocator's IDispatch (kept alive)
}

// liveBackend is the wmiBackend backed by a live Hyper-V host.
type liveBackend struct {
	com  *comWorker
	conn *wmiConn

	hostName string // the host's own Msvm_ComputerSystem.ElementName
	ver      string

	// computerName is the WMI server the backend is connected to: "" / "." for the
	// LOCAL host, or a remote host's name/IP for a DCOM connection.
	computerName string
	// remote is true when the connection targets another machine: operations that go
	// through the local filesystem are refused.
	remote bool

	// extraRoots are the additional storage directories configured on the Provider.
	extraRoots []string

	// unproven enables the write paths whose on-host tests have not been run yet
	// (see liveUnprovenCaps).
	unproven bool
	// maintenance is the recorded maintenance state of the host (see EnterMaintenance).
	maintenance atomic.Bool
}

// NewLive constructs a Provider backed by a live Hyper-V host via direct COM/WMI on
// root\virtualization\v2. computerName selects the WMI server: "" or "." connects to
// the LOCAL host (integrated auth); a non-local name/IP connects to a REMOTE host via
// DCOM under the current process credentials (use NewLiveRemote for explicit ones).
func NewLive(id, computerName string, opts ...Option) (*Provider, error) {
	return NewLiveRemote(id, computerName, "", "", opts...)
}

// NewLiveRemote constructs a Provider connected to a (possibly remote) Hyper-V host.
// For a local connection (computerName "" / "." / this machine's name) credentials
// are ignored (WMI rejects explicit credentials for a local connection).
//
// On a REMOTE connection everything done through WMI works against the remote host;
// the operations that use the local filesystem (ISO upload, volume listing/deletion,
// disk export, deleting a VM's disk files) return ErrUnsupported.
func NewLiveRemote(id, computerName, username, password string, opts ...Option) (*Provider, error) {
	be, err := newLiveBackend(computerName, username, password)
	if err != nil {
		return nil, err
	}
	// The live WMI backend implements the extension interfaces; advertise their caps.
	opts = append([]Option{WithCaps(liveFullCaps)}, opts...)
	opts = append(opts, WithBackend(be))
	p := New(id, opts...)
	if p.unprovenWrites {
		p.caps |= liveUnprovenCaps
		be.unproven = true
	}
	be.extraRoots = append(be.extraRoots, p.storageRoots...)
	for _, d := range strings.Split(os.Getenv("UNIHV_HYPERV_STORAGE_PATHS"), ";") {
		if strings.TrimSpace(d) != "" {
			be.extraRoots = append(be.extraRoots, d)
		}
	}
	return p, nil
}

func newLiveBackend(computerName, username, password string) (*liveBackend, error) {
	com, err := startCOMWorker()
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	name := strings.TrimSpace(computerName)
	be := &liveBackend{com: com, conn: &wmiConn{}, computerName: name, remote: !isLocalConnection(name, host)}
	err = com.do(func() error {
		c := be.conn
		loc, err := oleutil.CreateObject("WbemScripting.SWbemLocator")
		if err != nil {
			return fmt.Errorf("hyperv: create SWbemLocator: %w", err)
		}
		c.loc = loc
		uni, err := loc.QueryInterface(ole.IID_IDispatch)
		if err != nil {
			return fmt.Errorf("hyperv: SWbemLocator QueryInterface: %w", err)
		}
		c.uni = uni
		connect := func(ns string) (*ole.IDispatch, error) {
			// SWbemLocator.ConnectServer(strServer, strNamespace, strUser, strPassword).
			var res *ole.VARIANT
			var err error
			switch {
			case !be.remote:
				res, err = oleutil.CallMethod(uni, "ConnectServer", ".", ns)
			case username != "":
				res, err = oleutil.CallMethod(uni, "ConnectServer", name, ns, username, password)
			default:
				res, err = oleutil.CallMethod(uni, "ConnectServer", name, ns)
			}
			if err != nil {
				return nil, fmt.Errorf("hyperv: ConnectServer(%q, %s): %w", name, ns, err)
			}
			return res.ToIDispatch(), nil
		}
		if c.svc, err = connect(virtNamespace); err != nil {
			return err
		}
		// root\cimv2 is only used for host facts and file checks: best effort.
		c.cim, _ = connect(cimNamespace)
		hostName, version, err := c.detectHostAndVersion()
		if err != nil {
			return err
		}
		be.hostName = hostName
		be.ver = "Microsoft Hyper-V (WMI " + virtNamespace + ")"
		if version != "" {
			be.ver = "Microsoft Hyper-V (WMI " + virtNamespace + ", v" + version + ")"
		}
		return nil
	})
	if err != nil {
		com.stop(be.conn.release)
		return nil, err
	}
	return be, nil
}

func (c *wmiConn) release() {
	if c.cim != nil {
		c.cim.Release()
		c.cim = nil
	}
	if c.svc != nil {
		c.svc.Release()
		c.svc = nil
	}
	if c.uni != nil {
		c.uni.Release()
		c.uni = nil
	}
	if c.loc != nil {
		c.loc.Release()
		c.loc = nil
	}
}

// run executes fn on the COM thread with the connection.
func (l *liveBackend) run(fn func(c *wmiConn) error) error {
	return l.com.do(func() error {
		if l.conn.svc == nil {
			return errBackendClosed
		}
		return fn(l.conn)
	})
}

// --- WMI helpers (COM thread only) -------------------------------------------------

func releaseAll(objs []*ole.IDispatch) {
	for _, o := range objs {
		if o != nil {
			o.Release()
		}
	}
}

// queryIn runs a WQL query on a namespace and returns the result objects. The caller
// MUST release each returned object.
func queryIn(svc *ole.IDispatch, wql string) ([]*ole.IDispatch, error) {
	if svc == nil {
		return nil, errBackendClosed
	}
	resRaw, err := oleutil.CallMethod(svc, "ExecQuery", wql)
	if err != nil {
		return nil, fmt.Errorf("WMI query %q: %w", wql, err)
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	out, err := enumDispatch(res)
	if err != nil {
		return nil, fmt.Errorf("WMI query %q: %w", wql, err)
	}
	return out, nil
}

func (c *wmiConn) query(wql string) ([]*ole.IDispatch, error) { return queryIn(c.svc, wql) }

// first returns the first object of a query (nil, nil when there is none).
func (c *wmiConn) first(wql string) (*ole.IDispatch, error) {
	objs, err := c.query(wql)
	if err != nil || len(objs) == 0 {
		return nil, err
	}
	releaseAll(objs[1:])
	return objs[0], nil
}

// get fetches one object by its WMI path (also used with a class name to get the
// class definition).
func (c *wmiConn) get(path string) (*ole.IDispatch, error) {
	v, err := oleutil.CallMethod(c.svc, "Get", path)
	if err != nil {
		return nil, fmt.Errorf("WMI Get(%s): %w", path, err)
	}
	if v.VT != ole.VT_DISPATCH || v.Val == 0 {
		return nil, fmt.Errorf("WMI Get(%s) returned no object", path)
	}
	return v.ToIDispatch(), nil
}

// enumDispatch walks an SWbemObjectSet (an IEnumVARIANT) into a slice of IDispatch.
func enumDispatch(set *ole.IDispatch) ([]*ole.IDispatch, error) {
	enumProp, err := set.GetProperty("_NewEnum")
	if err != nil {
		return nil, err
	}
	enum, err := enumProp.ToIUnknown().IEnumVARIANT(ole.IID_IEnumVariant)
	enumProp.Clear()
	if err != nil {
		return nil, err
	}
	if enum == nil {
		return nil, errors.New("no enumerator")
	}
	defer enum.Release()
	var out []*ole.IDispatch
	for {
		v, length, err := enum.Next(1)
		if err != nil || length == 0 {
			break
		}
		if v.VT == ole.VT_DISPATCH && v.Val != 0 {
			out = append(out, v.ToIDispatch())
		}
	}
	return out, nil
}

// prop reads a scalar property as a string (empty if absent / null).
func prop(obj *ole.IDispatch, name string) string {
	v, err := obj.GetProperty(name)
	if err != nil {
		return ""
	}
	defer v.Clear()
	if v.VT == ole.VT_NULL || v.VT == ole.VT_EMPTY || v.VT&ole.VT_ARRAY != 0 {
		return ""
	}
	val := v.Value()
	if val == nil {
		return ""
	}
	return fmt.Sprintf("%v", val)
}

// propIntOK reads an integer property; ok is false when it is absent or null.
func propIntOK(obj *ole.IDispatch, name string) (int64, bool) {
	s := strings.TrimSpace(prop(obj, name))
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func propInt(obj *ole.IDispatch, name string) int64 {
	n, _ := propIntOK(obj, name)
	return n
}

func propBool(obj *ole.IDispatch, name string) bool {
	return strings.EqualFold(prop(obj, name), "true")
}

// propStrings reads an array property (or a scalar one as a single element).
func propStrings(obj *ole.IDispatch, name string) []string {
	v, err := obj.GetProperty(name)
	if err != nil {
		return nil
	}
	defer v.Clear()
	if v.VT == ole.VT_NULL || v.VT == ole.VT_EMPTY {
		return nil
	}
	if v.VT&ole.VT_ARRAY == 0 {
		if val := v.Value(); val != nil {
			return []string{fmt.Sprintf("%v", val)}
		}
		return nil
	}
	arr := v.ToArray()
	if arr == nil {
		return nil
	}
	var out []string
	for _, e := range arr.ToValueArray() {
		if e != nil {
			out = append(out, fmt.Sprintf("%v", e))
		}
	}
	return out
}

// objPath returns an object's absolute WMI path (used as a REF method argument).
func objPath(obj *ole.IDispatch) string {
	pv, err := obj.GetProperty("Path_")
	if err != nil {
		return ""
	}
	if pv.VT != ole.VT_DISPATCH || pv.Val == 0 {
		pv.Clear()
		return ""
	}
	po := pv.ToIDispatch()
	defer po.Release()
	return prop(po, "Path")
}

// putProp sets a property on an in-memory WMI object (never written back with Put_).
func putProp(obj *ole.IDispatch, name string, value any) error {
	switch x := value.(type) {
	case int64:
		value = strconv.FormatInt(x, 10) // 64-bit CIM integers travel as strings
	case uint64:
		value = strconv.FormatUint(x, 10)
	}
	res, err := oleutil.PutProperty(obj, name, value)
	if err != nil {
		return fmt.Errorf("set %s: %w", name, err)
	}
	if res != nil {
		res.Clear()
	}
	return nil
}

// objText serializes an object as CIM-XML (DTD 2.0), the embedded-instance format the
// Hyper-V methods take for their *Settings parameters.
func objText(obj *ole.IDispatch) (string, error) {
	const wbemObjectTextFormatCIMDTD20 = 1
	v, err := oleutil.CallMethod(obj, "GetText_", wbemObjectTextFormatCIMDTD20)
	if err != nil {
		return "", fmt.Errorf("GetText_: %w", err)
	}
	defer v.Clear()
	s := v.ToString()
	if s == "" {
		return "", errors.New("GetText_ returned no text")
	}
	return s, nil
}

// spawn creates a blank in-memory instance of a class.
func (c *wmiConn) spawn(class string) (*ole.IDispatch, error) {
	cls, err := c.get(class)
	if err != nil {
		return nil, err
	}
	defer cls.Release()
	v, err := oleutil.CallMethod(cls, "SpawnInstance_")
	if err != nil {
		return nil, fmt.Errorf("SpawnInstance_(%s): %w", class, err)
	}
	return v.ToIDispatch(), nil
}

// instanceText materializes a wmiInstance description as embedded-instance text. For
// a resource sub-type it starts from the host's default instance of that sub-type
// (as the Hyper-V tools do), else from a blank instance.
func (c *wmiConn) instanceText(spec wmiInstance) (string, error) {
	var inst *ole.IDispatch
	if spec.SubType != "" {
		d, err := c.first(fmt.Sprintf(
			"SELECT * FROM %s WHERE ResourceSubType='%s' AND InstanceID LIKE '%%Default'",
			spec.Class, wqlEscape(spec.SubType)))
		if err != nil {
			return "", err
		}
		inst = d
	}
	if inst == nil && spec.FromDefault {
		d, err := c.first("SELECT * FROM " + spec.Class + " WHERE InstanceID LIKE '%Default'")
		if err != nil {
			return "", err
		}
		inst = d
	}
	if inst == nil {
		s, err := c.spawn(spec.Class)
		if err != nil {
			return "", err
		}
		inst = s
		if spec.SubType != "" {
			if err := putProp(inst, "ResourceType", spec.ResourceType); err != nil {
				inst.Release()
				return "", fmt.Errorf("%s: %w", spec.Class, err)
			}
			if err := putProp(inst, "ResourceSubType", spec.SubType); err != nil {
				inst.Release()
				return "", fmt.Errorf("%s: %w", spec.Class, err)
			}
		}
	}
	defer inst.Release()
	for _, p := range spec.Props {
		if err := putProp(inst, p.Name, p.Value); err != nil {
			return "", fmt.Errorf("%s: %w", spec.Class, err)
		}
	}
	return objText(inst)
}

// exec invokes a WMI method through ExecMethod_ and returns its ReturnValue and its
// out-parameter object (caller releases).
func (c *wmiConn) exec(obj *ole.IDispatch, method string, in []wmiProp) (int, *ole.IDispatch, error) {
	methodsV, err := oleutil.GetProperty(obj, "Methods_")
	if err != nil {
		return 0, nil, fmt.Errorf("%s: Methods_: %w", method, err)
	}
	methods := methodsV.ToIDispatch()
	defer methods.Release()
	mV, err := oleutil.CallMethod(methods, "Item", method)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: no such method: %w", method, err)
	}
	m := mV.ToIDispatch()
	defer m.Release()

	var inObj *ole.IDispatch
	inV, err := oleutil.GetProperty(m, "InParameters")
	if err == nil && inV.VT == ole.VT_DISPATCH && inV.Val != 0 {
		def := inV.ToIDispatch()
		spV, serr := oleutil.CallMethod(def, "SpawnInstance_")
		def.Release()
		if serr != nil {
			return 0, nil, fmt.Errorf("%s: InParameters.SpawnInstance_: %w", method, serr)
		}
		inObj = spV.ToIDispatch()
		defer inObj.Release()
	}
	if inObj == nil && len(in) > 0 {
		return 0, nil, fmt.Errorf("%s: the method takes no input parameters", method)
	}
	for _, p := range in {
		if err := putProp(inObj, p.Name, p.Value); err != nil {
			return 0, nil, fmt.Errorf("%s: %w", method, err)
		}
	}
	var outV *ole.VARIANT
	if inObj != nil {
		outV, err = oleutil.CallMethod(obj, "ExecMethod_", method, inObj)
	} else {
		outV, err = oleutil.CallMethod(obj, "ExecMethod_", method)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", method, err)
	}
	if outV.VT != ole.VT_DISPATCH || outV.Val == 0 {
		return 0, nil, fmt.Errorf("%s: no output parameters returned", method)
	}
	out := outV.ToIDispatch()
	rv, ok := propIntOK(out, "ReturnValue")
	if !ok {
		out.Release()
		return 0, nil, fmt.Errorf("%s: no ReturnValue returned", method)
	}
	return int(rv), out, nil
}

// service returns the single instance of a Hyper-V service class (caller releases).
func (c *wmiConn) service(class string) (*ole.IDispatch, error) {
	o, err := c.first("SELECT * FROM " + class)
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, fmt.Errorf("%w: %s is not available on this host", vp.ErrUnsupported, class)
	}
	return o, nil
}

// --- method invocation with job wait -------------------------------------------------

// wmiCall describes one WMI method invocation.
type wmiCall struct {
	what   string                                   // label used in errors
	target func(c *wmiConn) (*ole.IDispatch, error) // object the method is called on
	method string                                   // method name
	in     func(c *wmiConn) ([]wmiProp, error)      // input parameters (nil: none)
	outs   []string                                 // out parameters to return
}

// invoke runs a WMI method, checks its ReturnValue and, when it started a job, waits
// for the job (bounded, ctx-aware, without holding the COM thread between polls). It
// returns the requested out parameters. A nil error means Hyper-V reported the
// operation as completed.
func (l *liveBackend) invoke(ctx context.Context, call wmiCall) (map[string][]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("hyperv: %s: %w", call.what, err)
	}
	var rv int
	var job string
	outs := map[string][]string{}
	read := func(out *ole.IDispatch) {
		for _, n := range call.outs {
			if v := propStrings(out, n); len(v) > 0 {
				outs[n] = v
			}
		}
	}
	err := l.run(func(c *wmiConn) error {
		target, err := call.target(c)
		if err != nil {
			return err
		}
		defer target.Release()
		var in []wmiProp
		if call.in != nil {
			if in, err = call.in(c); err != nil {
				return err
			}
		}
		r, out, err := c.exec(target, call.method, in)
		if err != nil {
			return err
		}
		defer out.Release()
		rv = r
		job = prop(out, "Job")
		read(out)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hyperv: %s: %w", call.what, err)
	}
	wait, err := methodOutcome(call.method, rv, job)
	if err != nil {
		return nil, fmt.Errorf("hyperv: %s: %w", call.what, err)
	}
	if wait {
		if err := l.waitJob(ctx, call.what, job); err != nil {
			return nil, err
		}
	}
	outs["Job"] = []string{job}
	return outs, nil
}

// waitJob waits for an Msvm_ConcreteJob identified by its WMI path.
func (l *liveBackend) waitJob(ctx context.Context, what, jobPath string) error {
	return waitForJob(ctx, what, func() (jobStatus, error) {
		var js jobStatus
		err := l.run(func(c *wmiConn) error {
			j, err := c.get(jobPath)
			if err != nil {
				return err
			}
			defer j.Release()
			state, ok := propIntOK(j, "JobState")
			if !ok {
				return errors.New("the job has no JobState")
			}
			js = jobStatus{
				State:            int(state),
				ErrorCode:        int(propInt(j, "ErrorCode")),
				ErrorDescription: prop(j, "ErrorDescription"),
				ErrorSummary:     prop(j, "ErrorSummaryDescription"),
				Percent:          int(propInt(j, "PercentComplete")),
			}
			return nil
		})
		return js, err
	}, jobPollInterval, jobTimeout)
}

// jobAffected returns the paths of the objects of a class a finished job affected.
func (c *wmiConn) jobAffected(jobPath, class string) []string {
	if jobPath == "" {
		return nil
	}
	objs, err := c.query(fmt.Sprintf(
		"ASSOCIATORS OF {%s} WHERE AssocClass=Msvm_AffectedJobElement ResultClass=%s", jobPath, class))
	if err != nil {
		return nil
	}
	defer releaseAll(objs)
	var out []string
	for _, o := range objs {
		if p := objPath(o); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// --- identity / health ---------------------------------------------------------------

// detectHostAndVersion reads the host's own Msvm_ComputerSystem (the only one whose
// Name is not a VM GUID) and the management-service version.
func (c *wmiConn) detectHostAndVersion() (host, version string, err error) {
	objs, err := c.query("SELECT Name,ElementName FROM Msvm_ComputerSystem")
	if err != nil {
		return "", "", fmt.Errorf("hyperv: reading %s: %w", virtNamespace, err)
	}
	for _, o := range objs {
		if !isGUID(prop(o, "Name")) {
			host = prop(o, "ElementName")
			if host == "" {
				host = prop(o, "Name")
			}
		}
	}
	releaseAll(objs)
	if svc, serr := c.first("SELECT Version FROM Msvm_VirtualSystemManagementService"); serr == nil && svc != nil {
		version = prop(svc, "Version")
		svc.Release()
	}
	if host == "" {
		return "", "", errors.New("hyperv: the Hyper-V host object was not found in " + virtNamespace)
	}
	return host, version, nil
}

// consoleHost resolves the host an RDP/VMConnect client should target.
func (l *liveBackend) consoleHost() string {
	if l.remote {
		return l.computerName
	}
	if l.hostName != "" {
		return l.hostName
	}
	return "localhost"
}

func (l *liveBackend) version() string { return l.ver }

// isLive reports true: this is the REAL WMI transport.
func (l *liveBackend) isLive() bool { return true }

func (l *liveBackend) healthy() bool {
	ok := false
	_ = l.run(func(c *wmiConn) error {
		o, err := c.first("SELECT Name FROM Msvm_VirtualSystemManagementService")
		if err == nil && o != nil {
			ok = true
			o.Release()
		}
		return nil
	})
	return ok
}

func (l *liveBackend) close() error {
	l.com.stop(l.conn.release)
	return nil
}

// --- hosts / clusters ------------------------------------------------------------------

func (l *liveBackend) hostID() string { return l.hostName }

// listHosts reports the connected host. CPU and memory come from root\cimv2
// (Win32_ComputerSystem / Win32_OperatingSystem); when that namespace cannot be read
// they stay 0 rather than being guessed.
func (l *liveBackend) listHosts() []*hypervHost {
	h := &hypervHost{HostID: l.hostID(), Name: l.hostName, NodeState: "Up", Version: l.ver, InMaintenance: l.maintenance.Load()}
	err := l.run(func(c *wmiConn) error {
		if c.cim == nil {
			return nil
		}
		if objs, err := queryIn(c.cim, "SELECT NumberOfLogicalProcessors,TotalPhysicalMemory FROM Win32_ComputerSystem"); err == nil {
			for _, o := range objs {
				h.CPUCores = int(propInt(o, "NumberOfLogicalProcessors"))
				h.MemoryBytes = propInt(o, "TotalPhysicalMemory")
			}
			releaseAll(objs)
		}
		if objs, err := queryIn(c.cim, "SELECT FreePhysicalMemory FROM Win32_OperatingSystem"); err == nil {
			for _, o := range objs {
				if freeKB, ok := propIntOK(o, "FreePhysicalMemory"); ok && h.MemoryBytes > 0 {
					h.MemUsedMB = h.MemoryBytes/(1<<20) - freeKB/1024
				}
			}
			releaseAll(objs)
		}
		if objs, err := queryIn(c.cim, "SELECT MaxClockSpeed FROM Win32_Processor"); err == nil {
			for _, o := range objs {
				h.CPUMHz = int(propInt(o, "MaxClockSpeed"))
			}
			releaseAll(objs)
		}
		return nil
	})
	if err != nil {
		h.NodeState = "Down"
	}
	return []*hypervHost{h}
}

func (l *liveBackend) getHost(hostID string) (*hypervHost, bool) {
	if hostID == "" || !strings.EqualFold(hostID, l.hostID()) {
		return nil, false
	}
	return l.listHosts()[0], true
}

// listClusters: a standalone host has no failover cluster and none is synthesized.
func (l *liveBackend) listClusters() []*hypervCluster { return nil }

func (l *liveBackend) getCluster(string) (*hypervCluster, bool) { return nil, false }

// --- VMs -------------------------------------------------------------------------------

// vmObject returns the Msvm_ComputerSystem of a VM (vp.ErrNotFound when absent).
func (c *wmiConn) vmObject(vmID string) (*ole.IDispatch, error) {
	if !isGUID(vmID) {
		return nil, vp.ErrNotFound // also keeps the host's own object out of reach
	}
	o, err := c.first(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, vp.ErrNotFound
	}
	return o, nil
}

// vmSettings returns the realized Msvm_VirtualSystemSettingData of a VM.
func (c *wmiConn) vmSettings(vmID string) (*ole.IDispatch, error) {
	o, err := c.first(fmt.Sprintf(
		"SELECT * FROM Msvm_VirtualSystemSettingData WHERE VirtualSystemIdentifier='%s' AND VirtualSystemType='%s'",
		wqlEscape(vmID), vmTypeRealized))
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, fmt.Errorf("VM %s has no realized settings", vmID)
	}
	return o, nil
}

// children returns the setting-data objects of a class that belong to a VM's
// settings (Msvm_VirtualSystemSettingDataComponent).
func (c *wmiConn) children(vssdPath, class string) ([]*ole.IDispatch, error) {
	return c.query(fmt.Sprintf(
		"ASSOCIATORS OF {%s} WHERE AssocClass=Msvm_VirtualSystemSettingDataComponent ResultClass=%s",
		vssdPath, class))
}

// vmSnapshots returns the snapshot setting-data objects of a VM.
func (c *wmiConn) vmSnapshots(vmPath string) ([]*ole.IDispatch, error) {
	return c.query(fmt.Sprintf(
		"ASSOCIATORS OF {%s} WHERE AssocClass=Msvm_SnapshotOfVirtualSystem ResultClass=Msvm_VirtualSystemSettingData",
		vmPath))
}

// loadVM reads one VM with its settings. Any failed read is an error: a VM is never
// returned half-read as if its CPU / disks / NICs were empty.
func (c *wmiConn) loadVM(o *ole.IDispatch, hostID string) (*hypervVM, error) {
	vmID := prop(o, "Name")
	raw, _ := propIntOK(o, "EnabledState")
	vm := &hypervVM{
		VMID:     vmID,
		Name:     prop(o, "ElementName"),
		State:    enabledStateFromV2(int(raw)),
		StateRaw: strconv.FormatInt(raw, 10),
		HostID:   hostID,
	}
	fail := func(err error) (*hypervVM, error) {
		return nil, fmt.Errorf("hyperv: reading VM %q (%s): %w", vm.Name, vmID, err)
	}
	vssd, err := c.vmSettings(vmID)
	if err != nil {
		return fail(err)
	}
	vssdPath := objPath(vssd)
	if strings.HasSuffix(prop(vssd, "VirtualSystemSubType"), ":2") {
		vm.Generation = 2
	} else {
		vm.Generation = 1
	}
	if ct := prop(vssd, "CreationTime"); ct != "" {
		vm.Created = parseCIMDate(ct)
	}
	opts, bootPaths, bootCodes := readSystemOptions(vssd, vm.Generation)
	notesText, meta := decodeNotes(strings.Join(propStrings(vssd, "Notes"), "\n"))
	opts.Notes, vm.Meta = &notesText, meta
	vssd.Release()
	if vssdPath == "" {
		return fail(errors.New("settings object has no path"))
	}

	// Every component setting of the VM in ONE query (six separate ones cost twice
	// as much), sorted by class.
	all, err := c.query(fmt.Sprintf(
		"ASSOCIATORS OF {%s} WHERE AssocClass=Msvm_VirtualSystemSettingDataComponent", vssdPath))
	if err != nil {
		return fail(err)
	}
	defer releaseAll(all)
	var procs, mems, rasds, disks, eps, nics []*ole.IDispatch
	for _, s := range all {
		switch objClass(s) {
		case "Msvm_ProcessorSettingData":
			procs = append(procs, s)
		case "Msvm_MemorySettingData":
			mems = append(mems, s)
		case classRASD:
			rasds = append(rasds, s)
		case classSASD:
			disks = append(disks, s)
		case classEPASD:
			eps = append(eps, s)
		case classSEPSD:
			nics = append(nics, s)
		}
	}
	if len(procs) == 0 || len(mems) == 0 {
		return fail(errors.New("the processor / memory settings were not returned"))
	}

	for _, p := range procs {
		vm.VCPUs = int(propInt(p, "VirtualQuantity"))
		readProcessorOptions(p, &opts)
	}

	for _, m := range mems {
		vm.MemoryMB = propInt(m, "VirtualQuantity")
		vm.Mem = readMemoryOptions(m, &opts)
	}

	// Controllers and drive slots: they give each disk its bus and are what the boot
	// entries of a generation-2 VM point at.
	type slot struct{ subType, parent, path string }
	slots := map[string]slot{}
	for _, r := range rasds {
		slots[strings.ToLower(prop(r, "InstanceID"))] = slot{prop(r, "ResourceSubType"), prop(r, "Parent"), objPath(r)}
	}

	for _, d := range disks {
		hr := propStrings(d, "HostResource")
		if len(hr) == 0 || strings.TrimSpace(hr[0]) == "" || !diskExtensions[winExt(hr[0])] {
			continue // empty drive or ISO media
		}
		idx := len(vm.Disks)
		disk := hypervDisk{Index: idx, Label: fmt.Sprintf("Hard Drive %d", idx), Path: hr[0], Format: vp.DiskVHDX,
			MediaPath: objPath(d)}
		if winExt(hr[0]) == ".vhd" {
			disk.Format = vp.DiskVHD
		}
		if drive, ok := slots[strings.ToLower(wmiPathKey(prop(d, "Parent"), "InstanceID"))]; ok {
			disk.DrivePath = drive.path
			if ctrl, ok := slots[strings.ToLower(wmiPathKey(drive.parent, "InstanceID"))]; ok {
				switch ctrl.subType {
				case subTypeSCSIController:
					disk.Bus = "scsi"
				case subTypeIDEController:
					disk.Bus = "ide"
				}
			}
		}
		// Virtual size from the image itself; 0 when it cannot be read.
		disk.SizeBytes, _ = c.vhdMaxSize(hr[0])
		vm.Disks = append(vm.Disks, disk)
	}

	// NICs: the adapters, then their connections (which carry the switch).
	type conn struct {
		sw   string
		on   bool
		path string
	}
	conns := map[string]conn{}
	for _, e := range eps {
		port := strings.ToLower(wmiPathKey(prop(e, "Parent"), "InstanceID"))
		cn := conn{on: propInt(e, "EnabledState") == 2, path: objPath(e)}
		if hr := propStrings(e, "HostResource"); len(hr) > 0 {
			cn.sw = wmiPathKey(hr[0], "Name")
		}
		if port != "" {
			conns[port] = cn
		}
	}
	for _, n := range nics {
		id := prop(n, "InstanceID")
		cn := conns[strings.ToLower(id)]
		guid := id
		if i := strings.LastIndex(guid, `\`); i >= 0 {
			guid = guid[i+1:]
		}
		vm.NICs = append(vm.NICs, hypervNIC{
			Index:     len(vm.NICs),
			MAC:       macFromWMI(prop(n, "Address")),
			SwitchID:  cn.sw,
			Connected: cn.sw != "" && cn.on,
			StaticMAC: propBool(n, "StaticMacAddress"),
			GUID:      guid,
			PortPath:  objPath(n),
			ConnPath:  cn.path,
		})
	}
	if len(vm.NICs) > 0 {
		if err := c.readNICOptions(vm, &opts); err != nil {
			return fail(err)
		}
	}

	// Boot order.
	if vm.Generation == 2 {
		var entries []bootEntry
		for _, p := range bootPaths {
			class, dev := bootEntryDevice(wmiPathKey(p, "InstanceID"))
			e := bootEntry{Path: p, Kind: class}
			if class == "drive" {
				e.Kind = "disk"
				if s, ok := slots[strings.ToLower(dev)]; ok && s.subType == subTypeDVDDrive {
					e.Kind = "dvd"
				}
			}
			entries = append(entries, e)
		}
		opts.BootOrder = bootKindOrder(entries)
	} else {
		opts.BootOrder = gen1BootKinds(bootCodes)
	}

	// vTPM (generation 2 only).
	if vm.Generation == 2 {
		sec, err := c.first(fmt.Sprintf("SELECT TpmEnabled FROM Msvm_SecuritySettingData WHERE InstanceID='%s'",
			wqlEscape("Microsoft:"+vmID+`\`+securitySettingID)))
		if err != nil {
			return fail(err)
		}
		if sec != nil {
			tpm := propBool(sec, "TpmEnabled")
			opts.TPM = &tpm
			sec.Release()
		}
	}

	vm.Opts = opts
	vm.Labels = surfacedLabels(vm)

	// Guest-reported data (running VMs only): operating system and addresses. Absent
	// when the guest does not report; never guessed.
	if vm.State == enabledRunning {
		if kvp, _, err := c.guestKVP(vmID); err == nil {
			vm.GuestOS = strings.TrimSpace(kvp["OSName"])
		}
		var ports []string
		for _, n := range vm.NICs {
			ports = append(ports, n.PortPath)
		}
		if ips, err := c.guestAdapterIPs(ports); err == nil {
			vm.GuestIPs = guestIPs(ips)
		}
	}

	snaps, err := c.vmSnapshots(objPath(o))
	if err != nil {
		return fail(err)
	}
	vm.Snapshots, vm.SnapshotsKnown = len(snaps), true
	releaseAll(snaps)
	return vm, nil
}

// listVMs returns every VM of the host, or an error when the inventory could not be
// read — never an empty list standing in for a failed query.
func (l *liveBackend) listVMs() ([]*hypervVM, error) {
	var out []*hypervVM
	err := l.run(func(c *wmiConn) error {
		objs, err := c.query("SELECT * FROM Msvm_ComputerSystem")
		if err != nil {
			return fmt.Errorf("hyperv: listing VMs: %w", err)
		}
		defer releaseAll(objs)
		for _, o := range objs {
			if !isGUID(prop(o, "Name")) {
				continue // the host's own Msvm_ComputerSystem
			}
			vm, err := c.loadVM(o, l.hostID())
			if err != nil {
				return err
			}
			out = append(out, vm)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (l *liveBackend) getVM(vmID string) (*hypervVM, error) {
	var vm *hypervVM
	err := l.run(func(c *wmiConn) error {
		o, err := c.vmObject(vmID)
		if err != nil {
			return err
		}
		defer o.Release()
		vm, err = c.loadVM(o, l.hostID())
		return err
	})
	if err != nil {
		return nil, err
	}
	return vm, nil
}

// vmState reads a VM's current state only.
func (l *liveBackend) vmState(vmID string) (enabledState, error) {
	var s enabledState
	err := l.run(func(c *wmiConn) error {
		o, err := c.vmObject(vmID)
		if err != nil {
			return err
		}
		defer o.Release()
		s = enabledStateFromV2(int(propInt(o, "EnabledState")))
		return nil
	})
	return s, err
}

func (l *liveBackend) vmsOnHost(hostID string) int {
	if !strings.EqualFold(hostID, l.hostID()) {
		return 0
	}
	n := 0
	_ = l.run(func(c *wmiConn) error {
		objs, err := c.query("SELECT Name FROM Msvm_ComputerSystem")
		if err != nil {
			return err
		}
		for _, o := range objs {
			if isGUID(prop(o, "Name")) {
				n++
			}
		}
		releaseAll(objs)
		return nil
	})
	return n
}

// --- storage / switches (inventory) ------------------------------------------------------

// storageRoots returns the directories the storage operations may work in: the
// host's Hyper-V default virtual-hard-disk and data paths, plus the configured ones.
func (l *liveBackend) storageRoots() ([]storageRoot, error) {
	var cands []storageRoot
	err := l.run(func(c *wmiConn) error {
		o, err := c.first("SELECT * FROM Msvm_VirtualSystemManagementServiceSettingData")
		if err != nil {
			return err
		}
		if o == nil {
			return nil
		}
		defer o.Release()
		cands = append(cands,
			storageRoot{Name: "Hyper-V virtual hard disks", Path: prop(o, "DefaultVirtualHardDiskPath")},
			storageRoot{Name: "Hyper-V data root", Path: prop(o, "DefaultExternalDataRoot")})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hyperv: reading the storage locations: %w", err)
	}
	for _, d := range l.extraRoots {
		cands = append(cands, storageRoot{Name: "Configured storage", Path: d})
	}
	return cleanStorageRoots(cands), nil
}

// listStorage surfaces the storage directories as local pools. Capacity and free
// space are those of the volume holding the directory (0 when not readable).
func (l *liveBackend) listStorage() []*hypervStorage {
	roots, err := l.storageRoots()
	if err != nil {
		return nil
	}
	var out []*hypervStorage
	for _, r := range roots {
		s := &hypervStorage{
			StorageID: r.ID, Name: r.Name + " (" + r.Path + ")", Type: "local", Path: r.Path,
			HostIDs: []string{l.hostID()}, Accessible: true,
		}
		if len(r.Path) >= 2 && r.Path[1] == ':' {
			_ = l.run(func(c *wmiConn) error {
				if c.cim == nil {
					return nil
				}
				objs, err := queryIn(c.cim, fmt.Sprintf(
					"SELECT Size,FreeSpace FROM Win32_LogicalDisk WHERE DeviceID='%s'", wqlEscape(r.Path[:2])))
				if err != nil {
					return nil
				}
				for _, o := range objs {
					s.CapacityBytes = propInt(o, "Size")
					s.FreeBytes = propInt(o, "FreeSpace")
				}
				releaseAll(objs)
				return nil
			})
		}
		out = append(out, s)
	}
	return out
}

// listSwitches returns the virtual switches with their real kind (external /
// internal / private), derived from what each switch's own ports are bound to.
func (l *liveBackend) listSwitches() ([]*hypervSwitch, error) {
	var out []*hypervSwitch
	err := l.run(func(c *wmiConn) error {
		sws, err := c.query("SELECT Name,ElementName FROM Msvm_VirtualEthernetSwitch")
		if err != nil {
			return fmt.Errorf("hyperv: listing virtual switches: %w", err)
		}
		defer releaseAll(sws)
		ports, err := c.query("SELECT InstanceID,HostResource FROM " + classEPASD)
		if err != nil {
			return fmt.Errorf("hyperv: listing switch ports: %w", err)
		}
		defer releaseAll(ports)
		bound := map[string][]string{} // lower-case switch GUID -> HostResource of its ports
		for _, p := range ports {
			g := strings.ToLower(instanceGUID(prop(p, "InstanceID")))
			bound[g] = append(bound[g], propStrings(p, "HostResource")...)
		}
		for _, o := range sws {
			id := prop(o, "Name")
			out = append(out, &hypervSwitch{
				SwitchID: id,
				Name:     prop(o, "ElementName"),
				Type:     classifySwitch(bound[strings.ToLower(id)]),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// vhdMaxSize reads a VHD/VHDX virtual size (MaxInternalSize, bytes) through
// Msvm_ImageManagementService.GetVirtualHardDiskSettingData.
func (c *wmiConn) vhdMaxSize(path string) (int64, error) {
	svc, err := c.service("Msvm_ImageManagementService")
	if err != nil {
		return 0, err
	}
	defer svc.Release()
	rv, out, err := c.exec(svc, "GetVirtualHardDiskSettingData", []wmiProp{{"Path", path}})
	if err != nil {
		return 0, err
	}
	defer out.Release()
	if rv != wmiCompleted {
		return 0, wmiReturnError("GetVirtualHardDiskSettingData", rv)
	}
	v, ok := cimXMLProperty(prop(out, "SettingData"), "MaxInternalSize")
	if !ok {
		return 0, errors.New("GetVirtualHardDiskSettingData returned no MaxInternalSize")
	}
	return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
}

// fileExists checks a file on the HOST (works for a remote host too) through
// CIM_DataFile; known is false when root\cimv2 could not answer.
func (c *wmiConn) fileExists(path string) (exists, known bool) {
	if c.cim == nil {
		return false, false
	}
	objs, err := queryIn(c.cim, fmt.Sprintf("SELECT Name FROM CIM_DataFile WHERE Name='%s'", wqlEscape(path)))
	if err != nil {
		return false, false
	}
	defer releaseAll(objs)
	return len(objs) > 0, true
}

var _ wmiBackend = (*liveBackend)(nil)
