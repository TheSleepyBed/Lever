package compose

import "testing"

// DSHAvailable has one definition (App.dshAvailable) shared by
// the task executor and the node handlers: without a core/dsh
// supervisor both report unavailable, never diverge.
func TestDSHAvailableSingleSource(t *testing.T) {
	a := &App{}
	if a.dshAvailable() {
		t.Fatal("no core: dshAvailable must be false")
	}
	deps := a.handlerDeps()
	if deps == nil || deps.DSHAvailable == nil {
		t.Fatal("handlerDeps must wire DSHAvailable")
	}
	if deps.DSHAvailable() != a.dshAvailable() {
		t.Fatal("handler DSHAvailable diverged from App.dshAvailable")
	}
}
