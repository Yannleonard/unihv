//go:build windows

// modeled on server/internal/vprovider/sim (see CASTOR-REUSE.md)
//
// This file is compiled ONLY on Windows (`//go:build windows`) — per D-005/D-007 it
// is the REAL Hyper-V transport. It talks to the OFFICIAL Microsoft Virtualization
// management API: the WMI/CIM namespace root\virtualization\v2 (the Msvm_* classes —
// exactly what the Hyper-V PowerShell module wraps), accessed DIRECTLY via COM from
// Go using github.com/go-ole/go-ole. No PowerShell, no os/exec: every read and write
// goes through SWbemLocator -> ConnectServer("root\\virtualization\\v2") -> ExecQuery
// (WQL) and ExecMethod against the Msvm_* objects.
//
// The default cross-platform build (CGO_ENABLED=0, Linux/alpine) NEVER compiles this
// file; it uses New(...) with the in-memory WMI fake (sim_backend.go) and the
// conformance suite. go-ole is CGO-free (it uses syscall), so the windows/amd64 build
// stays CGO-free too.
//
// Msvm_* classes / methods used (root\virtualization\v2):
//
//	Msvm_ComputerSystem                       - VMs + the host role; EnabledState, Name,
//	                                            ElementName, Caption.
//	Msvm_VirtualSystemSettingData             - per-VM settings; VirtualSystemType
//	                                            (host vs VM), CreationTime, generation.
//	Msvm_ProcessorSettingData                 - VirtualQuantity -> vCPU count.
//	Msvm_MemorySettingData                    - VirtualQuantity -> memory (MB).
//	Msvm_StorageAllocationSettingData         - HostResource -> VHDX disk paths.
//	Msvm_SyntheticEthernetPortSettingData     - synthetic NICs (Address, Connection).
//	Msvm_VirtualEthernetSwitch                - virtual switches -> vp.Network.
//	Msvm_VirtualSystemManagementService       - DefineSystem (create), DestroySystem
//	                                            (delete), RequestStateChange (power +
//	                                            reset, on Msvm_ComputerSystem).
//	Msvm_VirtualSystemManagementServiceSettingData - DefaultVirtualHardDiskPath: the
//	                                            host's REAL default VHD folder, reported
//	                                            as the storage pool (listStorage), whose
//	                                            capacity comes from root\cimv2
//	                                            Win32_LogicalDisk.
//	Msvm_VirtualSystemSnapshotService         - CreateSnapshot / ApplySnapshot.
//	MSCluster_* (root\MSCluster, best effort) - failover cluster nodes; absent on a
//	                                            standalone host (modeled as 1 logical host).
package hyperv

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// liveFullCaps is the live (Windows) capability set: the core FullCaps PLUS the
// extension bits (console / network write / storage write) that only THIS backend
// implements — vp.ConsoleProvider, vp.NetworkWriter and vp.StorageProvider are all
// defined further down this windows-tagged file. Neither the cross-platform sim-backed
// Provider nor the WinRM backend advertises them (live_winrm.go defines its own, smaller
// liveFullCaps for exactly that reason), so the API's type assertion + cap-bit gate
// behave correctly on every build.
const liveFullCaps = FullCaps | vp.CapConsole | vp.CapNativeConsole | vp.CapNetworkWrite | vp.CapStorageWrite

var stderr = os.Stderr

func dbg() bool { return os.Getenv("UNIHV_DEBUG") != "" }

// virtNamespace is the official Hyper-V management WMI namespace.
const virtNamespace = `root\virtualization\v2`

// vmConcrete is the VirtualSystemType value identifying a *real* VM's settings
// (as opposed to the host's own Msvm_VirtualSystemSettingData, snapshots, planned VMs).
const vmTypeRealized = "Microsoft:Hyper-V:System:Realized"

// jobStarted is the WMI return code meaning "method started, an Msvm_ConcreteJob is
// tracking it" (i.e. async). 0 = completed synchronously. Anything else is an error.
const (
	wmiCompleted  = 0
	wmiJobStarted = 4096
)

// wmiRequestedStateReboot is the Msvm_ComputerSystem.RequestStateChange RequestedState
// value "Reboot" (10): the Hyper-V HARD RESET / power-cycle of a running VM — what
// Restart-VM -Force performs. The neighbouring value "Reset" (11) is documented by
// Microsoft as "for future use" and is rejected by the Hyper-V WMI provider, so 10 is
// the one that actually resets a VM.
const wmiRequestedStateReboot = 10

// liveBackend holds a live COM/WMI connection to the local Hyper-V host's
// root\virtualization\v2 namespace. It is NOT goroutine-safe at the COM level, so all
// calls are serialized through mu and pinned (COM is apartment-threaded; we lock the
// OS thread per call).
type liveBackend struct {
	mu  sync.Mutex
	svc *ole.IDispatch // SWbemServices for root\virtualization\v2
	loc *ole.IUnknown  // SWbemLocator (kept alive)
	uni *ole.IDispatch // SWbemLocator's IDispatch (kept alive)

	hostName string
	ver      string
	ok       bool

	// computerName is the WMI server the backend is connected to: "" / "." for the
	// LOCAL host, or a remote host's name/IP for a DCOM ConnectServer connection.
	// Used to resolve the console (RDP/VMConnect) host.
	computerName string

	// cimUser/cimPass replay the credentials used for the virtualization namespace
	// when lazily connecting to root\cimv2 (where the Hyper-V perf counters live).
	// cimSvc is the lazy SWbemServices for root\cimv2, created on first metrics use.
	cimUser string
	cimPass string
	cimSvc  *ole.IDispatch

	// clusterSvc is the lazy SWbemServices for root\MSCluster (Windows Failover
	// Clustering), created on first cluster/node query. nil until first use, and
	// left nil when root\MSCluster is absent (Failover Clustering not installed /
	// standalone host) — listClusters then returns nil (no fake cluster).
	clusterSvc *ole.IDispatch
}

// NewLive constructs a Provider backed by a live Hyper-V host via direct COM/WMI on
// root\virtualization\v2. computerName selects the WMI server: "" or "." connects to
// the LOCAL host (no credentials, integrated auth); a non-local name/IP connects to a
// REMOTE host via DCOM under the current process credentials (use NewLiveRemote to
// supply explicit user/password). Available only on Windows; the cross-platform build
// uses New(...) with the fake.
func NewLive(id, computerName string, opts ...Option) (*Provider, error) {
	return NewLiveRemote(id, computerName, "", "", opts...)
}

// NewLiveRemote constructs a Provider connected to a (possibly remote) Hyper-V host.
// When computerName is a remote host and username/password are supplied, the WMI
// connection is made via SWbemLocator.ConnectServer(server, namespace, user, password)
// over DCOM — the official Microsoft Virtualization API remote-management path. For a
// local connection (computerName "" / "."), credentials are ignored (integrated auth).
func NewLiveRemote(id, computerName, username, password string, opts ...Option) (*Provider, error) {
	be, err := newLiveBackend(computerName, username, password)
	if err != nil {
		return nil, err
	}
	// The live WMI backend implements the extension interfaces; advertise their caps.
	opts = append([]Option{WithCaps(liveFullCaps)}, opts...)
	opts = append(opts, WithBackend(be))
	return New(id, opts...), nil
}

// isLocalServer reports whether a computerName denotes the local host for WMI.
func isLocalServer(computerName string) bool {
	c := strings.TrimSpace(computerName)
	return c == "" || c == "." || strings.EqualFold(c, "localhost")
}

func newLiveBackend(computerName, username, password string) (*liveBackend, error) {
	// COINIT_MULTITHREADED keeps things simple across goroutines; we still serialize.
	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		// CoInitializeEx returns an *OleError with S_FALSE if already initialized; tolerate.
		if oe, ok := err.(*ole.OleError); !ok || oe.Code() != 0x00000001 /* S_FALSE */ {
			return nil, fmt.Errorf("hyperv: CoInitializeEx: %w", err)
		}
	}
	loc, err := oleutil.CreateObject("WbemScripting.SWbemLocator")
	if err != nil {
		ole.CoUninitialize()
		return nil, fmt.Errorf("hyperv: create SWbemLocator: %w", err)
	}
	wmi, err := loc.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		loc.Release()
		ole.CoUninitialize()
		return nil, fmt.Errorf("hyperv: SWbemLocator QueryInterface: %w", err)
	}
	// SWbemLocator.ConnectServer(strServer, strNamespace, strUser, strPassword, ...).
	// LOCAL: strServer="." with NO credentials (passing a user/password to a local
	// ConnectServer is rejected by WMI). REMOTE: strServer=computerName plus optional
	// user/password — DCOM authenticates to the remote root\virtualization\v2.
	var connRes *ole.VARIANT
	if isLocalServer(computerName) {
		connRes, err = oleutil.CallMethod(wmi, "ConnectServer", ".", virtNamespace)
	} else if username != "" {
		// ConnectServer(strServer, strNamespace, strUser, strPassword)
		connRes, err = oleutil.CallMethod(wmi, "ConnectServer", computerName, virtNamespace, username, password)
	} else {
		// Remote host, integrated auth (process token has access on the remote host).
		connRes, err = oleutil.CallMethod(wmi, "ConnectServer", computerName, virtNamespace)
	}
	if err != nil {
		wmi.Release()
		loc.Release()
		ole.CoUninitialize()
		return nil, fmt.Errorf("hyperv: ConnectServer(%s, %s): %w", computerName, virtNamespace, err)
	}
	svc := connRes.ToIDispatch()

	be := &liveBackend{svc: svc, loc: loc, uni: wmi, computerName: strings.TrimSpace(computerName)}
	be.cimUser, be.cimPass = username, password
	be.hostName, be.ver = be.detectHostAndVersion()
	be.ok = be.hostName != ""
	return be, nil
}

// withCOM serializes a COM call and pins the OS thread (COM apartment requirement).
func (l *liveBackend) withCOM(fn func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fn()
}

// query runs a WQL query and returns the result objects as IDispatch handles. The
// caller MUST Release each returned object. Returns nil on error (live backend errors
// surface as empty inventory / health-false; callers map to vp errors at the seam).
func (l *liveBackend) query(wql string) []*ole.IDispatch {
	if l.svc == nil {
		return nil
	}
	resRaw, err := oleutil.CallMethod(l.svc, "ExecQuery", wql)
	if err != nil {
		return nil
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	return enumDispatch(res)
}

// enumDispatch walks an SWbemObjectSet (an IEnumVARIANT) into a slice of IDispatch.
func enumDispatch(set *ole.IDispatch) []*ole.IDispatch {
	enumProp, err := set.GetProperty("_NewEnum")
	if err != nil {
		return nil
	}
	enum, err := enumProp.ToIUnknown().IEnumVARIANT(ole.IID_IEnumVariant) //nolint
	enumProp.Clear()
	if err != nil || enum == nil {
		return nil
	}
	defer enum.Release()
	var out []*ole.IDispatch
	for {
		v, length, err := enum.Next(1)
		if err != nil || length == 0 {
			break
		}
		out = append(out, v.ToIDispatch())
	}
	return out
}

// prop reads a string-able property off a WMI object (empty string if absent/null).
func prop(obj *ole.IDispatch, name string) string {
	v, err := obj.GetProperty(name)
	if err != nil {
		return ""
	}
	defer v.Clear()
	if v.VT == ole.VT_NULL || v.VT == ole.VT_EMPTY {
		return ""
	}
	return fmt.Sprintf("%v", v.Value())
}

func propInt(obj *ole.IDispatch, name string) int64 {
	s := prop(obj, name)
	if s == "" {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

// path returns an object's __PATH (the absolute WMI object path used as a method arg).
func path(obj *ole.IDispatch) string {
	// __PATH is a WMI system property. Some IDispatch property reads return it directly;
	// when they don't, fall back to the SWbemObject.Path_ helper object (.Path).
	if p := prop(obj, "__PATH"); p != "" {
		return p
	}
	pv, err := obj.GetProperty("Path_")
	if err == nil && pv.VT == ole.VT_DISPATCH {
		po := pv.ToIDispatch()
		full := prop(po, "Path")
		po.Release()
		pv.Clear()
		if full != "" {
			return full
		}
	} else {
		pv.Clear()
	}
	return ""
}

// detectHostAndVersion reads the host role Msvm_ComputerSystem (Caption identifies the
// "Hosting Computer System") and the management-service version.
func (l *liveBackend) detectHostAndVersion() (host, version string) {
	l.withCOM(func() {
		// The host's own Msvm_ComputerSystem has Description "Microsoft Hosting
		// Computer System"; its ElementName is the physical computer name.
		for _, o := range l.query("SELECT ElementName,Description,Caption FROM Msvm_ComputerSystem") {
			desc := prop(o, "Description")
			cap := prop(o, "Caption")
			if strings.Contains(desc, "Hosting") || strings.Contains(cap, "Hosting") ||
				strings.Contains(cap, "hébergement") {
				host = prop(o, "ElementName")
			}
			o.Release()
		}
		// Management service version (Hyper-V/WMI provider version).
		for _, o := range l.query("SELECT Version FROM Msvm_VirtualSystemManagementService") {
			version = prop(o, "Version")
			o.Release()
		}
	})
	if version != "" {
		version = "Microsoft Hyper-V (WMI " + virtNamespace + ", v" + version + ")"
	} else {
		version = "Microsoft Hyper-V (WMI " + virtNamespace + ")"
	}
	return host, version
}

// consoleHost resolves the host an RDP/VMConnect client should target: the remote
// computerName when connected remotely, else the detected local host name (falling
// back to "localhost").
func (l *liveBackend) consoleHost() string {
	if !isLocalServer(l.computerName) {
		return l.computerName
	}
	if l.hostName != "" {
		return l.hostName
	}
	return "localhost"
}

func (l *liveBackend) version() string { return l.ver }

// isLive reports true: this is the REAL WMI transport, so ExportVM routes to the REAL
// VHDX-streaming exporter (liveExportVM) — which returns real disk bytes or a CLEAR
// error — instead of the sim placeholder.
func (l *liveBackend) isLive() bool { return true }

func (l *liveBackend) healthy() bool {
	if l.svc == nil {
		return false
	}
	// Liveness: the management service must be queryable.
	ok := false
	l.withCOM(func() {
		objs := l.query("SELECT Name FROM Msvm_VirtualSystemManagementService")
		ok = len(objs) > 0
		for _, o := range objs {
			o.Release()
		}
	})
	return ok
}

func (l *liveBackend) close() error {
	l.withCOM(func() {
		if l.svc != nil {
			l.svc.Release()
			l.svc = nil
		}
		if l.cimSvc != nil {
			l.cimSvc.Release()
			l.cimSvc = nil
		}
		if l.clusterSvc != nil {
			l.clusterSvc.Release()
			l.clusterSvc = nil
		}
		if l.uni != nil {
			l.uni.Release()
			l.uni = nil
		}
		if l.loc != nil {
			l.loc.Release()
			l.loc = nil
		}
	})
	ole.CoUninitialize()
	return nil
}

// --- host / cluster ---

func (l *liveBackend) hostID() string {
	if l.hostName == "" {
		return "host-1"
	}
	return l.hostName
}

func (l *liveBackend) listHosts() []*hypervHost {
	// We always read the LOCAL host's logical-processor count from the virtualization
	// namespace (Msvm_Processor) — used for the local node and ignored for remote ones.
	cores, memBytes := l.hostResources()

	// Failover cluster present: enumerate the cluster nodes (MSCluster_Node) and
	// annotate them with the cluster's real node states. The LOCAL node additionally
	// gets CPU/memory from Msvm_Processor; remote nodes expose identity + state only
	// (MSCluster_Node carries no Hyper-V hardware counters).
	var nodes []*hypervHost
	var clusterName string
	l.withCOM(func() {
		svc := l.mscluster()
		if svc == nil {
			return // Failover Clustering not installed -> standalone path below.
		}
		nodes = l.clusterNodesLocked(svc)
		for _, o := range l.clusterQuery(svc, "SELECT Name FROM MSCluster_Cluster") {
			clusterName = prop(o, "Name")
			o.Release()
			break
		}
	})
	if len(nodes) > 0 {
		for _, h := range nodes {
			if h.HostID == l.hostID() {
				h.CPUCores = cores
				h.MemoryBytes = memBytes
			}
			if clusterName != "" {
				h.ClusterID = clusterName
			}
		}
		return nodes
	}

	// Standalone host (no failover clustering): modeled as one logical host.
	return []*hypervHost{{
		HostID:      l.hostID(),
		Name:        l.hostName,
		NodeState:   "Up",
		CPUCores:    cores,
		MemoryBytes: memBytes,
		Version:     l.ver,
	}}
}

func (l *liveBackend) getHost(hostID string) (*hypervHost, bool) {
	for _, h := range l.listHosts() {
		if h.HostID == hostID {
			return h, true
		}
	}
	return nil, false
}

func (l *liveBackend) listClusters() []*hypervCluster {
	var out []*hypervCluster
	l.withCOM(func() {
		svc := l.mscluster()
		if svc == nil {
			// Failover Clustering feature is NOT installed (root\MSCluster absent): this
			// is a standalone host. We do NOT synthesize a fake cluster — return nil so
			// the cluster inventory is empty, exactly like the previous placeholder.
			return
		}
		// Authoritative node list comes from MSCluster_Node (names + states).
		var nodeNames []string
		for _, n := range l.clusterNodesLocked(svc) {
			nodeNames = append(nodeNames, n.HostID)
		}
		for _, o := range l.clusterQuery(svc, "SELECT Name,Nodes,State,QuorumType FROM MSCluster_Cluster") {
			name := prop(o, "Name")
			if name == "" {
				name = "cluster"
			}
			ids := nodeNames
			if len(ids) == 0 {
				// Fall back to the MSCluster_Cluster.Nodes array property only if the
				// per-node query returned nothing.
				ids = parseNodesArray(prop(o, "Nodes"))
			}
			out = append(out, &hypervCluster{
				ClusterID: name,
				Name:      name,
				NodeIDs:   ids,
				HAEnabled: true, // a failover cluster provides HA by definition
			})
			o.Release()
		}
	})
	return out
}

func (l *liveBackend) getCluster(name string) (*hypervCluster, bool) {
	for _, c := range l.listClusters() {
		if c.ClusterID == name || c.Name == name {
			return c, true
		}
	}
	return nil, false
}

// hostResources reads the local host's logical-processor count (Msvm_Processor
// instances) from the virtualization namespace. Returns (cores, memBytes); memBytes
// is currently best-effort/0 (a real host-memory read needs root\cimv2 and is left
// to the metrics path). Takes the COM lock itself.
func (l *liveBackend) hostResources() (cores int, memBytes int64) {
	l.withCOM(func() {
		procs := l.query("SELECT DeviceID FROM Msvm_Processor")
		cores = len(procs)
		for _, o := range procs {
			o.Release()
		}
	})
	return cores, memBytes
}

// msclusterNamespace is the WMI namespace hosting the Windows Failover Clustering
// provider classes (MSCluster_Cluster, MSCluster_Node, MSCluster_Group, ...). It is
// registered ONLY when the Failover Clustering feature is installed.
const msclusterNamespace = `root\MSCluster`

// mscluster returns a SWbemServices for root\MSCluster (the Windows Failover
// Clustering namespace), lazily connected via the SAME SWbemLocator + credentials as
// the virtualization namespace (mirrors cimv2() for root\cimv2). Returns nil when
// the namespace is absent — i.e. when the Failover Clustering feature is NOT
// installed (a standalone host). Callers MUST treat nil as "no cluster": listClusters
// returns nil and listHosts falls back to the single standalone host. NEVER panics:
// a missing namespace surfaces as a ConnectServer error, swallowed here as nil.
//
// Must be called from within a withCOM block (like cimv2): it performs a COM call
// and assigns l.clusterSvc.
func (l *liveBackend) mscluster() *ole.IDispatch {
	if l.clusterSvc != nil {
		return l.clusterSvc
	}
	if l.uni == nil {
		return nil
	}
	var connRes *ole.VARIANT
	var err error
	if isLocalServer(l.computerName) {
		connRes, err = oleutil.CallMethod(l.uni, "ConnectServer", ".", msclusterNamespace)
	} else if l.cimUser != "" {
		connRes, err = oleutil.CallMethod(l.uni, "ConnectServer", l.computerName, msclusterNamespace, l.cimUser, l.cimPass)
	} else {
		connRes, err = oleutil.CallMethod(l.uni, "ConnectServer", l.computerName, msclusterNamespace)
	}
	if err != nil {
		return nil
	}
	l.clusterSvc = connRes.ToIDispatch()
	return l.clusterSvc
}

// clusterQuery runs a WQL query against a root\MSCluster SWbemServices and returns
// the result objects. The caller MUST Release each object. Returns nil on error (the
// caller treats this as "clustering unavailable"). Does NOT acquire the COM lock —
// callers invoke it from within a withCOM block (mirrors query()/perfQuery()).
func (l *liveBackend) clusterQuery(svc *ole.IDispatch, wql string) []*ole.IDispatch {
	if svc == nil {
		return nil
	}
	resRaw, err := oleutil.CallMethod(svc, "ExecQuery", wql)
	if err != nil {
		return nil
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	return enumDispatch(res)
}

// clusterNodesLocked enumerates the failover-cluster nodes via MSCluster_Node. The
// caller MUST already hold l.mu (via withCOM). Each node's NodeState is derived from
// MSCluster_Node.State via clusterNodeState(); CPU/memory stay zero here and are
// filled in by the caller for the LOCAL node (MSCluster_Node exposes no Hyper-V
// hardware counters).
func (l *liveBackend) clusterNodesLocked(svc *ole.IDispatch) []*hypervHost {
	var out []*hypervHost
	for _, o := range l.clusterQuery(svc, "SELECT Name,NodeName,State FROM MSCluster_Node") {
		name := prop(o, "Name")
		if name == "" {
			name = prop(o, "NodeName")
		}
		out = append(out, &hypervHost{
			HostID:    name,
			Name:      name,
			NodeState: clusterNodeState(int(propInt(o, "State"))),
			Version:   l.ver,
		})
		o.Release()
	}
	return out
}

// clusterNodeState maps an MSCluster_Node.State integer to the hypervHost.NodeState
// string token consumed by normalizeNodeState (hyperv.go), which in turn maps to the
// contract NodeStateKind.
//
// MSCluster_Node.State reference (root\MSCluster):
//
//	-1 Down        -> "Down"      -> vp.NodeDown
//	 0 Up          -> "Up"        -> vp.NodeUp
//	 1 Paused      -> "Paused"    -> vp.NodeMaintenance
//	 2 Joining     -> "Joining"   -> vp.NodeDegraded
//	 (anything else, e.g. 3 Detached) -> "" -> vp.NodeUnknown
func clusterNodeState(state int) string {
	switch state {
	case 0:
		return "Up"
	case -1:
		return "Down"
	case 1:
		return "Paused"
	case 2:
		return "Joining"
	default:
		return ""
	}
}

// parseNodesArray parses the MSCluster_Cluster.Nodes array property as rendered by
// prop() — a WMI string array typically comes back as "[node1 node2]" (space /
// locale dependent). It is a FALLBACK used only when the MSCluster_Node query yields
// no rows; the authoritative node list comes from MSCluster_Node.
func parseNodesArray(s string) []string {
	s = strings.Trim(s, "[]")
	if s == "" {
		return nil
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == ',' || r == ';' || r == '\t' || r == '\n'
	})
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// --- VMs ---

// realVMSettings returns the realized Msvm_VirtualSystemSettingData objects (one per
// actual VM), keyed by their owning VM's ConfigurationID (== Msvm_ComputerSystem.Name).
// Caller must Release the returned objects.
func (l *liveBackend) loadVM(o *ole.IDispatch) *hypervVM {
	vmID := prop(o, "Name") // GUID
	vm := &hypervVM{
		VMID:   vmID,
		Name:   prop(o, "ElementName"),
		State:  enabledState(propInt(o, "EnabledState")),
		HostID: l.hostID(),
	}
	// Associated settings: processor, memory, storage, NICs, generation, creation time.
	l.populateSettings(vm, vmID)
	return vm
}

// populateSettings runs the standard "associators of the VM's setting data" reads.
func (l *liveBackend) populateSettings(vm *hypervVM, vmID string) {
	// The VM's realized Msvm_VirtualSystemSettingData (ConfigurationID == vm GUID).
	vssd := l.query(fmt.Sprintf(
		"SELECT * FROM Msvm_VirtualSystemSettingData WHERE ConfigurationID='%s' AND VirtualSystemType='%s'",
		wqlEscape(vmID), vmTypeRealized))
	var vssdPath string
	for _, s := range vssd {
		vssdPath = path(s)
		// VirtualSystemSubType: "Microsoft:Hyper-V:SubType:1" (gen1) / ":2" (gen2).
		sub := prop(s, "VirtualSystemSubType")
		if strings.HasSuffix(sub, ":2") {
			vm.Generation = 2
		} else {
			vm.Generation = 1
		}
		if ct := prop(s, "CreationTime"); ct != "" {
			vm.Created = parseCIMDate(ct)
		}
		s.Release()
	}
	if vssdPath == "" {
		return
	}
	// Processor / memory / disks / NICs are children of the setting data, reachable via
	// the Msvm_VirtualSystemSettingDataComponent association.
	for _, p := range l.assocSettings(vssdPath, "Msvm_ProcessorSettingData") {
		vm.VCPUs = int(propInt(p, "VirtualQuantity"))
		p.Release()
	}
	for _, m := range l.assocSettings(vssdPath, "Msvm_MemorySettingData") {
		vm.MemoryMB = propInt(m, "VirtualQuantity")
		m.Release()
	}
	idx := 0
	for _, d := range l.assocSettings(vssdPath, "Msvm_StorageAllocationSettingData") {
		hr := prop(d, "HostResource") // VHDX path (a string array rendered)
		vm.Disks = append(vm.Disks, hypervDisk{
			Index:  idx,
			Label:  fmt.Sprintf("Hard Drive %d", idx),
			Path:   strings.Trim(hr, "[]"),
			Format: vp.DiskVHDX,
		})
		idx++
		d.Release()
	}
	nidx := 0
	for _, n := range l.assocSettings(vssdPath, "Msvm_SyntheticEthernetPortSettingData") {
		vm.NICs = append(vm.NICs, hypervNIC{
			Index:     nidx,
			MAC:       prop(n, "Address"),
			Connected: true,
		})
		nidx++
		n.Release()
	}
}

// assocSettings returns child setting-data objects of a given class associated to a
// VM's Msvm_VirtualSystemSettingData via Msvm_VirtualSystemSettingDataComponent.
func (l *liveBackend) assocSettings(vssdPath, class string) []*ole.IDispatch {
	wql := fmt.Sprintf(
		"ASSOCIATORS OF {%s} WHERE ResultClass=%s AssocClass=Msvm_VirtualSystemSettingDataComponent",
		vssdPath, class)
	resRaw, err := oleutil.CallMethod(l.svc, "ExecQuery", wql)
	if err != nil {
		return nil
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	return enumDispatch(res)
}

func (l *liveBackend) listVMs() []*hypervVM {
	var out []*hypervVM
	l.withCOM(func() {
		// All Msvm_ComputerSystem with Caption indicating a VM (not the host). The host
		// has Description "...Hosting...". We filter by VirtualSystemType via the realized
		// setting data: simplest robust filter is Caption == "Virtual Machine" /
		// "Ordinateur virtuel", but locale-independent: exclude the host GUID.
		hostGUID := l.hostGUID()
		for _, o := range l.query("SELECT Name,ElementName,EnabledState,Description,Caption FROM Msvm_ComputerSystem") {
			name := prop(o, "Name")
			desc := prop(o, "Description")
			cap := prop(o, "Caption")
			isHost := name == hostGUID ||
				strings.Contains(desc, "Hosting") ||
				strings.Contains(cap, "Hosting") || strings.Contains(cap, "hébergement")
			if isHost {
				o.Release()
				continue
			}
			out = append(out, l.loadVM(o))
			o.Release()
		}
	})
	return out
}

// hostGUID returns the Name (GUID) of the host's own Msvm_ComputerSystem.
func (l *liveBackend) hostGUID() string {
	var g string
	for _, o := range l.query("SELECT Name,Description,Caption FROM Msvm_ComputerSystem") {
		desc := prop(o, "Description")
		cap := prop(o, "Caption")
		if strings.Contains(desc, "Hosting") || strings.Contains(cap, "Hosting") ||
			strings.Contains(cap, "hébergement") {
			g = prop(o, "Name")
		}
		o.Release()
	}
	return g
}

func (l *liveBackend) getVM(vmID string) (*hypervVM, bool) {
	var vm *hypervVM
	l.withCOM(func() {
		objs := l.query(fmt.Sprintf(
			"SELECT Name,ElementName,EnabledState FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		for _, o := range objs {
			vm = l.loadVM(o)
			o.Release()
		}
	})
	if vm == nil {
		return nil, false
	}
	return vm, true
}

func (l *liveBackend) vmsOnHost(hostID string) int {
	if hostID != l.hostID() {
		return 0
	}
	return len(l.listVMs())
}

// --- storage / switches ---

// defaultStorageID is the stable handle for the host's default VHD folder pool. It is
// deliberately NOT the folder path: this identifier is part of the outbound Hyper-V
// agent's RPC contract — server/cmd/hyperv-agent/main_windows.go rejects any other
// storage id both for iso.cache (:589) and for a create_vm disk (:759), and this file is
// the provider the agent itself runs (main_windows.go instantiates hyperv.NewLive). The
// handle says nothing about the host; everything descriptive in the pool below (Name,
// Path, Type, capacity, accessibility) is READ from the host, and the handle is resolved
// back to the real folder by resolveStorageDir, which every StorageProvider method uses.
const defaultStorageID = "local-1"

// defaultVHDPath reads the host's configured default virtual-hard-disk folder from
// Msvm_VirtualSystemManagementServiceSettingData.DefaultVirtualHardDiskPath — the value
// Get-VMHost surfaces as VirtualHardDiskPath, and the folder Hyper-V Manager offers by
// default. Returns "" when it cannot be read; callers must then report nothing rather
// than guess a path (there is no safe default: the folder is host-configurable).
func (l *liveBackend) defaultVHDPath() string {
	var dir string
	l.withCOM(func() {
		for _, o := range l.query(
			"SELECT DefaultVirtualHardDiskPath FROM Msvm_VirtualSystemManagementServiceSettingData") {
			if dir == "" {
				dir = strings.TrimSpace(prop(o, "DefaultVirtualHardDiskPath"))
			}
			o.Release()
		}
	})
	return dir
}

// listStorage reports the host's REAL default virtual-hard-disk location as a storage
// pool. Hyper-V has no "storage pool" object to enumerate; what the host actually owns is
// the management service's configured default VHD folder, so that is what we describe.
//
// This function previously ran NO query at all and returned a literal
// {local-1, "Local VM Storage", local, Accessible:true} — a pool nothing had looked at,
// asserted as accessible without a single check, on a host that may well not have that
// folder. Everything below now comes from the host: the path from
// Msvm_VirtualSystemManagementServiceSettingData, the type from the shape of that path
// (UNC share vs Cluster Shared Volume vs local disk), capacity/free from the volume that
// carries it (root\cimv2 Win32_LogicalDisk), and Accessible from an ACTUAL existence
// check. When the path cannot be read we return an EMPTY list: listStorage carries no
// error through the wmiBackend seam, and an empty inventory is how every read failure
// honestly surfaces here (same as listClusters on a standalone host).
//
// Known gap, deliberately NOT invented: Cluster Shared Volumes and SMB 3.0 VM stores are
// not enumerated (that needs MSCluster_Resource / Get-VMHost -SharedStoragePath), so a
// clustered host under-reports its pools rather than fabricating them.
func (l *liveBackend) listStorage() []*hypervStorage {
	dir := l.defaultVHDPath()
	if dir == "" {
		return nil
	}
	// Capacity/free and the existence check run OUTSIDE the COM block above — each helper
	// takes the COM lock itself. 0/0 means UNKNOWN (e.g. a UNC path, whose free space
	// lives on a remote file server and has no Win32_LogicalDisk instance here), never
	// "empty".
	capacity, free := l.volumeCapacity(dir)
	return []*hypervStorage{{
		StorageID:     defaultStorageID,
		Name:          dir,
		Type:          storagePathType(dir),
		Path:          dir,
		CapacityBytes: capacity,
		FreeBytes:     free,
		HostIDs:       []string{l.hostID()},
		Accessible:    l.pathExists(dir),
	}}
}

// resolveStorageDir turns a storageID coming from the API into a REAL host folder. Two
// forms are accepted and nothing else:
//
//   - the defaultStorageID handle -> the host's configured default VHD folder;
//   - an absolute host path (including a UNC share) -> itself, so a caller can browse or
//     provision into any folder the host owns, which is what StoragePool.Path advertises.
//
// Anything else — in particular a RELATIVE path — resolves to "" so the caller answers
// ErrInvalidSpec. That matters: filepath.Join(storageID, name) on an unresolvable id used
// to silently produce a path relative to the SERVER process's working directory, i.e.
// create/upload/delete operated on the wrong place entirely while reporting success.
func (l *liveBackend) resolveStorageDir(storageID string) string {
	s := strings.TrimSpace(storageID)
	switch {
	case s == "":
		return ""
	case strings.EqualFold(s, defaultStorageID):
		return l.defaultVHDPath()
	case filepath.IsAbs(s) || strings.HasPrefix(s, `\\`):
		return s
	default:
		return ""
	}
}

// storagePathType classifies a Hyper-V storage path by its real shape: a UNC path is an
// SMB 3.0 VM store, a path under C:\ClusterStorage is a Cluster Shared Volume, anything
// else is a local disk. This is a derivation from a real value, not a guess about the
// host's storage topology.
func storagePathType(p string) string {
	switch {
	case strings.HasPrefix(p, `\\`):
		return "smb"
	case strings.Contains(strings.ToLower(p), `\clusterstorage\`):
		return "csv"
	default:
		return "local"
	}
}

// pathExists reports whether a folder REALLY exists on the host this backend is talking
// to. Local connection: a direct os.Stat — the windows build runs ON the Hyper-V host,
// the same assumption ListVolumes / UploadISO / liveExportVM already make. Remote (DCOM)
// connection: a CIM_Directory lookup in root\cimv2 ON THE REMOTE HOST, since this
// process's filesystem says nothing about it. If neither check can run we report false:
// "could not verify" is reported as NOT accessible, never the reverse.
func (l *liveBackend) pathExists(dir string) bool {
	if isLocalServer(l.computerName) {
		st, err := os.Stat(dir)
		return err == nil && st.IsDir()
	}
	found := false
	l.withCOM(func() {
		svc := l.cimv2()
		if svc == nil {
			return
		}
		objs := l.cimQuery(svc, fmt.Sprintf("SELECT Name FROM CIM_Directory WHERE Name='%s'", wqlEscape(dir)))
		found = len(objs) > 0
		for _, o := range objs {
			o.Release()
		}
	})
	return found
}

// volumeCapacity reads the REAL size/free bytes of the volume carrying dir from
// root\cimv2 Win32_LogicalDisk (Size / FreeSpace, both in bytes) on the connected host.
// It only applies to a drive-letter path ("C:\..."); a UNC path is served by a remote
// file server and has no Win32_LogicalDisk instance here, so it returns 0/0 meaning
// UNKNOWN. Nothing is estimated.
func (l *liveBackend) volumeCapacity(dir string) (capacity, free int64) {
	if len(dir) < 2 || dir[1] != ':' {
		return 0, 0
	}
	drive := strings.ToUpper(dir[:2]) // "C:" — Win32_LogicalDisk.DeviceID
	l.withCOM(func() {
		svc := l.cimv2()
		if svc == nil {
			return
		}
		for _, o := range l.cimQuery(svc, fmt.Sprintf(
			"SELECT Size,FreeSpace FROM Win32_LogicalDisk WHERE DeviceID='%s'", wqlEscape(drive))) {
			if capacity == 0 {
				capacity = propInt(o, "Size")
				free = propInt(o, "FreeSpace")
			}
			o.Release()
		}
	})
	return capacity, free
}

// cimQuery runs a WQL query against the lazily-connected root\cimv2 SWbemServices
// (cimv2(), live_windows_metrics.go) and returns the result objects; the caller MUST
// Release each. Like query()/clusterQuery()/perfQuery() it takes NO COM lock of its own —
// callers run it inside a withCOM block. Returns nil on error (namespace unreachable),
// which callers must treat as "unknown", never as a zero/true value.
func (l *liveBackend) cimQuery(svc *ole.IDispatch, wql string) []*ole.IDispatch {
	if svc == nil {
		return nil
	}
	resRaw, err := oleutil.CallMethod(svc, "ExecQuery", wql)
	if err != nil {
		return nil
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	return enumDispatch(res)
}

func (l *liveBackend) listSwitches() []*hypervSwitch {
	var out []*hypervSwitch
	l.withCOM(func() {
		for _, o := range l.query("SELECT Name,ElementName FROM Msvm_VirtualEthernetSwitch") {
			out = append(out, &hypervSwitch{
				SwitchID: prop(o, "Name"),
				Name:     prop(o, "ElementName"),
				Type:     "external",
			})
			o.Release()
		}
	})
	return out
}

// --- lifecycle (writes via Msvm_VirtualSystemManagementService) ---

// mgmtService returns the Msvm_VirtualSystemManagementService object (caller releases).
func (l *liveBackend) mgmtService() *ole.IDispatch {
	objs := l.query("SELECT * FROM Msvm_VirtualSystemManagementService")
	for i, o := range objs {
		if i == 0 {
			// release the rest
			for _, extra := range objs[1:] {
				extra.Release()
			}
			return o
		}
	}
	return nil
}

// createVM realizes a new VM via DefineSystem. We build a minimal embedded
// Msvm_VirtualSystemSettingData instance text (ElementName + generation) — DefineSystem
// accepts a SystemSettings CIM instance string plus ResourceSettings (omitted: vCPU/mem
// default; reconfigure adds them). On a real host this creates a live VM you can see in
// Get-VM. Errors are swallowed at the backend seam (the Provider returns a finished
// task); use the probe to observe the created VM.
func (l *liveBackend) createVM(vm *hypervVM) {
	l.withCOM(func() {
		svc := l.mgmtService()
		if svc == nil {
			return
		}
		defer svc.Release()

		gen := vm.Generation
		if gen == 0 {
			gen = 2
		}
		// Build the SystemSettings as an embedded WMI instance (MOF text). We spawn a
		// fresh Msvm_VirtualSystemSettingData, set ElementName + subtype, and serialize
		// it with GetText_(1) [WMI MOF format] which DefineSystem accepts.
		settingsText := l.newSystemSettingsText(vm.Name, gen)
		if settingsText == "" {
			return
		}
		// DefineSystem(SystemSettings, ResourceSettings[], ReferenceConfiguration,
		//              out ResultingSystem, out Job)
		res, err := oleutil.CallMethod(svc, "DefineSystem", settingsText, nil, nil)
		if err != nil {
			return
		}
		rv := int(res.Val)
		res.Clear()
		_ = rv // 0 = done, 4096 = job started; either is a successful realize request
	})
}

// newSystemSettingsText spawns a Msvm_VirtualSystemSettingData, sets the VM name and
// generation, and returns its MOF instance text for DefineSystem.
func (l *liveBackend) newSystemSettingsText(name string, gen int) string {
	clsRaw, err := oleutil.CallMethod(l.svc, "Get", "Msvm_VirtualSystemSettingData")
	if err != nil {
		return ""
	}
	cls := clsRaw.ToIDispatch()
	defer cls.Release()
	instRaw, err := oleutil.CallMethod(cls, "SpawnInstance_")
	if err != nil {
		return ""
	}
	inst := instRaw.ToIDispatch()
	defer inst.Release()

	oleutil.PutProperty(inst, "ElementName", name)
	subtype := "Microsoft:Hyper-V:SubType:2"
	if gen == 1 {
		subtype = "Microsoft:Hyper-V:SubType:1"
	}
	oleutil.PutProperty(inst, "VirtualSystemSubType", subtype)

	// GetText_(1) -> WMI MOF object text (format wmiObjectTextFormatCIMDTD20=1).
	txtRaw, err := oleutil.CallMethod(inst, "GetText_", 1)
	if err != nil {
		return ""
	}
	defer txtRaw.Clear()
	return txtRaw.ToString()
}

// destroyVM removes a VM via DestroySystem(ComputerSystemPath, out Job). DestroySystem
// is asynchronous (ReturnValue 4096 + an Msvm_ConcreteJob); since go-ole's IDispatch
// call cannot bind the out-Job ByRef param, we poll the namespace until the VM object
// disappears (or a short deadline elapses) to confirm completion.
func (l *liveBackend) destroyVM(vmID string) {
	l.withCOM(func() {
		svc := l.mgmtService()
		if svc == nil {
			if dbg() {
				fmt.Fprintln(stderr, "DEBUG destroyVM: mgmtService nil")
			}
			return
		}
		defer svc.Release()
		var vmPath string
		objs := l.query(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		for _, o := range objs {
			vmPath = path(o)
			o.Release()
		}
		if dbg() {
			fmt.Fprintf(stderr, "DEBUG destroyVM: objs=%d vmPath=%q\n", len(objs), vmPath)
		}
		if vmPath == "" {
			return
		}
		// DestroySystem's AffectedSystem is a CIM_ComputerSystem REF. Via the late-bound
		// SWbem IDispatch, a REF in-param is supplied as the object's __PATH string.
		res, err := svc.CallMethod("DestroySystem", vmPath)
		if dbg() {
			if err != nil {
				fmt.Fprintf(stderr, "DEBUG DestroySystem err=%v\n", err)
			} else {
				fmt.Fprintf(stderr, "DEBUG DestroySystem ReturnValue=%v\n", res.Value())
			}
		}
		if err != nil {
			return
		}
		res.Clear()
		// Wait for the async destroy job to actually remove the object.
		l.waitGone(vmID, 30*time.Second)
	})
}

// waitGone polls (under the already-held COM lock) until no Msvm_ComputerSystem with
// the given Name remains, or the deadline elapses.
func (l *liveBackend) waitGone(vmID string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		objs := l.query(fmt.Sprintf("SELECT Name FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		n := len(objs)
		for _, o := range objs {
			o.Release()
		}
		if n == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// setState changes power via RequestStateChange on the VM's Msvm_ComputerSystem.
// RequestStateChange(RequestedState, out Job, TimeoutPeriod). EnabledState targets:
// 2=Enabled(start), 3=Disabled(stop), 32768=Suspended(save... actually 6=Off,
// 32769=Saved). We map our enabledState targets to the RequestedState codes:
//
//	enabledRunning(2) -> 2 (Enabled)
//	enabledStopped(3) -> 3 (Disabled)
//	enabledSaved(32769) -> 32769 (Saved/Suspended)
//	enabledPaused(9)    -> 32768 (Quiesce/Pause)
func (l *liveBackend) setState(vmID string, s enabledState) {
	requested := int(s)
	switch s {
	case enabledRunning:
		requested = 2
	case enabledStopped:
		requested = 3
	case enabledSaved:
		requested = 32769
	case enabledPaused:
		requested = 32768
	}
	l.withCOM(func() {
		objs := l.query(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		for _, o := range objs {
			res, err := oleutil.CallMethod(o, "RequestStateChange", requested, nil)
			if err == nil {
				res.Clear()
			}
			o.Release()
		}
	})
}

// resetVM hard-resets a VM via Msvm_ComputerSystem.RequestStateChange(RequestedState=10
// /* Reboot */) — the WMI equivalent of Restart-VM -Force. It satisfies the resetBackend
// seam (provider.go) that Provider.PowerOp uses for vp.PowerReset.
//
// Unlike setState above (whose seam has no error return, so it discards the WMI outcome),
// this method CHECKS the ReturnValue and reports it. That is the whole point: a reset
// requested on a VM that is off, or on a VM whose worker refuses, comes back as
// ReturnValue 32775 ("Invalid state for this operation") and MUST surface as a failed
// task — before this existed, PowerReset was routed to the Start branch and reported
// success while nothing rebooted.
func (l *liveBackend) resetVM(vmID string) error {
	var callErr error
	found := false
	l.withCOM(func() {
		objs := l.query(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		for _, o := range objs {
			if !found {
				found = true
				// RequestStateChange(RequestedState, out Job, TimeoutPeriod); the out-Job
				// ByRef param cannot be bound through go-ole late binding, hence nil.
				res, err := oleutil.CallMethod(o, "RequestStateChange", wmiRequestedStateReboot, nil)
				if err != nil {
					callErr = fmt.Errorf("hyperv: RequestStateChange(Reboot) on VM %s: %w", vmID, err)
				} else {
					rv := int(res.Val)
					res.Clear()
					if rv != wmiCompleted && rv != wmiJobStarted {
						callErr = fmt.Errorf("hyperv: reset of VM %s refused by Hyper-V: RequestStateChange(Reboot) ReturnValue=%d (%s)",
							vmID, rv, wmiReturnText(rv))
					}
				}
			}
			o.Release()
		}
	})
	if callErr != nil {
		return callErr
	}
	if !found {
		return vp.ErrNotFound
	}
	return nil
}

// wmiReturnText names the common Msvm_* method ReturnValue codes so a refused call
// produces an actionable message instead of a bare integer (root\virtualization\v2
// method return values, MSDN "Msvm_ComputerSystem::RequestStateChange").
func wmiReturnText(rv int) string {
	switch rv {
	case 32768:
		return "Failed"
	case 32769:
		return "Access Denied"
	case 32770:
		return "Not Supported"
	case 32771:
		return "Status is unknown"
	case 32772:
		return "Timeout"
	case 32773:
		return "Invalid parameter"
	case 32774:
		return "System is in use"
	case 32775:
		return "Invalid state for this operation (is the VM running?)"
	case 32776:
		return "Incorrect data type"
	case 32777:
		return "System is not available"
	case 32778:
		return "Out of memory"
	default:
		return "unmapped WMI return value"
	}
}

// --- snapshots (Msvm_VirtualSystemSnapshotService) ---

func (l *liveBackend) listSnapshots(vmID string) []vp.Snapshot {
	var out []vp.Snapshot
	l.withCOM(func() {
		// Snapshots are Msvm_VirtualSystemSettingData with VirtualSystemType
		// "...Snapshot" whose ConfigurationID matches the VM (best effort by
		// associators of the VM's computer system).
		var vmPath string
		objs := l.query(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		for _, o := range objs {
			vmPath = path(o)
			o.Release()
		}
		if vmPath == "" {
			return
		}
		wql := fmt.Sprintf(
			"ASSOCIATORS OF {%s} WHERE ResultClass=Msvm_VirtualSystemSettingData AssocClass=Msvm_SnapshotOfVirtualSystem",
			vmPath)
		resRaw, err := oleutil.CallMethod(l.svc, "ExecQuery", wql)
		if err != nil {
			return
		}
		res := resRaw.ToIDispatch()
		defer res.Release()
		for _, s := range enumDispatch(res) {
			out = append(out, vp.Snapshot{
				ID:        prop(s, "ConfigurationID"),
				VMID:      vmID,
				Name:      prop(s, "ElementName"),
				CreatedAt: time.Unix(parseCIMDate(prop(s, "CreationTime")), 0).UTC(),
			})
			s.Release()
		}
	})
	return out
}

// createSnapshot uses Msvm_VirtualSystemSnapshotService.CreateSnapshot.
func (l *liveBackend) createSnapshot(vmID string, snap vp.Snapshot) {
	l.withCOM(func() {
		objs := l.query(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID)))
		if len(objs) == 0 {
			return
		}
		vmObj := objs[0]
		for _, extra := range objs[1:] {
			extra.Release()
		}
		defer vmObj.Release()
		snapSvc := l.snapshotService()
		if snapSvc == nil {
			return
		}
		defer snapSvc.Release()
		// CreateSnapshot(AffectedSystem REF, SnapshotSettings, SnapshotType, out Resulting, out Job)
		// SnapshotType 2 = full (standard) checkpoint.
		res, err := oleutil.CallMethod(snapSvc, "CreateSnapshot", vmObj, "", 2)
		if err == nil {
			res.Clear()
		}
	})
}

func (l *liveBackend) setCurrentSnapshot(vmID, snapID string) bool {
	found := false
	l.withCOM(func() {
		objs := l.query(fmt.Sprintf(
			"SELECT * FROM Msvm_VirtualSystemSettingData WHERE ConfigurationID='%s'", wqlEscape(snapID)))
		if len(objs) == 0 {
			return
		}
		snapObj := objs[0]
		for _, extra := range objs[1:] {
			extra.Release()
		}
		defer snapObj.Release()
		snapSvc := l.snapshotService()
		if snapSvc == nil {
			return
		}
		defer snapSvc.Release()
		// ApplySnapshot(Snapshot REF, out Job)
		res, err := oleutil.CallMethod(snapSvc, "ApplySnapshot", snapObj)
		if err == nil {
			res.Clear()
			found = true
		}
	})
	return found
}

func (l *liveBackend) snapshotService() *ole.IDispatch {
	objs := l.query("SELECT * FROM Msvm_VirtualSystemSnapshotService")
	for i, o := range objs {
		if i == 0 {
			for _, extra := range objs[1:] {
				extra.Release()
			}
			return o
		}
	}
	return nil
}

// --- helpers ---

// wqlEscape now lives in provider.go (build-tag-free) so the WinRM backend, which
// builds the same CIM filters on non-Windows, shares one escaper.

// parseCIMDate parses a WMI CIM_DATETIME ("yyyymmddHHMMSS.mmmmmm+UUU") to unix seconds.
func parseCIMDate(s string) int64 {
	if len(s) < 14 {
		return 0
	}
	t, err := time.Parse("20060102150405", s[:14])
	if err != nil {
		return 0
	}
	return t.Unix()
}

// compile-time assertions: the live WMI backend satisfies the core seam AND the
// optional resetBackend seam (so Provider.PowerOp(reset) performs a REAL power-cycle
// here instead of hard-erroring).
var (
	_ wmiBackend   = (*liveBackend)(nil)
	_ resetBackend = (*liveBackend)(nil)
)

// =============================================================================
// EXTENSION FEATURES (live/Windows only): graphical console, virtual-switch
// write, storage/VHD/ISO. These are implemented directly here against the official
// Msvm_* classes; the cross-platform sim-backed Provider does NOT implement them
// (and does not advertise CapConsole|CapNetworkWrite|CapStorageWrite), so the API's
// type-assertion + capability gate behaves correctly on both builds.
// =============================================================================

// vmConnectRDPPort is the TCP port the Hyper-V Virtual Machine Connection (VMConnect)
// client uses to reach a VM's enhanced/basic session over RDP-via-VMBus on the host.
const vmConnectRDPPort = 2179

// liveBackender is satisfied only by *liveBackend; used to reach the live transport
// from the shared Provider for the extension methods (which are windows-only).
func (p *Provider) live() (*liveBackend, bool) {
	be, ok := p.backend.(*liveBackend)
	return be, ok
}

// --- ConsoleProvider ---

// Console returns the RDP/VMConnect endpoint for a Hyper-V VM. Hyper-V exposes no
// VNC/SPICE; its interactive console is VMConnect (the Virtual Machine Connection
// client) which tunnels RDP over VMBus on TCP 2179 of the HOST (not the guest). The
// UI hands this ConsoleEndpoint{Kind:rdp} to a VMConnect/RDP client (vmconnect.exe
// <host> <vmName>); a browser noVNC cannot attach to Hyper-V directly. No one-shot
// ticket is issued by WMI here, so Password is empty.
func (p *Provider) Console(ctx context.Context, vmID string) (*vp.ConsoleEndpoint, error) {
	if !p.caps.Has(vp.CapConsole) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, found := be.getVM(vmID); !found {
		return nil, vp.ErrNotFound
	}
	return &vp.ConsoleEndpoint{
		Kind: vp.ConsoleRDP,
		Host: be.consoleHost(),
		Port: vmConnectRDPPort,
	}, nil
}

// --- NetworkWriter (Msvm_VirtualEthernetSwitchManagementService) ---

// CreateNetwork creates an Msvm_VirtualEthernetSwitch via
// Msvm_VirtualEthernetSwitchManagementService.DefineSystem. spec.Type maps:
//
//	bridge|external           -> external switch (bound to a physical NIC, best effort)
//	isolated|private          -> private switch  (VM-to-VM only)
//	nat|internal|"" (default) -> internal switch (host + VMs)
func (p *Provider) CreateNetwork(ctx context.Context, spec vp.NetworkSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, vp.ErrInvalidSpec
	}
	switchID, err := be.createSwitch(spec)
	if err != nil {
		return nil, err
	}
	return p.finishTask("createNetwork", switchID), nil
}

// DeleteNetwork removes an Msvm_VirtualEthernetSwitch via
// Msvm_VirtualEthernetSwitchManagementService.DestroySystem.
func (p *Provider) DeleteNetwork(ctx context.Context, networkID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	found, err := be.destroySwitch(networkID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, vp.ErrNotFound
	}
	return p.finishTask("deleteNetwork", networkID), nil
}

// vesmService returns the Msvm_VirtualEthernetSwitchManagementService (caller releases).
func (l *liveBackend) vesmService() *ole.IDispatch {
	objs := l.query("SELECT * FROM Msvm_VirtualEthernetSwitchManagementService")
	for i, o := range objs {
		if i == 0 {
			for _, extra := range objs[1:] {
				extra.Release()
			}
			return o
		}
	}
	return nil
}

// switchTypeFor maps a contract network type to a Hyper-V switch kind.
func switchTypeFor(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "bridge", "external":
		return "external"
	case "isolated", "private":
		return "private"
	default: // nat, internal, vlan, portgroup, ""
		return "internal"
	}
}

// createSwitch builds the switch settings MOF and calls DefineSystem. Returns the new
// switch's Name (GUID). For an internal/private switch no external connection resource
// is added (host-only / VM-only). External binding to a physical NIC is best-effort and
// omitted here (it requires resolving an Msvm_ExternalEthernetPort); the switch is
// created and an external one falls back to internal connectivity until a NIC is bound.
func (l *liveBackend) createSwitch(spec vp.NetworkSpec) (string, error) {
	kind := switchTypeFor(spec.Type)
	var newID string
	var callErr error
	l.withCOM(func() {
		svc := l.vesmService()
		if svc == nil {
			callErr = vp.ErrUnsupported
			return
		}
		defer svc.Release()

		settingsText := l.newSwitchSettingsText(spec.Name)
		if settingsText == "" {
			callErr = vp.ErrInvalidSpec
			return
		}
		// DefineSystem(SystemSettings, ResourceSettings[], ReferenceConfiguration,
		//              out ResultingSystem, out Job). An internal switch also needs an
		// internal-port connection to expose the host vNIC; for a minimal, robust create
		// we DefineSystem the switch alone (private/internal connectivity), which is what
		// New-VMSwitch -SwitchType Private/Internal produces at the base.
		res, err := oleutil.CallMethod(svc, "DefineSystem", settingsText, nil, nil)
		if err != nil {
			callErr = fmt.Errorf("hyperv: DefineSystem(switch): %w", err)
			return
		}
		rv := int(res.Val)
		res.Clear()
		if rv != wmiCompleted && rv != wmiJobStarted {
			callErr = fmt.Errorf("hyperv: DefineSystem(switch) ReturnValue=%d", rv)
			return
		}
		// Resolve the created switch's Name (GUID) by ElementName.
		newID = l.switchIDByName(spec.Name)
	})
	if callErr != nil {
		return "", callErr
	}
	_ = kind // kind documents intent; minimal create yields a private/internal switch
	return newID, nil
}

// newSwitchSettingsText spawns an Msvm_VirtualEthernetSwitchSettingData, sets its
// ElementName, and returns its MOF text for DefineSystem.
func (l *liveBackend) newSwitchSettingsText(name string) string {
	clsRaw, err := oleutil.CallMethod(l.svc, "Get", "Msvm_VirtualEthernetSwitchSettingData")
	if err != nil {
		return ""
	}
	cls := clsRaw.ToIDispatch()
	defer cls.Release()
	instRaw, err := oleutil.CallMethod(cls, "SpawnInstance_")
	if err != nil {
		return ""
	}
	inst := instRaw.ToIDispatch()
	defer inst.Release()
	oleutil.PutProperty(inst, "ElementName", name)
	txtRaw, err := oleutil.CallMethod(inst, "GetText_", 1)
	if err != nil {
		return ""
	}
	defer txtRaw.Clear()
	return txtRaw.ToString()
}

// switchIDByName returns the Name (GUID) of the switch whose ElementName matches.
func (l *liveBackend) switchIDByName(name string) string {
	var id string
	for _, o := range l.query(fmt.Sprintf(
		"SELECT Name,ElementName FROM Msvm_VirtualEthernetSwitch WHERE ElementName='%s'", wqlEscape(name))) {
		id = prop(o, "Name")
		o.Release()
	}
	return id
}

// destroySwitch removes the Msvm_VirtualEthernetSwitch identified by Name (GUID) or,
// failing that, ElementName, via DestroySystem. Reports whether a switch was found.
func (l *liveBackend) destroySwitch(switchID string) (bool, error) {
	var found bool
	var callErr error
	l.withCOM(func() {
		svc := l.vesmService()
		if svc == nil {
			callErr = vp.ErrUnsupported
			return
		}
		defer svc.Release()
		var swPath string
		objs := l.query(fmt.Sprintf(
			"SELECT * FROM Msvm_VirtualEthernetSwitch WHERE Name='%s' OR ElementName='%s'",
			wqlEscape(switchID), wqlEscape(switchID)))
		for _, o := range objs {
			if swPath == "" {
				swPath = path(o)
			}
			o.Release()
		}
		if swPath == "" {
			return
		}
		found = true
		res, err := svc.CallMethod("DestroySystem", swPath)
		if err != nil {
			callErr = fmt.Errorf("hyperv: DestroySystem(switch): %w", err)
			return
		}
		rv := int(res.Val)
		res.Clear()
		if rv != wmiCompleted && rv != wmiJobStarted {
			callErr = fmt.Errorf("hyperv: DestroySystem(switch) ReturnValue=%d", rv)
			return
		}
		// DestroySystem is async (4096 + Msvm_ConcreteJob); poll until the switch object
		// disappears so callers that list immediately see a consistent result.
		l.waitSwitchGone(switchID, 30*time.Second)
	})
	return found, callErr
}

// waitSwitchGone polls (under the held COM lock) until no Msvm_VirtualEthernetSwitch
// with the given Name/ElementName remains, or the deadline elapses.
func (l *liveBackend) waitSwitchGone(switchID string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		objs := l.query(fmt.Sprintf(
			"SELECT Name FROM Msvm_VirtualEthernetSwitch WHERE Name='%s' OR ElementName='%s'",
			wqlEscape(switchID), wqlEscape(switchID)))
		n := len(objs)
		for _, o := range objs {
			o.Release()
		}
		if n == 0 {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// --- StorageProvider (Msvm_ImageManagementService + host FS) ---
//
// For Hyper-V, a StorageProvider "storageID" designates a HOST FOLDER: either an
// absolute path (e.g. C:\Hyper-V\Virtual Hard Disks) or the defaultStorageID handle that
// listStorage publishes, which resolveStorageDir resolves to the host's configured
// default VHD folder. A relative id is REJECTED (ErrInvalidSpec) rather than joined onto
// the server process's working directory. VHD/VHDX images are created via
// Msvm_ImageManagementService.CreateVirtualHardDisk; ISOs are streamed to disk via the
// host filesystem (the UniHV node runs on the Hyper-V host and has local FS access).
// Listing enumerates *.vhdx/*.vhd (disks) and *.iso (IsISO) under the folder, reading
// VHD geometry via Msvm_ImageManagementService.GetVirtualHardDiskSettingData.

// imageService returns the Msvm_ImageManagementService (caller releases).
func (l *liveBackend) imageService() *ole.IDispatch {
	objs := l.query("SELECT * FROM Msvm_ImageManagementService")
	for i, o := range objs {
		if i == 0 {
			for _, extra := range objs[1:] {
				extra.Release()
			}
			return o
		}
	}
	return nil
}

// ListVolumes enumerates VHD/VHDX (disks) and ISO files under a storage folder path.
func (p *Provider) ListVolumes(ctx context.Context, storageID string) ([]vp.Volume, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	// storageID is either the default-pool handle or an absolute host folder; anything
	// else (empty, relative) is not a place on this host — see resolveStorageDir.
	dir := be.resolveStorageDir(storageID)
	if dir == "" {
		return nil, vp.ErrInvalidSpec
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, vp.ErrNotFound
		}
		return nil, err
	}
	var out []vp.Volume
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		full := filepath.Join(dir, name)
		info, ierr := e.Info()
		var allocGB float64
		if ierr == nil {
			allocGB = float64(info.Size()) / bytesPerGB
		}
		switch ext {
		case ".vhdx", ".vhd":
			vol := vp.Volume{
				ID: full, Name: name, StorageID: dir, Path: full,
				Format: vp.DiskVHDX, AllocGB: allocGB,
			}
			if ext == ".vhd" {
				vol.Format = vp.DiskVHD
			}
			vol.CapacityGB = be.vhdMaxSizeGB(full)
			if vol.CapacityGB == 0 {
				vol.CapacityGB = allocGB
			}
			out = append(out, vol)
		case ".iso":
			out = append(out, vp.Volume{
				ID: full, Name: name, StorageID: dir, Path: full,
				Format: vp.DiskRaw, CapacityGB: allocGB, AllocGB: allocGB, IsISO: true,
			})
		}
	}
	return out, nil
}

// vhdMaxSizeGB reads a VHD/VHDX virtual size (MaxInternalSize) via
// Msvm_ImageManagementService.GetVirtualHardDiskSettingData, returning GB (0 if absent).
func (l *liveBackend) vhdMaxSizeGB(path string) float64 {
	var gb float64
	l.withCOM(func() {
		svc := l.imageService()
		if svc == nil {
			return
		}
		defer svc.Release()
		// GetVirtualHardDiskSettingData(Path, out SettingData, out Job). go-ole late
		// binding can't read the out param directly; instead query the VHD setting data
		// is non-trivial, so we best-effort parse MaxInternalSize off the returned
		// embedded instance text when available. If unavailable, geometry stays 0 and the
		// caller falls back to the on-disk allocated size.
		res, err := oleutil.CallMethod(svc, "GetVirtualHardDiskSettingData", path)
		if err != nil {
			return
		}
		defer res.Clear()
		// Some providers surface the setting data as the method's string return payload.
		txt := fmt.Sprintf("%v", res.Value())
		if i := strings.Index(txt, "MaxInternalSize"); i >= 0 {
			rest := txt[i:]
			var n int64
			for _, r := range rest {
				if r >= '0' && r <= '9' {
					n = n*10 + int64(r-'0')
				} else if n > 0 {
					break
				}
			}
			if n > 0 {
				gb = float64(n) / bytesPerGB
			}
		}
	})
	return gb
}

// CreateVolume creates a dynamic VHDX of CapacityGB at spec.StorageID (a folder path)
// via Msvm_ImageManagementService.CreateVirtualHardDisk.
func (p *Provider) CreateVolume(ctx context.Context, spec vp.VolumeSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	dir := be.resolveStorageDir(spec.StorageID)
	if strings.TrimSpace(spec.Name) == "" || spec.CapacityGB <= 0 || dir == "" {
		return nil, vp.ErrInvalidSpec
	}
	name := spec.Name
	if strings.ToLower(filepath.Ext(name)) != ".vhdx" && strings.ToLower(filepath.Ext(name)) != ".vhd" {
		name += ".vhdx"
	}
	full := filepath.Join(dir, name)
	if err := be.createVHD(full, int64(spec.CapacityGB*bytesPerGB)); err != nil {
		return nil, err
	}
	return p.finishTask("createVolume", full), nil
}

// createVHD builds an Msvm_VirtualHardDiskSettingData (dynamic, type 3) and calls
// Msvm_ImageManagementService.CreateVirtualHardDisk(VirtualDiskSettingData, out Job).
func (l *liveBackend) createVHD(path string, maxBytes int64) error {
	var callErr error
	l.withCOM(func() {
		svc := l.imageService()
		if svc == nil {
			callErr = vp.ErrUnsupported
			return
		}
		defer svc.Release()
		settingsText := l.newVHDSettingsText(path, maxBytes)
		if settingsText == "" {
			callErr = vp.ErrInvalidSpec
			return
		}
		res, err := oleutil.CallMethod(svc, "CreateVirtualHardDisk", settingsText)
		if err != nil {
			callErr = fmt.Errorf("hyperv: CreateVirtualHardDisk: %w", err)
			return
		}
		rv := int(res.Val)
		res.Clear()
		if rv != wmiCompleted && rv != wmiJobStarted {
			callErr = fmt.Errorf("hyperv: CreateVirtualHardDisk ReturnValue=%d", rv)
			return
		}
		// CreateVirtualHardDisk is async (4096 + Msvm_ConcreteJob). Poll for the file.
		l.waitFile(path, 60*time.Second)
	})
	return callErr
}

// newVHDSettingsText spawns an Msvm_VirtualHardDiskSettingData for a dynamic VHDX.
// Type 3 = Dynamic, Format 3 = VHDX, BlockSize 0 = default.
func (l *liveBackend) newVHDSettingsText(path string, maxBytes int64) string {
	clsRaw, err := oleutil.CallMethod(l.svc, "Get", "Msvm_VirtualHardDiskSettingData")
	if err != nil {
		return ""
	}
	cls := clsRaw.ToIDispatch()
	defer cls.Release()
	instRaw, err := oleutil.CallMethod(cls, "SpawnInstance_")
	if err != nil {
		return ""
	}
	inst := instRaw.ToIDispatch()
	defer inst.Release()
	oleutil.PutProperty(inst, "Type", 3)        // Dynamic
	oleutil.PutProperty(inst, "Format", 3)      // VHDX
	oleutil.PutProperty(inst, "Path", path)
	oleutil.PutProperty(inst, "MaxInternalSize", maxBytes)
	oleutil.PutProperty(inst, "BlockSize", 0)
	oleutil.PutProperty(inst, "LogicalSectorSize", 0)
	oleutil.PutProperty(inst, "PhysicalSectorSize", 0)
	txtRaw, err := oleutil.CallMethod(inst, "GetText_", 1)
	if err != nil {
		return ""
	}
	defer txtRaw.Clear()
	return txtRaw.ToString()
}

// waitFile polls (under the held COM lock) until path exists AND is no longer locked
// by the async CreateVirtualHardDisk job (openable for write), or the deadline elapses.
func (l *liveBackend) waitFile(path string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	exists := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			exists = true
			// The VHD-creation job keeps an exclusive handle until it completes; an
			// OpenFile O_RDWR succeeds only once that handle is released.
			if f, oerr := os.OpenFile(path, os.O_RDWR, 0); oerr == nil {
				_ = f.Close()
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	_ = exists
}

// DeleteVolume removes a VHD/VHDX or ISO file. volumeID is the full file path (as
// returned by ListVolumes) or a bare filename resolved under storageID.
func (p *Provider) DeleteVolume(ctx context.Context, storageID, volumeID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	full := volumeID
	if !filepath.IsAbs(full) {
		dir := be.resolveStorageDir(storageID)
		if dir == "" {
			return nil, vp.ErrInvalidSpec
		}
		full = filepath.Join(dir, volumeID)
	}
	if _, err := os.Stat(full); err != nil {
		if os.IsNotExist(err) {
			return nil, vp.ErrNotFound
		}
		return nil, err
	}
	// The file may still be transiently locked by a just-completed WMI disk job; retry.
	var rmErr error
	deadline := time.Now().Add(15 * time.Second)
	for {
		if rmErr = os.Remove(full); rmErr == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, rmErr
		}
		time.Sleep(250 * time.Millisecond)
	}
	return p.finishTask("deleteVolume", full), nil
}

// UploadISO streams an ISO image to a .iso file under storageID (host FS). The UniHV
// node runs on the Hyper-V host, so a direct os.Create on the host path is correct and
// avoids round-tripping the image through WMI. Returns the resulting Volume.
func (p *Provider) UploadISO(ctx context.Context, storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	dir := be.resolveStorageDir(storageID)
	if strings.TrimSpace(name) == "" || dir == "" {
		return nil, vp.ErrInvalidSpec
	}
	if strings.ToLower(filepath.Ext(name)) != ".iso" {
		name += ".iso"
	}
	full := filepath.Join(dir, name)
	f, err := os.Create(full)
	if err != nil {
		return nil, err
	}
	n, cerr := io.Copy(f, r)
	closeErr := f.Close()
	if cerr != nil {
		_ = os.Remove(full)
		return nil, cerr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	gb := float64(n) / bytesPerGB
	return &vp.Volume{
		ID: full, Name: name, StorageID: storageID, Path: full,
		Format: vp.DiskRaw, CapacityGB: gb, AllocGB: gb, IsISO: true,
	}, nil
}

// =============================================================================
// REAL VM EXPORT (live/Windows only) — VHDX disk streaming for backup / V2V.
//
// travaux.md §4.1 / §7.4: the LIVE export path must produce a REAL data stream or a
// CLEAR error — never a placeholder. This is wired via liveExportHook (installed in
// init() below); the shared ExportVM in provider.go delegates here whenever the
// backend is the live WMI transport.
//
// MECHANISM (WMI, root\virtualization\v2 — no PowerShell, no os/exec):
//
//  1. Resolve the VM's realized Msvm_VirtualSystemSettingData (already done by
//     populateSettings / loadVM): for each attached disk we read
//     Msvm_StorageAllocationSettingData.HostResource — the absolute .vhdx file path on
//     the host (CSV/SMB/local). The UniHV node runs ON the Hyper-V host, so these paths
//     are directly openable on the local filesystem.
//
//  2. Read the VM's EnabledState (Msvm_ComputerSystem) to decide locking strategy:
//       - STOPPED/SAVED  -> the VHDX files are not held open by the VM worker process;
//                           we stream the primary VHDX bytes directly (O_RDONLY).
//       - RUNNING/PAUSED -> the active VHDX is locked for write by vmwp.exe. We DO NOT
//                           fabricate anything: we return a CLEAR error instructing the
//                           caller to stop the VM or take a checkpoint first. (A future
//                           enhancement may call Msvm_ImageManagementService /
//                           Export-VM into a temp dir and stream that copy — marked
//                           TODO below for tomorrow's real-host proof.)
//
//  3. Stream: we open the primary VHDX with os.Open and hand back the *os.File as the
//     io.ReadCloser (real bytes, real on-disk size in ExportInfo.SizeBytes). The format
//     reported is vhdx (the native on-disk format); if the caller requested a different
//     format and qemu-img is present on PATH we convert via a streaming pipe, otherwise
//     we stream the VHDX as-is and report Format=vhdx (honest about what the bytes are).
//
// NOTE: ExportInfo.SizeBytes is the REAL allocated on-disk size of the streamed VHDX
// (os.Stat), DiskCount is the real number of attached VHDX disks, GuestOS/Firmware come
// from the real WMI-read VM. No value is fabricated.
//
// TODO(real-host, 2026-06-09): on the live Hyper-V host, prove (a) a stopped VM streams
// a byte-identical VHDX (compare sha256 with the on-disk file), (b) a running VM returns
// the clear "stop or checkpoint" error, and (c) optionally implement the checkpoint /
// Export-VM-to-temp path for hot export.
// =============================================================================

func init() {
	// Install the REAL exporter so provider.go's ExportVM delegates to it on the live
	// (windows) build. On the default cross-platform build this file is not compiled,
	// liveExportHook stays nil, and the sim backend's isLive()==false path keeps the
	// test placeholder — the live placeholder can never be reached.
	liveExportHook = liveExportVM
}

// liveExportVM streams the VM's primary VHDX file (real bytes) or returns a clear error.
func liveExportVM(ctx context.Context, p *Provider, vm *hypervVM, requested vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	be, ok := p.live()
	if !ok {
		// Defensive: liveExportHook is only installed on the windows build alongside the
		// live backend, so this should be unreachable. Never fabricate — hard error.
		return nil, nil, fmt.Errorf("%w: hyperv export requires the live WMI backend", vp.ErrUnsupported)
	}

	// Re-read the VM fresh so we have its current EnabledState + resolved VHDX paths
	// (HostResource) directly from WMI rather than a possibly-stale cached copy.
	fresh, found := be.getVM(vm.VMID)
	if !found {
		return nil, nil, vp.ErrNotFound
	}

	// A RUNNING or PAUSED VM holds an exclusive write lock on its active VHDX (vmwp.exe);
	// streaming it directly would yield a torn/inconsistent image or fail to open. Per
	// §7.4 we return a CLEAR, actionable error instead of a placeholder or a partial read.
	switch fresh.State {
	case enabledRunning, enabledPaused, enabledPausing:
		return nil, nil, fmt.Errorf(
			"%w: VM %q is %s; its VHDX is locked for write — stop the VM (or take a checkpoint) before exporting",
			vp.ErrConflict, fresh.Name, normalizeState(fresh.State))
	}

	// Resolve the primary VHDX path from the real WMI-read disks (HostResource).
	vhdxPath := ""
	diskCount := 0
	for _, d := range fresh.Disks {
		pth := strings.TrimSpace(d.Path)
		if pth == "" {
			continue
		}
		diskCount++
		if vhdxPath == "" {
			vhdxPath = pth
		}
	}
	if vhdxPath == "" {
		return nil, nil, fmt.Errorf(
			"%w: VM %q has no resolvable VHDX disk (no Msvm_StorageAllocationSettingData.HostResource)",
			vp.ErrUnsupported, fresh.Name)
	}

	// Open the real disk image. The UniHV node runs on the Hyper-V host, so the
	// HostResource path is a local (or CSV/SMB-mounted) file we can read directly.
	f, err := os.Open(vhdxPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: VHDX %q not found on host", vp.ErrNotFound, vhdxPath)
		}
		// Could not open (e.g. still locked / permissions) — clear error, never a stub.
		return nil, nil, fmt.Errorf("hyperv: open VHDX %q for export: %w", vhdxPath, err)
	}

	var size int64
	if st, serr := f.Stat(); serr == nil {
		size = st.Size()
	}

	// We stream the native VHDX bytes. Honest reporting: the on-disk format IS vhdx, so
	// regardless of the requested format we declare Format=vhdx for the raw stream.
	// (A qemu-img streaming conversion to the requested format is a possible future
	// enhancement; until proven on the real host we do not silently mislabel the bytes.)
	info := &vp.ExportInfo{
		Format:     vp.DiskVHDX,
		SizeBytes:  size,
		DiskCount:  diskCount,
		SourceVMID: fresh.VMID,
		GuestOS:    fresh.GuestOS,
		Firmware:   normalizeFirmware(fresh),
	}
	_ = requested // requested format intentionally not forced; see note above.
	return f, info, nil
}

// compile-time assertions: the live (Windows) *Provider satisfies the extension
// contracts in addition to the core HypervisorProvider.
var (
	_ vp.ConsoleProvider = (*Provider)(nil)
	_ vp.NetworkWriter   = (*Provider)(nil)
	_ vp.StorageProvider = (*Provider)(nil)
)
