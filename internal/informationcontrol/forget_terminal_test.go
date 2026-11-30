package informationcontrol

import (
	"context"
	"errors"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
)

type terminalGuardAuthority struct {
	state contract.ControlState
	wrote bool
}

func (a *terminalGuardAuthority) ReadControl() contract.ControlState { return a.state }
func (a *terminalGuardAuthority) CompareAndSwapControl(uint64, contract.ControlState) (contract.ControlState, error) {
	a.wrote = true
	return contract.ControlState{}, errors.New("unexpected commit")
}

func TestControlBeginPreservesAuthorityReadFailuresAndStoppingBarrier(t *testing.T) {
	failure := errors.New("injected authority read failure")
	a := &terminalGuardAuthority{state: contract.ControlState{ReadError: failure}}
	c := New(a)
	if _, _, err := c.Begin(context.Background(), contract.ReadPermission); !errors.Is(err, failure) {
		t.Fatalf("expected authority read failure, got %v", err)
	}
	if a.wrote {
		t.Fatal("read failure caused a write")
	}

	stoppingAuth := &terminalGuardAuthority{state: contract.ControlState{
		Schema:                 contract.UserControlStateSchema,
		Revision:               1,
		ActiveComposition:      "comp",
		ActiveKernelGeneration: "kern",
		Stopping:               true,
		InformationControl:     &contract.InformationControlState{SystemID: "ow_test"},
	}}
	if _, _, err := New(stoppingAuth).Begin(context.Background(), contract.ReadPermission); err == nil {
		t.Fatal("Stopping barrier allowed Begin")
	}
}
