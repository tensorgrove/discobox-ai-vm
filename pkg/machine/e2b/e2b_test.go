package e2b

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func fakeDriver(t *testing.T) (*fakeAPI, *Driver) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the fake E2B's guests run on the host, and E2B's guests are linux")
	}
	f := newFakeAPI(t)
	return f, f.driver(t, "p")
}

func create(t *testing.T, d *Driver, spec machine.InstanceSpec) machine.Instance {
	t.Helper()
	inst, err := d.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// startedVM is a running VM named a, and its machine.
func startedVM(t *testing.T) (*fakeAPI, *Driver, machine.Instance, machine.Machine) {
	t.Helper()
	f, d := fakeDriver(t)
	inst := create(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	return f, d, inst, m
}

func wantLeft(t *testing.T, f *fakeAPI, n int) {
	t.Helper()
	if left := f.left(); len(left) != n {
		t.Errorf("the account holds %q, want %d", left, n)
	}
}

func set[T any](t *testing.T, v *T, to T) {
	t.Helper()
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

// once answers the first call whose method and path match how, and no other.
func (f *fakeAPI) once(method, part string, how int) {
	done := false
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = func(m, p string) int {
		f.mu.Lock()
		defer f.mu.Unlock()
		if done || m != method || !strings.Contains(p, part) {
			return 0
		}
		done = true
		return how
	}
}

// TestACreateWhoseAnswerIsLost: E2B made the sandbox, and its gateway
// answered 502: the create fails, and the sandbox is found by its
// idempotency key and removed.
func TestACreateWhoseAnswerIsLost(t *testing.T) {
	f, d := fakeDriver(t)
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "warm"}); err != nil {
		t.Fatal(err) // and the plan's run time is known
	}
	f.once(http.MethodPost, "/v2/sandboxes", gateway)
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("create: %v, want ErrUnavailable", err)
	}
	wantLeft(t, f, 1)
}

// TestACreateThatFailsLeavesNothing, at each call after the sandbox is made.
func TestACreateThatFailsLeavesNothing(t *testing.T) {
	for _, c := range []struct{ method, part string }{
		{http.MethodGet, "/sandboxes/i"}, {http.MethodPost, "/pause"}, {http.MethodPost, "/connect"},
	} {
		t.Run(c.method+c.part, func(t *testing.T) {
			f, d := fakeDriver(t)
			f.once(c.method, c.part, http.StatusTeapot)
			if inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}}); err == nil {
				t.Fatalf("created %+v", inst)
			}
			wantLeft(t, f, 0)
		})
	}
}

// TestTwoCreatesOfAName: one is the VM, and the other ErrExists and gone,
// though each listing misses a new sandbox once.
func TestTwoCreatesOfAName(t *testing.T) {
	f, d := fakeDriver(t)
	for i := range 5 {
		name := "a" + strconv.Itoa(i)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j := range errs {
			wg.Go(func() { _, errs[j] = d.Create(t.Context(), machine.InstanceSpec{Name: name}) })
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			if err == nil {
				won++
			} else if !errors.Is(err, machine.ErrExists) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if won != 1 {
			t.Errorf("%s: %d creates won: %v", name, won, errs)
		}
		wantLeft(t, f, i+1)
	}
}

// TestAListingThatMissesAVM: E2B's was seen to leave out a sandbox it had
// shown a moment before. A name is still taken, and found, and destroyed.
func TestAListingThatMissesAVM(t *testing.T) {
	f, d := fakeDriver(t)
	inst := create(t, d, machine.InstanceSpec{Name: "a"})
	miss := func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sandboxes[inst.ID].missed = false
	}
	miss()
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrExists) {
		t.Errorf("create: %v, want ErrExists", err)
	}
	miss()
	if got, err := d.Instance(t.Context(), "a"); err != nil || got.ID != inst.ID {
		t.Errorf("found %+v, %v", got, err)
	}
	miss()
	if err := d.Destroy(t.Context(), machine.Instance{Name: "a"}); err != nil {
		t.Error(err)
	}
	wantLeft(t, f, 0)
}

// TestAMachineIDOfItsOwn: E2B's every guest comes with one machine ID.
func TestAMachineIDOfItsOwn(t *testing.T) {
	f, d := fakeDriver(t)
	a := create(t, d, machine.InstanceSpec{Name: "a"})
	if _, err := d.Commit(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	b := create(t, d, machine.InstanceSpec{Name: "b", From: &a})
	ids := []string{fakeMachineID, strings.TrimSpace(f.file(t, a.ID, "etc/machine-id")), strings.TrimSpace(f.file(t, b.ID, "etc/machine-id"))}
	if ids[0] == ids[1] || ids[0] == ids[2] || ids[1] == ids[2] || len(ids[2]) != 32 {
		t.Errorf("the template's, a VM's, and its copy's machine IDs are %q", ids)
	}
}

// TestAGuestThatPoweredItselfOff is one E2B goes on calling running, whose
// agent never answers: it is stopped, its disk starts again, and it stops
// and is destroyed as any other.
func TestAGuestThatPoweredItselfOff(t *testing.T) {
	set(t, &healthTry, 20*time.Millisecond)
	set(t, &waitLimit, 5*time.Second)
	f, d, inst, m := startedVM(t)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(f.dir, inst.ID, "kept"), []byte("yes"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.poweroff(inst.ID)
	select {
	case <-m.Done():
		if m.Err() != nil {
			t.Errorf("it ended in %v", m.Err())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the machine is not done")
	}
	if s, err := d.State(ctx, inst); err != nil || s != machine.StateStopped {
		t.Fatalf("state %q, %v", s, err)
	}
	if _, err := d.Attach(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("attach: %v, want ErrNotRunning", err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if s, err := d.State(ctx, inst); err != nil || s != machine.StateRunning {
		t.Fatalf("state %q, %v", s, err)
	}
	f.poweroff(inst.ID)
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatalf("shutdown of a guest already off: %v", err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	f.poweroff(inst.ID)
	if _, err := d.Commit(ctx, inst); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	wantLeft(t, f, 0)
}

// TestAPauseThatNeverAnswers: E2B stopped the sandbox and its answer never
// came. The state is read, and the stop done.
func TestAPauseThatNeverAnswers(t *testing.T) {
	set(t, &changeTry, 50*time.Millisecond)
	f, d, inst, m := startedVM(t)
	f.once(http.MethodPost, "/pause", hang)
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if s, err := d.State(t.Context(), inst); err != nil || s != machine.StateStopped {
		t.Fatalf("state %q, %v", s, err)
	}
	f.once(http.MethodPost, "/connect", hang)
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestThePlansLimits: the longest run the plan allows is learned from its
// refusal and asked for from then on; a rate limit is waited out; and the
// cap on running sandboxes is ErrCapacity, and leaves the VM stopped.
func TestThePlansLimits(t *testing.T) {
	f, d, inst, m := startedVM(t)
	f.mu.Lock()
	if got := f.sandboxes[inst.ID].timeout; got != 3600 {
		t.Errorf("the VM runs %d seconds, want 3600", got)
	}
	f.mu.Unlock()
	f.once(http.MethodGet, "/sandboxes/", http.StatusTooManyRequests)
	if _, err := d.State(t.Context(), inst); err != nil {
		t.Errorf("a rate limit: %v", err)
	}
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.cap = 0
	f.mu.Unlock()
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); !errors.Is(err, machine.ErrCapacity) {
		t.Errorf("start: %v, want ErrCapacity", err)
	}
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "b"}); !errors.Is(err, machine.ErrCapacity) {
		t.Errorf("create: %v, want ErrCapacity", err)
	}
	if _, err := d.Commit(t.Context(), inst); !errors.Is(err, machine.ErrCapacity) {
		t.Errorf("commit: %v, want ErrCapacity", err)
	}
	wantLeft(t, f, 1)
}

// TestCommitIsOfTheDiskAsItIs: a commit asked again makes nothing, one after
// a start replaces the last, and a copy is refused in between.
func TestCommitIsOfTheDiskAsItIs(t *testing.T) {
	f, d := fakeDriver(t)
	ctx := t.Context()
	a := create(t, d, machine.InstanceSpec{Name: "a"})
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "b", From: &a}); err == nil || !strings.Contains(err.Error(), "commit it first") {
		t.Errorf("a copy of a VM never committed: %v", err)
	}
	for range 2 {
		if got, err := d.Commit(ctx, a); err != nil || got.ID != a.ID {
			t.Fatalf("commit: %+v, %v", got, err)
		}
		wantLeft(t, f, 2)
	}
	m, err := d.Start(ctx, a, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(ctx, a); err == nil {
		t.Error("committed a running VM")
	}
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "b", From: &a}); err == nil {
		t.Error("made a copy of a disk that is no longer the VM's")
	}
	if _, err := d.Commit(ctx, a); err != nil {
		t.Fatal(err)
	}
	wantLeft(t, f, 2)
}

// TestACommitCutShort: a snapshot that fails leaves the VM stopped and as it
// was, and one whose answer was lost is found.
func TestACommitCutShort(t *testing.T) {
	f, d := fakeDriver(t)
	a := create(t, d, machine.InstanceSpec{Name: "a"})
	f.once(http.MethodPost, "/snapshots", http.StatusTeapot)
	if _, err := d.Commit(t.Context(), a); err == nil {
		t.Fatal("a commit whose snapshot failed passed")
	}
	if s, err := d.State(t.Context(), a); err != nil || s != machine.StateStopped {
		t.Fatalf("state %q, %v", s, err)
	}
	wantLeft(t, f, 1)
	f.once(http.MethodPost, "/snapshots", gateway)
	if _, err := d.Commit(t.Context(), a); err != nil {
		t.Fatalf("a commit whose snapshot was made: %v", err)
	}
	wantLeft(t, f, 2)
}

// TestDestroyOfACommittedVMInUse refuses, and loses nothing.
func TestDestroyOfACommittedVMInUse(t *testing.T) {
	set(t, &inUseLimit, 20*time.Millisecond)
	f, d := fakeDriver(t)
	ctx := t.Context()
	a := create(t, d, machine.InstanceSpec{Name: "a"})
	if _, err := d.Commit(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := create(t, d, machine.InstanceSpec{Name: "b", From: &a})
	if err := d.Destroy(ctx, a); !errors.Is(err, machine.ErrInUse) {
		t.Fatalf("destroy: %v, want ErrInUse", err)
	}
	c := create(t, d, machine.InstanceSpec{Name: "c", From: &a})
	for _, inst := range []machine.Instance{b, c, a, a} {
		if err := d.Destroy(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	wantLeft(t, f, 0)
}

// TestDestroyLeavesTheNextVMOfTheName, and one by name alone takes it, with
// what an interrupted destroy left.
func TestDestroyLeavesTheNextVMOfTheName(t *testing.T) {
	f, d := fakeDriver(t)
	ctx := t.Context()
	old := create(t, d, machine.InstanceSpec{Name: "a"})
	if err := d.Destroy(ctx, old); err != nil {
		t.Fatal(err)
	}
	now := create(t, d, machine.InstanceSpec{Name: "a"})
	if _, err := d.Commit(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, old); err != nil {
		t.Fatal(err)
	}
	wantLeft(t, f, 2)
	if err := d.api.delete(ctx, now.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, machine.Instance{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	wantLeft(t, f, 0)
}

// TestPoolResources lists the pool's alone, a snapshot with no VM included.
func TestPoolResources(t *testing.T) {
	f, d := fakeDriver(t)
	ctx := t.Context()
	other := f.driver(t, "p-2")
	create(t, other, machine.InstanceSpec{Name: "a"})
	a := create(t, d, machine.InstanceSpec{Name: "a"})
	if _, err := d.Commit(ctx, a); err != nil {
		t.Fatal(err)
	}
	create(t, d, machine.InstanceSpec{Name: "b"})
	if err := d.api.delete(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * f.lag)
	got, err := d.PoolResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, r := range got {
		kinds = append(kinds, string(r.Kind)+" "+r.Name)
	}
	if !slices.Equal(kinds, []string{"sandbox b", "snapshot a"}) {
		t.Errorf("the pool holds %q", kinds)
	}
}

// TestAFence: every one closes E2B's resolver, names are given an address in
// the guest, and a replaced one leaves none of the last's.
func TestAFence(t *testing.T) {
	f, d := fakeDriver(t)
	ctx := t.Context()
	fence := &machine.Egress{Allow: []string{"a.example.net", "192.0.2.7", "198.51.100.0/24"}}
	inst := create(t, d, machine.InstanceSpec{Name: "a", Egress: fence, Start: &machine.BootOptions{}})
	if inst.Egress == nil || !slices.Equal(inst.Egress.Allow, fence.Allow) {
		t.Errorf("the fence is %+v", inst.Egress)
	}
	check := func(names ...string) {
		t.Helper()
		f.mu.Lock()
		n := f.sandboxes[inst.ID].net
		f.mu.Unlock()
		if n.DNSServers == nil || len(*n.DNSServers) != 0 || !slices.Equal(n.DenyOut, []string{everywhere}) || n.AllowPublic == nil || !*n.AllowPublic {
			t.Errorf("E2B holds %+v", n)
		}
		want := "127.0.0.1 localhost\n127.0.1.1 e2b.local\n"
		for _, name := range names {
			want += namesAt + " " + name + " # disco-vm\n"
		}
		if got := f.file(t, inst.ID, "etc/hosts"); got != want {
			t.Errorf("/etc/hosts is %q, want %q", got, want)
		}
	}
	check("a.example.net")
	got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"b.example.net", "c.example.net"}})
	if err != nil || len(got.Allow) != 2 {
		t.Fatalf("set: %+v, %v", got, err)
	}
	check("b.example.net", "c.example.net")
	if got, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil || len(got.Allow) != 0 {
		t.Fatalf("set none: %+v, %v", got, err)
	}
	check()

	f.mu.Lock()
	f.loosen = true
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, *fence); err == nil {
		t.Error("a fence E2B did not hold was reported held")
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "b", Egress: fence}); err == nil {
		t.Error("a VM was made with a fence E2B did not hold")
	}
	wantLeft(t, f, 1)
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); !errors.Is(err, machine.ErrPaused) {
		t.Errorf("set on a paused VM: %v", err)
	}
}

// TestFencesRefused before any call.
func TestFencesRefused(t *testing.T) {
	f, d := fakeDriver(t)
	for allow, unsupported := range map[string]bool{
		"*.example.net": true, "2001:db8::1": true, "2001:db8::/32": true, "192.0.2.7/24": false, "Example.net": false, "a b": false, "": false,
	} {
		e := machine.Egress{Allow: []string{allow}}
		_, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a", Egress: &e})
		if err == nil || errors.Is(err, machine.ErrUnsupported) != unsupported {
			t.Errorf("a fence of %q: %v", allow, err)
		}
		if _, serr := d.SetEgress(t.Context(), machine.Instance{Name: "a"}, e); serr == nil || serr.Error() != err.Error() {
			t.Errorf("setting a fence of %q: %v, and a create %v", allow, serr, err)
		}
	}
	if len(f.requests) != 0 {
		t.Errorf("a refusal called E2B: %+v", f.requests)
	}
}

// TestURLs: on unless asked off, whatever the project's default, and the
// same for both scopes, running or not.
func TestURLs(t *testing.T) {
	_, d := fakeDriver(t)
	on, off := machine.URLRequest{Mode: machine.URLOn, Strict: true}, machine.URLRequest{Mode: machine.URLOff, Strict: true}
	for i, c := range []struct {
		urls machine.URLRequests
		want bool
	}{
		{machine.URLRequests{}, true},
		{machine.URLRequests{Ingress: off}, false},
		{machine.URLRequests{Pool: off}, false},
		{machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOn}, Pool: off}, false},
		{machine.URLRequests{Ingress: on, Pool: machine.URLRequest{Mode: machine.URLOff}}, true},
	} {
		inst := create(t, d, machine.InstanceSpec{Name: "a" + strconv.Itoa(i), URLs: c.urls})
		s, err := d.Service(t.Context(), inst)
		want := ""
		if c.want {
			want = "https://7302-" + inst.ID + "." + fakeDomain
		}
		if err != nil || s.IngressURL != want || s.PoolURL != want || s.Credential != nil {
			t.Errorf("%+v: %+v, %v, want %q", c.urls, s, err, want)
		}
	}
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "b", URLs: machine.URLRequests{Ingress: on, Pool: off}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("one URL strictly on and the other strictly off: %v", err)
	}
}

// TestEveryByteArrives through stdin and back, over more than one call.
func TestEveryByteArrives(t *testing.T) {
	_, _, _, m := startedVM(t)
	in := make([]byte, 2*stdinChunk+77)
	for i := range in {
		in[i] = byte(i * 7)
	}
	var out bytes.Buffer
	if code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"cat"}}, bytes.NewReader(in), &out, nil); err != nil || code != 0 {
		t.Fatalf("cat: %d, %v", code, err)
	}
	if !bytes.Equal(out.Bytes(), in) {
		t.Errorf("%d bytes came back of %d", out.Len(), len(in))
	}
}

// TestUsers: a command runs as root or who was asked for, with its home.
func TestUsers(t *testing.T) {
	_, _, _, m := startedVM(t)
	for user, want := range map[string]string{"": "root /root", "user": "user /home/user"} {
		var out strings.Builder
		_, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo $USER $HOME"}, User: user}, nil, &out, &out)
		if err != nil || strings.TrimSpace(out.String()) != want {
			t.Errorf("as %q: %q, %v", user, out.String(), err)
		}
	}
	if _, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"true"}, User: "nobody-here"}); err == nil || !strings.Contains(err.Error(), "invalid username") {
		t.Errorf("as nobody the guest has: %v", err)
	}
}

// TestACutStream: E2B's connection ended before the process did. Its end is
// unknown, and never read as an exit.
func TestACutStream(t *testing.T) {
	f, _, _, m := startedVM(t)
	f.mu.Lock()
	f.cutAfter = 1
	f.mu.Unlock()
	var out bytes.Buffer
	_, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo one; sleep 0.2; echo two; exit 3"}}, nil, &out, nil)
	if !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("a cut stream: %v, want ErrUnavailable", err)
	}
}

// TestASilentStream that says not even that it lives is given up.
func TestASilentStream(t *testing.T) {
	set(t, &streamIdle, 100*time.Millisecond)
	_, _, _, m := startedVM(t)
	_, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sleep", "30"}}, nil, nil, nil)
	if !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("a silent stream: %v, want ErrUnavailable", err)
	}
}

// TestAStdinThatFailed kills the process: it never takes part of its input
// for the whole.
func TestAStdinThatFailed(t *testing.T) {
	f, _, inst, m := startedVM(t)
	f.failStdinAt.Store(2)
	_, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", "cat >/dev/null; echo done >done"}},
		bytes.NewReader(make([]byte, 3*stdinChunk)), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "stdin did not all reach it") || !errors.Is(err, machine.ErrUnavailable) {
		t.Errorf("Wait: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(f.dir, inst.ID, "done")); err == nil {
		t.Error("the process took part of its input for the whole")
	}
}

// TestAnExitWithStdinLeft is an exit, not a failed write.
func TestAnExitWithStdinLeft(t *testing.T) {
	_, _, _, m := startedVM(t)
	for range 5 {
		code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", "exit 4"}}, bytes.NewReader(make([]byte, 3*stdinChunk)), nil, nil)
		if err != nil || code != 4 {
			t.Fatalf("exit %d, %v, want 4", code, err)
		}
	}
}

// TestCloseKillsWhatTheCommandStarted, not it alone.
func TestCloseKillsWhatTheCommandStarted(t *testing.T) {
	_, _, _, m := startedVM(t)
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sh", "-c", "sleep 600 & echo $!; wait"}})
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	go func() { _, _ = p.Wait(w, nil) }()
	line := make([]byte, 32)
	n, err := r.Read(line)
	if err != nil {
		t.Fatal(err)
	}
	child := strings.TrimSpace(string(line[:n]))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile("/proc/" + child + "/stat")
		if err != nil || strings.Contains(string(b), ") Z ") {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("the command's child %s outlived it", child)
		}
	}
}

// TestASlowReaderLosesNothing: a caller that takes its time is not a stream
// that went silent.
func TestASlowReaderLosesNothing(t *testing.T) {
	set(t, &streamIdle, 200*time.Millisecond)
	_, _, _, m := startedVM(t)
	var n int
	slow := writerFunc(func(b []byte) (int, error) {
		if n == 0 {
			time.Sleep(500 * time.Millisecond)
		}
		n += len(b)
		return len(b), nil
	})
	code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"head", "-c", "3000000", "/dev/zero"}}, nil, slow, nil)
	if err != nil || code != 0 || n != 3000000 {
		t.Errorf("%d bytes, exit %d, %v", n, code, err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// TestATokenThatChanged is read again, once.
func TestATokenThatChanged(t *testing.T) {
	f, _, inst, m := startedVM(t)
	f.mu.Lock()
	f.sandboxes[inst.ID].token = "another"
	f.mu.Unlock()
	if code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Errorf("exit %d, %v", code, err)
	}
}

// TestStoppedWhilePaused: a Kill of a paused VM drops its memory.
func TestStoppedWhilePaused(t *testing.T) {
	_, d, inst, m := startedVM(t)
	ctx := t.Context()
	if err := m.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(ctx, false); !errors.Is(err, machine.ErrPaused) {
		t.Errorf("shutdown: %v, want ErrPaused", err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if s, err := d.State(ctx, inst); err != nil || s != machine.StateStopped {
		t.Errorf("state %q, %v", s, err)
	}
}

// TestCanceled: a caller that gave up is told so, and a start it had asked
// for is taken back.
func TestCanceled(t *testing.T) {
	f, d, inst, m := startedVM(t)
	if err := m.Shutdown(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	f.mu.Lock()
	f.hook = func(_, p string) int {
		if strings.HasSuffix(p, "/connect") {
			cancel()
			return hang
		}
		return 0
	}
	f.mu.Unlock()
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("start: %v, want it canceled", err)
	}
	if s, err := d.State(t.Context(), inst); err != nil || s != machine.StateStopped {
		t.Errorf("state %q, %v", s, err)
	}
}
