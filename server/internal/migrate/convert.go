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
// the bytes are copied through unchanged. When they differ and qemu-img is not
// installed, Convert returns an error: it never passes bytes through under the
// wrong format label.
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

// Convert streams src->dst converting from `from` to `to`. If the formats match
// it copies the bytes through unchanged. Otherwise (qemu-img required)
// it stages src to a temp file, runs `qemu-img convert -f <from> -O <to>`, and
// streams the result back out.
func (QemuImgConverter) Convert(ctx context.Context, src io.Reader, dst io.Writer, from, to vp.DiskFormat) (int64, error) {
	if from == to {
		return io.Copy(dst, src)
	}
	fromTok, ok1 := qemuImgFormat(from)
	toTok, ok2 := qemuImgFormat(to)
	if !ok1 || !ok2 {
		return 0, fmt.Errorf("disk conversion %s -> %s is not supported", from, to)
	}
	qemuImg, lookErr := lookPath("qemu-img")
	if lookErr != nil {
		// The formats differ and there is no converter. Copying the bytes through
		// would hand the caller an image in the WRONG format labelled as the right
		// one (an unbootable disk or a corrupt backup), so fail instead.
		return 0, fmt.Errorf("disk conversion %s -> %s requires qemu-img, which is not installed: %w", from, to, lookErr)
	}

	tmpDir, err := os.MkdirTemp(StagingDir(), "unihv-v2v-*")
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

// PassthroughConverter copies bytes unchanged regardless of format. Used in tests
// and as the no-qemu-img fallback baseline.
type PassthroughConverter struct{}

// Convert copies src to dst verbatim.
func (PassthroughConverter) Convert(_ context.Context, src io.Reader, dst io.Writer, _, _ vp.DiskFormat) (int64, error) {
	return io.Copy(dst, src)
}

// Available reports whether this server can convert from -> to: identical formats
// need nothing; otherwise both formats must be known to qemu-img and qemu-img
// must be installed. The message names qemu-img and both formats so a pre-flight
// can show it to the operator verbatim.
func (QemuImgConverter) Available(from, to vp.DiskFormat) error {
	if from == to {
		return nil
	}
	if _, ok := qemuImgFormat(from); !ok {
		return fmt.Errorf("disk conversion %s -> %s is not supported", from, to)
	}
	if _, ok := qemuImgFormat(to); !ok {
		return fmt.Errorf("disk conversion %s -> %s is not supported", from, to)
	}
	if _, err := lookPath("qemu-img"); err != nil {
		return fmt.Errorf("disk conversion %s -> %s requires qemu-img, which is not installed on the UniHV server", from, to)
	}
	return nil
}

// lookPath is exec.LookPath, replaceable in tests.
var lookPath = exec.LookPath
