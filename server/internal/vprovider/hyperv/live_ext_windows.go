//go:build windows

package hyperv

// Extension features of the live backend: graphical console endpoint, virtual-switch
// write, storage (VHD/ISO) and disk export. The cross-platform sim-backed Provider
// does not advertise CapConsole|CapNetworkWrite|CapStorageWrite, so the API's
// type-assertion + capability gate behaves correctly on both builds.
//
// Storage model: a "storage" is a HOST DIRECTORY. Only the directories returned by
// liveBackend.storageRoots (the host's Hyper-V default paths plus the configured
// ones) and their sub-directories are accepted; a storage id is either the pool id
// from ListStorage or such a path. Creating a VHD goes through WMI and therefore
// works on a remote host too. Listing, deleting, uploading and exporting go through
// the LOCAL filesystem and are refused on a remote connection.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// vmConnectRDPPort is the TCP port the Hyper-V Virtual Machine Connection (VMConnect)
// client uses to reach a VM's console on the host.
const vmConnectRDPPort = 2179

const classVESMS = "Msvm_VirtualEthernetSwitchManagementService"

// live returns the live transport behind the Provider.
func (p *Provider) live() (*liveBackend, bool) {
	be, ok := p.backend.(*liveBackend)
	return be, ok
}

// --- ConsoleProvider ---

// Console returns the RDP/VMConnect endpoint for a Hyper-V VM: VMConnect tunnels RDP
// over VMBus on TCP 2179 of the HOST. WMI issues no one-shot ticket, so Password is
// empty.
func (p *Provider) Console(ctx context.Context, vmID string) (*vp.ConsoleEndpoint, error) {
	if !p.caps.Has(vp.CapConsole) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if _, err := be.getVM(vmID); err != nil {
		return nil, err
	}
	return &vp.ConsoleEndpoint{Kind: vp.ConsoleRDP, Host: be.consoleHost(), Port: vmConnectRDPPort}, nil
}

// --- NetworkWriter (Msvm_VirtualEthernetSwitchManagementService) ---

// CreateNetwork creates a virtual switch. spec.Type maps:
//
//	isolated | private        -> private switch  (VM-to-VM only)
//	nat | internal | ""       -> internal switch (host + VMs)
//	bridge | external         -> ErrUnsupported: binding a physical adapter is not
//	                             implemented, and a switch of another kind must not
//	                             be reported as the external one that was asked for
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
	switchID, err := be.createSwitch(ctx, spec)
	if err != nil {
		return nil, err
	}
	return p.finishTask("createNetwork", switchID), nil
}

// DeleteNetwork removes a virtual switch (DestroySystem) and confirms it is gone.
func (p *Provider) DeleteNetwork(ctx context.Context, networkID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapNetworkWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := be.destroySwitch(ctx, networkID); err != nil {
		return nil, err
	}
	return p.finishTask("deleteNetwork", networkID), nil
}

func (l *liveBackend) createSwitch(ctx context.Context, spec vp.NetworkSpec) (string, error) {
	kind := switchKindFor(spec.Type)
	switch kind {
	case "":
		return "", fmt.Errorf("%w: unknown network type %q for Hyper-V (private, internal)", vp.ErrInvalidSpec, spec.Type)
	case "external":
		return "", fmt.Errorf("%w: creating an external virtual switch (bound to a physical adapter) is not implemented", vp.ErrUnsupported)
	}
	// A second switch with the same name would make the name ambiguous.
	var clash bool
	if err := l.run(func(c *wmiConn) error {
		o, err := c.first(fmt.Sprintf("SELECT Name FROM Msvm_VirtualEthernetSwitch WHERE ElementName='%s'", wqlEscape(spec.Name)))
		if err != nil {
			return err
		}
		if o != nil {
			clash = true
			o.Release()
		}
		return nil
	}); err != nil {
		return "", fmt.Errorf("hyperv: checking for an existing switch: %w", err)
	}
	if clash {
		return "", fmt.Errorf("%w: a virtual switch named %q already exists", vp.ErrConflict, spec.Name)
	}
	outs, err := l.serviceCall(ctx, "create virtual switch "+spec.Name, classVESMS, "DefineSystem",
		func(c *wmiConn) ([]wmiProp, error) {
			text, err := c.instanceText(wmiInstance{Class: "Msvm_VirtualEthernetSwitchSettingData",
				Props: []wmiProp{{"ElementName", spec.Name}}})
			if err != nil {
				return nil, err
			}
			in := []wmiProp{{"SystemSettings", text}}
			if kind == "internal" {
				// An internal switch is a switch with one port bound to the host itself.
				host, err := c.first("SELECT * FROM Msvm_ComputerSystem WHERE Name='" + wqlEscape(l.hostObjectName(c)) + "'")
				if err != nil {
					return nil, err
				}
				if host == nil {
					return nil, errors.New("the host computer system was not found")
				}
				hostPath := objPath(host)
				host.Release()
				port, err := c.instanceText(wmiInstance{Class: classEPASD, SubType: subTypeEthernetConn, ResourceType: 33,
					Props: []wmiProp{{"ElementName", spec.Name}, {"HostResource", []string{hostPath}}}})
				if err != nil {
					return nil, err
				}
				in = append(in, wmiProp{"ResourceSettings", []string{port}})
			}
			return in, nil
		}, "ResultingSystem")
	if err != nil {
		return "", err
	}
	id := wmiPathKey(firstOf(outs["ResultingSystem"]), "Name")
	if id == "" {
		_ = l.run(func(c *wmiConn) error {
			if o, err := c.first(fmt.Sprintf("SELECT Name FROM Msvm_VirtualEthernetSwitch WHERE ElementName='%s'", wqlEscape(spec.Name))); err == nil && o != nil {
				id = prop(o, "Name")
				o.Release()
			}
			return nil
		})
	}
	if id == "" {
		return "", fmt.Errorf("hyperv: the switch creation job completed but switch %q does not exist", spec.Name)
	}
	// Read the kind back: the switch must be what was asked for.
	sws, err := l.listSwitches()
	if err != nil {
		return "", err
	}
	for _, s := range sws {
		if strings.EqualFold(s.SwitchID, id) && s.Type != kind {
			return "", fmt.Errorf("hyperv: switch %q was created as %s instead of %s (id %s)", spec.Name, s.Type, kind, id)
		}
	}
	return id, nil
}

// hostObjectName returns the Name of the host's own Msvm_ComputerSystem.
func (l *liveBackend) hostObjectName(c *wmiConn) string {
	objs, err := c.query("SELECT Name FROM Msvm_ComputerSystem")
	if err != nil {
		return ""
	}
	defer releaseAll(objs)
	for _, o := range objs {
		if n := prop(o, "Name"); !isGUID(n) {
			return n
		}
	}
	return ""
}

// destroySwitch removes the switch identified by its id (GUID) or, when unambiguous,
// its name.
func (l *liveBackend) destroySwitch(ctx context.Context, switchID string) error {
	var swPath, swName string
	err := l.run(func(c *wmiConn) error {
		p, err := c.switchPath(switchID)
		if err != nil {
			return err
		}
		swPath, swName = p, wmiPathKey(p, "Name")
		return nil
	})
	if err != nil {
		return err
	}
	if swPath == "" || swName == "" {
		return fmt.Errorf("hyperv: switch %q has no usable WMI path", switchID)
	}
	if _, err := l.serviceCall(ctx, "delete virtual switch "+switchID, classVESMS, "DestroySystem",
		func(*wmiConn) ([]wmiProp, error) {
			return []wmiProp{{"AffectedSystem", swPath}}, nil
		}); err != nil {
		return err
	}
	return waitUntil(ctx, "confirm switch "+switchID+" is gone", func() (bool, error) {
		gone := false
		err := l.run(func(c *wmiConn) error {
			o, err := c.first(fmt.Sprintf("SELECT Name FROM Msvm_VirtualEthernetSwitch WHERE Name='%s'", wqlEscape(swName)))
			if err != nil {
				return err
			}
			if o == nil {
				gone = true
			} else {
				o.Release()
			}
			return nil
		})
		return gone, err
	}, jobPollInterval, stateWaitTimeout)
}

// --- StorageProvider ---

// storageDir resolves a storage id to a directory inside the known storage roots.
func (l *liveBackend) storageDir(storageID string) (string, error) {
	roots, err := l.storageRoots()
	if err != nil {
		return "", err
	}
	return resolveStorageDir(storageID, roots)
}

// realPathWithin re-checks containment after resolving symbolic links and junctions
// of the directory part, so a link inside the storage directory cannot redirect a
// file operation elsewhere. full's last element may not exist yet.
func realPathWithin(dir, full string) error {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: storage directory %s", vp.ErrNotFound, dir)
		}
		return err
	}
	realParent, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil {
		if os.IsNotExist(err) {
			return vp.ErrNotFound
		}
		return err
	}
	a, ok1 := winClean(realDir)
	b, ok2 := winClean(realParent)
	if !ok1 || !ok2 || !winPathWithin(a, b) {
		return fmt.Errorf("%w: %s resolves outside storage %s", vp.ErrInvalidSpec, full, dir)
	}
	return nil
}

// ListVolumes enumerates VHD/VHDX (disks) and ISO files in a storage directory.
func (p *Provider) ListVolumes(ctx context.Context, storageID string) ([]vp.Volume, error) {
	if !p.caps.Has(vp.CapListStorage) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := localFileOpError(be.remote, "listing volumes", be.computerName); err != nil {
		return nil, err
	}
	dir, err := be.storageDir(storageID)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, vp.ErrNotFound
		}
		return nil, err
	}
	out := []vp.Volume{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := winExt(name)
		full := winJoin(dir, name)
		info, ierr := e.Info()
		if ierr != nil {
			return nil, ierr
		}
		allocGB := float64(info.Size()) / bytesPerGB
		switch ext {
		case ".vhdx", ".vhd":
			vol := vp.Volume{ID: full, Name: name, StorageID: dir, Path: full, Format: vp.DiskVHDX, AllocGB: allocGB}
			if ext == ".vhd" {
				vol.Format = vp.DiskVHD
			}
			// Virtual size from the image; stays 0 (unknown) when it cannot be read.
			_ = be.run(func(c *wmiConn) error {
				if n, err := c.vhdMaxSize(full); err == nil {
					vol.CapacityGB = float64(n) / bytesPerGB
				}
				return nil
			})
			out = append(out, vol)
		case ".iso":
			out = append(out, vp.Volume{ID: full, Name: name, StorageID: dir, Path: full,
				Format: vp.DiskRaw, CapacityGB: allocGB, AllocGB: allocGB, IsISO: true})
		}
	}
	return out, nil
}

// CreateVolume creates a virtual hard disk (dynamic VHDX unless the name ends in
// .vhd) in a storage directory through Msvm_ImageManagementService. This goes
// through WMI and works on a remote host too.
func (p *Provider) CreateVolume(ctx context.Context, spec vp.VolumeSpec) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if spec.CapacityGB <= 0 {
		return nil, vp.ErrInvalidSpec
	}
	name, err := volumeFileName(spec.Name)
	if err != nil {
		return nil, err
	}
	dir, err := be.storageDir(spec.StorageID)
	if err != nil {
		return nil, err
	}
	full, err := resolveNewFile(dir, name)
	if err != nil {
		return nil, err
	}
	format := vp.DiskVHDX
	if winExt(full) == ".vhd" {
		format = vp.DiskVHD
	}
	if spec.Format != "" && spec.Format != format {
		return nil, fmt.Errorf("%w: format %q does not match file name %q", vp.ErrInvalidSpec, spec.Format, name)
	}
	exists, err := be.hostFileExists(full)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, fmt.Errorf("%w: %s already exists", vp.ErrConflict, full)
	}
	if err := be.createVHD(ctx, diskPlan{path: full, create: true, size: diskSizeBytes(spec.CapacityGB), format: format}); err != nil {
		return nil, err
	}
	return p.finishTask("createVolume", full), nil
}

// DeleteVolume removes a virtual disk or ISO file. It only ever deletes a regular
// file that (1) is inside the given storage, itself inside the known storage roots,
// (2) has a .vhdx/.vhd/.avhdx/.iso extension and (3) is not attached to any VM.
func (p *Provider) DeleteVolume(ctx context.Context, storageID, volumeID string) (*vp.Task, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := localFileOpError(be.remote, "deleting a volume", be.computerName); err != nil {
		return nil, err
	}
	dir, err := be.storageDir(storageID)
	if err != nil {
		return nil, err
	}
	full, err := resolveVolumePath(dir, volumeID)
	if err != nil {
		return nil, err
	}
	if err := realPathWithin(dir, full); err != nil {
		return nil, err
	}
	st, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, vp.ErrNotFound
		}
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", vp.ErrInvalidSpec, full)
	}
	// Never delete an image a VM uses (a stopped VM does not lock its disks).
	vms, err := be.listVMs()
	if err != nil {
		return nil, err
	}
	for _, vm := range vms {
		for _, f := range be.diskFilesOf(vm) {
			if strings.EqualFold(f, full) {
				return nil, fmt.Errorf("%w: %s is a disk of VM %q", vp.ErrConflict, full, vm.Name)
			}
		}
	}
	// The file may still be held briefly by a just-completed disk job.
	if err := removeLocalFile(ctx, full, 15*time.Second); err != nil {
		return nil, err
	}
	return p.finishTask("deleteVolume", full), nil
}

// ctxReader aborts a copy when the context is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// UploadISO streams an ISO image into a storage directory. name must be a bare file
// name; an existing file is never overwritten. When size is known (> 0) the number
// of bytes written must match it.
func (p *Provider) UploadISO(ctx context.Context, storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	if !p.caps.Has(vp.CapStorageWrite) {
		return nil, vp.ErrUnsupported
	}
	be, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if err := localFileOpError(be.remote, "uploading an ISO", be.computerName); err != nil {
		return nil, err
	}
	fileName, err := isoFileName(name)
	if err != nil {
		return nil, err
	}
	dir, err := be.storageDir(storageID)
	if err != nil {
		return nil, err
	}
	full, err := resolveNewFile(dir, fileName)
	if err != nil {
		return nil, err
	}
	if err := realPathWithin(dir, full); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("%w: %s already exists", vp.ErrConflict, full)
		}
		return nil, err
	}
	n, cerr := io.Copy(f, ctxReader{ctx, r})
	closeErr := f.Close()
	if cerr == nil {
		cerr = closeErr
	}
	if cerr == nil && size > 0 && n != size {
		cerr = fmt.Errorf("hyperv: ISO upload is incomplete: %d of %d bytes received", n, size)
	}
	if cerr != nil {
		_ = os.Remove(full)
		return nil, cerr
	}
	gb := float64(n) / bytesPerGB
	return &vp.Volume{ID: full, Name: fileName, StorageID: dir, Path: full,
		Format: vp.DiskRaw, CapacityGB: gb, AllocGB: gb, IsISO: true}, nil
}

// --- export ---

func init() {
	// Install the REAL exporter so provider.go's ExportVM delegates to it on the live
	// (windows) build; on the default build this file is not compiled and the live
	// path hard-errors instead of serving the simulator placeholder.
	liveExportHook = liveExportVM
}

// liveExportVM streams the real bytes of the VM's primary virtual disk, or returns a
// clear error — never a placeholder. The disk is read through the LOCAL filesystem,
// so a remote connection is refused. A VM that is not stopped or saved keeps its
// disk open for writing, so it is refused too. The stream is the on-disk VHDX/VHD and
// ExportInfo.Format says so whatever format was requested.
func liveExportVM(ctx context.Context, p *Provider, vm *hypervVM, requested vp.DiskFormat) (io.ReadCloser, *vp.ExportInfo, error) {
	be, ok := p.live()
	if !ok {
		return nil, nil, fmt.Errorf("%w: hyperv export requires the live WMI backend", vp.ErrUnsupported)
	}
	if err := localFileOpError(be.remote, "exporting a VM disk", be.computerName); err != nil {
		return nil, nil, err
	}
	fresh, err := be.getVM(vm.VMID)
	if err != nil {
		return nil, nil, err
	}
	if fresh.State != enabledStopped && fresh.State != enabledSaved {
		return nil, nil, fmt.Errorf(
			"%w: VM %q is not stopped (EnabledState %s); its disk is open for writing — stop the VM before exporting",
			vp.ErrConflict, fresh.Name, fresh.StateRaw)
	}
	if len(fresh.Disks) == 0 {
		return nil, nil, fmt.Errorf("%w: VM %q has no virtual disk to export", vp.ErrUnsupported, fresh.Name)
	}
	diskPath := fresh.Disks[0].Path
	f, err := os.Open(diskPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: disk %q not found on this host", vp.ErrNotFound, diskPath)
		}
		return nil, nil, fmt.Errorf("hyperv: open disk %q for export: %w", diskPath, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("hyperv: stat disk %q: %w", diskPath, err)
	}
	_ = requested // the stream is the native image; see the function comment
	return f, &vp.ExportInfo{
		Format:     fresh.Disks[0].Format,
		SizeBytes:  st.Size(),
		DiskCount:  len(fresh.Disks),
		SourceVMID: fresh.VMID,
		GuestOS:    fresh.GuestOS,
		Firmware:   normalizeFirmware(fresh),
	}, nil
}

// compile-time assertions: the live (Windows) *Provider satisfies the extension
// contracts in addition to the core HypervisorProvider.
var (
	_ vp.ConsoleProvider = (*Provider)(nil)
	_ vp.NetworkWriter   = (*Provider)(nil)
	_ vp.StorageProvider = (*Provider)(nil)
)
