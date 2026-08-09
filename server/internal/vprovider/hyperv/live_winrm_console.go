//go:build !windows

// Native Hyper-V console over WinRM (the cross-platform / Linux-container build).
//
// This is the production path when UniHV runs in a Linux container and manages a
// REMOTE Windows Hyper-V host over WinRM (see live_winrm.go). Hyper-V's interactive
// console is NOT ordinary RDP: VMConnect tunnels RDP-over-VMBus on TCP 2179 with a
// proprietary pre-connection blob, so guacd/FreeRDP cannot attach. (Before this file
// existed the non-windows Provider had no Console() at all — the console request on
// Linux ended in a 405, NOT a guacd fallback, which only the windows build can do.)
// Instead we drive the framebuffer + typed input directly against the official Msvm_*
// WMI classes, run as PowerShell over the existing WinRM transport:
//
//	Msvm_VirtualSystemManagementService.GetVirtualSystemThumbnailImage -> RGB565 frame
//	Msvm_Keyboard.PressKey / ReleaseKey / TypeCtrlAltDel               -> keyboard
//	Msvm_SyntheticMouse.SetAbsolutePosition / SetButtonState           -> mouse
//	Msvm_VideoHead.Current{Horizontal,Vertical}Resolution              -> pointer scale
//
// The PowerShell scripts mirror the outbound Windows agent (cmd/hyperv-agent): the
// frame script encodes the PNG on the host and returns it base64 in a small JSON
// envelope, so no raw pixel buffer crosses WinRM. Every op returns a REAL result or a
// CLEAR error — never a mock frame or a silently-dropped input.
package hyperv

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// compile-time assertion: the WinRM-backed Provider satisfies NativeConsoleProvider on
// the non-windows build (so the API's type assertion + CapNativeConsole gate route real
// Hyper-V consoles here instead of ending in a 405).
var _ vp.NativeConsoleProvider = (*Provider)(nil)

// winrm returns the underlying *winrmBackend if this Provider is WinRM-backed (mirrors
// the windows build's live()). The sim backend does not satisfy it, so the type
// assertion + CapNativeConsole gate keep the sim provider off this path.
func (p *Provider) winrm() (*winrmBackend, bool) {
	be, ok := p.backend.(*winrmBackend)
	return be, ok
}

// consoleVMID resolves the console target to its AUTHORITATIVE Hyper-V VM GUID.
// getVM also matches a VM by friendly name, so the caller-supplied id is not
// necessarily a GUID; we always continue with the inventory's VMID and additionally
// require it to look like a GUID before it reaches a WQL filter or a remote script.
func (p *Provider) consoleVMID(vmID string) (*winrmBackend, string, error) {
	if !p.caps.Has(vp.CapNativeConsole) {
		return nil, "", vp.ErrUnsupported
	}
	be, ok := p.winrm()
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

// NativeConsoleFrame grabs a real framebuffer snapshot of the VM as PNG via
// GetVirtualSystemThumbnailImage on the remote host, returning it decoded from the
// host-side base64 PNG envelope. Requested size is clamped by the API handler
// (320..1280 x 240..1024).
func (p *Provider) NativeConsoleFrame(ctx context.Context, vmID string, width, height int) (*vp.NativeConsoleFrame, error) {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return nil, err
	}
	script := psConsolePreamble(guid) +
		// $headFilter lets the frame body clamp the request to the guest's video head.
		fmt.Sprintf("$headFilter=%s\n", psQuote("SystemName='"+wqlEscape(guid)+"'")) +
		fmt.Sprintf("$w=[uint16]%d; $h=[uint16]%d\n", width, height) +
		winrmConsoleFrameBody
	out, err := be.runPS(ctx, script)
	if err != nil {
		return nil, fmt.Errorf("hyperv console: %w", err)
	}
	var env struct {
		MIMEType string `json:"mimeType"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		Data     string `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &env); err != nil {
		return nil, fmt.Errorf("hyperv console: decode frame envelope: %w", err)
	}
	data, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("hyperv console: invalid frame payload")
	}
	mime := env.MIMEType
	if mime == "" {
		mime = "image/png"
	}
	return &vp.NativeConsoleFrame{MIMEType: mime, Width: env.Width, Height: env.Height, Data: data}, nil
}

// NativeConsoleKey injects a key press/release via Msvm_Keyboard.PressKey / ReleaseKey.
// keyCode is a Windows Virtual-Key code (bounded 1..255 by the API handler).
func (p *Provider) NativeConsoleKey(ctx context.Context, vmID string, keyCode uint32, down bool) error {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return err
	}
	method := "ReleaseKey"
	if down {
		method = "PressKey"
	}
	script := psConsolePreamble(guid) + fmt.Sprintf(winrmConsoleKeyBody, method, keyCode)
	if _, err := be.runPS(ctx, script); err != nil {
		return fmt.Errorf("hyperv console: %w", err)
	}
	return nil
}

// NativeConsoleMouse injects absolute pointer input via Msvm_SyntheticMouse. x/y are
// normalized to 0..vp.NativeConsoleAbsMax (see the NativeConsoleProvider contract) and
// re-scaled ON THE HOST to the guest's real screen pixels, because
// SetAbsolutePosition takes guest-screen pixels while the frame we render is a scaled
// thumbnail. The synthetic mouse is present only when the guest has the Hyper-V
// synthetic pointer (Gen2 firmware / integration services); its absence yields a CLEAR
// error from the script rather than a silent drop.
func (p *Provider) NativeConsoleMouse(ctx context.Context, vmID string, x, y int, buttons uint8) error {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return err
	}
	script := psConsolePreamble(guid) +
		fmt.Sprintf("$headFilter=%s\n", psQuote("SystemName='"+wqlEscape(guid)+"'")) +
		fmt.Sprintf("$nx=[int]%d; $ny=[int]%d; $absMax=[int]%d; $buttons=[int]%d\n",
			x, y, vp.NativeConsoleAbsMax, buttons) +
		winrmConsoleMouseBody
	if _, err := be.runPS(ctx, script); err != nil {
		return fmt.Errorf("hyperv console: %w", err)
	}
	return nil
}

// NativeConsoleCtrlAltDel sends the secure-attention sequence via
// Msvm_Keyboard.TypeCtrlAltDel (the one input a normal keyboard cannot synthesize).
func (p *Provider) NativeConsoleCtrlAltDel(ctx context.Context, vmID string) error {
	be, guid, err := p.consoleVMID(vmID)
	if err != nil {
		return err
	}
	script := psConsolePreamble(guid) + winrmConsoleCtrlAltDelBody
	if _, err := be.runPS(ctx, script); err != nil {
		return fmt.Errorf("hyperv console: %w", err)
	}
	return nil
}

// psConsolePreamble resolves the VM's Msvm_ComputerSystem into $vm on the remote host.
// The id is escaped for BOTH nested layers it crosses: wqlEscape for the WQL/CIM filter
// literal (backslash escaping — the WQL rule) and psQuote for the PowerShell literal
// that carries it (single-quote doubling). Escaping only the PowerShell layer, as an
// earlier revision did, would still let a quote break out of the WQL literal.
// consoleVMID has already restricted the value to a GUID.
func psConsolePreamble(vmID string) string {
	return "$ns='root/virtualization/v2'\n" +
		fmt.Sprintf("$vmFilter=%s\n", psQuote("Name='"+wqlEscape(vmID)+"'")) +
		"$vm=Get-CimInstance -Namespace $ns -ClassName Msvm_ComputerSystem -Filter $vmFilter -ErrorAction Stop | Select-Object -First 1\n" +
		"if($null -eq $vm){throw 'VM not found'}\n"
}

// winrmConsoleFrameBody expects $vm, $w, $h to be set. It resolves the realized VM
// settings, grabs the RGB565 thumbnail, converts it to PNG on the host, and emits a
// compact JSON envelope {mimeType,width,height,data(base64 PNG)}.
const winrmConsoleFrameBody = `Add-Type -AssemblyName System.Drawing
$setting=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_VirtualSystemSettingData -ErrorAction Stop | Where-Object {$_.VirtualSystemType -eq 'Microsoft:Hyper-V:System:Realized'} | Select-Object -First 1
if($null -eq $setting){throw 'realized VM settings unavailable'}
$svc=Get-CimInstance -Namespace $ns -ClassName Msvm_VirtualSystemManagementService -ErrorAction Stop | Select-Object -First 1
# Clamp to the guest's video head: GetVirtualSystemThumbnailImage refuses to magnify.
# Measured on a real host, a guest at 640x400 serves 800x400, 1024x400 and 640x1080 but
# rejects 641x401, 800x600 and 1024x768 with ReturnValue 32775 — the request may exceed
# the guest resolution on at most ONE axis. A Linux guest at 640x400 therefore failed
# every frame while the UI asked for a fixed 1024x768.
$head=Get-CimInstance -Namespace $ns -ClassName Msvm_VideoHead -Filter $headFilter -ErrorAction SilentlyContinue | Where-Object {$_.CurrentHorizontalResolution -gt 0} | Select-Object -First 1
if($null -ne $head){
  if([int]$w -gt [int]$head.CurrentHorizontalResolution){$w=[uint16]$head.CurrentHorizontalResolution}
  if([int]$h -gt [int]$head.CurrentVerticalResolution){$h=[uint16]$head.CurrentVerticalResolution}
}
$result=Invoke-CimMethod -InputObject $svc -MethodName GetVirtualSystemThumbnailImage -Arguments @{TargetSystem=$setting;WidthPixels=$w;HeightPixels=$h} -ErrorAction Stop
if([uint32]$result.ReturnValue -ne 0){throw ('GetVirtualSystemThumbnailImage('+$w+'x'+$h+') returned '+$result.ReturnValue+' - the VM may be off or saved, or have no active display')}
$raw=[byte[]]$result.ImageData
# ImageData = 4-byte BIG-ENDIAN total-length prefix + width*height*2 RGB565 bytes.
# Measured on a real host at every size (1024x768 -> 1572868 = w*h*2+4, header
# 00 18 00 04 = 1572868). The previous strict equality rejected EVERY frame, so this
# console never rendered once. Tolerate the bare form too, and copy from the offset
# rather than reallocating a 1.5 MB array.
$expected=[int]$w*[int]$h*2
$offset=0
if($raw.Length -eq ($expected+4)){$offset=4}
elseif($raw.Length -ne $expected){throw ('unexpected thumbnail length '+$raw.Length+' for '+$w+'x'+$h+' (want '+$expected+', or '+($expected+4)+' with the length prefix)')}
$bitmap=New-Object System.Drawing.Bitmap([int]$w,[int]$h,[System.Drawing.Imaging.PixelFormat]::Format16bppRgb565)
$rect=New-Object System.Drawing.Rectangle(0,0,[int]$w,[int]$h)
$bits=$bitmap.LockBits($rect,[System.Drawing.Imaging.ImageLockMode]::WriteOnly,[System.Drawing.Imaging.PixelFormat]::Format16bppRgb565)
try {
  $rowBytes=[int]$w*2
  for($y=0;$y -lt [int]$h;$y++){
    $dest=[IntPtr]::Add($bits.Scan0,$y*$bits.Stride)
    [Runtime.InteropServices.Marshal]::Copy($raw,$offset+$y*$rowBytes,$dest,$rowBytes)
  }
} finally {$bitmap.UnlockBits($bits)}
$stream=New-Object IO.MemoryStream
try {
  $bitmap.Save($stream,[System.Drawing.Imaging.ImageFormat]::Png)
  @{mimeType='image/png';width=[int]$w;height=[int]$h;data=[Convert]::ToBase64String($stream.ToArray())} | ConvertTo-Json -Compress
} finally {$stream.Dispose();$bitmap.Dispose()}`

// winrmConsoleKeyBody expects $vm; format args are the method name ("PressKey"/
// "ReleaseKey") and the VK code.
const winrmConsoleKeyBody = `$keyboard=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_Keyboard -ErrorAction Stop | Select-Object -First 1
if($null -eq $keyboard){throw 'virtual keyboard unavailable'}
$r=Invoke-CimMethod -InputObject $keyboard -MethodName %s -Arguments @{keyCode=[uint32]%d} -ErrorAction Stop
if([uint32]$r.ReturnValue -ne 0){throw ('keyboard WMI error '+$r.ReturnValue)}`

// winrmConsoleMouseBody expects $vm, $nx, $ny (normalized 0..$absMax), $absMax and
// $buttons (bit0=left, bit1=right, bit2=middle — the same order as the 1-based
// ButtonIndex of SetButtonState). The guest's CURRENT screen resolution is read from
// Msvm_VideoHead: SetAbsolutePosition documents its arguments as "the new position of
// the mouse cursor, in pixels", and the frame we render is a scaled thumbnail, so the
// normalized position must be expanded to real guest pixels here.
const winrmConsoleMouseBody = `$mouse=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_SyntheticMouse -ErrorAction Stop | Select-Object -First 1
if($null -eq $mouse){throw 'synthetic mouse unavailable (guest needs Gen2 firmware or integration services)'}
$head=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_VideoHead -ErrorAction SilentlyContinue | Select-Object -First 1
if($null -eq $head){$head=Get-CimInstance -Namespace $ns -ClassName Msvm_VideoHead -Filter $headFilter -ErrorAction SilentlyContinue | Select-Object -First 1}
if($null -eq $head -or [uint32]$head.CurrentHorizontalResolution -eq 0 -or [uint32]$head.CurrentVerticalResolution -eq 0){throw 'guest video resolution unavailable (the VM may be off or have no display head)'}
$sw=[int]$head.CurrentHorizontalResolution; $sh=[int]$head.CurrentVerticalResolution
$px=[int][Math]::Round(($nx*($sw-1))/$absMax); $py=[int][Math]::Round(($ny*($sh-1))/$absMax)
$r=Invoke-CimMethod -InputObject $mouse -MethodName SetAbsolutePosition -Arguments @{horizontalPosition=[int]$px;verticalPosition=[int]$py} -ErrorAction Stop
if([uint32]$r.ReturnValue -ne 0){throw ('mouse position WMI error '+$r.ReturnValue)}
for($i=1;$i -le 3;$i++){
  $down=(($buttons -band (1 -shl ($i-1))) -ne 0)
  $r=Invoke-CimMethod -InputObject $mouse -MethodName SetButtonState -Arguments @{buttonIndex=[uint32]$i;isDown=$down} -ErrorAction Stop
  if([uint32]$r.ReturnValue -ne 0){throw ('mouse button WMI error '+$r.ReturnValue)}
}`

// winrmConsoleCtrlAltDelBody expects $vm.
const winrmConsoleCtrlAltDelBody = `$keyboard=Get-CimAssociatedInstance -InputObject $vm -ResultClassName Msvm_Keyboard -ErrorAction Stop | Select-Object -First 1
if($null -eq $keyboard){throw 'virtual keyboard unavailable'}
$r=Invoke-CimMethod -InputObject $keyboard -MethodName TypeCtrlAltDel -ErrorAction Stop
if([uint32]$r.ReturnValue -ne 0){throw ('ctrl-alt-del WMI error '+$r.ReturnValue)}`
