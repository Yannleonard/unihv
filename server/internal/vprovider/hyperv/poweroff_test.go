package hyperv

import (
	"errors"
	"testing"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// TestPlanPowerOff: the hard power-off never asks the guest to shut down, is a no-op
// on a VM that is already off and refuses to discard a saved state.
func TestPlanPowerOff(t *testing.T) {
	for _, cur := range []enabledState{enabledRunning, enabledPaused} {
		p, err := planPowerOp(vp.PowerOff, cur)
		if err != nil || p.GuestShutdown || p.Noop || p.RequestedState != reqStateOff || p.Want != enabledStopped {
			t.Errorf("PowerOff from %v = %+v, %v; want a plain turn-off", cur, p, err)
		}
	}
	if p, err := planPowerOp(vp.PowerOff, enabledStopped); err != nil || !p.Noop {
		t.Errorf("PowerOff on a stopped VM = %+v, %v; want a no-op", p, err)
	}
	if _, err := planPowerOp(vp.PowerOff, enabledSaved); !errors.Is(err, vp.ErrConflict) {
		t.Errorf("PowerOff on a saved VM = %v; want ErrConflict", err)
	}
	// The graceful stop still goes through the guest.
	if p, _ := planPowerOp(vp.PowerStop, enabledRunning); !p.GuestShutdown {
		t.Errorf("PowerStop must still request a guest shutdown: %+v", p)
	}
	if !vp.PowerOff.Valid() || vp.PowerOpCapability(vp.PowerOff) != vp.CapPowerStop {
		t.Errorf("PowerOff must be a valid op gated on the power_stop capability")
	}
}
