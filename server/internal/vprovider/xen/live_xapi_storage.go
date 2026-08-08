// modeled on server/internal/vprovider/esxi/live_vsphere_storage.go (see CASTOR-REUSE.md)
//
// live_xapi_storage.go is the REAL Xen/XAPI storage-write + network-write extension
// for the live XAPI XML-RPC backend. It is PURE Go (stdlib net/http + the package's
// own XML-RPC codec) and carries NO build tag, like the rest of the live backend.
//
// The whole point: a LIVE XAPI provider performs REAL VDI.create / VDI.destroy /
// network.create / network.destroy calls and streams ISO content over the XAPI HTTP
// import handler. NOTHING is fabricated — a permission/availability failure
// surfaces as a contract sentinel, never a silent success.
//
// Official XAPI methods used (XML-RPC, POST to https://<master>/):
//   storage : VDI.get_all_records (filter by SR) ; VDI.create (provision a disk in
//             an SR) ; VDI.destroy (delete a disk) ; SR.get_by_name_label (resolve
//             a storage name to its opaque ref)
//   iso     : XAPI HTTP import handler — PUT /import/?session_id=<sess>&sr=<sr>&vdi=<ref>
//             streams raw ISO bytes into a freshly-created VDI
//   network : network.create (create a network in the pool) ; network.destroy
package xen

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// errNoConn is returned when the backend has no live XAPI session. Surfacing it
// (rather than fabricating) keeps a disconnected backend honest.
var xenErrNoConn = fmt.Errorf("xen: no XAPI connection")

// extBackend is the OPTIONAL extension seam a xapiBackend may satisfy to expose
// storage/ISO write and network write (extended.go: StorageProvider, NetworkWriter).
// The real liveBackend implements it; the simBackend does not, so the default
// sim-backed provider returns ErrUnsupported for these operations.
// These methods DO return errors (unlike the core seam) because they map XAPI RPC
// failures to the contract sentinels directly.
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

// resolveSR resolves a storageID to an SR opaque ref. storageID may already be an
// opaque ref (starts with "OpaqueRef:") or a name/uuid; the latter is resolved via
// SR.get_by_name_label. Returns ErrNotFound when the SR is unknown.
func (b *liveBackend) resolveSR(storageID string) (string, error) {
	if storageID == "" {
		return "", vp.ErrInvalidSpec
	}
	if strings.HasPrefix(storageID, "OpaqueRef:") {
		return storageID, nil
	}
	// Resolve by name label.
	val, err := b.callSession("SR.get_by_name_label", xmlrpcString(storageID))
	if err != nil {
		return "", mapXapiErr(err)
	}
	arr := val.arrayValues()
	if len(arr) == 0 {
		return "", vp.ErrNotFound
	}
	return arr[0].text(), nil
}

// listVolumes returns the VDIs (disks + ISOs) in an SR. It satisfies the
// extBackend seam consumed by Provider.ListVolumes.
func (b *liveBackend) listVolumes(storageID string) ([]vp.Volume, error) {
	if !b.healthy() {
		return nil, xenErrNoConn
	}
	srRef, err := b.resolveSR(storageID)
	if err != nil {
		return nil, err
	}
	val, err := b.callSession("VDI.get_all_records")
	if err != nil {
		b.fail(err)
		return nil, mapXapiErr(err)
	}
	var out []vp.Volume
	for ref, rec := range val.structMap() {
		// Only VDIs belonging to the requested SR.
		if rec.field("SR").text() != srRef {
			continue
		}
		vol := vp.Volume{
			ID:        ref,
			Name:      rec.field("name_label").text(),
			StorageID: storageID,
			Path:      rec.field("location").text(),
		}
		// type "system" + read-only is the convention for ISO VDIs in some SRs.
		vol.IsISO = strings.EqualFold(rec.field("type").text(), "system") &&
			xapiBool(rec.field("read_only").text())
		if vs := rec.field("virtual_size").text(); vs != "" {
			if n, perr := strconv.ParseInt(vs, 10, 64); perr == nil && n >= 0 {
				vol.CapacityGB = float64(n) / 1024 / 1024 / 1024
			}
		}
		if pu := rec.field("physical_utilisation").text(); pu != "" {
			if n, perr := strconv.ParseInt(pu, 10, 64); perr == nil && n >= 0 {
				vol.AllocGB = float64(n) / 1024 / 1024 / 1024
			}
		}
		out = append(out, vol)
	}
	return out, nil
}

// createVolume provisions a new VDI (disk) in an SR via VDI.create. It satisfies
// the extBackend seam consumed by Provider.CreateVolume.
func (b *liveBackend) createVolume(spec vp.VolumeSpec) error {
	if !b.healthy() {
		return xenErrNoConn
	}
	srRef, err := b.resolveSR(spec.StorageID)
	if err != nil {
		return err
	}
	virtualSize := int64(spec.CapacityGB * 1024 * 1024 * 1024)
	if virtualSize <= 0 {
		return vp.ErrInvalidSpec
	}
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"name_label":        xmlrpcString(spec.Name),
		"name_description":  xmlrpcString(""),
		"SR":                xmlrpcString(srRef),
		"virtual_size":      xmlrpcString(strconv.FormatInt(virtualSize, 10)),
		"type":              xmlrpcString("user"),
		"sharable":          xmlrpcBool(false),
		"read_only":         xmlrpcBool(false),
		"other_config":      xmlrpcStruct(map[string]xmlrpcValue{}),
		"sm_config":         xmlrpcStruct(map[string]xmlrpcValue{}),
		"storage_lock":      xmlrpcBool(false),
		"missing":           xmlrpcBool(false),
		"on_boot":           xmlrpcString("persist"),
		"allow_caching":     xmlrpcBool(false),
		"tags":              xmlrpcArray(nil),
	})
	if _, err := b.callSession("VDI.create", rec); err != nil {
		b.fail(err)
		return mapXapiErr(err)
	}
	return nil
}

// deleteVolume destroys a VDI via VDI.destroy. It satisfies the extBackend seam
// consumed by Provider.DeleteVolume.
func (b *liveBackend) deleteVolume(storageID, volumeID string) error {
	if !b.healthy() {
		return xenErrNoConn
	}
	// volumeID should be the VDI opaque ref. Validate it is a known VDI first to
	// surface a clean ErrNotFound instead of a XAPI HANDLE_INVALID.
	if _, err := b.callSession("VDI.get_UUID", xmlrpcString(volumeID)); err != nil {
		return mapXapiErr(err)
	}
	if _, err := b.callSession("VDI.destroy", xmlrpcString(volumeID)); err != nil {
		b.fail(err)
		return mapXapiErr(err)
	}
	return nil
}

// uploadISO streams an ISO image into an SR. XAPI stores ISO content via the HTTP
// import handler: a VDI is created in the SR, then the raw bytes are PUT to the
// /import/ endpoint with the session id, sr ref and new vdi ref. It satisfies the
// extBackend seam consumed by Provider.UploadISO.
func (b *liveBackend) uploadISO(storageID, name string, size int64, r io.Reader) (*vp.Volume, error) {
	if !b.healthy() {
		return nil, xenErrNoConn
	}
	srRef, err := b.resolveSR(storageID)
	if err != nil {
		return nil, err
	}
	virtualSize := size
	if virtualSize <= 0 {
		virtualSize = 1 << 20 // default 1 MiB floor when the caller omits size
	}
	// Create the target VDI (ISO content is stored as a raw VDI in the SR).
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"name_label":       xmlrpcString(name),
		"name_description": xmlrpcString("ISO image uploaded via UniHV"),
		"SR":               xmlrpcString(srRef),
		"virtual_size":     xmlrpcString(strconv.FormatInt(virtualSize, 10)),
		"type":             xmlrpcString("system"),
		"sharable":         xmlrpcBool(false),
		"read_only":        xmlrpcBool(true),
		"other_config":     xmlrpcStruct(map[string]xmlrpcValue{}),
		"sm_config":        xmlrpcStruct(map[string]xmlrpcValue{}),
	})
	val, err := b.callSession("VDI.create", rec)
	if err != nil {
		b.fail(err)
		return nil, mapXapiErr(err)
	}
	vdiRef := val.text()
	if vdiRef == "" {
		return nil, fmt.Errorf("xen: VDI.create returned empty ref")
	}

	// Stream the ISO bytes into the VDI via the XAPI HTTP import handler.
	b.mu.RLock()
	sess := b.session
	importURL := b.url
	b.mu.RUnlock()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut,
		importURL+"import/", r)
	if err != nil {
		return nil, fmt.Errorf("xen: build import request: %w", err)
	}
	q := req.URL.Query()
	q.Set("session_id", sess)
	q.Set("sr_ref", srRef)
	q.Set("vdi", vdiRef)
	q.Set("format", "raw")
	req.URL.RawQuery = q.Encode()
	resp, err := b.client.Do(req)
	if err != nil {
		// Best-effort cleanup of the half-created VDI on transport failure.
		_, _ = b.callSession("VDI.destroy", xmlrpcString(vdiRef))
		b.fail(err)
		return nil, fmt.Errorf("xen: ISO import: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		_, _ = b.callSession("VDI.destroy", xmlrpcString(vdiRef))
		return nil, fmt.Errorf("xen: ISO import failed: HTTP %d", resp.StatusCode)
	}
	return &vp.Volume{
		ID:        vdiRef,
		Name:      name,
		StorageID: storageID,
		IsISO:     true,
		CapacityGB: float64(virtualSize) / 1024 / 1024 / 1024,
	}, nil
}

// createNetwork creates a pool network via network.create. It satisfies the
// extBackend seam consumed by Provider.CreateNetwork.
func (b *liveBackend) createNetwork(spec vp.NetworkSpec) error {
	if !b.healthy() {
		return xenErrNoConn
	}
	oc := map[string]xmlrpcValue{"automatic": xmlrpcString("false")}
	if spec.VLAN > 0 {
		// XAPI does not model VLAN as a top-level network field; it is applied at
		// the PIF/server level. Record the intent for traceability.
		oc["vlan"] = xmlrpcString(strconv.Itoa(spec.VLAN))
	}
	rec := xmlrpcStruct(map[string]xmlrpcValue{
		"name_label":       xmlrpcString(spec.Name),
		"name_description": xmlrpcString(""),
		"other_config":     xmlrpcStruct(oc),
		"MTU":              xmlrpcString("0"),
		"tags":             xmlrpcArray(nil),
		"bridge":           xmlrpcString(""),
	})
	if _, err := b.callSession("network.create", rec); err != nil {
		b.fail(err)
		return mapXapiErr(err)
	}
	return nil
}

// deleteNetwork destroys a pool network via network.destroy. It satisfies the
// extBackend seam consumed by Provider.DeleteNetwork.
func (b *liveBackend) deleteNetwork(networkID string) error {
	if !b.healthy() {
		return xenErrNoConn
	}
	// networkID should be the network opaque ref. Validate first for a clean
	// ErrNotFound instead of a XAPI HANDLE_INVALID.
	if _, err := b.callSession("network.get_name_label", xmlrpcString(networkID)); err != nil {
		return mapXapiErr(err)
	}
	if _, err := b.callSession("network.destroy", xmlrpcString(networkID)); err != nil {
		b.fail(err)
		return mapXapiErr(err)
	}
	return nil
}

// compile-time assertion: *liveBackend satisfies the optional extension seam.
var _ extBackend = (*liveBackend)(nil)
