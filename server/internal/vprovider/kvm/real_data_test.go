package kvm

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	libvirt "github.com/digitalocean/go-libvirt"
	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// cdromSources lists the <source file> of the domain's CD-ROM drives.
func cdromSources(t *testing.T, pr *proof, id string) []string {
	t.Helper()
	var dx struct {
		Devices struct {
			Disks []struct {
				Device string `xml:"device,attr"`
				Source struct {
					File string `xml:"file,attr"`
				} `xml:"source"`
			} `xml:"disk"`
		} `xml:"devices"`
	}
	if err := xmlUnmarshal(rawXML(t, pr.live, id, libvirt.DomainXMLInactive), &dx); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range dx.Devices.Disks {
		if d.Device == "cdrom" && d.Source.File != "" {
			out = append(out, d.Source.File)
		}
	}
	return out
}

// TestReal_SeedISO: the cloud-init / sysprep seed ISOs are built in the app's own
// staging directory and PUSHED to the pool through libvirt (no write to the
// hypervisor's filesystem), carry the rendered data, and are removed with the VM.
func TestReal_SeedISO(t *testing.T) {
	if _, err := exec.LookPath("xorriso"); err != nil {
		t.Skip("xorriso not present")
	}
	pr := realProof(t, "seed")
	staging := t.TempDir()
	t.Setenv("UNIHV_STAGING_DIR", staging)

	id := pr.emptyVM("vm", false, func(s *vp.VMSpec) {
		s.CloudInit = &vp.CloudInitSpec{Hostname: "proof-host-4711", Username: "admin", Password: "S3cr3t!pw", RunCmd: []string{"echo proof-runcmd"}}
		s.Sysprep = &vp.SysprepSpec{ComputerName: "PROOFWIN4711", AdminPassword: "W1nd0ws!"}
	})
	defer pr.deleteVM(id)
	seeds := cdromSources(t, pr, id)
	if len(seeds) != 2 {
		t.Fatalf("expected the cloud-init and sysprep seed cdroms, got %v", seeds)
	}
	want := map[string][]string{
		"-seed.iso":    {"proof-host-4711", "proof-runcmd", "S3cr3t!pw", "CD001", "cidata"},
		"-sysprep.iso": {"PROOFWIN4711", "CD001", "sysprep"},
	}
	for _, s := range seeds {
		pr.own(filepath.Base(s))
		if !volExists(pr.live, s) {
			t.Fatalf("seed %s is not a storage volume: it was not pushed through libvirt", s)
		}
		content, err := os.ReadFile(pr.downloadVol(s))
		if err != nil {
			t.Fatal(err)
		}
		matched := false
		for suffix, needles := range want {
			if !strings.HasSuffix(s, suffix) {
				continue
			}
			matched = true
			for _, n := range needles {
				if !bytes.Contains(content, []byte(n)) {
					t.Errorf("seed %s does not contain %q", filepath.Base(s), n)
				}
			}
		}
		if !matched {
			t.Errorf("unexpected seed volume name %s", s)
		}
	}
	if entries, _ := os.ReadDir(staging); len(entries) != 0 {
		t.Errorf("the staging directory was not cleaned: %v", entries)
	}
	// The VM starts with its seeds attached.
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatalf("PowerStart with seed cdroms: %v", err)
	}
	// Deleting the VM (even WITHOUT DeleteDisks) removes its seeds.
	disk := getVM(t, pr.p, id).Disks[0].Path
	if _, err := pr.p.DeleteVM(pr.ctx, id, vp.DeleteOptions{Force: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	for _, s := range seeds {
		if volExists(pr.live, s) {
			t.Errorf("seed %s survived the deletion of its VM", s)
		}
	}
	if !volExists(pr.live, disk) {
		t.Errorf("DeleteVM without DeleteDisks removed the data disk")
	}
	_ = pr.live.deleteVolumeByPath(disk)

	// xorriso missing: a clear error, and nothing left behind.
	before := proofVolumes(t, pr)
	t.Setenv("PATH", t.TempDir())
	_, err := pr.p.CreateVM(pr.ctx, vp.VMSpec{Name: pr.name("noxorriso"), VCPUs: 1, MemoryMB: 128,
		Disks: []vp.DiskSpec{{CapacityGB: 0.0625}}, CloudInit: &vp.CloudInitSpec{Hostname: "x"}})
	if !errors.Is(err, vp.ErrUnsupported) || !strings.Contains(err.Error(), "xorriso") {
		t.Fatalf("without xorriso the create must fail with a clear ErrUnsupported, got %v", err)
	}
	if after := proofVolumes(t, pr); len(after) != len(before) {
		t.Fatalf("the failed create leaked volumes: %v", after)
	}
	vms, err := pr.p.ListVMs(pr.ctx, vp.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vms {
		if v.Name == pr.name("noxorriso") {
			t.Fatal("the failed create left the VM defined")
		}
	}
}

// TestReal_ExportDisks: a multi-disk VM is exported disk by disk (and refused as a
// single stream), each export carries exactly the disk's content in the requested
// format, with no temporary copy when no conversion is needed.
func TestReal_ExportDisks(t *testing.T) {
	pr := realProof(t, "export")
	q := qemuImgPath(t)
	staging := t.TempDir()
	t.Setenv("UNIHV_STAGING_DIR", staging)
	id, refRaw := pr.bootVM("vm", false, func(s *vp.VMSpec) {
		s.Disks = append(s.Disks, vp.DiskSpec{CapacityGB: 0.03125, Format: vp.DiskRaw})
	})
	defer pr.deleteVM(id)
	d := getVM(t, pr.p, id)
	if len(d.Disks) != 2 {
		t.Fatalf("want 2 disks, got %+v", d.Disks)
	}

	// Single-stream export of a multi-disk VM would silently drop a disk: refused.
	if rc, info, err := pr.p.ExportVM(pr.ctx, id, vp.DiskQcow2); !errors.Is(err, vp.ErrUnsupported) || !strings.Contains(err.Error(), "2 disks") {
		if rc != nil {
			rc.Close()
		}
		t.Fatalf("ExportVM of a 2-disk VM must be refused, got info=%+v err=%v", info, err)
	}

	compare := func(got, gotFmt, ref, refFmt string) {
		t.Helper()
		if out, err := exec.Command(q, "compare", "-f", gotFmt, "-F", refFmt, got, ref).CombinedOutput(); err != nil {
			t.Fatalf("exported disk differs from the source: %v: %s", err, out)
		}
	}
	for _, c := range []struct {
		format vp.DiskFormat
		qfmt   string
	}{{vp.DiskQcow2, "qcow2"}, {vp.DiskRaw, "raw"}, {vp.DiskVMDK, "vmdk"}, {vp.DiskVHDX, "vhdx"}} {
		rc, info, err := pr.p.ExportDisk(pr.ctx, id, d.Disks[0].ID, c.format)
		if err != nil {
			t.Fatalf("ExportDisk %s: %v", c.format, err)
		}
		if c.format == vp.DiskQcow2 {
			// Same format, stopped VM: streamed as is, nothing staged.
			if entries, _ := os.ReadDir(staging); len(entries) != 0 {
				t.Errorf("a same-format export must not stage a copy, found %v", entries)
			}
		} else if entries, _ := os.ReadDir(staging); len(entries) != 1 {
			t.Errorf("a converting export stages its work in UNIHV_STAGING_DIR, found %v", entries)
		}
		got := drain(t, rc, "disk0."+c.qfmt)
		fi, _ := os.Stat(got)
		if info.DiskID != d.Disks[0].ID || info.Format != c.format || (info.SizeBytes != 0 && info.SizeBytes != fi.Size()) {
			t.Errorf("export info %+v does not match the %d-byte stream", info, fi.Size())
		}
		if out := run(t, q, "info", got); !strings.Contains(out, "file format: "+c.qfmt) {
			t.Errorf("exported file is not %s: %s", c.qfmt, out)
		}
		compare(got, c.qfmt, refRaw, "raw")
		if entries, _ := os.ReadDir(staging); len(entries) != 0 {
			t.Errorf("staging not cleaned after closing the %s export: %v", c.format, entries)
		}
	}
	// The second disk (raw, blank) exports too, with its own size.
	rc, _, err := pr.p.ExportDisk(pr.ctx, id, d.Disks[1].ID, vp.DiskQcow2)
	if err != nil {
		t.Fatalf("ExportDisk disk 2: %v", err)
	}
	got := drain(t, rc, "disk1.qcow2")
	if out := run(t, q, "info", got); !strings.Contains(out, "virtual size: 32 MiB") {
		t.Errorf("second disk export: %s", out)
	}
	if _, _, err := pr.p.ExportDisk(pr.ctx, id, "no-such-disk", vp.DiskRaw); !errors.Is(err, vp.ErrNotFound) {
		t.Errorf("ExportDisk(missing disk) must be ErrNotFound, got %v", err)
	}
	if _, _, err := pr.p.ExportDisk(pr.ctx, id, d.Disks[0].ID, "floppy"); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Errorf("ExportDisk(bad format) must be ErrInvalidSpec, got %v", err)
	}
	// A cancelled context stops a converting export.
	cctx, cancel := context.WithCancel(pr.ctx)
	cancel()
	if rc, _, err := pr.p.ExportDisk(cctx, id, d.Disks[0].ID, vp.DiskVMDK); err == nil {
		rc.Close()
		t.Error("ExportDisk with a cancelled context must fail")
	}
	if entries, _ := os.ReadDir(staging); len(entries) != 0 {
		t.Errorf("a cancelled export left staging files: %v", entries)
	}

	// Running VM: the disk in use is exported (shared lock), same content.
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatal(err)
	}
	rc, _, err = pr.p.ExportDisk(pr.ctx, id, d.Disks[0].ID, vp.DiskRaw)
	if err != nil {
		t.Fatalf("ExportDisk on a running VM: %v", err)
	}
	compare(drain(t, rc, "running.raw"), "raw", refRaw, "raw")
}

// TestReal_DiskEncryption: a disk created with Encryption is a real LUKS volume
// whose key lives in a libvirt secret (never in the VM definition), the VM starts
// on it, and deleting the VM removes the volume AND the key.
func TestReal_DiskEncryption(t *testing.T) {
	pr := realProof(t, "luks")
	const pass = "correct horse battery staple 4711"
	if _, err := pr.p.CreateVM(pr.ctx, vp.VMSpec{Name: pr.name("nopass"), VCPUs: 1, MemoryMB: 128,
		Disks: []vp.DiskSpec{{CapacityGB: 0.0625, Encryption: &vp.DiskEncryptionSpec{}}}}); !errors.Is(err, vp.ErrInvalidSpec) {
		t.Fatalf("encryption without a passphrase must be ErrInvalidSpec, got %v", err)
	}
	id := pr.emptyVM("vm", false, func(s *vp.VMSpec) {
		s.Disks = []vp.DiskSpec{{CapacityGB: 0.0625, Encryption: &vp.DiskEncryptionSpec{Passphrase: pass}}}
	})
	defer pr.deleteVM(id)
	d := getVM(t, pr.p, id)
	if len(d.Disks) != 1 || !d.Disks[0].Encrypted {
		t.Fatalf("GetVM does not report the disk as encrypted: %+v", d.Disks)
	}
	path := d.Disks[0].Path
	pr.own(filepath.Base(path))
	secure := rawXML(t, pr.live, id, libvirt.DomainXMLSecure|libvirt.DomainXMLInactive)
	xmlHas(t, "domain XML", secure, "<encryption format='luks'", "<secret type='passphrase' uuid='")
	if strings.Contains(secure, pass) {
		t.Fatal("the passphrase is stored in the VM definition")
	}
	model, _, err := pr.live.domainModel(pr.live.l, mustDom(t, pr, id), libvirt.DomainXMLInactive)
	if err != nil || model.Disks[0].SecretUUID == "" {
		t.Fatalf("secret UUID not found in the definition: %v", err)
	}
	secretUUID := model.Disks[0].SecretUUID
	u, _ := parseUUID(secretUUID)
	secret, err := pr.live.l.SecretLookupByUUID(u)
	if err != nil {
		t.Fatalf("the libvirt secret %s does not exist: %v", secretUUID, err)
	}
	// libvirt refuses to hand a PRIVATE secret's value back over the API.
	if val, err := pr.live.l.SecretGetValue(secret, 0); err == nil {
		t.Fatalf("the disk key is readable through the API: %q", val)
	}
	// The volume really is LUKS: magic bytes on disk, and no plaintext structure.
	head, err := os.ReadFile(pr.downloadVol(path))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(head, []byte("LUKS\xba\xbe")) {
		t.Fatalf("the volume does not start with the LUKS magic: % x", head[:8])
	}
	// qemu opens it with the secret: the VM starts.
	if _, err := pr.p.PowerOp(pr.ctx, id, vp.PowerStart); err != nil {
		t.Fatalf("a VM with an encrypted disk must start: %v", err)
	}
	if st := getVM(t, pr.p, id).State; st != vp.StateRunning {
		t.Fatalf("state %s", st)
	}
	if _, _, err := pr.p.ExportDisk(pr.ctx, id, d.Disks[0].ID, vp.DiskRaw); !errors.Is(err, vp.ErrUnsupported) {
		t.Errorf("exporting an encrypted disk must be refused, got %v", err)
	}
	// A hot-added encrypted disk works the same way.
	if _, err := pr.p.AttachDisk(pr.ctx, id, vp.DiskSpec{CapacityGB: 0.0625, Encryption: &vp.DiskEncryptionSpec{Passphrase: "second key"}}); err != nil {
		t.Fatalf("hot-attach of an encrypted disk: %v", err)
	}
	d = getVM(t, pr.p, id)
	if len(d.Disks) != 2 || !d.Disks[1].Encrypted {
		t.Fatalf("hot-attached encrypted disk: %+v", d.Disks)
	}
	secretsBefore := countProofSecrets(t, pr)
	if secretsBefore != 2 {
		t.Fatalf("expected 2 disk keys in libvirt, found %d", secretsBefore)
	}
	if _, err := pr.p.DeleteVM(pr.ctx, id, vp.DeleteOptions{Force: true, DeleteDisks: true}); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}
	if volExists(pr.live, path) {
		t.Error("the encrypted volume survived DeleteVM(DeleteDisks)")
	}
	if n := countProofSecrets(t, pr); n != 0 {
		t.Errorf("%d disk key(s) survived the deletion of the VM and its disks", n)
	}
}

func mustDom(t *testing.T, pr *proof, id string) libvirt.Domain {
	t.Helper()
	_, dom, ok := pr.live.domainHandle(id)
	if !ok {
		t.Fatalf("domain %s not found", id)
	}
	return dom
}

func countProofSecrets(t *testing.T, pr *proof) int {
	t.Helper()
	secrets, _, err := pr.live.l.ConnectListAllSecrets(1, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range secrets {
		if x, err := pr.live.l.SecretGetXMLDesc(s, 0); err == nil && strings.Contains(x, pr.prefix) {
			n++
		}
	}
	return n
}
