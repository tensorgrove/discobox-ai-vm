package vercel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// created is a VM the test made, and removes.
func created(t *testing.T, d *Driver, spec machine.InstanceSpec) machine.Instance {
	t.Helper()
	inst, err := d.Create(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// startedVM is a fake, its driver, and a VM of it that runs.
func startedVM(t *testing.T) (*fakeAPI, *Driver, machine.Instance) {
	t.Helper()
	quick(t)
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	return f, d, created(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
}

func (f *fakeAPI) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for name := range f.sandboxes {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// TestConfig: what a configuration must name, and what it may not.
func TestConfig(t *testing.T) {
	for config, want := range map[string]string{
		`{"teamId":"t","projectId":"p"}`:                                        "region is required",
		`{"region":"iad1","projectId":"p"}`:                                     "teamId is required",
		`{"region":"iad1","teamId":"t"}`:                                        "projectId is required",
		`{"region":"iad1-x","teamId":"t","projectId":"p"}`:                      "is no Vercel region",
		`{"region":"iad1","teamId":"t","projectId":"p","sessionMinutes":1441}`:  "longest session is 1440",
		`{"region":"iad1","teamId":"t","projectId":"p","sessionMinutes":-1}`:    "longest session is 1440",
		`{"region":"iad1","teamId":"t","projectId":"p","baseUrl":"http://x.y"}`: "is https",
	} {
		if err := Validate(json.RawMessage(config)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", config, err, want)
		}
	}
	if err := Validate(json.RawMessage(`{"region":"iad1","teamId":"t","projectId":"p","sessionMinutes":300}`)); err != nil {
		t.Error(err)
	}
}

// TestFenceRules maps a fence to Vercel's firewall and back: names to
// allowed domains, an address to a range of one, and nothing to deny-all.
func TestFenceRules(t *testing.T) {
	for _, c := range []struct {
		fence *machine.Egress
		want  networkPolicy
		back  []string
	}{
		{&machine.Egress{}, networkPolicy{Mode: modeDenyAll}, nil},
		{&machine.Egress{Allow: []string{"10.0.0.0/8", "Example.COM.", "1.1.1.1", "*.github.com"}},
			networkPolicy{Mode: modeCustom, AllowedDomains: []string{"example.com", "*.github.com"}, AllowedCIDRs: []string{"10.0.0.0/8", "1.1.1.1/32"}},
			[]string{"example.com", "*.github.com", "10.0.0.0/8", "1.1.1.1"}},
	} {
		got := policyOf(c.fence)
		if !c.want.holds(&got) {
			t.Errorf("%+v maps to %+v, want %+v", *c.fence, got, c.want)
		}
		if back, err := fenceOf(&got); err != nil || back == nil || !slices.Equal(back.Allow, c.back) {
			t.Errorf("%+v reads back as %+v, %v", *c.fence, back, err)
		}
	}
	open := policyOf(nil)
	if back, err := fenceOf(&open); err != nil || back != nil || open.Mode != modeAllowAll {
		t.Errorf("no fence is %+v, and reads back as %+v, %v", open, back, err)
	}
	if _, err := fenceOf(&networkPolicy{Mode: "default-deny"}); err == nil {
		t.Error("a mode the driver does not know read as a fence, or as none")
	}
	for _, bad := range []string{"2001:db8::/32", "::1", "10.0.0.1/8"} {
		if err := checkFence(&machine.Egress{Allow: []string{bad}}); err == nil {
			t.Errorf("a fence allowing %s was taken", bad)
		}
	}
}

// TestSizes: Vercel gives 2 GiB for each vCPU, one or an even number, so
// either says both, and no other pair is rounded to one.
func TestSizes(t *testing.T) {
	src := &sandbox{VCPUs: 4, MemoryMiB: 8192}
	for _, c := range []struct {
		cpus   int
		memory uint64
		src    *sandbox
		want   *resources
	}{
		{0, 0, nil, nil},
		{0, 0, src, &resources{4, 8192}},
		{1, 0, src, &resources{1, 2048}},
		{0, 8 << 30, nil, &resources{4, 8192}},
		{2, 4 << 30, nil, &resources{2, 4096}},
	} {
		got, err := sizeOf(c.cpus, c.memory, c.src)
		if err != nil || (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%d vCPUs, %d bytes: %+v, %v, want %+v", c.cpus, c.memory, got, err, c.want)
		}
	}
	for _, c := range []struct {
		cpus   int
		memory uint64
	}{{3, 0}, {2, 2 << 30}, {0, 3 << 30}, {-1, 0}, {0, 1}, {1, 2<<30 + 1}} {
		if _, err := sizeOf(c.cpus, c.memory, nil); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%d vCPUs, %d bytes: %v, want ErrUnsupported", c.cpus, c.memory, err)
		}
	}
}

// TestURLRequests: one URL is both scopes', so it is given or withheld
// whole, and two strict requests that differ are refused.
func TestURLRequests(t *testing.T) {
	on, off := machine.URLRequest{Mode: machine.URLOn}, machine.URLRequest{Mode: machine.URLOff}
	strict := func(r machine.URLRequest) machine.URLRequest { r.Strict = true; return r }
	none := machine.URLRequest{}
	for _, c := range []struct {
		ingress, pool machine.URLRequest
		open          bool
	}{
		{none, none, true}, {off, none, false}, {none, off, false}, {on, none, true},
		{on, off, true}, {off, on, false}, {off, strict(on), true}, {on, strict(off), false},
		{strict(off), on, false}, {strict(on), off, true}, {strict(off), strict(off), false},
	} {
		if open, err := opens(machine.URLRequests{Ingress: c.ingress, Pool: c.pool}); err != nil || open != c.open {
			t.Errorf("ingress %+v, pool %+v: %t, %v, want %t", c.ingress, c.pool, open, err, c.open)
		}
	}
	if _, err := opens(machine.URLRequests{Ingress: strict(on), Pool: strict(off)}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("on with off, both strict: %v, want ErrUnsupported", err)
	}
}

// TestEveryVMOutlivesAStop: what a create sends keeps the VM's disk for
// good, names its region and opens its service's port alone, for a fresh VM
// and for a copy.
func TestEveryVMOutlivesAStop(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	src := created(t, d, machine.InstanceSpec{Name: "src"})
	created(t, d, machine.InstanceSpec{Name: "copy", From: &src})
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, s := range f.sandboxes {
		if s.expiration != 0 || s.keep != 1 || s.region != "iad1" || s.timeout != (45*time.Minute).Milliseconds() || !slices.Equal(s.ports, []uint32{guest.ServicePort}) {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

// TestACopyHasItsOwnIdentity: a copy has a machine ID of its own, and a URL
// of its own.
func TestACopyHasItsOwnIdentity(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	src := created(t, d, machine.InstanceSpec{Name: "src"})
	inst := created(t, d, machine.InstanceSpec{Name: "copy", From: &src})
	a, err := d.Service(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.Service(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	if a.IngressURL == "" || a.IngressURL == b.IngressURL || a.PoolURL != a.IngressURL {
		t.Errorf("the services are %+v and %+v", a, b)
	}
	ids := map[string]bool{}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		ids[readFile(t, s.current.root, "etc/machine-id")] = true
	}
	if len(ids) != 2 {
		t.Errorf("two VMs have the machine IDs %v", ids)
	}
}

// TestTheURLIsTheSameAcrossAStop, and is the service's, not the system's
// route a start's answer lists beside it.
func TestTheURLIsTheSameAcrossAStop(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst := created(t, d, machine.InstanceSpec{Name: "a"})
	stopped, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	running, err := d.Service(ctx, inst)
	if err != nil || running != stopped || running.IngressURL == "" {
		t.Fatalf("running %+v, stopped %+v, %v", running, stopped, err)
	}
	off := created(t, d, machine.InstanceSpec{Name: "b", URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}})
	if s, err := d.Service(ctx, off); err != nil || s != (machine.Service{}) {
		t.Errorf("a VM whose URL was asked off has %+v, %v", s, err)
	}
}

// TestANameIsTaken: Vercel keeps a sandbox's name unique, and says one is
// taken with the code of any bad request. The VM that has it is left.
func TestANameIsTaken(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	first := created(t, d, machine.InstanceSpec{Name: "a"})
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("a second create of the name: %v, want ErrExists", err)
	}
	if got, err := d.Instance(t.Context(), "a"); err != nil || !got.Created.Equal(first.Created) {
		t.Fatalf("the first VM is %+v, %v", got, err)
	}
	// Two at once.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() { _, errs[i] = d.Create(t.Context(), machine.InstanceSpec{Name: "b"}) })
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		if err == nil {
			made++
		} else if !errors.Is(err, machine.ErrExists) {
			t.Errorf("a create that lost: %v, want ErrExists", err)
		}
	}
	if made != 1 {
		t.Errorf("%d creates of one name made a VM", made)
	}
	if _, err := d.Instance(t.Context(), "b"); err != nil {
		t.Errorf("the create that won: %v", err)
	}
}

// TestAnotherSandboxOfTheNameIsLeft: a sandbox of a VM's name that is not
// tagged as the VM is not it: it is not read, listed, or removed.
func TestAnotherSandboxOfTheNameIsLeft(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	created(t, d, machine.InstanceSpec{Name: "a"})
	f.mu.Lock()
	f.sandboxes[d.sandboxName("a")].tags = map[string]string{"whose": "another's"}
	f.mu.Unlock()
	ctx := t.Context()
	if _, err := d.Instance(ctx, "a"); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("instance: %v, want ErrNotFound", err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrExists) {
		t.Errorf("create: %v, want ErrExists", err)
	}
	if err := d.Destroy(ctx, machine.Instance{Name: "a"}); err != nil {
		t.Errorf("destroy: %v", err)
	}
	if names := f.names(); len(names) != 1 {
		t.Errorf("the sandboxes left are %v", names)
	}
}

// TestAVMMadeAgainIsAnother: a handle of a VM since removed, whose name
// another has, reaches nothing of it.
func TestAVMMadeAgainIsAnother(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	ctx := t.Context()
	old := created(t, d, machine.InstanceSpec{Name: "a"})
	if err := d.Destroy(ctx, old); err != nil {
		t.Fatal(err)
	}
	now := created(t, d, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if _, err := d.Attach(ctx, old); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("attach by the old handle: %v, want ErrNotRunning", err)
	}
	if _, err := d.SetEgress(ctx, old, machine.Egress{}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("fence by the old handle: %v, want ErrNotFound", err)
	}
	if err := d.Destroy(ctx, old); err != nil {
		t.Errorf("destroy by the old handle: %v", err)
	}
	if state, err := d.State(ctx, now); err != nil || state != machine.StateRunning {
		t.Errorf("the VM is %s, %v, want running", state, err)
	}
}

// TestPoolsAndRegionsKeepTheirOwnVMs: a driver lists its pool's and its
// region's VMs alone, whole past a page, and one a listing leaves out is
// still read and removed by name.
func TestPoolsAndRegionsKeepTheirOwnVMs(t *testing.T) {
	f := newFakeAPI(t)
	ctx := t.Context()
	d := f.driver(t, "p", "")
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		created(t, d, machine.InstanceSpec{Name: name})
	}
	created(t, f.driver(t, "p-2", ""), machine.InstanceSpec{Name: "a"})
	sfo := f.regionDriver(t, "sfo1", "p", "")
	created(t, sfo, machine.InstanceSpec{Name: "a"})
	all, err := d.Instances(ctx)
	var names []string
	for _, inst := range all {
		names = append(names, inst.Name)
	}
	if err != nil || !slices.Equal(names, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("the pool lists %v, %v", names, err)
	}
	resources, err := d.PoolResources(ctx)
	if err != nil || len(resources) != 5 || resources[0].Kind != machine.ResourceSandbox || resources[0].Status != statusStopped {
		t.Fatalf("the pool's resources are %+v, %v", resources, err)
	}
	f.mu.Lock()
	f.missOnce = 1
	f.mu.Unlock()
	if err := d.Destroy(ctx, machine.Instance{Name: "e"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Instance(ctx, "e"); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a VM destroyed while a listing left it out: %v, want ErrNotFound", err)
	}
	if one, err := sfo.Instances(ctx); err != nil || len(one) != 1 {
		t.Errorf("the other region lists %+v, %v", one, err)
	}
}

// TestACommittedVMIsDestroyedWhateverWasMadeOfIt: a copy keeps its disk once
// its source is gone, across a stop and a start of its own.
func TestACommittedVMIsDestroyedWhateverWasMadeOfIt(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	ctx := t.Context()
	src, err := d.Commit(ctx, created(t, d, machine.InstanceSpec{Name: "src"}))
	if err != nil {
		t.Fatal(err)
	}
	inst := created(t, d, machine.InstanceSpec{Name: "copy", From: &src})
	if inst.From != "src" {
		t.Errorf("the copy is from %q", inst.From)
	}
	if err := d.Destroy(ctx, src); err != nil {
		t.Fatal(err)
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "late", From: &src}); !errors.Is(err, machine.ErrNotFound) {
		t.Errorf("a copy of a VM gone: %v, want ErrNotFound", err)
	}
}

// TestStartGivesTheConfiguredSession: a VM another configuration made starts
// with this one's limit.
func TestStartGivesTheConfiguredSession(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	inst := created(t, d, machine.InstanceSpec{Name: "a"})
	d.session = 10 * time.Minute
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.sandboxes[inst.ID].timeout; got != d.session.Milliseconds() {
		t.Errorf("the session is %d ms", got)
	}
}

// TestSetEgress: a running VM's fence is replaced in its session and in what
// its next start has; a stopped VM's is left.
func TestSetEgress(t *testing.T) {
	f, d, inst := startedVM(t)
	ctx := t.Context()
	want := machine.Egress{Allow: []string{"example.com", "1.1.1.1"}}
	got, err := d.SetEgress(ctx, inst, want)
	if err != nil || !slices.Equal(got.Allow, want.Allow) {
		t.Fatalf("fenced to %+v, %v", got, err)
	}
	f.mu.Lock()
	s := f.sandboxes[inst.ID]
	if p := policyOf(&want); !p.holds(&s.network) || !p.holds(&s.current.network) {
		t.Errorf("the sandbox holds %+v and its session %+v", s.network, s.current.network)
	}
	f.mu.Unlock()
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.com"}, CloseDNS: true}); !errors.Is(err, machine.ErrUnsupported) {
		t.Errorf("a fence that closes DNS: %v, want ErrUnsupported", err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("a stopped VM's fence: %v, want ErrNotRunning", err)
	}
	if now, err := d.Instance(ctx, "a"); err != nil || now.Egress == nil || !slices.Equal(now.Egress.Allow, want.Allow) {
		t.Errorf("the stopped VM holds %+v, %v", now.Egress, err)
	}
}

// TestAFenceNotHeldFailsTheStart: a session that runs without the fence its
// sandbox has is stopped, not used.
func TestAFenceNotHeldFailsTheStart(t *testing.T) {
	quick(t)
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	inst := created(t, d, machine.InstanceSpec{Name: "a", Egress: &machine.Egress{}})
	f.failing(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("resume") != "true" {
			return false
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		s := f.sandboxes[inst.ID]
		root, _ := f.newRoot(f.snapshots[s.snapshot].root)
		f.begin(s, root)
		s.current.network = networkPolicy{Mode: modeAllowAll}
		reply(w, http.StatusOK, f.view(s, true))
		return true
	}, nil)
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "firewall") {
		t.Fatalf("start: %v, want the firewall it does not hold", err)
	}
	if state, err := d.State(t.Context(), inst); err != nil || state != machine.StateStopped {
		t.Errorf("the VM is %s, %v, want stopped", state, err)
	}
}

// TestTheReportAnswersWhenSystemdIsGone: a running VM's report says whether
// systemd runs, with its log, and one whose systemd died says down; a
// start launches it again, and the report then has the dead one's log too.
func TestTheReportAnswersWhenSystemdIsGone(t *testing.T) {
	f, d, inst := startedVM(t)
	ctx := t.Context()
	component := func() machine.Component {
		t.Helper()
		r, err := d.Report(ctx, inst)
		if err != nil || len(r.Components) != 1 || r.Components[0].Kind != machine.ComponentGuestInit {
			t.Fatalf("report: %+v, %v", r, err)
		}
		return r.Components[0]
	}
	if c := component(); c.Health != machine.HealthOK || len(c.Details) != 2 || !strings.Contains(c.Details[1].Text, "systemd started") {
		t.Errorf("running: %+v", c)
	}
	f.mu.Lock()
	f.sandboxes[inst.ID].current.systemd = false
	f.mu.Unlock()
	if c := component(); c.Health != machine.HealthDown {
		t.Errorf("with no systemd: %+v", c)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); !errors.Is(err, machine.ErrGuestNotRunning) {
		t.Errorf("a command with no systemd: %v, want ErrGuestNotRunning", err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	if c := component(); c.Health != machine.HealthOK || len(c.Details) != 3 || c.Details[2].Name != "previous-logs" {
		t.Errorf("systemd started again: %+v", c)
	}
	f.failing(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/cmd") {
			return false
		}
		fail(w, http.StatusInternalServerError, "internal_server_error", "not now")
		return true
	}, nil)
	if c := component(); c.Health != machine.HealthUnknown || c.Details[0].Error == "" {
		t.Errorf("a guest that can't be asked: %+v", c)
	}
}

// TestRefusalsMakeNoCall: what the driver does not do is refused before
// Vercel is asked anything.
func TestRefusalsMakeNoCall(t *testing.T) {
	f := newFakeAPI(t)
	d := f.driver(t, "p", "")
	for name, spec := range map[string]machine.InstanceSpec{
		"a bare machine": {Name: "a", Bare: true},
		"networks":       {Name: "a", Networks: []string{"n"}},
		"a window":       {Name: "a", Start: &machine.BootOptions{GUI: true}},
		"closed DNS":     {Name: "a", Egress: &machine.Egress{Allow: []string{"example.com"}, CloseDNS: true}},
		"IPv6":           {Name: "a", Egress: &machine.Egress{Allow: []string{"::1"}}},
		"an odd size":    {Name: "a", CPUs: 3},
		"another pool":   {Name: "a", From: &machine.Instance{Name: "b", Pool: "q"}},
	} {
		if _, err := d.Create(context.Background(), spec); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("%s: %v, want ErrUnsupported", name, err)
		}
	}
	long := f.driver(t, strings.Repeat("p", 60), "")
	if _, err := long.Create(context.Background(), machine.InstanceSpec{Name: strings.Repeat("n", 63)}); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Errorf("a name past Vercel's limit: %v", err)
	}
	if len(f.requests) != 0 {
		t.Errorf("the refusals called Vercel: %+v", f.requests)
	}
}
