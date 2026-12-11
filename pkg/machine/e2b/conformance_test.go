package e2b

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against E2B itself. It needs
// E2B_API_KEY, so it runs only where that is set, and makes fresh VMs of
// DISCO_VM_BASE, or of E2B's base template where it is empty, in a pool
// of its own, and removes them.
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" {
		t.Skipf("set %s to run the conformance suite against E2B", APIKeyEnv)
	}
	config, err := machine.ConfigFromValues("e2b", machine.ConfigFromEnv("e2b"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "conformance", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("e2b"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/lib",
		Pause:      d.providerPause,
	})
}

// providerPause pauses a VM's sandbox as E2B does when its timeout runs
// out with the sandbox's memory kept.
func (d *Driver) providerPause(ctx context.Context, inst machine.Instance) error {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return err
	}
	return d.api.pause(ctx, sb.ID, true)
}

// TestConformanceFakeAPI runs the conformance suite against the fake E2B,
// whose listings page two at a time and miss a new sandbox at first, and
// finds nothing left behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake E2B's guests run on the host, and E2B's guests are linux")
	}
	f := newFakeE2B(t)
	f.hideNew, f.flap = 2, true
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		for _, left := range f.leftovers() {
			t.Errorf("%s was left behind", left)
		}
	})
	d := f.driver(t, machine.DefaultPool)
	machinetest.Run(t, d, machinetest.Config{
		Timeout:    30 * time.Second,
		ScratchDir: "/var/lib",
		HostGuest:  "the fake E2B's guest is a process on this host, on its network and its mounts",
		Pause:      d.providerPause,
		// The fake's hosts resolve nowhere: the suite reaches them only
		// through the driver's dialer.
		UnreachedIngress: true,
	})
}
