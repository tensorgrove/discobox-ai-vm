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

// liveDriver is the driver of pool against E2B itself, or skips the test.
func liveDriver(t *testing.T, pool string) *Driver {
	t.Helper()
	if os.Getenv(APIKeyEnv) == "" {
		t.Skipf("set %s to run against E2B", APIKeyEnv)
	}
	config, err := machine.ConfigFromValues("e2b", machine.ConfigFromEnv("e2b"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: pool, Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("e2b"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// pauseIt pauses a VM's sandbox as E2B does at the end of its longest run.
func (d *Driver) pauseIt(ctx context.Context, inst machine.Instance) error {
	return d.api.pause(ctx, inst.ID, true)
}

// TestConformance runs the conformance suite against E2B itself, in pool
// conformance, and removes what it made. It needs E2B_API_KEY.
func TestConformance(t *testing.T) {
	d := liveDriver(t, "conformance")
	machinetest.Run(t, d, machinetest.Config{
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/lib",
		Pause:      d.pauseIt,
	})
}

// TestConformanceFakeAPI runs the conformance suite against the fake E2B,
// and finds nothing left behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake E2B's guests run on the host, and E2B's guests are linux")
	}
	f := newFakeAPI(t)
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		for _, l := range f.left() {
			t.Errorf("%s was left behind", l)
		}
	})
	d := f.driver(t, machine.DefaultPool)
	machinetest.Run(t, d, machinetest.Config{
		Timeout:          30 * time.Second,
		ScratchDir:       "/var/lib",
		HostGuest:        "the fake E2B's guest is a process on this host, on its network and its mounts",
		UnreachedIngress: true,
		Pause:            d.pauseIt,
		PauseHold:        2 * time.Second,
	})
}
