// modeled on server/internal/vprovider/kvm/live_libvirt.go storage extension
// (see CASTOR-REUSE.md)
//
// live_vsphere_storage.go implements the storage/ISO write extension
// (vprovider.StorageProvider) on the live govmomi vSphere backend. It is PURE Go
// (govmomi SOAP, no cgo) and carries NO build tag. The simBackend does NOT
// implement extBackend, so the default sim-backed provider does not advertise
// CapStorageWrite and these methods return ErrUnsupported at the Provider seam.
//
// Official vSphere API surface used (via govmomi, 1:1 with the vim25 SOAP API):
//   list  : object.Datastore.Browser -> HostDatastoreBrowser.SearchDatastoreSubFolders
//           (returns VmDiskFileInfo / IsoImageFileInfo / FileInfo with sizes)
//   create: object.VirtualDiskManager.CreateVirtualDisk (FileBackedVirtualDiskSpec,
//           thin-provisioned, LsiLogic adapter)
//   delete: object.VirtualDiskManager.DeleteVirtualDisk
//   upload: object.Datastore.Upload (soap.DefaultUpload; NFC HTTP PUT to the
//           datastore endpoint — the same path govc datastore.upload uses)
package esxi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// errNoConn is the sentinel for "no live vSphere connection" shared across the
// live extension files. Surfacing it (rather than fabricating) keeps a
// disconnected backend honest.
var errNoConn = errors.New("esxi: no vSphere connection")

// extBackend is the OPTIONAL extension seam a vsphereBackend may satisfy to
// expose storage/ISO write and network write (extended.go: StorageProvider,
// NetworkWriter). The real liveBackend implements it; the simBackend does not, so
// the default sim-backed provider returns ErrUnsupported for these operations.
// These methods DO return errors (unlike the core seam) because they map govmomi
// RPC failures to the contract sentinels directly.
type extBackend interface {
	// storage / ISO write
	listVolumes(storageID string) ([]vp.Volume, error)
	createVolume(spec vp.VolumeSpec) error
	deleteVolume(storageID, volumeID string) error
	uploadISO(storageID, name string, size int64, r io.Reader) (*vp.Volume, error)
	// network write
	createNetwork(spec vp.NetworkSpec) error
	deleteNetwork(networkID string) error
}

// defaultDatacenter resolves the vCenter/ESXi default datacenter (needed by the
// VirtualDiskManager and to finder-build a Datastore with the right
// DatacenterPath for HTTP upload).
func (b *liveBackend) defaultDatacenter(ctx context.Context) (*object.Datacenter, error) {
	client := b.clientRef()
	if client == nil {
		return nil, errNoConn
	}
	finder := find.NewFinder(client, true)
	return finder.DefaultDatacenter(ctx)
}

// datastoreByMoRef resolves a Datastore managed object from its moRef. It fetches
// the name and re-resolves via the finder so the returned object carries the
// correct DatacenterPath (required by Datastore.Upload / NewURL).
func (b *liveBackend) datastoreByMoRef(ctx context.Context, storageID string) (*object.Datastore, error) {
	client := b.clientRef()
	if client == nil {
		return nil, errNoConn
	}
	dsRef := types.ManagedObjectReference{Type: "Datastore", Value: storageID}
	var moDS mo.Datastore
	pc := property.DefaultCollector(client)
	if err := pc.RetrieveOne(ctx, dsRef, []string{"name"}, &moDS); err != nil {
		return nil, mapVimErr(err)
	}
	dc, err := b.defaultDatacenter(ctx)
	if err != nil {
		return nil, err
	}
	finder := find.NewFinder(client, true)
	finder.SetDatacenter(dc)
	return finder.Datastore(ctx, moDS.Name)
}

// listVolumes lists the VMDK / ISO files in a datastore via the
// HostDatastoreBrowser (recursive SearchDatastoreSubFolders). Each file becomes
// a Volume; directories are skipped. CapacityGB reflects the on-disk allocated
// size reported by the browser.
func (b *liveBackend) listVolumes(storageID string) ([]vp.Volume, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ds, err := b.datastoreByMoRef(ctx, storageID)
	if err != nil {
		return nil, err
	}
	browser, err := ds.Browser(ctx)
	if err != nil {
		return nil, mapVimErr(err)
	}
	spec := types.HostDatastoreBrowserSearchSpec{
		Query: []types.BaseFileQuery{
			&types.FileQuery{},
			&types.VmDiskFileQuery{},
			&types.IsoImageFileQuery{},
		},
		Details: &types.FileQueryFlags{
			FileSize:     true,
			FileType:     true,
			Modification: true,
		},
		MatchPattern: []string{"*"},
	}
	task, err := browser.SearchDatastoreSubFolders(ctx, ds.Path(""), &spec)
	if err != nil {
		return nil, mapVimErr(err)
	}
	info, err := task.WaitForResult(ctx, nil)
	if err != nil {
		return nil, mapVimErr(err)
	}
	var results []types.HostDatastoreBrowserSearchResults
	switch r := info.Result.(type) {
	case types.HostDatastoreBrowserSearchResults:
		results = []types.HostDatastoreBrowserSearchResults{r}
	case types.ArrayOfHostDatastoreBrowserSearchResults:
		results = r.HostDatastoreBrowserSearchResults
	default:
		return nil, fmt.Errorf("esxi: unexpected datastore browser result type %T", info.Result)
	}
	out := make([]vp.Volume, 0)
	for _, res := range results {
		for _, f := range res.File {
			fi := f.GetFileInfo()
			if fi.Path == "" {
				continue
			}
			if _, isDir := f.(*types.FolderFileInfo); isDir {
				continue
			}
			vol := vp.Volume{
				ID:         fi.Path,
				Name:       fi.Path,
				StorageID:  storageID,
				CapacityGB: float64(fi.FileSize) / bytesPerGB,
				AllocGB:    float64(fi.FileSize) / bytesPerGB,
				Path:       strings.TrimSpace(res.FolderPath + " " + fi.Path),
				IsISO:      isISOFile(fi.Path),
				Format:     guessDiskFormat(fi.Path),
			}
			switch f.(type) {
			case *types.VmDiskFileInfo:
				vol.Format = vp.DiskVMDK
			case *types.IsoImageFileInfo:
				vol.Format = vp.DiskRaw
				vol.IsISO = true
			}
			out = append(out, vol)
		}
	}
	return out, nil
}

// createVolume provisions a new thin-provisioned VMDK via the VirtualDiskManager
// (CreateVirtualDisk). The volume lands at [datastore] <name>.vmdk.
func (b *liveBackend) createVolume(spec vp.VolumeSpec) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ds, err := b.datastoreByMoRef(ctx, spec.StorageID)
	if err != nil {
		return err
	}
	dc, err := b.defaultDatacenter(ctx)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(spec.Name)
	if !strings.HasSuffix(strings.ToLower(name), ".vmdk") {
		name += ".vmdk"
	}
	diskPath := ds.Path(name)
	vdm := object.NewVirtualDiskManager(b.clientRef())
	diskSpec := &types.FileBackedVirtualDiskSpec{
		VirtualDiskSpec: types.VirtualDiskSpec{
			AdapterType: string(types.VirtualDiskAdapterTypeLsiLogic),
			DiskType:    string(types.VirtualDiskTypeThin),
		},
		CapacityKb: int64(spec.CapacityGB * bytesPerGB / 1024),
	}
	task, err := vdm.CreateVirtualDisk(ctx, diskPath, dc, diskSpec)
	if err != nil {
		return mapVimErr(err)
	}
	if _, err := task.WaitForResult(ctx, nil); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// deleteVolume removes a VMDK via the VirtualDiskManager (DeleteVirtualDisk).
// volumeID is the file name as surfaced by listVolumes (.ID); it is resolved to a
// full datastore path.
func (b *liveBackend) deleteVolume(storageID, volumeID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ds, err := b.datastoreByMoRef(ctx, storageID)
	if err != nil {
		return err
	}
	dc, err := b.defaultDatacenter(ctx)
	if err != nil {
		return err
	}
	diskPath := ds.Path(volumeID)
	vdm := object.NewVirtualDiskManager(b.clientRef())
	task, err := vdm.DeleteVirtualDisk(ctx, diskPath, dc)
	if err != nil {
		return mapVimErr(err)
	}
	if _, err := task.WaitForResult(ctx, nil); err != nil {
		return mapVimErr(err)
	}
	return nil
}

// uploadISO streams an ISO image into a datastore via Datastore.Upload (the NFC
// HTTP PUT endpoint — the same path govc datastore.upload uses). It returns the
// resulting Volume descriptor.
func (b *liveBackend) uploadISO(storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	ds, err := b.datastoreByMoRef(ctx, storageID)
	if err != nil {
		return nil, err
	}
	fname := strings.TrimSpace(name)
	if !strings.HasSuffix(strings.ToLower(fname), ".iso") {
		fname += ".iso"
	}
	isoPath := ds.Path(fname)
	// soap.DefaultUpload is a package-level default; copy then take its address
	// (mutating the package var would be a race). Matches the govc CLI usage.
	p := soap.DefaultUpload
	if err := ds.Upload(ctx, r, isoPath, &p); err != nil {
		return nil, mapVimErr(err)
	}
	return &vp.Volume{
		ID:         fname,
		Name:       fname,
		StorageID:  storageID,
		Format:     vp.DiskRaw,
		CapacityGB: float64(size) / bytesPerGB,
		AllocGB:    float64(size) / bytesPerGB,
		IsISO:      true,
		Path:       isoPath,
	}, nil
}

// isISOFile reports whether a datastore file name is an ISO image.
func isISOFile(name string) bool {
	return strings.EqualFold(path.Ext(name), ".iso")
}

// guessDiskFormat infers the normalized disk format from a file extension.
func guessDiskFormat(name string) vp.DiskFormat {
	switch strings.ToLower(path.Ext(name)) {
	case ".vmdk":
		return vp.DiskVMDK
	case ".iso":
		return vp.DiskRaw
	case ".img":
		return vp.DiskRaw
	default:
		return ""
	}
}

// compile-time assertion: the live backend serves the storage/network extension.
var _ extBackend = (*liveBackend)(nil)
