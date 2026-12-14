package daytona

import (
	"context"
	"net/http"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the shared suite on Daytona itself, in pool
// conformance, its VMs fresh from machine.BaseEnv's image, or Daytona's
// default one. It needs APIKeyEnv and RegionEnv.
func TestConformance(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s and %s (such as us) to run the conformance suite against Daytona", APIKeyEnv, RegionEnv)
	}
	config, err := machine.ConfigFromValues("daytona", machine.ConfigFromEnv("daytona"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "conformance", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("daytona"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		// Not the driver's default size, so a size not kept shows.
		CPUs:             4,
		Memory:           3 << 30,
		Size:             d.size,
		Timeout:          3 * time.Minute,
		ScratchDir:       "/var/lib",
		URLRefusalStatus: http.StatusNotFound,
		Pause:            d.pauseOutside,
		ProviderAPI:      d.api.base,
	})
}

// size reads the size Daytona holds a VM's sandbox to, as someone with its
// API would.
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	sb, err := d.api.sandbox(ctx, inst.ID)
	return cpusOf(sb), sb.MemoryMiB << 20, err
}

// pauseOutside pauses a VM's sandbox as Daytona does at its session's limit:
// it is taken, and goes through pausing.
func (d *Driver) pauseOutside(ctx context.Context, inst machine.Instance) error {
	return d.api.act(ctx, inst.ID, "pause")
}

// TestConformanceFakeAPI runs the shared suite on the fake Daytona, and
// checks that nothing it made is left.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFakeAPI(t)
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		for _, left := range f.made() {
			t.Errorf("left behind: %s", left)
		}
	})
	d := f.driver(t, machine.DefaultPool, "debian:13")
	machinetest.Run(t, d, machinetest.Config{
		CPUs:             4,
		Memory:           3 << 30,
		Size:             d.size,
		Timeout:          30 * time.Second,
		ScratchDir:       "/var/lib",
		URLClient:        f.client(),
		URLRefusalStatus: http.StatusNotFound,
		Credentials: func(_ context.Context, inst machine.Instance) ([]string, error) {
			return f.honored(inst.ID), nil
		},
		HostGuest: "the fake Daytona's guest is a process on this host, on its network and its mounts",
		Pause:     d.pauseOutside,
		// The fake's guest is on this host's clock.
		PauseHold: 2 * time.Second,
	})
}

// TestMain has the driver read a state that is changing more often than
// Daytona is asked to, unless it is Daytona that is asked.
func TestMain(m *testing.M) {
	if os.Getenv(APIKeyEnv) == "" {
		pollEvery = 20 * time.Millisecond
	}
	os.Exit(m.Run())
}
