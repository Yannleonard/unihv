//go:build windows

// Native Hyper-V console (windows-only). Hyper-V's interactive console is NOT
// ordinary RDP: VMConnect tunnels RDP-over-VMBus on TCP 2179 with a proprietary
// pre-connection blob (the VM GUID), so a browser/guacd FreeRDP client CANNOT
// attach to it (see live_windows.go Console(), which only yields an endpoint for
// the desktop vmconnect.exe). To give the browser a real console WITHOUT guest
// networking, RDP-enabled guests, or credentials, we implement the framebuffer +
// typed-input path directly against the official Msvm_* classes:
//
//	Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage
//	                                          -> raw RGB565 framebuffer snapshot
//	Msvm_Keyboard.PressKey / ReleaseKey / TypeCtrlAltDel
//	                                          -> synthetic keyboard input
//	Msvm_SyntheticMouse.SetAbsolutePosition / SetButtonState
//	                                          -> absolute pointer input (present only
//	                                             when the guest has the synthetic mouse)
//	Msvm_VideoHead.Current{Horizontal,Vertical}Resolution
//	                                          -> guest screen size, to scale the pointer
//
// This is the NativeConsoleProvider contract the API's console handler
// (server/internal/api/console.go serveNativeConsole) already drives at 2 fps.
// Everything here returns REAL pixels/real WMI results or a CLEAR error — never a
// mock frame or a silently-dropped input.
package hyperv

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unsafe"

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// compile-time assertion: the live-backed Provider satisfies NativeConsoleProvider.
// (The sim-backed Provider does NOT — it never advertises CapNativeConsole — so the
// API's type assertion + cap gate route only live Hyper-V through this path.)
var _ vp.NativeConsoleProvider = (*Provider)(nil)

// --- console handle cache ---
//
// A console session is a LOOP: the handler asks for a frame several times a second and
// issues one WMI call per keystroke (two per typed character: press + release) and per
// pointer move. On the customer's Windows Server 2022 host the only irreducible cost in
// that loop is GetVirtualSystemThumbnailImage itself, measured at ~135 ms for a
// 1024x768 thumbnail. Everything AROUND it was pure re-resolution work, redone on every
// single operation:
//
//	getVM                  -> Msvm_ComputerSystem + the full per-VM scan (10+ queries:
//	                          setting data, processor/memory/storage/NIC associators,
//	                          Msvm_KvpExchangeComponent, ...)
//	vmSettingsData         -> Msvm_VirtualSystemSettingData          (1 query)
//	mgmtService            -> Msvm_VirtualSystemManagementService    (1 query)
//	assocDevice            -> Msvm_ComputerSystem + ASSOCIATORS OF   (2 queries)
//	videoResolutionLocked  -> Msvm_VideoHead                         (1 query)
//
// Those resolutions are stable for the life of a console session, so they are cached
// per (backend, VM) here. What is NOT cached is the framebuffer: every frame is a fresh
// GetVirtualSystemThumbnailImage capture. This cache removes lookups around the capture,
// never a pixel — a frame that could not be captured is still an error, never a replay
// of the previous one.
//
// Staleness is handled two ways, because a VM can be restarted, destroyed and re-created,
// or have its devices changed under us:
//
//  1. a short TTL bounds how long any cached value can be wrong, and
//  2. a WMI call that fails AT THE COM LEVEL drops the handles it used, so the next call
//     re-resolves from WMI instead of retrying a dead object.

const (
	// consoleHandleTTL bounds the reuse of a resolved console handle. Short enough that a
	// VM which was re-created, or whose devices changed, is picked up within a handful of
	// frames; long enough that a 2-10 fps loop re-resolves once every few hundred
	// operations instead of on every one.
	consoleHandleTTL = 15 * time.Second

	// consoleVideoTTL bounds the cached guest screen size (Msvm_VideoHead). It is much
	// shorter than consoleHandleTTL because the guest can change its display mode at any
	// moment and this value is what SCALES the operator's click onto the guest screen: a
	// stale value puts the pointer in the wrong place. Two seconds stops a stream of
	// pointer moves from re-querying Msvm_VideoHead for every move, while keeping the
	// mis-scaling window after a guest mode change down to a blink.
	consoleVideoTTL = 2 * time.Second
)

// cachedCOM is one cached COM object and the instant it was resolved. The cache owns
// exactly ONE reference to obj; a borrower takes its own with AddRef and Releases it when
// done, so evicting a handle can never free an object a call is still using.
type cachedCOM struct {
	obj *ole.IDispatch
	at  time.Time
}

// consoleVMHandles is everything the console path resolves for ONE VM.
type consoleVMHandles struct {
	// guid is the authoritative Msvm_ComputerSystem.Name that getVM resolved — and the
	// proof the VM existed at guidAt. "" means "not resolved yet / expired".
	guid   string
	guidAt time.Time

	// settingsPath is the __PATH of the VM's realized Msvm_VirtualSystemSettingData, the
	// REF in-param of GetVirtualSystemThumbnailImage. A plain string: no COM reference.
	settingsPath string
	settingsAt   time.Time

	// devices holds the VM's input devices keyed by WMI class name: "Msvm_Keyboard" and
	// "Msvm_SyntheticMouse".
	devices map[string]*cachedCOM

	// videoW/videoH is the guest's screen size read from Msvm_VideoHead.
	videoW, videoH int
	videoAt        time.Time
}

// consoleCache is one liveBackend's console cache. Its mutex is a LEAF lock: everything
// done under it touches Go memory and COM AddRef/Release only — never another lock, never
// a WMI round trip — so it can be taken both inside and outside the backend's COM lock
// with no ordering hazard.
type consoleCache struct {
	mu sync.Mutex

	// svc is the host's single Msvm_VirtualSystemManagementService (per host, not per VM).
	svc cachedCOM

	vms map[string]*consoleVMHandles
}

// consoleCaches maps a live backend to its console cache, keyed by the backend pointer.
// Two mechanisms bound it, and BOTH are needed:
//   - sweep releases handles that aged past their TTL, but it only runs when a new console
//     operation arrives on that same backend — it can do nothing for an idle backend;
//   - dropConsoleCache, called from liveBackend.close(), removes the entry and releases
//     what it still holds, which is also what satisfies COM's "release every pointer
//     before CoUninitialize" rule.
var (
	consoleCachesMu sync.Mutex
	consoleCaches   = map[*liveBackend]*consoleCache{}
)

func (l *liveBackend) consoleCache() *consoleCache {
	consoleCachesMu.Lock()
	defer consoleCachesMu.Unlock()
	c := consoleCaches[l]
	if c == nil {
		c = &consoleCache{vms: map[string]*consoleVMHandles{}}
		consoleCaches[l] = c
	}
	return c
}

// dropConsoleCache removes a backend's console cache and releases every COM reference it
// still owns. liveBackend.close() MUST call it before CoUninitialize: COM requires all
// interface pointers to be released first, and this cache holds AddRef'd
// Msvm_VirtualSystemManagementService / Msvm_Keyboard / Msvm_SyntheticMouse proxies.
//
// It also bounds the map itself. sweep() only ever runs when a NEW console operation
// arrives on the SAME backend, so a backend that is consoled once and then goes idle — or
// is closed — would keep both its entry and those proxies forever. That is invisible on
// the outbound agent (one backend for the process lifetime) but accumulates on a
// Windows-hosted server, where a hypervisor connection can be rebuilt many times.
func dropConsoleCache(l *liveBackend) {
	consoleCachesMu.Lock()
	c := consoleCaches[l]
	delete(consoleCaches, l)
	consoleCachesMu.Unlock()
	if c == nil {
		return
	}
	// Collect under the cache lock, release outside it: Release is a COM call and the
	// cache mutex is documented as a leaf lock.
	var stale []*ole.IDispatch
	c.mu.Lock()
	if c.svc.obj != nil {
		stale = append(stale, c.svc.obj)
		c.svc = cachedCOM{}
	}
	for _, e := range c.vms {
		for _, d := range e.devices {
			if d != nil && d.obj != nil {
				stale = append(stale, d.obj)
			}
		}
		e.devices = nil
	}
	c.vms = map[string]*consoleVMHandles{}
	c.mu.Unlock()
	for _, o := range stale {
		o.Release()
	}
}

// consoleKey normalizes a VM id into a cache key. WQL's '=' is case-INsensitive, so
// Msvm_ComputerSystem.Name can come back in a different case than the id we queried with;
// lower-casing keeps the pre-resolution key (the caller's id) and the post-resolution key
// (the WMI GUID) pointing at the same entry.
func consoleKey(vmID string) string { return strings.ToLower(strings.TrimSpace(vmID)) }

// entryLocked returns the VM's handle set, creating it on demand. Caller holds c.mu.
func (c *consoleCache) entryLocked(vmID string) *consoleVMHandles {
	k := consoleKey(vmID)
	e := c.vms[k]
	if e == nil {
		e = &consoleVMHandles{devices: map[string]*cachedCOM{}}
		c.vms[k] = e
	}
	return e
}

// lookupGUID returns the cached authoritative VM GUID, or "" when absent/expired.
func (c *consoleCache) lookupGUID(vmID string, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.vms[consoleKey(vmID)]
	if e == nil || e.guid == "" || now.Sub(e.guidAt) > consoleHandleTTL {
		return ""
	}
	return e.guid
}

func (c *consoleCache) putGUID(vmID, guid string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entryLocked(vmID)
	e.guid, e.guidAt = guid, now
}

// lookupSettingsPath returns the cached Msvm_VirtualSystemSettingData __PATH, or "".
func (c *consoleCache) lookupSettingsPath(vmID string, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.vms[consoleKey(vmID)]
	if e == nil || e.settingsPath == "" || now.Sub(e.settingsAt) > consoleHandleTTL {
		return ""
	}
	return e.settingsPath
}

func (c *consoleCache) putSettingsPath(vmID, settingsPath string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entryLocked(vmID)
	e.settingsPath, e.settingsAt = settingsPath, now
}

func (c *consoleCache) dropSettingsPath(vmID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.vms[consoleKey(vmID)]; e != nil {
		e.settingsPath, e.settingsAt = "", time.Time{}
	}
}

// borrowSvc returns the cached Msvm_VirtualSystemManagementService with a reference the
// caller MUST Release, or nil when nothing usable is cached.
func (c *consoleCache) borrowSvc(now time.Time) *ole.IDispatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.svc.obj == nil || now.Sub(c.svc.at) > consoleHandleTTL {
		return nil
	}
	c.svc.obj.AddRef()
	return c.svc.obj
}

// putSvc caches svc. The cache takes its OWN reference (AddRef), so the caller keeps and
// releases the reference it already holds exactly as if nothing had been cached.
func (c *consoleCache) putSvc(svc *ole.IDispatch, now time.Time) {
	svc.AddRef()
	c.mu.Lock()
	old := c.svc.obj
	c.svc = cachedCOM{obj: svc, at: now}
	c.mu.Unlock()
	if old != nil {
		old.Release() // the cache's previous reference
	}
}

// dropSvc evicts the management service and releases the cache's reference. A caller still
// using the object keeps it alive through its own borrowed reference.
func (c *consoleCache) dropSvc() {
	c.mu.Lock()
	old := c.svc.obj
	c.svc = cachedCOM{}
	c.mu.Unlock()
	if old != nil {
		old.Release()
	}
}

// borrowDevice returns a cached device object of the given WMI class with a reference the
// caller MUST Release, or nil when nothing usable is cached.
func (c *consoleCache) borrowDevice(vmID, class string, now time.Time) *ole.IDispatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.vms[consoleKey(vmID)]
	if e == nil {
		return nil
	}
	d := e.devices[class]
	if d == nil || d.obj == nil || now.Sub(d.at) > consoleHandleTTL {
		return nil
	}
	d.obj.AddRef()
	return d.obj
}

// putDevice caches a device object; the cache takes its own reference (see putSvc).
func (c *consoleCache) putDevice(vmID, class string, obj *ole.IDispatch, now time.Time) {
	obj.AddRef()
	c.mu.Lock()
	e := c.entryLocked(vmID)
	old := e.devices[class]
	e.devices[class] = &cachedCOM{obj: obj, at: now}
	c.mu.Unlock()
	if old != nil && old.obj != nil {
		old.obj.Release()
	}
}

// dropDevice evicts one device handle and releases the cache's reference to it.
func (c *consoleCache) dropDevice(vmID, class string) {
	c.mu.Lock()
	var old *cachedCOM
	if e := c.vms[consoleKey(vmID)]; e != nil {
		old = e.devices[class]
		delete(e.devices, class)
	}
	c.mu.Unlock()
	if old != nil && old.obj != nil {
		old.obj.Release()
	}
}

// lookupVideo returns the cached guest screen size, or (0,0) when absent/expired.
func (c *consoleCache) lookupVideo(vmID string, now time.Time) (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.vms[consoleKey(vmID)]
	if e == nil || e.videoW <= 0 || e.videoH <= 0 || now.Sub(e.videoAt) > consoleVideoTTL {
		return 0, 0
	}
	return e.videoW, e.videoH
}

func (c *consoleCache) putVideo(vmID string, w, h int, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entryLocked(vmID)
	e.videoW, e.videoH, e.videoAt = w, h, now
}

// dropVM forgets EVERYTHING cached for one VM — identity, setting-data path, input
// devices, screen size — and releases the cache's COM references. Used when a WMI call
// fails at the COM level, i.e. when the cached objects themselves are the suspects.
func (c *consoleCache) dropVM(vmID string) {
	k := consoleKey(vmID)
	c.mu.Lock()
	e := c.vms[k]
	delete(c.vms, k)
	c.mu.Unlock()
	if e == nil {
		return
	}
	for _, d := range e.devices {
		if d.obj != nil {
			d.obj.Release()
		}
	}
}

// sweep releases every handle that has aged past its TTL and forgets VMs with nothing
// cached left. It runs on every console entry point (consoleVMID), which is what gives the
// COM references of a finished session back to the host instead of pinning them: a
// keyboard, a synthetic mouse and the management service per consoled VM is small, but on
// a host that is consoled all day it must not accumulate.
func (c *consoleCache) sweep(now time.Time) {
	var stale []*ole.IDispatch
	c.mu.Lock()
	if c.svc.obj != nil && now.Sub(c.svc.at) > consoleHandleTTL {
		stale = append(stale, c.svc.obj)
		c.svc = cachedCOM{}
	}
	for k, e := range c.vms {
		for class, d := range e.devices {
			if now.Sub(d.at) > consoleHandleTTL {
				if d.obj != nil {
					stale = append(stale, d.obj)
				}
				delete(e.devices, class)
			}
		}
		if e.settingsPath != "" && now.Sub(e.settingsAt) > consoleHandleTTL {
			e.settingsPath, e.settingsAt = "", time.Time{}
		}
		if e.guid != "" && now.Sub(e.guidAt) > consoleHandleTTL {
			e.guid, e.guidAt = "", time.Time{}
		}
		if e.videoW != 0 && now.Sub(e.videoAt) > consoleVideoTTL {
			e.videoW, e.videoH, e.videoAt = 0, 0, time.Time{}
		}
		if len(e.devices) == 0 && e.settingsPath == "" && e.guid == "" && e.videoW == 0 {
			delete(c.vms, k)
		}
	}
	c.mu.Unlock()
	// Released outside the lock: Release is a COM call, and c.mu must stay a leaf.
	for _, o := range stale {
		o.Release()
	}
}

// consoleVMID resolves the console target to its AUTHORITATIVE Hyper-V VM GUID and
// checks the capability + backend gates once for every console entry point. The id is
// additionally required to look like a GUID before it reaches a WQL filter.
//
// The getVM behind that resolution is the single most expensive call on the console path
// (it runs the whole per-VM scan), so the resolved GUID is cached for consoleHandleTTL.
// The cached GUID is ALSO the "this VM exists" answer, so a VM destroyed mid-session is
// reported as ErrNotFound only once the entry expires; until then its first real WMI call
// fails and the operator gets that error. Nothing is fabricated either way — no frame and
// no input is ever reported as delivered because a cache entry was still warm.
func (p *Provider) consoleVMID(vmID string) (*liveBackend, string, error) {
	if !p.caps.Has(vp.CapNativeConsole) {
		return nil, "", vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, "", vp.ErrUnsupported
	}
	cache := be.consoleCache()
	now := time.Now()
	cache.sweep(now)
	if guid := cache.lookupGUID(vmID, now); guid != "" {
		return be, guid, nil
	}
	vm, found := be.getVM(vmID)
	if !found {
		return nil, "", vp.ErrNotFound
	}
	if !safeVMID.MatchString(vm.VMID) {
		return nil, "", fmt.Errorf("hyperv console: refusing non-GUID VM id %q", vm.VMID)
	}
	cache.putGUID(vmID, vm.VMID, now)
	return be, vm.VMID, nil
}

// NativeConsoleFrame returns a real framebuffer snapshot of the VM as PNG, produced
// by Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage. The method
// returns a raw RGB565 (16-bpp little-endian) buffer of WidthPixels*HeightPixels*2
// bytes, which we decode to RGBA and encode as PNG for the browser. Requested size is
// clamped by the caller (320..1280 x 240..1024).
//
// The setting-data path and the management service come from the console cache, so a
// steady-state frame costs ONE WMI round trip: the thumbnail itself.
func (p *Provider) NativeConsoleFrame(ctx context.Context, vmID string, width, height int) (*vp.NativeConsoleFrame, error) {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return nil, err
	}
	vmID = guid
	cache := be.consoleCache()

	var raw []byte
	var callErr error
	be.withCOM(func() {
		now := time.Now()
		settingsPath, pathErr := be.consoleSettingsPath(cache, vmID, now)
		if pathErr != nil {
			callErr = pathErr
			return
		}
		svc := be.consoleMgmtService(cache, now)
		if svc == nil {
			callErr = fmt.Errorf("hyperv console: Msvm_VirtualSystemManagementService unavailable")
			return
		}
		defer svc.Release()

		// Clamp the request to what the guest's video head can actually serve.
		//
		// GetVirtualSystemThumbnailImage refuses to magnify: measured against a real host,
		// a guest at 640x400 answers 800x400, 1024x400 and 640x1080, but rejects 641x401,
		// 800x600 and 1024x768 with ReturnValue 32775. The rule is that the request may
		// exceed the guest resolution on AT MOST ONE axis. A Linux guest sitting at 640x400
		// therefore failed every single frame while the UI asked for a fixed 1024x768, and
		// the operator was told "the VM may be off or saved" about a VM that had been
		// running for an hour.
		//
		// Clamping to the guest's own resolution satisfies the rule on both axes and is
		// also the cheapest capture — asking for more pixels than the guest has costs time
		// and invents nothing. The frame carries the size actually captured, and the
		// browser sizes its canvas from that.
		if gw, gh := be.consoleVideoResolution(cache, vmID, now); gw > 0 && gh > 0 {
			if width > gw {
				width = gw
			}
			if height > gh {
				height = gh
			}
		}

		// GetVirtualSystemThumbnailImage(TargetSystem REF, WidthPixels, HeightPixels,
		//                                out ImageData uint8[])
		// TargetSystem is the VM's Msvm_VirtualSystemSettingData (NOT its ComputerSystem).
		// Like DestroySystem's AffectedSystem, it is a REF in-param: via the late-bound
		// SWbem IDispatch it MUST be supplied as the object's __PATH string, not as the
		// SWbemObject itself (go-ole would marshal that as a by-value VT_DISPATCH, which
		// WMI rejects for a reference parameter). That __PATH is exactly what the cache
		// holds, which is why a cached frame needs no setting-data query at all.
		var imageOut ole.VARIANT
		ole.VariantInit(&imageOut)
		defer imageOut.Clear()
		res, err := oleutil.CallMethod(svc, "GetVirtualSystemThumbnailImage", settingsPath, width, height, &imageOut)
		if err != nil {
			// The call did not even reach the provider: the management service object we
			// used is suspect (VMMS restarted, DCOM connection dropped). Drop it and the
			// VM's handles so the next frame re-resolves everything from WMI.
			cache.dropVM(vmID)
			cache.dropSvc()
			callErr = fmt.Errorf("hyperv console: GetVirtualSystemThumbnailImage: %w", err)
			return
		}
		rc := int(res.Val)
		res.Clear()
		if rc != wmiCompleted {
			// A non-zero return (commonly 32768 "Failed") means the VM has no active
			// video surface — e.g. it is Off/Saved so there is no framebuffer to grab.
			// It is ALSO what a setting-data path that no longer resolves looks like
			// (VM destroyed and re-created), and the two are not distinguishable here, so
			// the cached path is dropped: the off-VM case then pays one extra
			// Msvm_VirtualSystemSettingData query per frame, and the re-created-VM case
			// recovers on the very next frame instead of failing until the TTL expires.
			cache.dropSettingsPath(vmID)
			// Report what Hyper-V actually said. The old text asserted "the VM may be off
			// or saved" for every non-zero return, which sent an operator hunting a
			// powered-off VM when the real cause was a request larger than the guest's
			// video head on both axes (ReturnValue 32775) — on a VM that had been running
			// for an hour. The requested size is included because it is the input most
			// likely to be at fault.
			gw, gh := be.consoleVideoResolution(cache, vmID, now)
			callErr = fmt.Errorf("hyperv console: GetVirtualSystemThumbnailImage(%dx%d) returned %d (%s); guest video head reports %dx%d — the VM may be off or saved, or have no active display",
				width, height, rc, wmiReturnText(rc), gw, gh)
			return
		}
		raw, callErr = variantByteArray(&imageOut)
	})
	if callErr != nil {
		return nil, callErr
	}
	// ImageData carries a 4-byte big-endian length prefix ahead of the pixels; the old
	// >= check accepted it and then decoded from offset 0, shifting the picture by two
	// pixels. rgb565Payload strips it (console_pixels.go).
	pixels, err := rgb565Payload(raw, width, height)
	if err != nil {
		return nil, err
	}

	png565, err := rgb565ToPNG(pixels, width, height)
	if err != nil {
		return nil, fmt.Errorf("hyperv console: encode frame: %w", err)
	}
	return &vp.NativeConsoleFrame{MIMEType: "image/png", Width: width, Height: height, Data: png565}, nil
}

// NativeConsoleKey injects a single key press/release via Msvm_Keyboard.PressKey /
// ReleaseKey. keyCode is a Windows Virtual-Key code (VK_*); the API's console handler
// bounds it to 1..255 before calling.
func (p *Provider) NativeConsoleKey(ctx context.Context, vmID string, keyCode uint32, down bool) error {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return err
	}
	method := "ReleaseKey"
	if down {
		method = "PressKey"
	}
	return be.keyboardCall(guid, method, int(keyCode))
}

// NativeConsoleMouse injects absolute pointer input via the guest's synthetic mouse
// (Msvm_SyntheticMouse.SetAbsolutePosition + SetButtonState). x/y are normalized to
// 0..vp.NativeConsoleAbsMax (see the NativeConsoleProvider contract) and re-scaled here
// to the guest's real screen pixels. The synthetic mouse device is present only when
// the guest has the Hyper-V synthetic pointer (integration services / Gen2 firmware
// console). If it is absent we return a CLEAR error rather than silently dropping the
// input.
func (p *Provider) NativeConsoleMouse(ctx context.Context, vmID string, x, y int, buttons uint8) error {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return err
	}
	return be.mouseInput(guid, x, y, buttons)
}

// NativeConsoleCtrlAltDel sends the secure-attention sequence via
// Msvm_Keyboard.TypeCtrlAltDel (the one input a normal keyboard cannot synthesize).
func (p *Provider) NativeConsoleCtrlAltDel(ctx context.Context, vmID string) error {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return err
	}
	return be.keyboardCall(guid, "TypeCtrlAltDel")
}

// --- cached resolvers (cache hit = no WMI round trip; miss = the query below) ---

// consoleSettingsPath returns the __PATH of the VM's realized
// Msvm_VirtualSystemSettingData — the REF in-param GetVirtualSystemThumbnailImage
// expects. Cached as a STRING, so it holds no COM reference and cannot go dangling; a
// path that stops resolving surfaces as a failed thumbnail call, which drops it. Must be
// called under withCOM.
func (l *liveBackend) consoleSettingsPath(c *consoleCache, vmID string, now time.Time) (string, error) {
	if p := c.lookupSettingsPath(vmID, now); p != "" {
		return p, nil
	}
	settings := l.vmSettingsData(vmID)
	if settings == nil {
		return "", fmt.Errorf("hyperv console: no realized setting data for vm %s", vmID)
	}
	defer settings.Release()
	p := path(settings)
	if p == "" {
		return "", fmt.Errorf("hyperv console: cannot resolve __PATH of the VM setting data for vm %s", vmID)
	}
	c.putSettingsPath(vmID, p, now)
	return p, nil
}

// consoleMgmtService returns the host's Msvm_VirtualSystemManagementService, from the
// cache when one is warm. The caller ALWAYS Releases the returned object (on a hit it owns
// a borrowed reference, on a miss the one mgmtService handed it). Must be called under
// withCOM. Returns nil when the service cannot be resolved.
func (l *liveBackend) consoleMgmtService(c *consoleCache, now time.Time) *ole.IDispatch {
	if svc := c.borrowSvc(now); svc != nil {
		return svc
	}
	svc := l.mgmtService()
	if svc == nil {
		return nil
	}
	c.putSvc(svc, now)
	return svc
}

// consoleDevice returns the VM's device object of the given WMI class (Msvm_Keyboard,
// Msvm_SyntheticMouse), from the cache when one is warm. Caller ALWAYS Releases. Must be
// called under withCOM. Returns nil when the VM has no such device.
func (l *liveBackend) consoleDevice(c *consoleCache, vmID, class string, now time.Time) *ole.IDispatch {
	if dev := c.borrowDevice(vmID, class, now); dev != nil {
		return dev
	}
	dev := l.assocDevice(vmID, class)
	if dev == nil {
		return nil
	}
	c.putDevice(vmID, class, dev, now)
	return dev
}

// consoleVideoResolution returns the guest's current screen size, re-reading Msvm_VideoHead
// only when the cached value is older than consoleVideoTTL. Returns (0,0) when the VM has
// no active display head. Must be called under withCOM.
func (l *liveBackend) consoleVideoResolution(c *consoleCache, vmID string, now time.Time) (int, int) {
	if w, h := c.lookupVideo(vmID, now); w > 0 && h > 0 {
		return w, h
	}
	w, h := l.videoResolutionLocked(vmID)
	if w > 0 && h > 0 {
		c.putVideo(vmID, w, h, now)
	}
	return w, h
}

// --- WMI helpers ---

// vmSettingsData returns the VM's realized Msvm_VirtualSystemSettingData object (caller
// releases). This is the cache-miss path behind consoleSettingsPath. Must be called under
// withCOM.
func (l *liveBackend) vmSettingsData(vmID string) *ole.IDispatch {
	objs := l.query(fmt.Sprintf(
		"SELECT * FROM Msvm_VirtualSystemSettingData WHERE ConfigurationID='%s' AND VirtualSystemType='%s'",
		wqlEscape(vmID), vmTypeRealized))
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

// keyboardCall invokes a method on the VM's associated Msvm_Keyboard (PressKey/ReleaseKey
// with a VK code, or TypeCtrlAltDel with none). The keyboard object comes from the console
// cache: typing a character is press+release, and re-running the two-query ASSOCIATORS OF
// resolution for each half of every character is what made a keystroke cost far more than
// the ~43 ms the WMI call itself takes.
func (l *liveBackend) keyboardCall(vmID, method string, args ...interface{}) error {
	cache := l.consoleCache()
	var callErr error
	l.withCOM(func() {
		kbd := l.consoleDevice(cache, vmID, "Msvm_Keyboard", time.Now())
		if kbd == nil {
			callErr = fmt.Errorf("hyperv console: no synthetic keyboard on vm %s (guest may lack integration services)", vmID)
			return
		}
		defer kbd.Release()
		res, err := oleutil.CallMethod(kbd, method, args...)
		if err != nil {
			// The object did not answer at all — it may be a keyboard whose VM has gone
			// away. Evict it so the next key re-resolves instead of retrying a dead handle.
			// A non-zero ReturnValue below is NOT an eviction: that is a live keyboard
			// refusing the input, and dropping it would re-query WMI for every keystroke.
			cache.dropDevice(vmID, "Msvm_Keyboard")
			callErr = fmt.Errorf("hyperv console: Msvm_Keyboard.%s: %w", method, err)
			return
		}
		rc := int(res.Val)
		res.Clear()
		if rc != wmiCompleted && rc != wmiJobStarted {
			callErr = fmt.Errorf("hyperv console: Msvm_Keyboard.%s returned %d", method, rc)
		}
	})
	return callErr
}

// mouseInput drives the guest's synthetic mouse: absolute position then button state.
// x/y arrive normalized to 0..vp.NativeConsoleAbsMax and are expanded to the guest's
// CURRENT screen pixels, because SetAbsolutePosition takes guest-screen pixels ("the
// new position of the mouse cursor, in pixels" per the root\virtualization\v2 MOF)
// while the frame the operator clicks on is a scaled thumbnail. Both the device and the
// screen size come from the console cache so a stream of pointer moves issues only the
// four Msvm_SyntheticMouse method calls, not three lookup queries on top of them.
func (l *liveBackend) mouseInput(vmID string, x, y int, buttons uint8) error {
	cache := l.consoleCache()
	var callErr error
	l.withCOM(func() {
		now := time.Now()
		// The class is Msvm_SyntheticMouse; there is no Msvm_Mouse in
		// root\virtualization\v2 (an earlier revision looked up that non-existent class
		// and therefore reported "no synthetic mouse" for every guest).
		ms := l.consoleDevice(cache, vmID, "Msvm_SyntheticMouse", now)
		if ms == nil {
			callErr = fmt.Errorf("hyperv console: no synthetic mouse on vm %s (absolute pointer needs Gen2/integration services)", vmID)
			return
		}
		defer ms.Release()
		sw, sh := l.consoleVideoResolution(cache, vmID, now)
		if sw <= 0 || sh <= 0 {
			callErr = fmt.Errorf("hyperv console: guest video resolution unavailable for vm %s (the VM may be off or have no display head)", vmID)
			return
		}
		px := x * (sw - 1) / vp.NativeConsoleAbsMax
		py := y * (sh - 1) / vp.NativeConsoleAbsMax
		res, err := oleutil.CallMethod(ms, "SetAbsolutePosition", px, py)
		if err != nil {
			cache.dropDevice(vmID, "Msvm_SyntheticMouse")
			callErr = fmt.Errorf("hyperv console: Msvm_SyntheticMouse.SetAbsolutePosition: %w", err)
			return
		}
		res.Clear()
		// SetButtonState takes a 1-BASED ButtonIndex plus an IsDown boolean — not a
		// mask. Buttons are ordered 1=left, 2=right, 3=middle, matching the bits of the
		// caller's mask (bit0=left, bit1=right, bit2=middle).
		for i := 1; i <= 3; i++ {
			down := buttons&(1<<(i-1)) != 0
			resB, err := oleutil.CallMethod(ms, "SetButtonState", i, down)
			if err != nil {
				cache.dropDevice(vmID, "Msvm_SyntheticMouse")
				callErr = fmt.Errorf("hyperv console: Msvm_SyntheticMouse.SetButtonState(%d): %w", i, err)
				return
			}
			resB.Clear()
		}
	})
	return callErr
}

// videoResolutionLocked reads the guest's current screen size from Msvm_VideoHead
// (CurrentHorizontalResolution / CurrentVerticalResolution). Returns (0,0) when the VM
// has no active display head — e.g. it is off or saved. This is the cache-miss path
// behind consoleVideoResolution. Must be called under withCOM.
func (l *liveBackend) videoResolutionLocked(vmID string) (int, int) {
	var w, h int
	for _, o := range l.query(fmt.Sprintf(
		"SELECT CurrentHorizontalResolution,CurrentVerticalResolution FROM Msvm_VideoHead WHERE SystemName='%s'",
		wqlEscape(vmID))) {
		if w == 0 {
			w = int(propInt(o, "CurrentHorizontalResolution"))
			h = int(propInt(o, "CurrentVerticalResolution"))
		}
		o.Release()
	}
	return w, h
}

// assocDevice returns a device object of the given class (e.g. Msvm_Keyboard,
// Msvm_SyntheticMouse) associated with the VM's Msvm_ComputerSystem via
// Msvm_SystemDevice. This is the cache-miss path behind consoleDevice. Must be called
// under withCOM. Caller releases.
func (l *liveBackend) assocDevice(vmID, class string) *ole.IDispatch {
	var vmPath string
	for _, o := range l.query(fmt.Sprintf("SELECT * FROM Msvm_ComputerSystem WHERE Name='%s'", wqlEscape(vmID))) {
		if vmPath == "" {
			vmPath = path(o)
		}
		o.Release()
	}
	if vmPath == "" {
		return nil
	}
	wql := fmt.Sprintf(
		"ASSOCIATORS OF {%s} WHERE ResultClass=%s AssocClass=Msvm_SystemDevice", vmPath, class)
	resRaw, err := oleutil.CallMethod(l.svc, "ExecQuery", wql)
	if err != nil {
		return nil
	}
	res := resRaw.ToIDispatch()
	defer res.Release()
	for i, o := range enumDispatch(res) {
		if i == 0 {
			return o
		}
		o.Release()
	}
	return nil
}

// --- pixel decoding ---

// oleaut32 exposes the two SAFEARRAY locking calls go-ole keeps unexported
// (safeArrayAccessData / safeArrayUnaccessData in its safearray_windows.go). Binding them
// here is what turns a per-byte element walk into a single copy; nothing else in the
// package needs them.
var (
	modOleaut32               = windows.NewLazySystemDLL("oleaut32.dll")
	procSafeArrayAccessData   = modOleaut32.NewProc("SafeArrayAccessData")
	procSafeArrayUnaccessData = modOleaut32.NewProc("SafeArrayUnaccessData")
)

// safeArrayBytes copies a VT_UI1 SAFEARRAY's payload with one memcpy.
//
// SafeArrayAccessData pins the array and hands back a pointer to its data; the pointer is
// valid only until SafeArrayUnaccessData, so the bytes are copied into Go memory
// immediately and the pointer is never retained. The element type is checked first: reading
// a wider element type as bytes would silently produce garbage pixels.
func safeArrayBytes(conv *ole.SafeArrayConversion) ([]byte, error) {
	if conv == nil || conv.Array == nil {
		return nil, fmt.Errorf("hyperv console: nil SAFEARRAY")
	}
	vt, err := conv.GetType()
	if err != nil {
		return nil, fmt.Errorf("hyperv console: SAFEARRAY element type: %w", err)
	}
	if ole.VT(vt) != ole.VT_UI1 {
		return nil, fmt.Errorf("hyperv console: SAFEARRAY holds VT %d, want VT_UI1", vt)
	}
	total, err := conv.TotalElements(0)
	if err != nil {
		return nil, fmt.Errorf("hyperv console: SAFEARRAY length: %w", err)
	}
	if total <= 0 {
		return nil, fmt.Errorf("hyperv console: empty thumbnail SAFEARRAY")
	}
	// data is declared as unsafe.Pointer, not uintptr: SafeArrayAccessData writes the
	// payload address into it, and converting a uintptr back into a pointer afterwards is
	// exactly the pattern go vet rejects (the value would be an untyped integer the GC
	// cannot reason about). The memory it points at is COM-allocated, outside the Go heap,
	// and is copied out before the array is unlocked.
	var data unsafe.Pointer
	hr, _, _ := procSafeArrayAccessData.Call(
		uintptr(unsafe.Pointer(conv.Array)), uintptr(unsafe.Pointer(&data)))
	if hr != 0 || data == nil {
		return nil, fmt.Errorf("hyperv console: SafeArrayAccessData failed (hresult 0x%x)", hr)
	}
	out := make([]byte, total)
	copy(out, unsafe.Slice((*byte)(data), int(total)))
	// Unlock as soon as the copy is done: the data pointer is dead after this call, and
	// leaving a SAFEARRAY locked would keep the frame's 1.5 MB pinned for the caller's
	// lifetime.
	procSafeArrayUnaccessData.Call(uintptr(unsafe.Pointer(conv.Array)))
	return out, nil
}

// variantByteArray extracts a WMI uint8[] out-parameter (a SAFEARRAY VARIANT) into a
// Go byte slice. GetVirtualSystemThumbnailImage returns the framebuffer this way.
//
// An element go-ole decodes to none of the integer types below is an ERROR, not a zero:
// substituting 0 would paint a black pixel byte the hypervisor never sent, and a whole
// frame of them is a plausible-looking black screen — the single worst failure mode for a
// console, because it is indistinguishable from a guest whose display is off.
func variantByteArray(v *ole.VARIANT) ([]byte, error) {
	arr := v.ToArray()
	if arr == nil {
		return nil, fmt.Errorf("hyperv console: thumbnail ImageData is not a SAFEARRAY")
	}
	// Fast path: lock the SAFEARRAY and copy its payload in one memcpy. The generic
	// go-ole conversions walk the array ELEMENT BY ELEMENT — ToValueArray boxes each of
	// the 1.5 million bytes of a 1024x768 frame into an interface{} behind a
	// SafeArrayGetElement call, ToByteArray drops the boxing but keeps the 1.5 million
	// calls. On the customer's 2-vCPU Hyper-V host that walk was a large part of the
	// agent's CPU, and CPU there is what starves the capture itself.
	if out, err := safeArrayBytes(arr); err == nil {
		return out, nil
	}
	// Fall back to the element walk if the array could not be locked, so an unexpected
	// SAFEARRAY shape degrades in speed rather than breaking the console.
	vals := arr.ToValueArray()
	out := make([]byte, 0, len(vals))
	// WMI/COM marshals a uint8[] SAFEARRAY element-by-element; the concrete Go type of
	// each element depends on go-ole's VARIANT decoding (byte==uint8, but a widened
	// integer VARIANT can surface as int16/int32/int). Mask to the low 8 bits.
	for i, e := range vals {
		switch n := e.(type) {
		case byte: // == uint8
			out = append(out, n)
		case int8:
			out = append(out, byte(n))
		case int16:
			out = append(out, byte(n))
		case uint16:
			out = append(out, byte(n))
		case int32:
			out = append(out, byte(n))
		case uint32:
			out = append(out, byte(n))
		case int:
			out = append(out, byte(n))
		default:
			return nil, fmt.Errorf("hyperv console: thumbnail element %d has unexpected type %T — refusing to substitute a pixel byte the host did not send", i, e)
		}
	}
	return out, nil
}

// rgb565ToPNG lives in console_pixels.go (build-tag-free), shared with the WinRM path.
