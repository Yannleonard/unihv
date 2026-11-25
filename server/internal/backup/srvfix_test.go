package backup

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
	"github.com/gtek-it/castor/server/internal/vprovider/sim"
)

// noConverter behaves like a server without qemu-img: it can only pass identical
// formats through, and says so up front.
type noConverter struct{ converted int }

func (c *noConverter) Available(from, to vp.DiskFormat) error {
	if from == to {
		return nil
	}
	return errors.New("disk conversion " + string(from) + " -> " + string(to) + " requires qemu-img, which is not installed on the UniHV server")
}

func (c *noConverter) Convert(_ context.Context, src io.Reader, dst io.Writer, from, to vp.DiskFormat) (int64, error) {
	c.converted++
	if from != to {
		return 0, errors.New("conversion attempted without a converter")
	}
	return io.Copy(dst, src)
}

type twoReg map[string]vp.HypervisorProvider

func (r twoReg) Get(id string) (vp.HypervisorProvider, bool) { p, ok := r[id]; return p, ok }

// TestConverterCheckedBeforeBackupAndRestore: when a format conversion is needed
// and no converter is available, backup and restore fail BEFORE touching the VM or
// downloading the artifact, with a message naming qemu-img and both formats.
func TestConverterCheckedBeforeBackupAndRestore(t *testing.T) {
	kvm := sim.New("kvm-1", sim.WithKind(vp.KindKVM))
	esxi := sim.New("esxi-1", sim.WithKind(vp.KindVMware))
	hv := sim.New("hv-1", sim.WithKind(vp.KindHyperV))
	ms, mr := newMemStore(), newMemRecorder()
	conv := &noConverter{}
	seq := 0
	e := New(twoReg{"kvm-1": kvm, "esxi-1": esxi, "hv-1": hv}, fixedBackends{store: ms}, mr, conv,
		func() string { seq++; return "bkp-" + itoa(seq) })
	ctx := context.Background()

	// Backup of a VMDK source needs vmdk -> qcow2: refused up front, nothing recorded.
	_, err := e.BackupNow(ctx, BackupRequest{ProviderID: "esxi-1", VMID: firstVMID(t, esxi), BackendID: "be-1"})
	if err == nil || !strings.Contains(err.Error(), "qemu-img") || !strings.Contains(err.Error(), "vmdk") || !strings.Contains(err.Error(), "qcow2") {
		t.Fatalf("backup without converter: err = %v", err)
	}
	if mr.count() != 0 || conv.converted != 0 {
		t.Fatalf("backup started despite the missing converter (records=%d, conversions=%d)", mr.count(), conv.converted)
	}
	if snaps, _ := esxi.ListSnapshots(ctx, firstVMID(t, esxi)); len(snaps) != 0 {
		t.Fatalf("a snapshot was taken before the converter check: %v", snaps)
	}

	// A qcow2 source needs no conversion: the backup works.
	rec, err := e.BackupNow(ctx, BackupRequest{ProviderID: "kvm-1", VMID: firstVMID(t, kvm), BackendID: "be-1"})
	if err != nil {
		t.Fatalf("same-format backup: %v", err)
	}

	// Restoring it onto Hyper-V needs qcow2 -> vhdx: refused before the download.
	before := conv.converted
	_, err = e.Restore(ctx, RestoreRequest{BackupID: rec.ID, TargetProviderID: "hv-1"})
	if err == nil || !strings.Contains(err.Error(), "qemu-img") || !strings.Contains(err.Error(), "vhdx") {
		t.Fatalf("restore without converter: err = %v", err)
	}
	if conv.converted != before {
		t.Fatal("restore reached the converter despite the failed availability check")
	}
	// Restoring onto KVM (same format) still works.
	if _, err := e.Restore(ctx, RestoreRequest{BackupID: rec.ID, TargetProviderID: "kvm-1", TargetName: "r1"}); err != nil {
		t.Fatalf("same-format restore: %v", err)
	}
}
