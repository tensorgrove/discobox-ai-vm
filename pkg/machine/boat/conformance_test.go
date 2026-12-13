package boat

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against Boat itself. It needs
// BOAT_API_KEY, so it runs only where that is set, and makes VMs of Boat's
// smallest size, at most two running at once, in a pool of its own, and
// removes them. A key without the host action fails what reads a service's
// URL.
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" {
		t.Skipf("set %s to run the conformance suite against Boat", APIKeyEnv)
	}
	config, err := machine.ConfigFromValues("boat", machine.ConfigFromEnv("boat"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "conformance", Keys: machine.KeyFromEnv("boat"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		CPUs:       2,
		Memory:     4 << 30,
		Size:       d.size,
		Timeout:    5 * time.Minute,
		ScratchDir: "/srv",
	})
}

// size reads the size Boat holds a VM's sandbox to, as someone with Boat's
// API would (GET /sandboxes/{id}).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	sb, err := d.api.sandbox(ctx, inst.ID)
	if err != nil {
		return 0, 0, err
	}
	return sb.VCPU, sb.memory(), nil
}

// TestConformanceFakeAPI runs the conformance suite against the fake Boat,
// whose listing pages two at a time, lags a create, and misses a VM now and
// then, whose states and fences settle after a read, and whose resumes find
// the machine as it was stopped, and finds nothing left behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	f := newFakeAPI(t)
	f.lag = 50 * time.Millisecond
	// Registered after the fake's own cleanup, so it runs before it, and
	// before the suite's, so after them.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			t.Errorf("sandbox %s (%s) was left behind", s.name, s.state)
		}
	})
	d := f.driver(t, machine.DefaultPool)
	machinetest.Run(t, d, machinetest.Config{
		// Not Boat's default size, so a size not kept shows.
		CPUs:       2,
		Memory:     4 << 30,
		Size:       d.size,
		Timeout:    30 * time.Second,
		ScratchDir: "/srv",
		HostGuest:  "the fake Boat's guest is a process on this host, on its network and its mounts",
	})
}
