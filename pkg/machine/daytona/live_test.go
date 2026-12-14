package daytona

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestLive checks on Daytona itself what no shared suite does: that a guest
// is a machine with a kernel of its own, an exec as another account,
// PoolResources, SetEgress of a running and of a stopped VM as the guest
// sees it, a reboot, a report, a copy's identity, and a process killed with
// what it started. It needs APIKeyEnv and RegionEnv.
func TestLive(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s and %s to run against Daytona", APIKeyEnv, RegionEnv)
	}
	config, err := machine.ConfigFromValues("daytona", machine.ConfigFromEnv("daytona"))
	if err != nil {
		t.Fatal(err)
	}
	pool := "live-" + strings.ToLower(rand.Text()[:8])
	d, err := New(machine.Config{Pool: pool, Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("daytona"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	t.Cleanup(func() {
		all, err := d.PoolResources(context.Background())
		if err != nil || len(all) != 0 {
			t.Errorf("left in pool %s: %+v, %v", pool, all, err)
		}
	})
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Destroy(context.Background(), inst); err != nil {
			t.Error(err)
		}
	})
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	sh := func(m machine.Machine, user, line string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", line}, User: user}, nil, &out, &stderr)
		if err != nil || code != 0 {
			t.Errorf("%s: exit %d, %v, %s", line, code, err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}

	t.Logf("kernel: %s", sh(m, "", "uname -a; nproc; free -m | sed -n 2p; ls /sys/class/block; ps -e -o comm= | grep -c '^kworker' || :; dmesg 2>/dev/null | grep -v 'Command line' | grep -iE 'hypervisor|kvm|virtio' | head -5"))
	if got := sh(m, "", "cat /proc/1/comm"); got != "systemd" {
		t.Errorf("PID 1 of a guest operation is %s", got)
	}
	if got := sh(m, "nobody", "id -u; echo $HOME; pwd"); !strings.HasPrefix(got, "65534\n") {
		t.Errorf("exec as nobody: %q", got)
	}

	res, err := d.PoolResources(ctx)
	if err != nil || len(res) != 1 || res[0].ID != inst.ID || res[0].Name != "vm" {
		t.Errorf("resources %+v, %v", res, err)
	}

	reach := func(m machine.Machine, url string) bool {
		t.Helper()
		return sh(m, "", "curl -sS -m 10 -o /dev/null "+url+" 2>/dev/null && echo yes || echo no") == "yes"
	}
	got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.com"}})
	if err != nil || !slices.Equal(got.Allow, []string{"example.com"}) {
		t.Errorf("SetEgress: %+v, %v", got, err)
	}
	if !reach(m, "https://example.com") || reach(m, "https://www.iana.org") || reach(m, "https://1.1.1.1") {
		t.Error("the running guest is not held to its new fence")
	}

	r, err := d.Report(ctx, inst)
	if err != nil || len(r.Components) != 1 || r.Components[0].Health == machine.HealthDown || r.Components[0].Health == machine.HealthUnknown {
		t.Errorf("report %+v, %v", r, err)
	} else {
		t.Logf("report: %s, %s", r.Components[0].Health, r.Components[0].Summary)
	}

	// A command with a child, and a child of a session of its own, all die.
	p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"sh", "-c", "sleep 4711 & setsid sleep 4712 & sleep 4713"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if sh(m, "", "pgrep -fc 'sleep 471[1-3]$' || :") == "3" {
			break
		}
	}
	if err := p.Close(); err != nil {
		t.Error(err)
	}
	if left := sh(m, "", "sleep 1; pgrep -fa 'sleep 471[1-3]$' || :"); left != "" {
		t.Errorf("left of a killed command: %s", left)
	}

	boot := sh(m, "", "cat /proc/sys/kernel/random/boot_id")
	started := time.Now()
	if err := m.Shutdown(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Logf("reboot: %s", time.Since(started).Round(time.Millisecond))
	if now := sh(m, "", "cat /proc/sys/kernel/random/boot_id"); now == boot || now == "" {
		t.Errorf("the boot ID after a reboot is %s, as before", now)
	}
	if reach(m, "https://www.iana.org") {
		t.Error("the fence did not outlive a reboot")
	}
	id := sh(m, "", "cat /etc/machine-id")

	started = time.Now()
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.Done():
		t.Logf("power-off read stopped after %s, %v", time.Since(started).Round(time.Millisecond), m.Err())
	case <-time.After(2 * time.Minute):
		t.Fatal("a power-off is not seen")
	}
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Errorf("SetEgress of a stopped VM: %v", err)
	}

	// A copy asked for with no fence has none, though its source has one.
	open, err := d.Create(ctx, machine.InstanceSpec{Name: "open", From: &inst, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := d.Destroy(context.Background(), open); err != nil {
			t.Error(err)
		}
	}()
	om, err := d.Attach(ctx, open)
	if err != nil {
		t.Fatal(err)
	}
	if open.Egress != nil || !reach(om, "https://www.iana.org") {
		t.Errorf("a copy with no fence is fenced: %+v", open.Egress)
	}
	if got := sh(om, "", "cat /etc/machine-id; hostname"); strings.HasPrefix(got, id) || !strings.HasSuffix(got, "\nopen") {
		t.Errorf("the copy is %q, and its source %q", got, id)
	}

	if m, err = d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if reach(m, "https://example.com") {
		t.Error("a fence set while the VM was stopped does not hold its next boot")
	}
	if _, err := d.SetEgress(ctx, machine.Instance{Name: "none"}, machine.Egress{}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("SetEgress of no VM: %v", err)
	}
}
