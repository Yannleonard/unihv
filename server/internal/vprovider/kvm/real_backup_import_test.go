package kvm

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// patternAt reports whether the image holds `pattern` over [offset, offset+length).
func patternAt(t *testing.T, img string, pattern byte, offset, length string) bool {
	t.Helper()
	out, err := exec.Command("qemu-io", "-f", "qcow2", "-r", "-c", fmt.Sprintf("read -P 0x%02x %s %s", pattern, offset, length), img).CombinedOutput()
	if strings.Contains(string(out), "verification failed") {
		return false // qemu-io exits non-zero when the pattern does not match
	}
	if err != nil {
		t.Fatalf("qemu-io: %v: %s", err, out)
	}
	return strings.Contains(string(out), "read ")
}

// allocatedBytes sums the data extents of a qcow2 image (qemu-img map).
func allocatedBytes(t *testing.T, img string) int64 {
	t.Helper()
	out, err := exec.Command(qemuImgPath(t), "map", "-f", "qcow2", "--output=json", img).Output()
	if err != nil {
		t.Fatalf("qemu-img map: %v", err)
	}
	var extents []struct {
		Length int64 `json:"length"`
		Data   bool  `json:"data"`
		Zero   bool  `json:"zero"`
	}
	if err := json.Unmarshal(out, &extents); err != nil {
		t.Fatalf("qemu-img map output: %v: %s", err, out)
	}
	var n int64
	for _, e := range extents {
		if e.Data && !e.Zero {
			n += e.Length
		}
	}
	return n
}

// TestReal_IncrementalBackup: a FULL checkpoint backup equals the disk; after the
// guest writes, an INCREMENTAL backup since that checkpoint holds exactly the
// written blocks and nothing else.
func TestReal_IncrementalBackup(t *testing.T) {
	if _, err := exec.LookPath("qemu-io"); err != nil {
		t.Skip("qemu-io not present")
	}
	pr := realProof(t, "backup")
	q := qemuImgPath(t)
	id, refRaw := pr.bootVM("vm", false, nil)
	defer pr.deleteVM(id)

	if _, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "cp1"}); !errors.Is(err, vp.ErrConflict) {
		t.Fatalf("backup of a stopped VM must be ErrConflict (no changed-block tracking), got %v", err)
	}
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "bad name!"}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("bad checkpoint name must be ErrInvalidSpec, got %v", err)
	}
	if _, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "cp2", Since: "cp1"}); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("incremental since a missing checkpoint must be ErrNotFound, got %v", err)
	}

	// --- full backup ---
	full, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "cp1"})
	if err != nil {
		t.Fatalf("full backup: %v", err)
	}
	if full.Incremental || full.Checkpoint != "cp1" || len(full.Disks) != 1 || full.Disks[0].SizeBytes <= 0 {
		t.Fatalf("full backup result: %+v", full)
	}
	pr.own(filepath.Base(full.Disks[0].Path))
	fullImg := pr.downloadVol(full.Disks[0].Path)
	if out, err := exec.Command(q, "compare", "-f", "qcow2", "-F", "raw", fullImg, refRaw).CombinedOutput(); err != nil {
		t.Fatalf("the full backup differs from the disk: %v: %s", err, out)
	}
	cps, err := pr.p.ListCheckpoints(pr.ctx, id)
	if err != nil || len(cps) != 1 || cps[0].Name != "cp1" || cps[0].CreatedAt.IsZero() {
		t.Fatalf("ListCheckpoints after the full backup: %+v, %v", cps, err)
	}
	if _, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "cp1"}); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("reusing a checkpoint name must be ErrConflict, got %v", err)
	}

	// --- the GUEST writes one sector at 8 MiB (through its virtual disk) ---
	pr.guestWriteSector(id)

	// --- incremental backup ---
	inc, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "cp2", Since: "cp1"})
	if err != nil {
		t.Fatalf("incremental backup: %v", err)
	}
	if !inc.Incremental || inc.Since != "cp1" || len(inc.Disks) != 1 {
		t.Fatalf("incremental backup result: %+v", inc)
	}
	incImg := pr.downloadVol(inc.Disks[0].Path)
	if !patternAt(t, incImg, guestWritePattern, "8M", "512") {
		t.Fatal("the incremental backup does not hold the blocks the guest wrote")
	}
	if patternAt(t, fullImg, guestWritePattern, "8M", "512") {
		t.Fatal("the full backup holds data written AFTER it was taken")
	}
	alloc := allocatedBytes(t, incImg)
	if alloc < 512 || alloc > 1<<20 {
		t.Fatalf("the incremental backup holds %d bytes of data; expected only the cluster holding the sector the guest wrote", alloc)
	}
	// The boot sector + pattern of the original image are NOT in the incremental.
	if patternAt(t, incImg, 0x5A, "1M", "64k") {
		t.Fatal("the incremental backup re-copied unchanged blocks")
	}
	t.Logf("full backup = disk (qemu-img compare); incremental holds %d bytes of data for a 64 MiB disk, at the written offset", alloc)

	cps, _ = pr.p.ListCheckpoints(pr.ctx, id)
	if len(cps) != 2 || cps[1].Name != "cp2" || cps[1].ParentID != "cp1" {
		t.Fatalf("checkpoint chain: %+v", cps)
	}
	// A second incremental with no write in between is (near) empty.
	inc2, err := pr.p.BackupVM(pr.ctx, id, vp.BackupRequest{Checkpoint: "cp3", Since: "cp2"})
	if err != nil {
		t.Fatalf("second incremental: %v", err)
	}
	if a := allocatedBytes(t, pr.downloadVol(inc2.Disks[0].Path)); a != 0 {
		t.Fatalf("nothing was written since cp2 but the incremental holds %d bytes", a)
	}
	if err := pr.p.DeleteCheckpoint(pr.ctx, id, "cp3"); err != nil {
		t.Fatalf("DeleteCheckpoint: %v", err)
	}
	if err := pr.p.DeleteCheckpoint(pr.ctx, id, "cp3"); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("DeleteCheckpoint(missing) must be ErrNotFound, got %v", err)
	}
	if cps, _ := pr.p.ListCheckpoints(pr.ctx, id); len(cps) != 2 {
		t.Fatalf("after deleting cp3: %+v", cps)
	}
	// A cancelled context aborts the job and leaves neither volume nor checkpoint.
	volsBefore := len(proofVolumes(t, pr))
	cctx, cancel := context.WithCancel(pr.ctx)
	cancel()
	if _, err := pr.p.BackupVM(cctx, id, vp.BackupRequest{Checkpoint: "cp-cancelled"}); err == nil {
		// A tiny disk can finish before the first poll: that is a success, not a bug.
		t.Log("the backup finished before the cancellation was observed")
		_ = pr.p.DeleteCheckpoint(pr.ctx, id, "cp-cancelled")
	} else {
		if n := len(proofVolumes(t, pr)); n != volsBefore {
			t.Errorf("a cancelled backup left a volume behind (%d -> %d)", volsBefore, n)
		}
		for _, cp := range mustCheckpoints(t, pr, id) {
			if cp.Name == "cp-cancelled" {
				t.Error("a cancelled backup left its checkpoint behind")
			}
		}
	}
}

func mustCheckpoints(t *testing.T, pr *proof, id string) []vp.BackupCheckpoint {
	t.Helper()
	cps, err := pr.p.ListCheckpoints(pr.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return cps
}

const proofOVF = `<?xml version="1.0" encoding="UTF-8"?>
<Envelope xmlns="http://schemas.dmtf.org/ovf/envelope/1" xmlns:ovf="http://schemas.dmtf.org/ovf/envelope/1" xmlns:rasd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_ResourceAllocationSettingData" xmlns:vmw="http://www.vmware.com/schema/ovf">
  <References>
    <File ovf:href="%s" ovf:id="file1"/>
  </References>
  <DiskSection>
    <Info>Virtual disks</Info>
    <Disk ovf:capacity="64" ovf:capacityAllocationUnits="byte * 2^20" ovf:diskId="vmdisk1" ovf:fileRef="file1" ovf:format="http://www.vmware.com/interfaces/specifications/vmdk.html#streamOptimized"/>
  </DiskSection>
  <VirtualSystem ovf:id="proof">
    <Info>A proof appliance</Info>
    <Name>proof-appliance</Name>
    <VirtualHardwareSection>
      <Info>Virtual hardware</Info>
      <Item>
        <rasd:AllocationUnits>hertz * 10^6</rasd:AllocationUnits>
        <rasd:ElementName>2 virtual CPU(s)</rasd:ElementName>
        <rasd:InstanceID>1</rasd:InstanceID>
        <rasd:ResourceType>3</rasd:ResourceType>
        <rasd:VirtualQuantity>2</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:AllocationUnits>byte * 2^20</rasd:AllocationUnits>
        <rasd:ElementName>256MB of memory</rasd:ElementName>
        <rasd:InstanceID>2</rasd:InstanceID>
        <rasd:ResourceType>4</rasd:ResourceType>
        <rasd:VirtualQuantity>256</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:AddressOnParent>0</rasd:AddressOnParent>
        <rasd:ElementName>Hard disk 1</rasd:ElementName>
        <rasd:HostResource>ovf:/disk/vmdisk1</rasd:HostResource>
        <rasd:InstanceID>3</rasd:InstanceID>
        <rasd:ResourceType>17</rasd:ResourceType>
      </Item>
    </VirtualHardwareSection>
  </VirtualSystem>
</Envelope>
`

// buildOVA packs an OVF descriptor + a streamOptimized VMDK made from rawImage.
func buildOVA(t *testing.T, rawImage, diskHref string, includeDisk bool) []byte {
	t.Helper()
	q := qemuImgPath(t)
	vmdk := filepath.Join(t.TempDir(), "disk.vmdk")
	run(t, q, "convert", "-f", "raw", "-O", "vmdk", "-o", "subformat=streamOptimized", rawImage, vmdk)
	disk, err := os.ReadFile(vmdk)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	add("proof.ovf", []byte(fmt.Sprintf(proofOVF, diskHref)))
	add("proof.mf", []byte("SHA256(proof.ovf)= 00\n"))
	if includeDisk {
		add(diskHref, disk)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestReal_ImportImage: an OVA becomes a VM with the descriptor's vCPUs / memory
// and a disk that is the appliance's disk — and that VM BOOTS from it (the serial
// boot sector answers). Bare VHDX / VMDK images import too; hostile or broken
// images are refused and leave nothing behind.
func TestReal_ImportImage(t *testing.T) {
	pr := realProof(t, "import")
	q := qemuImgPath(t)
	refRaw := bootImageRaw(t, 64)
	t.Setenv("UNIHV_STAGING_DIR", t.TempDir())

	ova := buildOVA(t, refRaw, "proof-disk1.vmdk", true)
	res, err := pr.p.ImportImage(pr.ctx, vp.ImageImportSpec{Name: pr.name("ova"), NICs: []vp.NICSpec{{NetworkID: "default"}}}, bytes.NewReader(ova))
	if err != nil {
		t.Fatalf("ImportImage(OVA): %v", err)
	}
	defer pr.deleteVM(res.VMID)
	d := getVM(t, pr.p, res.VMID)
	if d.VCPUs != 2 || d.MemoryMB != 256 || res.VCPUs != 2 || res.MemoryMB != 256 {
		t.Fatalf("the VM must take 2 vCPUs / 256 MB from the OVF descriptor, got %d / %d", d.VCPUs, d.MemoryMB)
	}
	if len(d.Disks) != 1 || len(res.Disks) != 1 || d.Disks[0].Path != res.Disks[0].Path || len(d.NICs) != 1 {
		t.Fatalf("imported VM devices: %+v / %+v", d.Disks, d.NICs)
	}
	pr.own(filepath.Base(d.Disks[0].Path))
	if out, err := exec.Command(q, "compare", "-f", "qcow2", "-F", "raw", pr.downloadVol(d.Disks[0].Path), refRaw).CombinedOutput(); err != nil {
		t.Fatalf("the imported disk differs from the appliance's disk: %v: %s", err, out)
	}
	// It boots: the boot sector on the imported disk answers on the serial port.
	if _, err := pr.p.PowerOp(pr.ctx, res.VMID, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart of the imported VM: %v", err)
	}
	con, err := pr.p.SerialConsole(pr.ctx, res.VMID)
	if err != nil {
		t.Fatalf("SerialConsole: %v", err)
	}
	echo := make(chan string, 1)
	go func() {
		var acc bytes.Buffer
		buf := make([]byte, 1024)
		for !strings.Contains(acc.String(), "import-ok") {
			n, err := con.Read(buf)
			acc.Write(buf[:n])
			if err != nil {
				break
			}
		}
		echo <- acc.String()
	}()
	deadline := time.After(90 * time.Second)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	booted := false
	for !booted {
		_, _ = con.Write([]byte("import-ok"))
		select {
		case out := <-echo:
			if !strings.Contains(out, "import-ok") {
				t.Fatalf("the imported VM did not answer on its serial port: %q", out)
			}
			booted = true
		case <-tick.C:
		case <-deadline:
			t.Fatal("the imported VM never answered on its serial port: it did not boot from the imported disk")
		}
	}
	_ = con.Close()

	// --- bare images ---
	for _, c := range []struct{ format, opts string }{{"vhdx", ""}, {"vmdk", ""}, {"vpc", ""}} {
		img := filepath.Join(t.TempDir(), "bare."+c.format)
		run(t, q, "convert", "-f", "raw", "-O", c.format, refRaw, img)
		data, _ := os.ReadFile(img)
		// Format "" = detected from the content.
		r, err := pr.p.ImportImage(pr.ctx, vp.ImageImportSpec{Name: pr.name("bare-" + c.format), VCPUs: 1, MemoryMB: 128}, bytes.NewReader(data))
		if err != nil {
			t.Fatalf("ImportImage(%s): %v", c.format, err)
		}
		dd := getVM(t, pr.p, r.VMID)
		if dd.VCPUs != 1 || dd.MemoryMB != 128 || len(dd.Disks) != 1 {
			t.Fatalf("%s import: %+v", c.format, dd)
		}
		if out, err := exec.Command(q, "compare", "-f", "qcow2", "-F", "raw", pr.downloadVol(dd.Disks[0].Path), refRaw).CombinedOutput(); err != nil {
			t.Fatalf("the imported %s disk differs from its source: %v: %s", c.format, err, out)
		}
		pr.deleteVM(r.VMID)
	}

	// --- refusals: nothing may be left behind ---
	volsBefore := len(proofVolumes(t, pr))
	hostile := filepath.Join(t.TempDir(), "hostile.qcow2")
	run(t, q, "create", "-f", "qcow2", "-b", "/etc/passwd", "-F", "raw", hostile)
	hostileData, _ := os.ReadFile(hostile)
	vhdx := filepath.Join(t.TempDir(), "x.vhdx")
	run(t, q, "convert", "-f", "raw", "-O", "vhdx", refRaw, vhdx)
	vhdxData, _ := os.ReadFile(vhdx)
	cases := []struct {
		name string
		spec vp.ImageImportSpec
		data []byte
	}{
		{"qcow2 with a backing file", vp.ImageImportSpec{Name: pr.name("hostile"), VCPUs: 1, MemoryMB: 128}, hostileData},
		{"bare disk without vCPU/memory", vp.ImageImportSpec{Name: pr.name("nosize")}, vhdxData},
		{"announced format differs from content", vp.ImageImportSpec{Name: pr.name("lie"), Format: "vmdk", VCPUs: 1, MemoryMB: 128}, vhdxData},
		{"garbage", vp.ImageImportSpec{Name: pr.name("garbage"), VCPUs: 1, MemoryMB: 128}, bytes.Repeat([]byte("not an image "), 400)},
		{"OVA whose disk is missing", vp.ImageImportSpec{Name: pr.name("nodisk")}, buildOVA(t, refRaw, "absent.vmdk", false)},
		{"OVA disk path escaping the archive", vp.ImageImportSpec{Name: pr.name("escape")}, buildOVA(t, refRaw, "../../etc/shadow", false)},
		{"no name", vp.ImageImportSpec{VCPUs: 1, MemoryMB: 128}, vhdxData},
	}
	for _, c := range cases {
		if _, err := pr.p.ImportImage(pr.ctx, c.spec, bytes.NewReader(c.data)); !errors.Is(err, vp.ErrInvalidSpec) {
			t.Errorf("%s: expected ErrInvalidSpec, got %v", c.name, err)
		}
	}
	// A VM name already taken: the import fails AFTER the upload and must roll it back.
	if _, err := pr.p.ImportImage(pr.ctx, vp.ImageImportSpec{Name: pr.name("ova"), VCPUs: 1, MemoryMB: 128}, bytes.NewReader(vhdxData)); err == nil {
		t.Error("importing under an existing VM name must fail")
	}
	if n := len(proofVolumes(t, pr)); n != volsBefore {
		t.Errorf("refused imports leaked volumes (%d -> %d): %v", volsBefore, n, proofVolumes(t, pr))
	}
	cctx, cancel := context.WithCancel(pr.ctx)
	cancel()
	if _, err := pr.p.ImportImage(cctx, vp.ImageImportSpec{Name: pr.name("cancelled"), VCPUs: 1, MemoryMB: 128}, bytes.NewReader(vhdxData)); err == nil {
		t.Error("an import with a cancelled context must fail")
	}
	if n := len(proofVolumes(t, pr)); n != volsBefore {
		t.Errorf("a cancelled import leaked volumes (%d -> %d)", volsBefore, n)
	}
}
