// import_image.go: import of an appliance (OVA) or a bare disk image (VMDK, VHDX,
// VHD, qcow2, raw) as a NEW VM (ImageImporter). The stream is spooled to the
// staging directory, every disk is converted to qcow2 with qemu-img, pushed into
// the pool through the libvirt stream (importDisk) and attached to a VM created
// from the appliance descriptor (vCPU / memory / firmware).
//
// The image is UNTRUSTED input: archive member names are never used as paths, a
// disk that references another file (backing image, out-of-archive extent) is
// refused, and qemu-img is always told the format instead of probing it.
package kvm

import (
	"archive/tar"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// maxImportDisks bounds what one appliance may carry.
const maxImportDisks = 16

// ovfEnvelope is the subset of an OVF descriptor needed to rebuild the VM.
type ovfEnvelope struct {
	References struct {
		Files []struct {
			ID   string `xml:"id,attr"`
			Href string `xml:"href,attr"`
		} `xml:"File"`
	} `xml:"References"`
	DiskSection struct {
		Disks []struct {
			DiskID  string `xml:"diskId,attr"`
			FileRef string `xml:"fileRef,attr"`
		} `xml:"Disk"`
	} `xml:"DiskSection"`
	VirtualSystem struct {
		Name     string `xml:"Name"`
		Hardware struct {
			Items []struct {
				ResourceType    int    `xml:"ResourceType"`
				VirtualQuantity int64  `xml:"VirtualQuantity"`
				AllocationUnits string `xml:"AllocationUnits"`
				HostResource    string `xml:"HostResource"`
			} `xml:"Item"`
			Configs []struct {
				Key   string `xml:"key,attr"`
				Value string `xml:"value,attr"`
			} `xml:"Config"`
		} `xml:"VirtualHardwareSection"`
	} `xml:"VirtualSystem"`
}

// ovfInfo is what the import needs from a descriptor.
type ovfInfo struct {
	VCPUs    int
	MemoryMB int64
	Firmware vp.Firmware
	// DiskFiles are the disk image hrefs in the order the VM uses them.
	DiskFiles []string
}

// parseOVF extracts vCPU / memory / firmware and the ordered disk files.
func parseOVF(raw []byte) (*ovfInfo, error) {
	var env ovfEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, invalid("the OVF descriptor is not valid XML: %v", err)
	}
	info := &ovfInfo{Firmware: vp.FirmwareBIOS}
	files := map[string]string{}
	for _, f := range env.References.Files {
		files[f.ID] = f.Href
	}
	disks := map[string]string{}
	for _, d := range env.DiskSection.Disks {
		disks[d.DiskID] = files[d.FileRef]
	}
	seen := map[string]bool{}
	for _, it := range env.VirtualSystem.Hardware.Items {
		switch it.ResourceType {
		case 3: // processor
			info.VCPUs = int(it.VirtualQuantity)
		case 4: // memory
			info.MemoryMB = ovfMemoryMB(it.VirtualQuantity, it.AllocationUnits)
		case 17: // disk drive: HostResource "ovf:/disk/<diskId>"
			id := it.HostResource[strings.LastIndex(it.HostResource, "/")+1:]
			if href := disks[id]; href != "" && !seen[href] {
				seen[href] = true
				info.DiskFiles = append(info.DiskFiles, href)
			}
		}
	}
	// Descriptors without disk-drive items: fall back to the DiskSection order.
	if len(info.DiskFiles) == 0 {
		for _, d := range env.DiskSection.Disks {
			if href := files[d.FileRef]; href != "" && !seen[href] {
				seen[href] = true
				info.DiskFiles = append(info.DiskFiles, href)
			}
		}
	}
	for _, c := range env.VirtualSystem.Hardware.Configs {
		if c.Key == "firmware" && strings.EqualFold(c.Value, "efi") {
			info.Firmware = vp.FirmwareUEFI
		}
	}
	return info, nil
}

// ovfMemoryMB converts an OVF memory quantity to MiB ("byte * 2^20" = MiB,
// "byte * 2^30" = GiB, "byte * 2^10" = KiB, plain "byte").
func ovfMemoryMB(qty int64, units string) int64 {
	u := strings.ReplaceAll(strings.ToLower(units), " ", "")
	switch {
	case strings.Contains(u, "2^30") || strings.Contains(u, "giga"):
		return qty * 1024
	case strings.Contains(u, "2^10") || strings.Contains(u, "kilo"):
		return qty / 1024
	case u == "byte" || u == "bytes":
		return qty >> 20
	default: // "byte*2^20", "megabytes", or unspecified (MiB by convention)
		return qty
	}
}

// qemuImgInfo is the subset of `qemu-img info --output=json` we check.
type qemuImgInfo struct {
	Format          string `json:"format"`
	VirtualSize     int64  `json:"virtual-size"`
	BackingFilename string `json:"backing-filename"`
	FormatSpecific  struct {
		Data struct {
			Extents []struct {
				Filename string `json:"filename"`
			} `json:"extents"`
			DataFile string `json:"data-file"`
		} `json:"data"`
	} `json:"format-specific"`
}

// importFormats maps accepted image formats to their qemu-img name.
var importFormats = map[string]string{"vmdk": "vmdk", "vhdx": "vhdx", "vhd": "vpc", "vpc": "vpc", "qcow2": "qcow2", "raw": "raw", "img": "raw"}

// sniffImageFormat recognises the supported formats from the file's magic bytes.
func sniffImageFormat(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	has := func(off int, magic string) bool {
		return len(head) >= off+len(magic) && string(head[off:off+len(magic)]) == magic
	}
	switch {
	case has(257, "ustar"):
		return "ova"
	case has(0, "QFI\xfb"):
		return "qcow2"
	case has(0, "KDMV"), has(0, "COWD"), has(0, "# Disk DescriptorFile"):
		return "vmdk"
	case has(0, "vhdxfile"):
		return "vhdx"
	case has(0, "conectix"):
		return "vhd"
	}
	// A fixed/dynamic VHD carries its "conectix" footer in the last 512 bytes.
	if fi, err := f.Stat(); err == nil && fi.Size() >= 512 {
		foot := make([]byte, 8)
		if _, err := f.ReadAt(foot, fi.Size()-512); err == nil && string(foot) == "conectix" {
			return "vhd"
		}
	}
	return ""
}

// convertToQcow2 validates one untrusted disk image and converts it to qcow2.
// dir is the only directory the image may reference files in.
func convertToQcow2(ctx context.Context, qemuImg, in, format, dir, out string) (int64, error) {
	qfmt, ok := importFormats[strings.ToLower(format)]
	if !ok {
		return 0, invalid("unsupported disk image format %q (vmdk, vhdx, vhd, qcow2, raw)", format)
	}
	infoOut, err := exec.CommandContext(ctx, qemuImg, "info", "-f", qfmt, "--output=json", in).Output()
	if err != nil {
		return 0, invalid("the image is not a valid %s disk: %v", format, err)
	}
	var info qemuImgInfo
	if err := json.Unmarshal(infoOut, &info); err != nil {
		return 0, fmt.Errorf("kvm: cannot read qemu-img info: %w", err)
	}
	if info.BackingFilename != "" || info.FormatSpecific.Data.DataFile != "" {
		return 0, invalid("the image depends on another file (%s), which an import must not follow", firstNonEmpty(info.BackingFilename, info.FormatSpecific.Data.DataFile))
	}
	for _, e := range info.FormatSpecific.Data.Extents {
		// A VMDK descriptor may name extent files: they must be members of the same
		// archive, never an arbitrary path of this machine.
		abs := e.Filename
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(dir, abs)
		}
		if filepath.Dir(filepath.Clean(abs)) != filepath.Clean(dir) {
			return 0, invalid("the VMDK references an extent outside the appliance (%s)", e.Filename)
		}
	}
	if info.VirtualSize <= 0 {
		return 0, invalid("the image has no virtual size")
	}
	cmd := exec.CommandContext(ctx, qemuImg, "convert", "-f", qfmt, "-O", "qcow2", in, out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("qemu-img convert failed: %v: %s", err, strings.TrimSpace(string(msg)))
	}
	return info.VirtualSize, nil
}

// extractOVA unpacks the regular members of an OVA into dir under GENERATED names
// and returns member name -> local path. Member names are only map keys.
func extractOVA(ctx context.Context, ova, dir string) (map[string]string, error) {
	f, err := os.Open(ova)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	members := map[string]string{}
	for i := 0; ; i++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalid("the OVA archive is corrupt: %v", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if len(members) >= maxImportDisks+8 {
			return nil, invalid("the OVA holds too many files")
		}
		ext := strings.ToLower(filepath.Ext(hdr.Name))
		switch ext {
		case ".ovf", ".vmdk", ".vhdx", ".vhd", ".qcow2", ".img", ".raw":
		default:
			continue // manifests, certificates, ISOs: not needed
		}
		local := filepath.Join(dir, fmt.Sprintf("member-%d%s", i, ext))
		out, err := os.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		_, cerr := io.Copy(out, ctxReader{ctx, tr})
		if err := out.Close(); cerr == nil {
			cerr = err
		}
		if cerr != nil {
			return nil, cerr
		}
		members[filepath.Base(filepath.ToSlash(hdr.Name))] = local
	}
	return members, nil
}

// importDiskCtx is importDisk honouring ctx (a cancelled upload is aborted and the
// partial volume removed).
func (b *liveBackend) importDiskCtx(ctx context.Context, spec vp.DiskImportSpec, r io.Reader) (*vp.Volume, error) {
	vol, err := b.importDisk(spec, ctxReader{ctx, r})
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return vol, err
}

// ImportImage imports an OVA appliance or a bare disk image as a new VM
// (vp.ImageImporter). Live backend only.
func (p *Provider) ImportImage(ctx context.Context, spec vp.ImageImportSpec, r io.Reader) (*vp.ImageImportResult, error) {
	if !p.caps.Has(vp.CapImageImport) {
		return nil, vp.ErrUnsupported
	}
	b, ok := p.live()
	if !ok {
		return nil, vp.ErrUnsupported
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, invalid("the imported VM needs a name")
	}
	for _, n := range spec.NICs {
		if err := validateNICSpec(n); err != nil {
			return nil, err
		}
	}
	qemuImg, err := exec.LookPath("qemu-img")
	if err != nil {
		return nil, fmt.Errorf("%w: importing an image needs the qemu-img tool, which is not installed where UniHV runs", vp.ErrUnsupported)
	}
	dir, err := os.MkdirTemp(stagingDir(), "unihv-import-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	spool := filepath.Join(dir, "upload.bin")
	sf, err := os.OpenFile(spool, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_, cerr := io.Copy(sf, ctxReader{ctx, r})
	if err := sf.Close(); cerr == nil {
		cerr = err
	}
	if cerr != nil {
		return nil, fmt.Errorf("receiving the image failed: %w", cerr)
	}

	format := strings.ToLower(strings.TrimPrefix(spec.Format, "."))
	sniffed := sniffImageFormat(spool)
	if format == "" || format == "ovf" {
		format = sniffed
	}
	if format == "" {
		return nil, invalid("the image format could not be recognised; state it (ova, vmdk, vhdx, vhd, qcow2, raw)")
	}
	if sniffed != "" && sniffed != format && !(format == "vpc" && sniffed == "vhd") && format != "raw" {
		return nil, invalid("the image was announced as %s but its content is %s", format, sniffed)
	}

	type srcDisk struct{ path, format string }
	var disks []srcDisk
	vcpus, memMB, firmware := spec.VCPUs, spec.MemoryMB, spec.Firmware
	if format == "ova" {
		work := filepath.Join(dir, "ova")
		if err := os.Mkdir(work, 0o700); err != nil {
			return nil, err
		}
		members, err := extractOVA(ctx, spool, work)
		if err != nil {
			return nil, err
		}
		_ = os.Remove(spool)
		var ovf []byte
		for name, local := range members {
			if strings.EqualFold(filepath.Ext(name), ".ovf") {
				if ovf != nil {
					return nil, invalid("the OVA holds several OVF descriptors")
				}
				if ovf, err = os.ReadFile(local); err != nil {
					return nil, err
				}
			}
		}
		if ovf == nil {
			return nil, invalid("the OVA holds no OVF descriptor")
		}
		info, err := parseOVF(ovf)
		if err != nil {
			return nil, err
		}
		if len(info.DiskFiles) == 0 {
			return nil, invalid("the OVF descriptor lists no disk")
		}
		if len(info.DiskFiles) > maxImportDisks {
			return nil, invalid("the appliance has %d disks (maximum %d)", len(info.DiskFiles), maxImportDisks)
		}
		for _, href := range info.DiskFiles {
			local, ok := members[filepath.Base(filepath.ToSlash(href))]
			if !ok {
				return nil, invalid("the OVF descriptor references disk %q, which is not in the archive", href)
			}
			dfmt := sniffImageFormat(local)
			if dfmt == "" || dfmt == "ova" {
				dfmt = strings.TrimPrefix(strings.ToLower(filepath.Ext(local)), ".")
			}
			disks = append(disks, srcDisk{local, dfmt})
		}
		if vcpus <= 0 {
			vcpus = info.VCPUs
		}
		if memMB <= 0 {
			memMB = info.MemoryMB
		}
		if firmware == "" {
			firmware = info.Firmware
		}
	} else {
		disks = []srcDisk{{spool, format}}
	}
	if vcpus <= 0 || memMB <= 0 {
		return nil, invalid("the image does not say how many vCPUs / how much memory the VM needs: give vcpus and memoryMb")
	}
	if firmware == "" {
		firmware = vp.FirmwareBIOS
	}

	res := &vp.ImageImportResult{VCPUs: vcpus, MemoryMB: memMB}
	rollback := func() {
		for _, v := range res.Disks {
			_ = b.deleteVolumeByPath(v.Path)
		}
	}
	vmSpec := vp.VMSpec{Name: spec.Name, VCPUs: vcpus, MemoryMB: memMB, Firmware: firmware, NICs: spec.NICs}
	for i, d := range disks {
		out := filepath.Join(dir, fmt.Sprintf("disk-%d.qcow2", i))
		if _, err := convertToQcow2(ctx, qemuImg, d.path, d.format, filepath.Dir(d.path), out); err != nil {
			rollback()
			return nil, err
		}
		_ = os.Remove(d.path)
		fi, err := os.Stat(out)
		if err != nil {
			rollback()
			return nil, err
		}
		f, err := os.Open(out)
		if err != nil {
			rollback()
			return nil, err
		}
		vol, err := b.importDiskCtx(ctx, vp.DiskImportSpec{
			StorageID: spec.StorageID, Name: fmt.Sprintf("%s-disk%d", spec.Name, i), Format: vp.DiskQcow2, SizeBytes: fi.Size(),
		}, f)
		_ = f.Close()
		_ = os.Remove(out)
		if err != nil {
			rollback()
			return nil, err
		}
		res.Disks = append(res.Disks, *vol)
		vmSpec.Disks = append(vmSpec.Disks, vp.DiskSpec{SourcePath: vol.Path, Format: vp.DiskQcow2, StorageID: vol.StorageID})
	}
	task, err := p.CreateVM(ctx, vmSpec)
	if err != nil {
		rollback()
		return nil, err
	}
	res.VMID = task.EntityID
	return res, nil
}
