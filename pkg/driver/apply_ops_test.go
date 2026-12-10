package one

import (
	"testing"

	vm "github.com/OpenNebula/one/src/oca/go/src/goca/schemas/vm"
)

func TestDiskResizeReadyOnlyWhenRunningOrPoweroff(t *testing.T) {
	if !diskResizeReady(vm.Active, vm.Running) {
		t.Fatal("running VM can resize its disk")
	}
	if !diskResizeReady(vm.Poweroff, vm.LcmInit) {
		t.Fatal("powered-off VM can resize its disk")
	}
	if diskResizeReady(vm.Active, vm.ShutdownPoweroff) {
		t.Fatal("disk resize must wait while the VM is powering off")
	}
	if diskResizeReady(vm.Active, vm.BootPoweroff) {
		t.Fatal("disk resize must wait while the VM is booting")
	}
}
