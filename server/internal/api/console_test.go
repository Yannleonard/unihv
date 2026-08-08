package api

import (
	"testing"

	"github.com/gtek-it/castor/server/internal/vprovider"
)

// TestNormalizePointer pins the contract the native console providers rely on: the
// browser sends FRAME pixels (the frame is a scaled thumbnail of the guest screen) and
// the provider receives a device-independent 0..NativeConsoleAbsMax position, which it
// re-expands with the guest's real resolution. Sending raw frame pixels down instead
// put the pointer in the wrong place on every guest whose resolution differed from the
// requested frame size.
func TestNormalizePointer(t *testing.T) {
	const maxAbs = vprovider.NativeConsoleAbsMax
	cases := []struct {
		name         string
		x, y         int
		width        int
		height       int
		wantX, wantY int
	}{
		{"origin", 0, 0, 1024, 768, 0, 0},
		{"bottom-right corner reaches the max", 1023, 767, 1024, 768, maxAbs, maxAbs},
		{"small frame maps to the same range", 319, 239, 320, 240, maxAbs, maxAbs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotX, gotY := normalizePointer(tc.x, tc.y, tc.width, tc.height)
			if gotX != tc.wantX || gotY != tc.wantY {
				t.Fatalf("normalizePointer(%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
					tc.x, tc.y, tc.width, tc.height, gotX, gotY, tc.wantX, tc.wantY)
			}
		})
	}
}

// TestNormalizePointerCenterStaysCentered checks the middle of the frame lands within a
// pixel of the middle of the range (integer division makes an exact midpoint
// impossible on an even-width frame).
func TestNormalizePointerCenterStaysCentered(t *testing.T) {
	const maxAbs = vprovider.NativeConsoleAbsMax
	x, y := normalizePointer(511, 383, 1024, 768)
	// One frame pixel is maxAbs/1023 ≈ 64 units wide; allow that much slack.
	const tolerance = maxAbs / 1000
	if diff := abs(x - maxAbs/2); diff > tolerance {
		t.Errorf("x = %d, want within %d of %d", x, tolerance, maxAbs/2)
	}
	if diff := abs(y - maxAbs/2); diff > tolerance {
		t.Errorf("y = %d, want within %d of %d", y, tolerance, maxAbs/2)
	}
}

// TestNormalizePointerNeverDividesByZero guards the degenerate frame size (a 1px frame
// is rejected upstream, but the helper must not panic).
func TestNormalizePointerNeverDividesByZero(t *testing.T) {
	if x, y := normalizePointer(0, 0, 1, 1); x != 0 || y != 0 {
		t.Fatalf("normalizePointer on a 1x1 frame = (%d,%d), want (0,0)", x, y)
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
