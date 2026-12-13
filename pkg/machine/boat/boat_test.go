package boat

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// run runs a command of the VM's, and returns its exit code.
func run(t *testing.T, d *Driver, inst machine.Instance, argv ...string) int {
	t.Helper()
	code, _ := output(t, d, inst, argv...)
	return code
}

func output(t *testing.T, d *Driver, inst machine.Instance, argv ...string) (int, string) {
	t.Helper()
	m, err := d.Attach(testContext(t), inst)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := machine.Run(testContext(t), m, machine.ExecRequest{Argv: argv}, nil, &out, nil)
	if err != nil {
		t.Fatal(err)
	}
	return code, out.String()
}

func create(t *testing.T, d *Driver, spec machine.InstanceSpec) machine.Instance {
	t.Helper()
	inst, err := d.Create(testContext(t), spec)
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

var started = &machine.BootOptions{}

func shutdown(t *testing.T, d *Driver, inst machine.Instance) {
	t.Helper()
	m, err := d.Attach(testContext(t), inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(testContext(t), false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.Done():
		if m.Err() != nil {
			t.Fatal(m.Err())
		}
	case <-testContext(t).Done():
		t.Fatal("the VM did not stop")
	}
}

// TestAStartIsABoot: Boat resumes a sandbox stopped a moment ago with its
// memory and processes as they were, so what ran before a stop would run on
// after it. Start boots the guest again.
func TestAStartIsABoot(t *testing.T) {
	for _, cold := range []bool{false, true} {
		f := newFakeAPI(t)
		f.cold = cold
		d := f.driver(t, "p")
		inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
		m, err := d.Attach(testContext(t), inst)
		if err != nil {
			t.Fatal(err)
		}
		p, err := m.Exec(testContext(t), machine.ExecRequest{Argv: []string{"sleep", "60"}})
		if err != nil {
			t.Fatal(err)
		}
		before := f.only(t).vm.boot
		shutdown(t, d, inst)
		if _, err := d.Start(testContext(t), inst, machine.BootOptions{}); err != nil {
			t.Fatal(err)
		}
		vm := f.only(t).vm
		vm.mu.Lock()
		after, procs := vm.boot, len(vm.procs)
		vm.mu.Unlock()
		if after == before || procs != 0 {
			t.Errorf("cold %v: the guest was resumed (boot kept: %v, %d processes of before run), want booted", cold, after == before, procs)
		}
		_ = p.Close()
	}
}

// TestAGuestThatPoweredOff: Boat reads a sandbox whose guest powered itself
// off as running for good, and can't stop it. It is stopped to a caller,
// and a start has Boat bring it back with its disk.
func TestAGuestThatPoweredOff(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	ctx := testContext(t)
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	done := m.Done()
	f.only(t).vm.halt()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("a machine whose guest powered itself off reads as running")
	}
	if _, err := d.Commit(ctx, inst); err == nil || !strings.Contains(err.Error(), "powered itself off") {
		t.Errorf("commit: %v, want why it can't be", err)
	}
	if s, err := d.State(ctx, inst); err != nil || s != machine.StateStopped {
		t.Fatalf("state %s, %v, want stopped", s, err)
	}
	if _, err := d.Attach(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("attach: %v, want ErrNotRunning", err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if code := run(t, d, inst, "true"); code != 0 {
		t.Fatalf("a command after the start exited %d", code)
	}
	if s, err := d.State(ctx, inst); err != nil || s != machine.StateRunning {
		t.Fatalf("state %s, %v, want running", s, err)
	}
}

// TestKillOfAGuestThatPoweredOff: an orderly shutdown of one can't flush it
// and asks no stop, and Boat's stop of one ends failed, since it can't save
// what it can't reach: a kill then forces it.
func TestKillOfAGuestThatPoweredOff(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	m, err := d.Attach(testContext(t), inst)
	if err != nil {
		t.Fatal(err)
	}
	f.only(t).vm.halt()
	if err := m.Shutdown(testContext(t), false); err == nil {
		t.Error("a shutdown of a guest that is off was reported made")
	}
	if err := m.Kill(testContext(t)); err != nil {
		t.Error(err)
	}
	if s, err := d.State(testContext(t), inst); err != nil || s != machine.StateStopped {
		t.Errorf("after the kill: %s, %v, want stopped", s, err)
	}
	if err := d.Destroy(testContext(t), inst); err != nil {
		t.Fatal(err)
	}
}

// TestACreateThatMayHaveHappenedLeavesNothing: a create, or a fork, that
// Boat served and whose answer was lost fails, and what it made is removed,
// learned by its idempotency key.
func TestACreateThatMayHaveHappenedLeavesNothing(t *testing.T) {
	for _, what := range []string{"/sandboxes", "/fork"} {
		f := newFakeAPI(t)
		d := f.driver(t, "p")
		base := create(t, d, machine.InstanceSpec{Name: "base"})
		spec := machine.InstanceSpec{Name: "a"}
		if what == "/fork" {
			spec.From = &base
		}
		ctx, cancel := context.WithCancel(testContext(t))
		defer cancel()
		var dropped atomic.Int32
		f.set(func() {
			f.dropAnswer = func(r *http.Request) bool {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, what) || dropped.Add(1) > 1 {
					return false
				}
				cancel()
				return true
			}
		})
		if _, err := d.Create(ctx, spec); err == nil {
			t.Fatalf("%s: a create its caller gave up on succeeded", what)
		}
		if s := f.only(t); s.labels[labelInstance] != "base" {
			t.Errorf("%s: sandbox %s was left", what, s.name)
		}
		// One that is only not served once is asked again, and makes one.
		dropped.Store(0)
		f.set(func() {
			f.dropAnswer = func(r *http.Request) bool {
				return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, what) && dropped.Add(1) == 1
			}
		})
		create(t, d, spec)
		if f.mu.Lock(); len(f.sandboxes) != 2 {
			t.Errorf("%s: the fake holds %d sandboxes, want 2", what, len(f.sandboxes))
		}
		f.mu.Unlock()
	}
}

// TestAFailedCreateLeavesNothing: a create refused at each call after the
// first removes its sandbox.
func TestAFailedCreateLeavesNothing(t *testing.T) {
	for _, c := range []struct{ method, suffix string }{{http.MethodPatch, ""}, {http.MethodPost, "/stop"}, {http.MethodPost, "/commands"}} {
		f := newFakeAPI(t)
		d := f.driver(t, "p")
		base := create(t, d, machine.InstanceSpec{Name: "base"})
		f.set(func() {
			f.fail = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != c.method || !strings.HasSuffix(r.URL.Path, c.suffix) {
					return false
				}
				refuse(w, http.StatusForbidden, "api_key_action_forbidden", "This API key cannot.")
				return true
			}
		})
		spec := machine.InstanceSpec{Name: "a", From: &base}
		if c.suffix == "/commands" {
			spec.Start = started
		}
		if _, err := d.Create(testContext(t), spec); !errors.Is(err, machine.ErrUnauthorized) {
			t.Errorf("%s %s: %v, want ErrUnauthorized", c.method, c.suffix, err)
		}
		if s := f.only(t); s.labels[labelInstance] != "base" {
			t.Errorf("%s %s: sandbox %s was left", c.method, c.suffix, s.name)
		}
	}
}

// TestTwoCreatesOfAName: both pass their checks, the older sandbox is the
// VM, and the other create gives way and removes its own.
func TestTwoCreatesOfAName(t *testing.T) {
	f := newFakeAPI(t)
	f.lag = 50 * time.Millisecond
	errs := make(chan error, 4)
	for range cap(errs) {
		d := f.driver(t, "p")
		go func() {
			_, err := d.Create(testContext(t), machine.InstanceSpec{Name: "a"})
			errs <- err
		}()
	}
	made := 0
	for range cap(errs) {
		if err := <-errs; err == nil {
			made++
		} else if !errors.Is(err, machine.ErrExists) {
			t.Errorf("a create that lost: %v, want ErrExists", err)
		}
	}
	if made != 1 {
		t.Errorf("%d creates of one name succeeded, want 1", made)
	}
	f.only(t)
}

// TestOnATrial: Boat refuses a trial account a sandbox that never stops, so
// the driver asks for the longest it allows, at a create, a fork and a
// start, and an attach puts the stop off.
func TestOnATrial(t *testing.T) {
	f := newFakeAPI(t)
	f.trial = true
	d := f.driver(t, "p")
	base := create(t, d, machine.InstanceSpec{Name: "base"})
	if _, err := d.Start(testContext(t), base, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	s := f.only(t)
	f.set(func() { short := 60; s.ttl = &short })
	run(t, d, base, "true")
	if f.mu.Lock(); s.ttl == nil || *s.ttl != trialTTL {
		t.Errorf("the attach left the stop %v seconds away, want %d", s.ttl, trialTTL)
	}
	f.mu.Unlock()
	shutdown(t, d, base)
	create(t, d, machine.InstanceSpec{Name: "a", From: &base})
}

// TestASandboxRunsUntilStopped: every sandbox is made and started with no
// stop of Boat's, with none of the account's environment, private, and with
// its policy said, whatever Boat's defaults are.
func TestASandboxRunsUntilStopped(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	base := create(t, d, machine.InstanceSpec{Name: "base"})
	create(t, d, machine.InstanceSpec{Name: "a", From: &base})
	if _, err := d.Start(testContext(t), base, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.method != http.MethodPost {
			continue
		}
		made := strings.HasSuffix(r.path, "/sandboxes") || strings.HasSuffix(r.path, "/fork")
		if (made || strings.HasSuffix(r.path, "/resume")) && (!strings.Contains(r.body, `"ttlSeconds":null`) || !strings.Contains(r.body, `"noEnv":true`)) {
			t.Errorf("%s was sent %s", r.path, r.body)
		}
		if made && !strings.Contains(r.body, `"inbound":"open"`) || strings.HasSuffix(r.path, "/sandboxes") && !strings.Contains(r.body, `"visibility":"private"`) {
			t.Errorf("%s was sent %s", r.path, r.body)
		}
	}
	if name := f.sandboxes[1].name; name != "dvm-p--a" {
		t.Errorf("the fork is named %q", name)
	}
}

// TestSizes: a size is Boat's type that has it, and one no type has is
// refused, before any call.
func TestSizes(t *testing.T) {
	for _, c := range []struct {
		cpus   int
		memory uint64
		want   string
	}{{0, 0, ""}, {2, 0, "small"}, {0, 8 << 30, "default"}, {8, 16 << 30, "large"}, {16, 32 << 30, "xlarge"}} {
		if got, err := typeOf(c.cpus, c.memory); err != nil || got != c.want {
			t.Errorf("%d vCPUs, %d bytes: %q, %v, want %q", c.cpus, c.memory, got, err, c.want)
		}
	}
	f := newFakeAPI(t)
	if _, err := f.driver(t, "p").Create(testContext(t), machine.InstanceSpec{Name: "a", CPUs: 3}); !errors.Is(err, machine.ErrUnsupported) || len(f.requests) > 0 {
		t.Errorf("a size Boat has none of: %v after %d calls, want ErrUnsupported and none", err, len(f.requests))
	}
}

// TestTheServiceURL: the URL is hosted at Service alone, public and with no
// token; a token in an answer is refused and never named; a key that can't
// host fails there alone.
func TestTheServiceURL(t *testing.T) {
	f := newFakeAPI(t)
	f.noHost = true
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	ctx := testContext(t)
	if _, err := d.Service(ctx, inst); !errors.Is(err, machine.ErrUnauthorized) {
		t.Errorf("service with a key that can't host: %v, want ErrUnauthorized", err)
	}
	f.set(func() { f.noHost = false })
	s, err := d.Service(ctx, inst)
	if err != nil || s.IngressURL == "" || s.PoolURL != s.IngressURL || !f.only(t).public {
		t.Fatalf("service: %+v, %v", s, err)
	}
	f.set(func() {
		f.fail = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/host") {
				return false
			}
			reply(w, http.StatusOK, map[string]any{"ok": true, "url": "https://x.on.boat.dev/?_token=synthetic"})
			return true
		}
	})
	if _, err := d.Service(ctx, inst); err == nil || strings.Contains(err.Error(), "synthetic") {
		t.Errorf("a URL with a token: %v, want it refused and the token unsaid", err)
	}
	f.set(func() { f.fail, f.requests = nil, nil })
	off := create(t, d, machine.InstanceSpec{Name: "b", Start: started, URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}})
	if s, err := d.Service(ctx, off); err != nil || s.IngressURL != "" || s.PoolURL != "" {
		t.Errorf("service with its ingress off: %+v, %v", s, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.ContainsFunc(f.requests, func(r fakeRequest) bool { return strings.HasSuffix(r.path, "/host") }) {
		t.Error("a VM whose ingress URL is off had its port hosted")
	}
}

// TestFencesBoatCannotHold are refused before any call.
func TestFencesBoatCannotHold(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	many := make([]string, maxAllow+1)
	for i := range many {
		many[i] = "example.com"
	}
	for _, allow := range [][]string{{"10.0.0.1"}, {"192.168.0.0/16"}, {"127.0.0.1"}, {"169.254.169.254"}, {"0.0.0.0/0"}, {"8.8.8.1/24"}, many} {
		if _, err := d.Create(testContext(t), machine.InstanceSpec{Name: "a", Egress: &machine.Egress{Allow: allow}}); err == nil {
			t.Errorf("a fence that allows %.60v was taken", allow)
		}
	}
	if len(f.requests) > 0 {
		t.Errorf("%d calls were made", len(f.requests))
	}
}

// TestSetEgress replaces a running VM's fence, returns it once Boat
// enforces it, keeps it across a stop, and refuses what it can't hold.
func TestSetEgress(t *testing.T) {
	f := newFakeAPI(t)
	f.settle = 3
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	ctx := testContext(t)
	want := machine.Egress{Allow: []string{"example.com", "8.8.8.8"}}
	got, err := d.SetEgress(ctx, inst, want)
	if err != nil || !sameFence(&got, &want) {
		t.Fatalf("set egress: %+v, %v", got, err)
	}
	if f.mu.Lock(); f.sandboxes[0].fenceReads != 0 {
		t.Error("the fence was returned before Boat enforced it")
	}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{CloseDNS: true, Allow: []string{"example.com"}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("close-dns: %v, want ErrUnsupported", err)
	}
	if _, err := d.SetEgress(ctx, machine.Instance{ID: "bx_gone", Name: "a"}, want); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a VM made again under the name: %v, want ErrNotFound", err)
	}
	shutdown(t, d, inst)
	if _, err := d.SetEgress(ctx, inst, want); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("a stopped VM: %v, want ErrNotRunning", err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if again, err := d.Instance(ctx, "a"); err != nil || !sameFence(again.Egress, &want) {
		t.Errorf("after a stop and a start the fence is %+v, %v", again.Egress, err)
	}
	// Another fence than the one asked for is not taken for it.
	f.set(func() {
		f.fail = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPut {
				reply(w, http.StatusAccepted, map[string]any{"ok": true})
			}
			return r.Method == http.MethodPut
		}
	})
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err == nil {
		t.Error("a fence Boat did not take was reported held")
	}
}

// TestAnExitNotHeardIsUnavailable: a connection that ends before Boat's
// guest said how a command exited leaves its outcome unknown, and it is not
// run again.
func TestAnExitNotHeardIsUnavailable(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	m, err := d.Attach(testContext(t), inst)
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int32
	f.set(func() {
		f.holdExit = func(argv []string) bool {
			if argv[0] == "true" {
				ran.Add(1)
				return true
			}
			return false
		}
	})
	if _, err := machine.Run(testContext(t), m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("a command whose exit was lost: %v, want ErrUnavailable", err)
	}
	if n := ran.Load(); n != 1 {
		t.Errorf("the command ran %d times, want once", n)
	}
	f.set(func() { f.holdExit = nil })
	if code := run(t, d, inst, "true"); code != 0 {
		t.Errorf("the next command exited %d", code)
	}
}

// TestOutputIsExact: what a command writes arrives byte for byte, and one
// that leaves a child holding its output ends when it does.
func TestOutputIsExact(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	want := make([]byte, 1<<20)
	for i := range want {
		want[i] = byte(i * 7)
	}
	m, err := d.Attach(testContext(t), inst)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code, err := machine.Run(testContext(t), m, machine.ExecRequest{Argv: []string{"cat"}}, bytes.NewReader(want), &out, io.Discard); err != nil || code != 0 || !bytes.Equal(out.Bytes(), want) {
		t.Errorf("cat of %d bytes: exit %d, %v, %d bytes back", len(want), code, err, out.Len())
	}
	began := time.Now()
	if code := run(t, d, inst, "sh", "-c", "sleep 8 & exit 3"); code != 3 || time.Since(began) > 7*time.Second {
		t.Errorf("a command that left a child: exit %d after %s", code, time.Since(began))
	}
}

// TestMoreCommandsThanAConnectionTakes: Boat's sshd holds 10 sessions to a
// connection, so more run on another.
func TestMoreCommandsThanAConnectionTakes(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	m, err := d.Attach(testContext(t), inst)
	if err != nil {
		t.Fatal(err)
	}
	var procs []machine.Process
	for range 25 {
		p, err := m.Exec(testContext(t), machine.ExecRequest{Argv: []string{"cat"}})
		if err != nil {
			t.Fatal(err)
		}
		procs = append(procs, p)
	}
	for _, p := range procs {
		if err := p.CloseStdin(); err != nil {
			t.Error(err)
		}
		if code, err := p.Wait(io.Discard, io.Discard); code != 0 || err != nil {
			t.Errorf("exit %d, %v", code, err)
		}
	}
}

// TestALimitIsSaid: an account at its limit has Boat's reason, and nothing
// is left.
func TestALimitIsSaid(t *testing.T) {
	f := newFakeAPI(t)
	f.maxRunning = 1
	d := f.driver(t, "p")
	create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	if _, err := d.Create(testContext(t), machine.InstanceSpec{Name: "b"}); err == nil || !strings.Contains(err.Error(), "Too many sandboxes run") {
		t.Errorf("a create over the limit: %v", err)
	}
	f.only(t)
}

// TestAReportIsBoats is Boat's health and its reason.
func TestAReportIsBoats(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: started})
	r, err := d.Report(testContext(t), inst)
	if err != nil || len(r.Components) != 1 || r.Components[0].Health != machine.HealthOK || r.Components[0].Kind != sandboxHealth {
		t.Errorf("report: %+v, %v", r, err)
	}
}

// TestPoolResources lists every sandbox of the pool, one another create
// lost with included, and none of another pool's.
func TestPoolResources(t *testing.T) {
	f := newFakeAPI(t)
	d, other := f.driver(t, "p"), f.driver(t, "q")
	for _, name := range []string{"a", "b", "c"} {
		create(t, d, machine.InstanceSpec{Name: name})
	}
	create(t, other, machine.InstanceSpec{Name: "a"})
	got, err := d.PoolResources(testContext(t))
	if err != nil || len(got) != 3 {
		t.Fatalf("resources: %+v, %v", got, err)
	}
	for _, r := range got {
		if r.Kind != machine.ResourceSandbox || r.ProviderName != "dvm-p--"+r.Name || r.ID == "" || r.Status != stateArchived {
			t.Errorf("resource %+v", r)
		}
	}
}

// TestTheBaseIsASavedSnapshot: a fresh VM is made from the configured one,
// a copy of a VM is not, and one Boat doesn't have is said.
func TestTheBaseIsASavedSnapshot(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p")
	d.base = fakeSnapshot
	base := create(t, d, machine.InstanceSpec{Name: "base"})
	create(t, d, machine.InstanceSpec{Name: "a", From: &base})
	f.mu.Lock()
	for _, r := range f.requests {
		if strings.HasSuffix(r.path, "/sandboxes") && r.method == http.MethodPost && !strings.Contains(r.body, `"from":"web-stack"`) ||
			strings.HasSuffix(r.path, "/fork") && strings.Contains(r.body, `"from"`) {
			t.Errorf("%s was sent %s", r.path, r.body)
		}
	}
	root := f.sandboxes[1].root
	f.mu.Unlock()
	if b, err := os.ReadFile(filepath.Join(root, "srv", "base")); err != nil || string(b) != fakeSnapshot {
		t.Errorf("the copy's disk holds %q, %v", b, err)
	}
	d.base = "gone"
	if _, err := d.Create(testContext(t), machine.InstanceSpec{Name: "b"}); err == nil || !strings.Contains(err.Error(), "No such saved snapshot") {
		t.Errorf("a base Boat doesn't have: %v", err)
	}
}
