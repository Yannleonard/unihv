package migrate

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// QemuImgConverter converts virtual-disk images between formats using the
// `qemu-img convert` tool (the industry-standard V2V disk converter, supporting
// vmdk, qcow2, raw, vhdx, vpc/vhd). When source and target formats already match
// it streams the bytes through unchanged (a same-format copy is always valid).
// When qemu-img is NOT installed, or a format is unknown, it returns an explicit
// error instead of silently passthrough-copying — renaming a VMDK to qcow2 does
// NOT produce a bootable disk, so a silent passthrough in production would yield
// an unusable image (P0). Tests that need byte-for-byte passthrough inject
// PassthroughConverter explicitly.
type QemuImgConverter struct{}

// qemuImgFormat maps our DiskFormat to qemu-img's `-O`/`-f` format token.
func qemuImgFormat(f vp.DiskFormat) (string, bool) {
	switch f {
	case vp.DiskVMDK:
		return "vmdk", true
	case vp.DiskQcow2:
		return "qcow2", true
	case vp.DiskRaw:
		return "raw", true
	case vp.DiskVHDX:
		return "vhdx", true
	case vp.DiskVHD:
		return "vpc", true // qemu calls VHD "vpc"
	default:
		return "", false
	}
}

// Convert streams src->dst converting from `from` to `to`. If the formats match it
// copies the bytes through unchanged (legitimate same-format copy). If qemu-img is
// not installed or a format is unknown it returns an explicit error (no silent
// passthrough). Otherwise it stages src to a temp file, runs
// `qemu-img convert -f <from> -O <to>`, and streams the result back out.
func (QemuImgConverter) Convert(ctx context.Context, src io.Reader, dst io.Writer, from, to vp.DiskFormat) (int64, error) {
	// Same format: no conversion needed, stream bytes through unchanged. This is
	// the ONLY legitimate passthrough — a renamed file of the same format is valid.
	if from == to {
		return io.Copy(dst, src)
	}
	fromTok, ok1 := qemuImgFormat(from)
	toTok, ok2 := qemuImgFormat(to)
	if !ok1 || !ok2 {
		// Unknown format: refuse rather than emit a misnamed, unbootable disk.
		return 0, fmt.Errorf("unsupported disk format for conversion: %v -> %v", from, to)
	}
	qemuImg, lookErr := exec.LookPath("qemu-img")
	if lookErr != nil {
		// qemu-img missing: refuse rather than silently passthrough a foreign
		// format (a VMDK renamed to qcow2 will not boot). The container image MUST
		// ship qemu-utils for V2V disk conversion.
		return 0, fmt.Errorf("qemu-img not found: V2V disk conversion requires qemu-utils installed in the container image")
	}

	tmpDir, err := os.MkdirTemp("", "unihv-v2v-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tmpDir)

	inPath := filepath.Join(tmpDir, "in."+fromTok)
	outPath := filepath.Join(tmpDir, "out."+toTok)

	inFile, err := os.Create(inPath)
	if err != nil {
		return 0, err
	}
	if _, err := io.Copy(inFile, src); err != nil {
		_ = inFile.Close()
		return 0, err
	}
	if err := inFile.Close(); err != nil {
		return 0, err
	}

	// qemu-img convert -f <from> -O <to> in out
	cmd := exec.CommandContext(ctx, qemuImg, "convert", "-f", fromTok, "-O", toTok, inPath, outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("qemu-img convert failed: %v: %s", err, string(out))
	}

	outFile, err := os.Open(outPath)
	if err != nil {
		return 0, err
	}
	defer outFile.Close()
	return io.Copy(dst, outFile)
}

// PassthroughConverter copies bytes unchanged regardless of format. It is a TEST
// double only: it is never selected automatically, because a converter that hands
// back a VMDK labelled qcow2 produces an unbootable disk. QemuImgConverter errors
// out instead of degrading to this when qemu-img is missing.
type PassthroughConverter struct{}

// Convert copies src to dst verbatim.
func (PassthroughConverter) Convert(_ context.Context, src io.Reader, dst io.Writer, _, _ vp.DiskFormat) (int64, error) {
	return io.Copy(dst, src)
}
