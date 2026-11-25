package xen

import (
	"context"
	"reflect"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestLive_PowerOff: the hard power-off is VM.hard_shutdown, with no clean shutdown
// attempt first, and a halted VM refuses it (conflict), never a silent success.
func TestLive_PowerOff(t *testing.T) {
	f, p := newLiveTest(t)
	ctx := context.Background()
	ok(t, nil2(p.PowerOp(ctx, fkVMHalt, vp.PowerStart)))
	f.resetCalls()
	ok(t, nil2(p.PowerOp(ctx, fkVMHalt, vp.PowerOff)))
	if s := f.str("VM", fkVMHalt, "power_state"); s != "Halted" {
		t.Fatalf("after PowerOff: %s", s)
	}
	if c := f.callsOf("VM.hard_shutdown"); len(c) != 1 || !reflect.DeepEqual(c[0].args, []any{fkVMHalt}) {
		t.Errorf("VM.hard_shutdown calls = %+v", c)
	}
	if c := f.callsOf("VM.clean_shutdown"); len(c) != 0 {
		t.Errorf("PowerOff must not try a clean shutdown: %+v", c)
	}
	task, err := p.PowerOp(ctx, fkVMHalt, vp.PowerOff)
	fails(t, task, err, vp.ErrConflict)
}
