package vercel

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// TestConformance runs the conformance suite against Vercel itself. It needs
// the key, a team, a project and a region, so it runs only where all are
// set, and makes fresh VMs of DISCO_VM_BASE, or of Vercel's default image
// where it is empty, in a pool of its own, and removes them. A VM fenced to
// nothing can install no systemd, so the base has to have it.
func TestConformance(t *testing.T) {
	for _, env := range []string{APIKeyEnv, TeamIDEnv, ProjectIDEnv, RegionEnv} {
		if os.Getenv(env) == "" {
			t.Skipf("set %s, %s, %s and %s (such as iad1) to run the conformance suite against Vercel", APIKeyEnv, TeamIDEnv, ProjectIDEnv, RegionEnv)
		}
	}
	config, err := machine.ConfigFromValues("vercel", machine.ConfigFromEnv("vercel"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "conformance", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("vercel"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	machinetest.Run(t, d, machinetest.Config{
		// Not Vercel's default size, so a size not kept shows.
		CPUs:       1,
		Memory:     2 << 30,
		Size:       d.size,
		Timeout:    5 * time.Minute,
		ScratchDir: "/var/lib",
	})
}

// size reads the size Vercel holds a VM's sandbox to, as someone with
// Vercel's API would.
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	v, err := d.api.read(ctx, inst.ID)
	if err != nil {
		return 0, 0, err
	}
	return v.Sandbox.VCPUs, v.Sandbox.MemoryMiB << 20, nil
}

// TestConformanceFakeAPI runs the conformance suite against the fake
// Vercel, which lists two sandboxes a page, lags a start, a stop and a
// listing, cuts every third command's stream short and its logs once, and
// does not say it took a command's first stdin; and finds nothing left
// behind in it.
func TestConformanceFakeAPI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Vercel's guests run on the host, and Vercel's guests are linux")
	}
	quick(t)
	f := newFakeAPI(t)
	f.listLag = 1
	f.pendingReads, f.stoppingReads = 1, 2
	f.cutEvery, f.cutAfter, f.cutLogs = 3, 20*time.Millisecond, true
	f.slowStdin = true
	// Registered first, so it runs once the suite's own cleanups have.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			t.Errorf("sandbox %s (%s) was left behind", s.name, s.status())
		}
		for _, s := range f.snapshots {
			if !s.deleted {
				t.Errorf("snapshot %s was left behind", s.id)
			}
		}
	})
	d := f.driver(t, machine.DefaultPool, "")
	machinetest.Run(t, d, machinetest.Config{
		CPUs:             1,
		Memory:           2 << 30,
		Size:             d.size,
		Timeout:          30 * time.Second,
		ScratchDir:       "/var/lib",
		HostGuest:        "the fake Vercel's guest is a process on this host, on its network and its mounts",
		UnreachedIngress: true,
	})
}
