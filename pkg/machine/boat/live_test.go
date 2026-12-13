package boat

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// TestOnBoat checks against Boat itself what the shared suites don't, on one
// VM: a command as another user, the pool's inventory, a running VM's fence
// replaced in place and held from inside the guest, output that is not text,
// a quick stop and start that boots, and a guest that powers itself off,
// read stopped and started again with its disk and its fence. It needs
// BOAT_API_KEY, as TestConformance does, and removes what it makes.
func TestOnBoat(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" {
		t.Skipf("set %s to run this against Boat", APIKeyEnv)
	}
	config, err := machine.ConfigFromValues("boat", machine.ConfigFromEnv("boat"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "onboat", Keys: machine.KeyFromEnv("boat"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	name := "live-" + fsutil.RandomHex(3)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, CPUs: 2, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer ccancel()
		if err := d.Destroy(cctx, inst); err != nil {
			t.Errorf("destroy %s: %v", name, err)
		}
	})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	sh := func(user, command string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", command}, User: user}, nil, &out, &out)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		return code, strings.TrimSpace(out.String())
	}
	if code, out := sh("nobody", "id -un"); code != 0 || out != "nobody" {
		t.Errorf("as nobody: exit %d, %q", code, out)
	}
	if _, out := sh("", `printf '\377\376\000\200' | od -An -tx1; printf '\377\376\200'`); !strings.HasSuffix(out, "\xff\xfe\x80") {
		t.Errorf("bytes that are not text came back as %q", out)
	}
	res, err := d.PoolResources(ctx)
	if err != nil || len(res) != 1 || res[0].ID != inst.ID || res[0].Name != name {
		t.Errorf("the pool's resources are %+v, %v", res, err)
	}

	const get = "curl -s -m 15 -o /dev/null https://"
	for _, c := range []struct {
		fence machine.Egress
		// yes and no are hosts the guest reaches and doesn't; "" is none.
		yes, no string
	}{{machine.Egress{Allow: []string{"example.com"}}, "example.com", "www.iana.org"},
		{machine.Egress{Allow: []string{"www.iana.org"}}, "www.iana.org", "example.com"},
		{machine.Egress{}, "", "example.com"}} {
		got, err := d.SetEgress(ctx, inst, c.fence)
		if err != nil || !sameFence(&got, &c.fence) {
			t.Fatalf("set egress %v: %+v, %v", c.fence.Allow, got, err)
		}
		if c.yes != "" {
			if code, _ := sh("", get+c.yes); code != 0 {
				t.Errorf("under %v, %s was not reached: curl exit %d", c.fence.Allow, c.yes, code)
			}
		}
		if code, _ := sh("", get+c.no); code == 0 {
			t.Errorf("under %v, %s was reached", c.fence.Allow, c.no)
		}
	}

	bootID := func() string { _, out := sh("", "cat /proc/sys/kernel/random/boot_id"); return out }
	sh("", "echo kept >/srv/kept; touch /tmp/before")
	before := bootID()
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	<-m.Done()
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if after := bootID(); after == before {
		t.Error("a start after a quick stop resumed the guest and did not boot it")
	}

	before = bootID()
	sh("", "sync; systemd-run --on-active=2 systemctl poweroff")
	began := time.Now()
	select {
	case <-m.Done():
		t.Logf("read stopped %s after its poweroff was asked", time.Since(began).Round(time.Second))
	case <-time.After(10 * time.Minute):
		t.Fatal("a guest that powered itself off still reads running after 10 minutes")
	}
	if s, err := d.State(ctx, inst); err != nil || s != machine.StateStopped {
		t.Errorf("its state is %s, %v, want stopped", s, err)
	}
	began = time.Now()
	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Logf("started again in %s", time.Since(began).Round(time.Second))
	if _, out := sh("", "cat /srv/kept"); out != "kept" || bootID() == before {
		t.Errorf("after the start /srv/kept holds %q", out)
	}
	if got, err := d.Instance(ctx, name); err != nil || got.Egress == nil || len(got.Egress.Allow) != 0 {
		t.Errorf("its fence is %+v, %v, want none allowed", got.Egress, err)
	}
}
