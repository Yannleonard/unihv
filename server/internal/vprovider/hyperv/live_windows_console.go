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

	ole "github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// compile-time assertion: the live-backed Provider satisfies NativeConsoleProvider.
// (The sim-backed Provider does NOT — it never advertises CapNativeConsole — so the
// API's type assertion + cap gate route only live Hyper-V through this path.)
var _ vp.NativeConsoleProvider = (*Provider)(nil)

// consoleVMID resolves the console target to its AUTHORITATIVE Hyper-V VM GUID and
// checks the capability + backend gates once for every console entry point. The id is
// additionally required to look like a GUID before it reaches a WQL filter.
func (p *Provider) consoleVMID(vmID string) (*liveBackend, string, error) {
	if !p.caps.Has(vp.CapNativeConsole) {
		return nil, "", vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, "", vp.ErrUnsupported
	}
	vm, found := be.getVM(vmID)
	if !found {
		return nil, "", vp.ErrNotFound
	}
	if !safeVMID.MatchString(vm.VMID) {
		return nil, "", fmt.Errorf("hyperv console: refusing non-GUID VM id %q", vm.VMID)
	}
	return be, vm.VMID, nil
}

// NativeConsoleFrame returns a real framebuffer snapshot of the VM as PNG, produced
// by Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage. The method
// returns a raw RGB565 (16-bpp little-endian) buffer of WidthPixels*HeightPixels*2
// bytes, which we decode to RGBA and encode as PNG for the browser. Requested size is
// clamped by the caller (320..1280 x 240..1024).
func (p *Provider) NativeConsoleFrame(ctx context.Context, vmID string, width, height int) (*vp.NativeConsoleFrame, error) {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return nil, err
	}
	vmID = guid

	var raw []byte
	var callErr error
	be.withCOM(func() {
		settings := be.vmSettingsData(vmID)
		if settings == nil {
			callErr = fmt.Errorf("hyperv console: no realized setting data for vm %s", vmID)
			return
		}
		defer settings.Release()
		svc := be.mgmtService()
		if svc == nil {
			callErr = fmt.Errorf("hyperv console: Msvm_VirtualSystemManagementService unavailable")
			return
		}
		defer svc.Release()

		// GetVirtualSystemThumbnailImage(TargetSystem REF, WidthPixels, HeightPixels,
		//                                out ImageData uint8[])
		// TargetSystem is the VM's Msvm_VirtualSystemSettingData (NOT its ComputerSystem).
		// Like DestroySystem's AffectedSystem, it is a REF in-param: via the late-bound
		// SWbem IDispatch it MUST be supplied as the object's __PATH string, not as the
		// SWbemObject itself (go-ole would marshal that as a by-value VT_DISPATCH, which
		// WMI rejects for a reference parameter).
		settingsPath := path(settings)
		if settingsPath == "" {
			callErr = fmt.Errorf("hyperv console: cannot resolve __PATH of the VM setting data for vm %s", vmID)
			return
		}
		var imageOut ole.VARIANT
		ole.VariantInit(&imageOut)
		res, err := oleutil.CallMethod(svc, "GetVirtualSystemThumbnailImage", settingsPath, width, height, &imageOut)
		if err != nil {
			callErr = fmt.Errorf("hyperv console: GetVirtualSystemThumbnailImage: %w", err)
			return
		}
		rc := int(res.Val)
		res.Clear()
		if rc != wmiCompleted {
			// A non-zero return (commonly 32768 "Failed") means the VM has no active
			// video surface — e.g. it is Off/Saved so there is no framebuffer to grab.
			callErr = fmt.Errorf("hyperv console: no framebuffer available (the VM may be off or saved)")
			imageOut.Clear()
			return
		}
		raw = variantByteArray(&imageOut)
		imageOut.Clear()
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

// --- WMI helpers ---

// vmSettingsData returns the VM's realized Msvm_VirtualSystemSettingData object (caller
// releases). This is the REF argument GetVirtualSystemThumbnailImage expects. Must be
// called under withCOM.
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

// keyboardCall resolves the VM's associated Msvm_Keyboard and invokes a method on it
// (PressKey/ReleaseKey with a VK code, or TypeCtrlAltDel with none).
func (l *liveBackend) keyboardCall(vmID, method string, args ...interface{}) error {
	var callErr error
	l.withCOM(func() {
		kbd := l.assocDevice(vmID, "Msvm_Keyboard")
		if kbd == nil {
			callErr = fmt.Errorf("hyperv console: no synthetic keyboard on vm %s (guest may lack integration services)", vmID)
			return
		}
		defer kbd.Release()
		res, err := oleutil.CallMethod(kbd, method, args...)
		if err != nil {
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
// while the frame the operator clicks on is a scaled thumbnail.
func (l *liveBackend) mouseInput(vmID string, x, y int, buttons uint8) error {
	var callErr error
	l.withCOM(func() {
		// The class is Msvm_SyntheticMouse; there is no Msvm_Mouse in
		// root\virtualization\v2 (an earlier revision looked up that non-existent class
		// and therefore reported "no synthetic mouse" for every guest).
		ms := l.assocDevice(vmID, "Msvm_SyntheticMouse")
		if ms == nil {
			callErr = fmt.Errorf("hyperv console: no synthetic mouse on vm %s (absolute pointer needs Gen2/integration services)", vmID)
			return
		}
		defer ms.Release()
		sw, sh := l.videoResolutionLocked(vmID)
		if sw <= 0 || sh <= 0 {
			callErr = fmt.Errorf("hyperv console: guest video resolution unavailable for vm %s (the VM may be off or have no display head)", vmID)
			return
		}
		px := x * (sw - 1) / vp.NativeConsoleAbsMax
		py := y * (sh - 1) / vp.NativeConsoleAbsMax
		res, err := oleutil.CallMethod(ms, "SetAbsolutePosition", px, py)
		if err != nil {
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
// has no active display head — e.g. it is off or saved. Must be called under withCOM.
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
// Msvm_Mouse) associated with the VM's Msvm_ComputerSystem via
// Msvm_SystemDevice. Must be called under withCOM. Caller releases.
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

// variantByteArray extracts a WMI uint8[] out-parameter (a SAFEARRAY VARIANT) into a
// Go byte slice. GetVirtualSystemThumbnailImage returns the framebuffer this way.
func variantByteArray(v *ole.VARIANT) []byte {
	arr := v.ToArray()
	if arr == nil {
		return nil
	}
	vals := arr.ToValueArray()
	out := make([]byte, 0, len(vals))
	// WMI/COM marshals a uint8[] SAFEARRAY element-by-element; the concrete Go type of
	// each element depends on go-ole's VARIANT decoding (byte==uint8, but a widened
	// integer VARIANT can surface as int16/int32/int). Mask to the low 8 bits.
	for _, e := range vals {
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
			out = append(out, 0)
		}
	}
	return out
}

// rgb565ToPNG lives in console_pixels.go (build-tag-free), shared with the WinRM path.
