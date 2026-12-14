package daytona

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// create makes a VM and removes it at the test's end.
func create(t *testing.T, d *Driver, spec machine.InstanceSpec) machine.Instance {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	inst, err := d.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Destroy(context.Background(), inst); err != nil {
			t.Error(err)
		}
	})
	return inst
}

func startedVM(t *testing.T, d *Driver, name string) machine.Machine {
	t.Helper()
	m, err := d.Attach(t.Context(), create(t, d, machine.InstanceSpec{Name: name, Start: &machine.BootOptions{}}))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (f *fakeAPI) named(name string) *fakeSandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if strings.HasSuffix(s.Name, "--"+name) && live(s.sandbox) {
			return s
		}
	}
	f.t.Fatalf("no sandbox of %s", name)
	return nil
}

func (f *fakeAPI) called(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, call) {
			n++
		}
	}
	return n
}

// TestTwoSandboxesOfOneName: Daytona takes a second sandbox of a name. The
// oldest is the VM, the other is in PoolResources, and Destroy removes both.
func TestTwoSandboxesOfOneName(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "twins", "")
	inst := create(t, d, machine.InstanceSpec{Name: "vm"})
	twin, err := d.api.create(t.Context(), createSandbox{Name: d.sandboxName("vm"), Labels: map[string]string{labelPool: "twins", labelInstance: "vm"},
		User: "root", Persistent: true, CPU: 1, CoresMax: 1, MemoryMiB: 1024, MemoryMaxMiB: 1024, Lifecycle: lifecyclePolicy()})
	if err != nil {
		t.Fatal(err)
	}
	all, err := d.Instances(t.Context())
	if err != nil || len(all) != 1 || all[0].ID != inst.ID || all[0].ID == twin.ID {
		t.Fatalf("listed %+v, %v; want the first made alone", all, err)
	}
	res, err := d.PoolResources(t.Context())
	if err != nil || len(res) != 2 || res[0].Name != "vm" || res[1].Name != "vm" {
		t.Fatalf("resources %+v, %v; want both", res, err)
	}
	if err := d.Destroy(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	if left := f.made(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// TestAForkKilledBeforeItsLabels is no VM, but it is found by its name, and
// removed. A sandbox whose labels are someone else's is neither, whatever its
// name.
func TestAForkKilledBeforeItsLabels(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "forks", "")
	src := create(t, d, machine.InstanceSpec{Name: "src"})
	if _, err := d.api.fork(t.Context(), src.ID, d.sandboxName("half")); err != nil {
		t.Fatal(err)
	}
	other, err := d.api.fork(t.Context(), src.ID, d.sandboxName("half"))
	if err == nil {
		err = d.api.setLabels(t.Context(), other.ID, map[string]string{"team": "x"})
	}
	if err != nil {
		t.Fatal(err)
	}
	if all, err := d.Instances(t.Context()); err != nil || len(all) != 1 {
		t.Fatalf("listed %+v, %v; want src alone", all, err)
	}
	res, err := d.PoolResources(t.Context())
	if err != nil || !slices.ContainsFunc(res, func(r machine.PoolResource) bool { return r.Name == "half" }) || len(res) != 2 {
		t.Fatalf("resources %+v, %v; want src and the half-made fork", res, err)
	}
	if err := d.Destroy(t.Context(), machine.Instance{Name: "half"}); err != nil {
		t.Fatal(err)
	}
	if left := f.made(); len(left) != 2 {
		t.Errorf("left %v, want src and the stranger's", left)
	}
}

// TestPoolsAreKeptApart, in one project, by label and by name.
func TestPoolsAreKeptApart(t *testing.T) {
	f := newFakeAPI(t)
	a, b := f.driver(t, "a", ""), f.driver(t, "a-b", "")
	inst := create(t, a, machine.InstanceSpec{Name: "vm"})
	create(t, b, machine.InstanceSpec{Name: "vm"})
	for _, d := range []*Driver{a, b} {
		all, err := d.Instances(t.Context())
		if err != nil || len(all) != 1 || all[0].Pool != d.pool {
			t.Errorf("pool %s lists %+v, %v", d.pool, all, err)
		}
	}
	if err := b.Destroy(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Instance(t.Context(), "vm"); err != nil {
		t.Errorf("pool a's VM after pool a-b's was destroyed: %v", err)
	}
}

// TestASandboxASearchDoesNotListYet is still the VM its ID says.
func TestASandboxASearchDoesNotListYet(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "lag", "")
	inst := create(t, d, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	f.mu.Lock()
	f.unlisted = true
	f.mu.Unlock()
	if st, err := d.State(t.Context(), inst); err != nil || st != machine.StateRunning {
		t.Errorf("state %q, %v; want running", st, err)
	}
	if err := d.Destroy(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	if left := f.made(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// TestStates: every state of Daytona's, and that reading one changes nothing.
func TestStates(t *testing.T) {
	for status, want := range map[string]machine.State{
		"queued": machine.StateRunning, "pending": machine.StateRunning, "assigned": machine.StateRunning, "booting": machine.StateRunning,
		"running": machine.StateRunning, "pausing": machine.StatePaused, "paused": machine.StatePaused,
		"stopping": machine.StateStopped, "stopped": machine.StateStopped, "failed": machine.StateStopped, "lost": machine.StateStopped,
	} {
		f := newFakeAPI(t)
		d := f.driver(t, "states", "")
		inst := create(t, d, machine.InstanceSpec{Name: "vm"})
		s := f.named("vm")
		f.mu.Lock()
		s.Status = status
		f.mu.Unlock()
		if got, err := d.State(t.Context(), inst); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", status, got, err, want)
		}
		_, err := d.Attach(t.Context(), inst)
		if (err == nil) != (want == machine.StateRunning) || errors.Is(err, machine.ErrPaused) != (want == machine.StatePaused) || errors.Is(err, machine.ErrNotRunning) != (want == machine.StateStopped) {
			t.Errorf("%s: attach %v", status, err)
		}
		if s.Status != status {
			t.Errorf("%s is %s once read", status, s.Status)
		}
	}
}

// TestAFenceIsHeldBeforeTheGuestRuns: systemd, and so the image's own
// services, runs only once Daytona says the guest has its rules; and a fence
// Daytona can't apply stops the start.
func TestAFenceIsHeldBeforeTheGuestRuns(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "fences", "")
	inst := create(t, d, machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: []string{"Example.com", "140.82.112.0/20", "1.1.1.1"}}})
	if want := []string{"example.com", "140.82.112.0/20", "1.1.1.1"}; inst.Egress == nil || !slices.Equal(inst.Egress.Allow, want) {
		t.Errorf("fence %+v, want %v", inst.Egress, want)
	}
	s := f.named("vm")
	m, err := d.Start(t.Context(), inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if p := s.policy; p.Status != "applied" || s.systemd.IsZero() {
		t.Errorf("systemd runs under a policy %s", p.Status)
	}
	f.mu.Unlock()
	if err := m.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.refuse["GET /sandboxes/{id}/network-policy"] = []*apiError{{Status: 500, Code: "INTERNAL", Message: "no"}}
	f.mu.Unlock()
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err == nil {
		t.Fatal("a VM whose fence could not be read started")
	}
	if st, err := d.State(t.Context(), inst); err != nil || st != machine.StateStopped {
		t.Errorf("it is left %s, %v; want stopped", st, err)
	}
}

// TestACopyHasTheSpecsFence: a fork keeps its source's rules, so a copy asked
// for with none has them cleared, and SetEgress replaces them, stopped or
// running, reading the revision again where another set came between.
func TestACopyHasTheSpecsFence(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "fences", "")
	src := create(t, d, machine.InstanceSpec{Name: "src", Egress: &machine.Egress{}})
	if src.Egress == nil || len(src.Egress.Allow) != 0 {
		t.Fatalf("fence %+v, want nothing allowed", src.Egress)
	}
	open := create(t, d, machine.InstanceSpec{Name: "open", From: &src})
	if open.Egress != nil {
		t.Errorf("a copy with no fence has its source's: %+v", open.Egress)
	}
	f.mu.Lock()
	f.refuse["PUT /sandboxes/{id}/network-policy"] = []*apiError{{Status: 412, Code: "PRECONDITION_FAILED", Message: "another revision"}}
	f.mu.Unlock()
	got, err := d.SetEgress(t.Context(), open, machine.Egress{Allow: []string{"example.com"}})
	if err != nil || !slices.Equal(got.Allow, []string{"example.com"}) {
		t.Fatalf("SetEgress: %+v %v", got, err)
	}
	if _, err := d.Start(t.Context(), open, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.SetEgress(t.Context(), open, machine.Egress{}); err != nil || len(got.Allow) != 0 {
		t.Fatalf("SetEgress of a running VM: %+v %v", got, err)
	}
	if st, _ := d.State(t.Context(), open); st != machine.StateRunning {
		t.Errorf("it is %s once its fence is replaced", st)
	}
	if _, err := d.SetEgress(t.Context(), machine.Instance{Name: "gone"}, machine.Egress{}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("SetEgress of no VM: %v, want ErrNotFound", err)
	}
}

// TestFencesRefusedBeforeAnythingIsMade: what Daytona refuses, or takes and
// then starts no sandbox with.
func TestFencesRefusedBeforeAnythingIsMade(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "fences", "")
	for _, allow := range [][]string{{"localhost"}, {"*.com"}, {"10.0.0.1/8"}, {"2606:4700::1111"}, {"1.1.1.0/24", "1.1.1.1"}, {"a.example.com:443"}} {
		if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{Allow: allow}}); err == nil {
			t.Errorf("%v: made", allow)
		}
	}
	if n := f.called(""); n != 0 {
		t.Errorf("%d calls made", n)
	}
}

// TestOneURLForBoth: the ingress and pool URLs are one, so the strict asks
// that would part them are refused, and off means no URL at all.
func TestOneURLForBoth(t *testing.T) {
	on, off := machine.URLRequest{Mode: machine.URLOn, Strict: true}, machine.URLRequest{Mode: machine.URLOff, Strict: true}
	f := newFakeAPI(t)
	d := f.driver(t, "urls", "")
	for _, r := range []machine.URLRequests{{Ingress: on, Pool: off}, {Ingress: off, Pool: on}} {
		if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm", URLs: r}); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%+v: %v, want ErrUnsupported", r, err)
		}
	}
	lax := machine.URLRequest{Mode: machine.URLOff}
	for i, c := range []struct {
		r   machine.URLRequests
		off bool
	}{{machine.URLRequests{}, false}, {machine.URLRequests{Ingress: off}, true}, {machine.URLRequests{Ingress: lax, Pool: on}, false}, {machine.URLRequests{Pool: lax}, true}} {
		inst := create(t, d, machine.InstanceSpec{Name: fmt.Sprintf("vm%d", i), URLs: c.r, Start: &machine.BootOptions{}})
		s, err := d.Service(t.Context(), inst)
		if err != nil || (s.IngressURL == "") != c.off || s.IngressURL != s.PoolURL || (s.Credential == nil) != c.off {
			t.Errorf("%+v: a URL %v, %v; want off %v", c.r, s.IngressURL != "", err, c.off)
		}
	}
}

// TestAURLOfAStoppedVMWakesNothing, and a commit revokes every one.
func TestAURLOfAStoppedVMWakesNothing(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "urls", "")
	inst := create(t, d, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	s, err := d.Service(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(t.Context(), inst)
	if err == nil {
		err = m.Pause(t.Context())
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Service(t.Context(), inst); !errors.Is(err, machine.ErrPaused) {
		t.Errorf("the service of a paused VM: %v, want ErrPaused", err)
	}
	if err := m.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Service(t.Context(), inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("the service of a stopped VM: %v, want ErrNotRunning", err)
	}
	status := func() int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.IngressURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := f.client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := status(); got != http.StatusConflict {
		t.Errorf("a stopped VM's URL answers %d, want 409", got)
	}
	if st, _ := d.State(t.Context(), inst); st != machine.StateStopped {
		t.Errorf("it is %s once its URL was asked", st)
	}
	if _, err := d.Commit(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != http.StatusNotFound {
		t.Errorf("a committed VM's URL answers %d, want 404", got)
	}
}

// TestACopyOutlivesItsSource, has an identity of its own, its source's size,
// and its source's image, which goes with the last of them.
func TestACopyOutlivesItsSource(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "copies", "debian:13")
	src := create(t, d, machine.InstanceSpec{Name: "src", CPUs: 4, Memory: 4 << 30, Start: &machine.BootOptions{}})
	m, err := d.Attach(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "early", From: &src}); err == nil {
		t.Error("a copy of a running VM was made")
	}
	if err := m.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "big", From: &src, CPUs: 8}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("a copy of another size: %v, want ErrUnsupported", err)
	}
	inst := create(t, d, machine.InstanceSpec{Name: "copy", From: &src, Start: &machine.BootOptions{}})
	if inst.From != "src" || inst.CPUs != 4 || inst.Memory != 4<<30 {
		t.Errorf("the copy is %+v", inst)
	}
	ids := map[string]bool{}
	for _, n := range []string{"src", "copy"} {
		id, err := os.ReadFile(filepath.Join(f.named(n).root, "machine-id"))
		if err != nil {
			t.Fatal(err)
		}
		ids[string(id)] = true
	}
	if len(ids) != 2 {
		t.Error("the copy has its source's machine ID")
	}
	if err := d.Destroy(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	if left := f.made(); len(left) != 2 {
		t.Errorf("left %v, want the copy and the image it uses", left)
	}
	m, err = d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := m.Info(t.Context()); err != nil || info.Hostname != "copy" {
		t.Errorf("the copy says %+v, %v", info, err)
	}
	if err := d.Destroy(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	if left := f.made(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// TestAFailedCreateLeavesNothing, whatever step failed.
func TestAFailedCreateLeavesNothing(t *testing.T) {
	for what, c := range map[string]struct {
		base, want string
		set        func(*fakeAPI)
		start      bool
	}{
		"an image that is not there": {base: "missing:1", want: "could not import", set: func(*fakeAPI) {}},
		"a base with no systemd":     {base: fakeUnsystemd, want: "/lib/systemd/systemd", set: func(*fakeAPI) {}},
		"a plan's limit": {base: "debian:13", want: machine.ErrCapacity.Error(), set: func(f *fakeAPI) {
			f.refuse["POST /sandboxes"] = []*apiError{{Status: 429, Code: "LIMIT_EXCEEDED", Message: "100 sandboxes"}}
		}},
		"a fence refused": {base: "debian:13", want: "no fence", set: func(f *fakeAPI) {
			f.refuse["PUT /sandboxes/{id}/network-policy"] = []*apiError{{Status: 400, Code: "BAD_REQUEST", Message: "no fence"}}
		}},
		"a systemd that does not run": {base: "debian:13", want: "systemd did not start", start: true, set: func(f *fakeAPI) { f.noSystemd = true }},
	} {
		t.Run(what, func(t *testing.T) {
			if runtime.GOOS != "linux" {
				t.Skip("the fake Daytona's guests run on the host")
			}
			was := launchLimit
			launchLimit = 2 * time.Second
			defer func() { launchLimit = was }()
			f := newFakeAPI(t)
			d := f.driver(t, "fails", c.base)
			f.mu.Lock()
			c.set(f)
			f.mu.Unlock()
			spec := machine.InstanceSpec{Name: "vm", Egress: &machine.Egress{}}
			if c.start {
				spec.Start = &machine.BootOptions{}
			}
			if _, err := d.Create(t.Context(), spec); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
			if left := f.made(); len(left) != 0 {
				t.Errorf("left: %v", left)
			}
		})
	}
}

// TestALostAnswerMakesOneSandbox: a create, and a fork, whose answer never
// came is asked again with the same key, and makes no second sandbox.
func TestALostAnswerMakesOneSandbox(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "lost", "")
	f.mu.Lock()
	f.lose["POST /sandboxes"], f.lose["POST /sandboxes/{id}/fork"] = 1, 1
	f.mu.Unlock()
	src := create(t, d, machine.InstanceSpec{Name: "src"})
	create(t, d, machine.InstanceSpec{Name: "copy", From: &src})
	if left := f.made(); len(left) != 2 {
		t.Errorf("made %v, want two sandboxes", left)
	}
}

// TestAPowerOffFromInsideReadsStopped, the machine Done with no error, and
// starts again; a reboot keeps it running and returns once it answers.
func TestAPowerOffFromInsideReadsStopped(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "power", "")
	m := startedVM(t, d, "vm")
	boots := f.named("vm").boots
	if err := m.Shutdown(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Info(t.Context()); err != nil || f.named("vm").boots != boots+1 {
		t.Errorf("after a reboot: %v, %d boots", err, f.named("vm").boots)
	}
	f.mu.Lock()
	f.mutePowerOff = true
	f.mu.Unlock()
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.Done():
		if err := m.Err(); err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("not done")
	}
}

// TestAWedgedGuestStillStops: with systemd gone, guest operations say so, a
// shutdown goes through Daytona, and a start runs systemd again.
func TestAWedgedGuestStillStops(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "wedged", "")
	inst := create(t, d, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	report := func(want machine.Health) {
		t.Helper()
		r, err := d.Report(t.Context(), inst)
		if err != nil || len(r.Components) != 1 || r.Components[0].Kind != machine.ComponentGuestInit || r.Components[0].Health != want {
			t.Errorf("report %+v, %v; want %s", r, err, want)
		}
	}
	report(machine.HealthOK)
	m.(*guestMachine).box.haltQuietly(t.Context())
	if _, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); !errors.Is(err, machine.ErrGuestNotRunning) {
		t.Errorf("exec with no systemd: %v, want ErrGuestNotRunning", err)
	}
	report(machine.HealthDown)
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err != nil {
		t.Fatalf("a start of a VM that runs with no systemd: %v", err)
	}
	report(machine.HealthOK)
	m.(*guestMachine).box.haltQuietly(t.Context())
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	<-m.Done()
	if st, _ := d.State(t.Context(), inst); st != machine.StateStopped {
		t.Errorf("it is %s", st)
	}
	if r, err := d.Report(t.Context(), inst); err != nil || len(r.Components) != 0 {
		t.Errorf("a stopped VM's report: %+v, %v", r, err)
	}
}

// TestAPausedVMIsKilledThroughAResume, since Daytona stops none, and a pause
// refused because the state changed under it is decided by the state.
func TestAPausedVMIsKilledThroughAResume(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "paused", "")
	inst := create(t, d, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.refuse["POST /sandboxes/{id}/pause"] = []*apiError{{Status: 409, Code: "CONFLICT", Message: "changing"}}
	f.mu.Unlock()
	if err := m.Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(t.Context()); err != nil {
		t.Errorf("a pause of a paused VM: %v", err)
	}
	if _, err := d.Boot(t.Context(), inst, machine.BootOptions{}); !errors.Is(err, machine.ErrPaused) {
		t.Errorf("boot of a paused VM: %v, want ErrPaused", err)
	}
	if err := m.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st, _ := d.State(t.Context(), inst); st != machine.StateStopped {
		t.Errorf("it is %s", st)
	}
}

// TestOutputDroppedIsNeverPassedAsWhole: Daytona keeps some of a process's
// output and drops the rest. An exec that needs it exact fails at once and is
// killed, and any other runs on, and fails at its end.
func TestOutputDroppedIsNeverPassedAsWhole(t *testing.T) {
	f := newFakeAPI(t)
	f.retain = 64 << 10
	d := f.driver(t, "drops", "")
	m := startedVM(t, d, "vm")
	flood := []string{"sh", "-c", "head -c 60000000 /dev/zero; exit 0"}
	_, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: flood}, nil, io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "dropped some of its output") {
		t.Errorf("a flood: %v, want a drop", err)
	}
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sh", "-c", "head -c 60000000 /dev/zero; sleep 600"}, ExactOutput: true})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := p.Wait(io.Discard, nil); err == nil || time.Since(started) > 60*time.Second {
		t.Errorf("an exact flood: %v after %s, want a failure before it ends", err, time.Since(started))
	}
	if err := p.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

// TestAStreamThatIsCutIsPickedUp where it was, with nothing lost or twice.
func TestAStreamThatIsCutIsPickedUp(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "cuts", "")
	m := startedVM(t, d, "vm")
	f.mu.Lock()
	f.cutEvery = 2
	f.mu.Unlock()
	var out bytes.Buffer
	code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", "i=0; while [ $i -lt 12 ]; do echo line $i; i=$((i+1)); sleep 0.02; done; exit 7"}}, nil, &out, nil)
	want := ""
	for i := range 12 {
		want += fmt.Sprintf("line %d\n", i)
	}
	if err != nil || code != 7 || out.String() != want {
		t.Errorf("exit %d, %v, %q", code, err, out.String())
	}
}

// TestAProcessOfAStoppedVMIsLost, never an exit of its own, and its Close
// says it is gone.
func TestAProcessOfAStoppedVMIsLost(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "stops", "")
	m := startedVM(t, d, "vm")
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sleep", "600"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code, err := p.Wait(nil, nil); err == nil {
		t.Errorf("a process whose VM was stopped exited %d", code)
	}
	if err := errors.Join(p.Close(), p.Close()); err != nil {
		t.Errorf("close: %v", err)
	}
}

// TestNamesTooLongForDaytona are refused before anything is made.
func TestNamesTooLongForDaytona(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, strings.Repeat("p", 63), "")
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: strings.Repeat("n", 63)}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("%v, want too long", err)
	}
	if n := f.called(""); n != 0 {
		t.Errorf("%d calls made", n)
	}
}
