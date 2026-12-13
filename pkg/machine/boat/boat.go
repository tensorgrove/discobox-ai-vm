// Package boat is a driver for Boat (https://boat.dev): Linux VMs as Boat's
// sandboxes, behind its REST API, with the guest reached over SSH. It runs
// on every host OS, because the hypervisor is not on the host.
//
// A VM is the sandbox labeled with its pool and its name, and named
// dvm-<pool>--<name> for a person reading Boat's dashboard. A fresh VM is a
// sandbox of Boat's own image. A committed VM is a stopped sandbox, which
// Boat does not tell from any other: that it is committed is the caller's
// to record. A VM created from one is a fork of its disk, which stands on
// its own once made.
//
// Boat stops a sandbox by saving its disk, and keeps the machine itself for
// a while after: a resume soon after finds its memory and processes as they
// were, and not a machine booting. So a Start that Boat answers that way
// reboots the guest. See DESIGN.md for what Boat does not offer.
package boat

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("boat", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// pollEvery is how often a wait reads the sandbox again.
	pollEvery = time.Second
	// waitLimit bounds each wait for a sandbox to change state. A stop
	// Boat can't make ends failed within five minutes (its docs).
	waitLimit = 10 * time.Minute
	// listLimit bounds a wait for Boat's listing to catch up with a create
	// or a delete. None was seen to lag (Dec 13, 2026).
	listLimit = 2 * time.Minute
	// readyLimit bounds a wait for a guest to answer once its sandbox
	// runs, a reboot included, which took 15 s.
	readyLimit = 3 * time.Minute
	// recoverLimit bounds a wait for Boat to bring a guest back, which
	// restarts its machine only after 2 minutes and took 3 in all.
	recoverLimit = 8 * time.Minute
	// undoLimit bounds taking back what a call that failed had made.
	undoLimit = 5 * time.Minute
)

// Driver is the boat driver.
type Driver struct {
	api  *api
	pool string
	// base is the saved snapshot a fresh VM is made from, or "" for Boat's
	// own image.
	base string
	dial machine.DialFunc
	// poll is pollEvery, shorter in a test.
	poll time.Duration
	// offLimit is how long a guest that does not answer is asked before it
	// is off: longer than its reboot, which took 15 s. Shorter in a test.
	offLimit time.Duration
	identity identity

	mu     sync.Mutex
	guests map[string]*guestSSH
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty) that
// calls Boat with the key cfg.Keys answers on each call. It calls nothing
// until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("boat", cfg.DriverConfig)
	if err != nil {
		return nil, err
	}
	conf, err := decode(config)
	if err != nil {
		return nil, err
	}
	pool := cfg.Pool
	if pool == "" {
		pool = machine.DefaultPool
	}
	return &Driver{
		api: newAPI(conf, cfg.Keys, cfg.HTTPTransport(), pollEvery), pool: pool, base: cfg.Base, dial: cfg.Dialer(),
		poll: pollEvery, offLimit: 30 * time.Second, guests: map[string]*guestSSH{},
	}, nil
}

func (*Driver) Name() string { return "boat" }

func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		// Boat's network policy, outside the VM. Not close-dns: Boat's
		// resolver answers an allowed name (edge.go).
		Egress: []machine.EgressFence{machine.EgressNone, machine.EgressAllow},
		// A committed VM is its stopped sandbox, and a copy a fork of its
		// disk, which outlives it.
		Commit: true,
		// A port of the guest's, hosted at a public URL: peers have no
		// other path, so where the ingress URL is withheld there is no
		// pool URL either.
		URLs: machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLOptional},
	}
}

// guest is the guest of a sandbox, whose connections every call of this
// driver's shares.
func (d *Driver) guest(id string) *guestSSH {
	d.mu.Lock()
	defer d.mu.Unlock()
	g := d.guests[id]
	if g == nil {
		g = &guestSSH{api: d.api, dial: d.dial, identity: &d.identity, id: id}
		d.guests[id] = g
	}
	return g
}

// Check lists the pool's sandboxes, which needs a key.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, d.poolLabels(""))
	return err
}

// Install is not offered: a fresh VM runs Boat's own image.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("boat: a fresh VM runs Boat's own image: %w", machine.ErrUnsupported)
}

// The labels of a sandbox the driver makes: its pool, its VM, the VM it was
// copied from, and the URLs asked off, which Boat has no setting for.
const (
	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	labelFrom     = "ai.discobox.vm.from"
	labelIngress  = "ai.discobox.vm.ingress"
	labelPoolURL  = "ai.discobox.vm.pool-url"

	namePrefix = "dvm-"
	// maxSandboxName is the longest name Boat takes (its spec).
	maxSandboxName = 120
)

func (d *Driver) sandboxName(name string) string {
	return machine.ResourcePrefix(namePrefix, d.pool) + name
}

// poolLabels find the pool's sandboxes; with a name, that VM's.
func (d *Driver) poolLabels(name string) labels {
	l := labels{labelPool: d.pool}
	if name != "" {
		l[labelInstance] = name
	}
	return l
}

// ours is a sandbox labeled as a VM of the pool.
func (d *Driver) ours(sb sandbox) bool {
	return sb.ID != "" && sb.Labels[labelPool] == d.pool && machine.ValidateName(sb.Labels[labelInstance]) == nil
}

// size is a sandbox type: Boat sizes a machine by type alone.
type size struct {
	name   string
	cpus   int
	memory uint64
}

// sizes are Boat's types, smallest first (its spec, read Dec 13, 2026).
// large and xlarge need a plan that has them.
var sizes = []size{
	{"small", 2, 4 << 30},
	{"default", 4, 8 << 30},
	{"large", 8, 16 << 30},
	{"xlarge", 16, 32 << 30},
}

// typeOf is the type that has exactly the vCPUs and memory asked for,
// either of them zero for any. Neither asked for is "", Boat's default type
// for a fresh VM, and its source's for a copy.
func typeOf(cpus int, memory uint64) (string, error) {
	if cpus == 0 && memory == 0 {
		return "", nil
	}
	var have []string
	for _, s := range sizes {
		if (cpus == 0 || cpus == s.cpus) && (memory == 0 || memory == s.memory) {
			return s.name, nil
		}
		have = append(have, fmt.Sprintf("%d vCPUs and %d GiB", s.cpus, s.memory>>30))
	}
	return "", fmt.Errorf("boat: a VM of %d vCPUs and %d MiB: Boat has %s: %w", cpus, memory>>20, strings.Join(have, ", "), machine.ErrUnsupported)
}

// trialTTL is the longest Boat lets a sandbox of a trial account run
// before it stops it, in seconds (its docs, read Dec 13, 2026).
const trialTTL = 7200

// untilStopped makes a call that sets how long a sandbox runs: for good, as
// a VM's power is its caller's, or, on a trial account, which Boat refuses
// that to, as long as it lets one run.
func untilStopped(call func(ttl *int) error) error {
	err := call(nil)
	if hasCode(err, "trial_auto_stop_required") {
		ttl := trialTTL
		return call(&ttl)
	}
	return err
}

// Create makes the VM's sandbox, fresh or a fork of spec.From's, labeled as
// the VM, at its size, under its fence. Boat starts every sandbox it makes,
// so a VM asked for stopped is stopped once Boat says it runs. A create
// that fails removes what it made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.refuse(spec); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.find(ctx, machine.Instance{Name: spec.Name}); err == nil {
		return machine.Instance{}, fmt.Errorf("boat: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, err
	}
	src := ""
	if spec.From != nil {
		sb, err := d.find(ctx, *spec.From)
		if err != nil {
			return machine.Instance{}, err
		}
		if sb.State == stateArchiving {
			if sb, err = d.waitFor(ctx, sb.ID, "stopped", archived); err != nil {
				return machine.Instance{}, err
			}
		}
		if err := committable(spec.From.Name, sb); err != nil {
			return machine.Instance{}, fmt.Errorf("boat: a VM is made from a stopped one: %w", err)
		}
		src = sb.ID
	}
	id, err := d.make(ctx, spec, src)
	if err == nil {
		var inst machine.Instance
		if inst, err = d.finish(ctx, spec, id); err == nil {
			return inst, nil
		}
	}
	if id == "" {
		return machine.Instance{}, err
	}
	undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
	defer cancel()
	if uerr := d.remove(undoCtx, spec.Name, id); uerr != nil {
		return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s may be left: %w)", err, id, uerr)
	}
	return machine.Instance{}, err
}

// refuse refuses what the driver does not do, before any call.
func (d *Driver) refuse(spec machine.InstanceSpec) error {
	if err := machine.ValidateName(spec.Name); err != nil {
		return err
	}
	if n := len(d.sandboxName(spec.Name)); n > maxSandboxName {
		return fmt.Errorf("boat: VM name %q is too long for pool %s: its sandbox's name would be %d characters, at most %d", spec.Name, d.pool, n, maxSandboxName)
	}
	caps := d.Capabilities()
	switch {
	case spec.Start != nil && spec.Start.GUI:
		return errWindow()
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return fmt.Errorf("boat: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case spec.From != nil && spec.From.GuestOS != "" && spec.From.GuestOS != machine.Linux:
		return fmt.Errorf("boat: VM %s is %s, and Boat's are linux: %w", spec.From.Name, spec.From.GuestOS, machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return fmt.Errorf("boat: forwards: %w", machine.ErrUnsupported)
	case spec.Bare:
		return fmt.Errorf("boat: a bare machine: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return fmt.Errorf("boat: networks: %w", machine.ErrUnsupported)
	case !caps.Fences(spec.Egress):
		return fmt.Errorf("boat: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	}
	if err := checkFence(spec.Egress); err != nil {
		return err
	}
	if _, err := typeOf(spec.CPUs, spec.Memory); err != nil {
		return err
	}
	if err := spec.URLs.Check(caps.URLs); err != nil {
		return fmt.Errorf("boat: %w", err)
	}
	if spec.URLs.Ingress.Mode == machine.URLOff && spec.URLs.Pool == (machine.URLRequest{Mode: machine.URLOn, Strict: true}) {
		return fmt.Errorf("boat: a pool URL with no ingress URL: they are one URL: %w", machine.ErrUnsupported)
	}
	return nil
}

func errWindow() error {
	return fmt.Errorf("boat: a window on the guest's display: %w", machine.ErrUnsupported)
}

// make asks Boat for the VM's sandbox, a fork of src where it is not empty,
// and returns its ID, also with an error that may have left one.
func (d *Driver) make(ctx context.Context, spec machine.InstanceSpec, src string) (string, error) {
	kind, err := typeOf(spec.CPUs, spec.Memory)
	if err != nil {
		return "", err
	}
	on := true
	body := createBody{Type: kind, Labels: d.poolLabels(spec.Name), NoEnv: true, Network: policyOf(spec.Egress)}
	if spec.From != nil {
		body.Labels[labelFrom] = spec.From.Name
	}
	if spec.URLs.Ingress.Mode == machine.URLOff {
		body.Labels[labelIngress] = "off"
	}
	if spec.URLs.Pool.Mode == machine.URLOff {
		body.Labels[labelPoolURL] = "off"
	}
	if src == "" {
		body.Name, body.From, body.Visibility, body.Snapshots = d.sandboxName(spec.Name), d.base, "private", &on
	}
	id := ""
	err = untilStopped(func(ttl *int) error {
		body.TTL = ttl
		key := rand.Text()
		ask := func(ctx context.Context) (sandbox, error) {
			if src != "" {
				return d.api.fork(ctx, src, key, body)
			}
			return d.api.create(ctx, key, body)
		}
		sb, err := ask(ctx)
		if err != nil && (ctx.Err() != nil || unserved(err)) {
			// Boat may have made it all the same. The same request, by its
			// idempotency key, answers the sandbox, so it can be removed.
			againCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
			defer cancel()
			made, aerr := ask(againCtx)
			if aerr != nil {
				return fmt.Errorf("%w (and a sandbox labeled %s=%s may be left: %w)", err, labelInstance, spec.Name, aerr)
			}
			id = made.ID
			return err
		}
		id = sb.ID
		return err
	})
	if err != nil {
		return id, fmt.Errorf("boat: create %s: %w", spec.Name, err)
	}
	if src != "" {
		// A fork takes no name with it: Boat names it after its source.
		if err := d.api.patch(ctx, id, change{Name: d.sandboxName(spec.Name)}); err != nil {
			return id, fmt.Errorf("boat: create %s: name its fork: %w", spec.Name, err)
		}
	}
	return id, nil
}

// finish brings a sandbox just made to the VM spec asks for.
func (d *Driver) finish(ctx context.Context, spec machine.InstanceSpec, id string) (machine.Instance, error) {
	// Two creates of a name both passed their checks: the older sandbox is
	// the VM, and the other's create gives way.
	all, err := d.listing(ctx, spec.Name, id)
	if err != nil {
		return machine.Instance{}, err
	}
	if vm := oldest(all); vm.ID != id {
		return machine.Instance{}, fmt.Errorf("boat: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	if _, err := d.waitFor(ctx, id, "running", sandbox.up); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.waitFence(ctx, id, spec.Egress); err != nil {
		return machine.Instance{}, fmt.Errorf("boat: fence %s: %w", spec.Name, err)
	}
	if spec.Start == nil {
		if err := d.stopAndWait(ctx, id); err != nil {
			return machine.Instance{}, err
		}
	} else {
		if _, err := d.ready(ctx, id, ""); err != nil {
			return machine.Instance{}, err
		}
		if spec.Start.Console != nil {
			fmt.Fprintf(spec.Start.Console, "boat: %s (%s) is running\n", spec.Name, d.sandboxName(spec.Name))
		}
	}
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(sb), nil
}

// listing is every sandbox of the VM name, once Boat lists the sandbox id
// among them.
func (d *Driver) listing(ctx context.Context, name, id string) ([]sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	for {
		all, err := d.labeled(ctx, name)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == id }) {
			return all, nil
		}
		if !sleep(ctx, d.poll) {
			return nil, fmt.Errorf("boat: Boat's listing does not show sandbox %s yet: %w", id, ctx.Err())
		}
	}
}

// oldest is the sandbox that is a VM, of those labeled as it.
func oldest(all []sandbox) sandbox {
	if len(all) == 0 {
		return sandbox{}
	}
	return slices.MinFunc(all, func(a, b sandbox) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// committable refuses a sandbox whose disk can't be copied now.
func committable(name string, sb sandbox) error {
	switch {
	case sb.State != stateArchived:
		return fmt.Errorf("%s is %s", name, sb.State)
	case sb.DataExpired != nil:
		return fmt.Errorf("its disk is gone: Boat deleted that of %s on %s, long stopped", name, sb.DataExpired.UTC().Format(time.DateOnly))
	}
	return nil
}

// instance is a VM as its sandbox reports it.
func (d *Driver) instance(sb sandbox) machine.Instance {
	return machine.Instance{
		ID: sb.ID, Name: sb.Labels[labelInstance], Pool: d.pool, From: sb.Labels[labelFrom], GuestOS: machine.Linux,
		CPUs: sb.VCPU, Memory: sb.memory(), Created: sb.Created, Egress: fenceOf(sb.Network),
	}
}

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	sb, err := d.find(ctx, machine.Instance{Name: name})
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(sb), nil
}

// Instances lists the pool's VMs, oldest first: of two sandboxes labeled as
// one VM, the older is it.
func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	all, err := d.api.sandboxes(ctx, d.poolLabels(""))
	if err != nil {
		return nil, fmt.Errorf("boat: list sandboxes: %w", err)
	}
	byName := map[string][]sandbox{}
	for _, sb := range all {
		if d.ours(sb) {
			name := sb.Labels[labelInstance]
			byName[name] = append(byName[name], sb)
		}
	}
	var out []machine.Instance
	for _, sbs := range byName {
		out = append(out, d.instance(oldest(sbs)))
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// find is the sandbox that is the VM, as it is now: by the instance's ID
// where Boat still has it, else the oldest labeled as it, or
// machine.ErrNotFound.
func (d *Driver) find(ctx context.Context, inst machine.Instance) (sandbox, error) {
	missing := fmt.Errorf("boat: VM %q: %w", inst.Name, machine.ErrNotFound)
	if machine.ValidateName(inst.Name) != nil || machine.OtherPool(inst.Pool, d.pool) {
		return sandbox{}, missing
	}
	if inst.ID != "" {
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case err == nil && d.ours(sb) && sb.Labels[labelInstance] == inst.Name:
			return sb, nil
		case err != nil && !isNotFound(err):
			return sandbox{}, err
		}
	}
	all, err := d.labeled(ctx, inst.Name)
	if err != nil {
		return sandbox{}, err
	}
	for len(all) > 0 {
		vm := oldest(all)
		// A listing may be behind: the sandbox is read by its ID.
		sb, err := d.api.sandbox(ctx, vm.ID)
		switch {
		case err == nil:
			return sb, nil
		case !isNotFound(err):
			return sandbox{}, err
		}
		all = slices.DeleteFunc(all, func(sb sandbox) bool { return sb.ID == vm.ID })
	}
	return sandbox{}, missing
}

// labeled is every sandbox labeled as the VM name, in either of two
// listings in a row: a listing that misses one that is there would have a
// create make a second, and a destroy leave it. Boat's was not seen to
// miss one; another provider's was.
func (d *Driver) labeled(ctx context.Context, name string) ([]sandbox, error) {
	var all []sandbox
	for range 2 {
		got, err := d.api.sandboxes(ctx, d.poolLabels(name))
		if err != nil {
			return nil, fmt.Errorf("boat: list sandboxes: %w", err)
		}
		for _, sb := range got {
			if !slices.ContainsFunc(all, func(have sandbox) bool { return have.ID == sb.ID }) {
				all = append(all, sb)
			}
		}
	}
	return all, nil
}

// waitFor reads the sandbox until is holds, and fails on one that failed or
// is gone, or after waitLimit.
func (d *Driver) waitFor(ctx context.Context, id, what string, is func(sandbox) bool) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case err != nil:
			return sb, err
		case is(sb):
			return sb, nil
		case sb.failed():
			return sb, fmt.Errorf("boat: sandbox %s is %s, not %s%s", id, sb.State, what, sb.said())
		case sb.State == stateArchiving && sb.Stop != nil && sb.Stop.Status == "failed":
			return sb, fmt.Errorf("boat: Boat could not stop sandbox %s%s", id, sb.said())
		}
		if !sleep(ctx, d.poll) {
			return sb, fmt.Errorf("boat: sandbox %s is still %s, not %s%s: %w", id, sb.State, what, sb.said(), ctx.Err())
		}
	}
}

func archived(sb sandbox) bool { return sb.State == stateArchived }

// stopAndWait stops a sandbox and waits until it has.
func (d *Driver) stopAndWait(ctx context.Context, id string) error {
	if err := d.api.stop(ctx, id, false); err != nil {
		return fmt.Errorf("boat: stop sandbox %s: %w", id, err)
	}
	d.guest(id).forget()
	_, err := d.waitFor(ctx, id, "stopped", archived)
	return err
}

// Destroy deletes every sandbox labeled as the VM, and returns once Boat
// neither reads nor lists them. A VM already gone is not an error. One made
// from it is a fork that stands on its own.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	// A name no VM can have has nothing to destroy.
	if machine.ValidateName(inst.Name) != nil || machine.OtherPool(inst.Pool, d.pool) {
		return nil //nolint:nilerr // there is no such VM
	}
	all, err := d.labeled(ctx, inst.Name)
	if err != nil {
		return fmt.Errorf("boat: destroy %s: %w", inst.Name, err)
	}
	if inst.ID != "" && !slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == inst.ID }) {
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case err == nil && d.ours(sb) && sb.Labels[labelInstance] == inst.Name:
			all = append(all, sb)
		case err != nil && !isNotFound(err):
			return fmt.Errorf("boat: destroy %s: %w", inst.Name, err)
		}
	}
	for _, sb := range all {
		if err := d.remove(ctx, inst.Name, sb.ID); err != nil {
			return fmt.Errorf("boat: destroy %s: %w", inst.Name, err)
		}
	}
	return nil
}

// remove deletes a sandbox of the VM name, as it is, and waits until Boat
// neither reads it nor lists it.
func (d *Driver) remove(ctx context.Context, name, id string) error {
	if err := d.api.remove(ctx, id); err != nil {
		return err
	}
	d.mu.Lock()
	g := d.guests[id]
	delete(d.guests, id)
	d.mu.Unlock()
	if g != nil {
		g.forget()
	}
	ctx, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	for {
		_, err := d.api.sandbox(ctx, id)
		if err != nil && !isNotFound(err) {
			return err
		}
		if err != nil {
			all, err := d.api.sandboxes(ctx, d.poolLabels(name))
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == id }) {
				return nil
			}
		}
		if !sleep(ctx, d.poll) {
			return fmt.Errorf("sandbox %s is still there after its delete: %w", id, ctx.Err())
		}
	}
}

// Start resumes the stopped sandbox and waits until its guest answers,
// booted: one Boat kept running through the stop is rebooted, so a stop
// always ends what ran. A guest that powered itself off under a sandbox
// Boat still runs is brought back by Boat. One already running is left as
// it is. Boat runs the sandbox, so Boot is Start.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, errWindow()
	}
	sb, err := d.find(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.State == stateArchiving {
		if sb, err = d.waitFor(ctx, sb.ID, "stopped", archived); err != nil {
			return nil, err
		}
	}
	id, started := sb.ID, false
	err = func() error {
		warm := false
		switch {
		case sb.DataExpired != nil:
			return committable(inst.Name, sb)
		case sb.State == stateArchived:
			d.guest(id).forget()
			if err := untilStopped(func(ttl *int) (err error) {
				warm, err = d.api.resume(ctx, id, ttl)
				return err
			}); err != nil {
				// One asked for that did not answer may have happened.
				started = ctx.Err() != nil || unserved(err)
				return err
			}
			started = true
		case sb.up() && d.off(ctx, sb):
			if err := d.revive(ctx, id); err != nil {
				return err
			}
		}
		if _, err := d.waitFor(ctx, id, "running", sandbox.up); err != nil {
			return err
		}
		// A fence set while the sandbox was stopped is enforced as it
		// starts, and read pending for a moment after it runs (Dec 13,
		// 2026).
		if sb, err := d.api.sandbox(ctx, id); err != nil {
			return err
		} else if _, err := d.waitFence(ctx, id, fenceOf(sb.Network)); err != nil {
			return err
		}
		boot, err := d.ready(ctx, id, "")
		if err != nil || !warm {
			return err
		}
		return d.reboot(ctx, id, boot)
	}()
	if err == nil {
		if opts.Console != nil {
			fmt.Fprintf(opts.Console, "boat: %s (%s) is running\n", inst.Name, sb.Name)
		}
		return d.machine(id, inst.Name), nil
	}
	err = fmt.Errorf("boat: start %s: %w", inst.Name, err)
	if started {
		// A start that failed is not left running.
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
		defer cancel()
		if uerr := d.stopAndWait(undoCtx, id); uerr != nil {
			return nil, fmt.Errorf("%w (and stopping it again failed, so sandbox %s may still run: %w)", err, id, uerr)
		}
	}
	return nil, err
}

// Boot is Start: Boat runs the sandbox, and has no pause to hold one.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	return d.Start(ctx, inst, opts)
}

// ready waits until a command runs in the guest, and returns the ID of the
// guest's boot, which is not before.
func (d *Driver) ready(ctx context.Context, id, before string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, readyLimit)
	defer cancel()
	g := d.guest(id)
	for {
		code, out, stderr, err := g.run(ctx, script(bootScript))
		boot := strings.TrimSpace(string(out))
		switch {
		case err == nil && code != 0:
			return "", fmt.Errorf("boat: read the guest's boot: exit %d: %s", code, strings.TrimSpace(string(stderr)))
		case err == nil && boot != "" && boot != before:
			return boot, nil
		case err != nil && !errors.Is(err, machine.ErrUnreachable) && !errors.Is(err, machine.ErrUnavailable) && ctx.Err() == nil:
			return "", err
		}
		if !sleep(ctx, d.poll) {
			return "", fmt.Errorf("boat: the guest of sandbox %s did not answer: %w: %w", id, machine.ErrUnreachable, errors.Join(ctx.Err(), err))
		}
	}
}

// reboot reboots a guest whose boot is boot, and waits until it has booted
// again.
func (d *Driver) reboot(ctx context.Context, id, boot string) error {
	g := d.guest(id)
	if code, _, stderr, err := g.run(ctx, script(rebootScript)); err != nil && !errors.Is(err, machine.ErrUnavailable) {
		return fmt.Errorf("boat: reboot the guest: %w", err)
	} else if err == nil && code != 0 {
		return fmt.Errorf("boat: reboot the guest: exit %d: %s", code, strings.TrimSpace(string(stderr)))
	}
	// The connection dies with the boot, and may not say so for a while.
	g.disconnect()
	_, err := d.ready(ctx, id, boot)
	return err
}

// off reports whether a sandbox Boat runs has no guest running: one that
// powered itself off. Boat reads it up for good, its health degraded, which
// a guest that runs or reboots may read too, so its SSH server is asked,
// for offLimit.
func (d *Driver) off(ctx context.Context, sb sandbox) bool {
	if sb.Health != "degraded" || sb.sshAddr() == "" {
		return false
	}
	offCtx, cancel := context.WithTimeout(ctx, d.offLimit)
	defer cancel()
	for !d.greets(offCtx, sb.sshAddr()) {
		if !sleep(offCtx, d.poll) {
			return ctx.Err() == nil
		}
	}
	return false
}

// greetLimit bounds one wait for an SSH server's greeting.
const greetLimit = 10 * time.Second

// greets reports whether an SSH server at addr says it is one.
func (d *Driver) greets(ctx context.Context, addr string) bool {
	ctx, cancel := context.WithTimeout(ctx, greetLimit)
	defer cancel()
	conn, err := d.dial(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	line, _ := bufio.NewReaderSize(conn, 256).ReadSlice('\n')
	return strings.HasPrefix(string(line), "SSH-")
}

// revive has Boat bring back a guest that powered itself off: it restarts
// the machine, its disk kept, and waits until its SSH server answers.
func (d *Driver) revive(ctx context.Context, id string) error {
	err := d.api.recover(ctx, id)
	// too_soon is one already under way.
	if err != nil && !hasCode(err, "too_soon") && !hasCode(err, "sandbox_is_reachable") {
		return fmt.Errorf("boat: recover its guest, which is off: %w", err)
	}
	g := d.guest(id)
	g.forget()
	ctx, cancel := context.WithTimeout(ctx, recoverLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		if err == nil && sb.up() && sb.sshAddr() != "" && d.greets(ctx, sb.sshAddr()) {
			return nil
		}
		if !sleep(ctx, d.poll) {
			return fmt.Errorf("boat: Boat did not bring back its guest, which is off: %w", errors.Join(ctx.Err(), err))
		}
	}
}

// running is the VM's sandbox as it is now, and whether its guest runs: one
// on its way up is waited for, and one whose guest powered itself off does
// not.
func (d *Driver) running(ctx context.Context, inst machine.Instance) (sandbox, bool, error) {
	sb, err := d.find(ctx, inst)
	if err != nil {
		return sb, false, err
	}
	if sb.settling() {
		if sb, err = d.waitFor(ctx, sb.ID, "settled", func(sb sandbox) bool { return !sb.settling() }); err != nil {
			return sb, false, err
		}
	}
	return sb, sb.up() && !d.off(ctx, sb), ctx.Err()
}

// State is running, or else stopped: stopping too, since nothing but a
// stop's end comes of it. A VM gone is stopped.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	_, up, err := d.running(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return machine.StateStopped, nil
	case err != nil:
		return "", err
	case up:
		return machine.StateRunning, nil
	}
	return machine.StateStopped, nil
}

// Attach is the running sandbox's machine. On a trial account it restarts
// the countdown to Boat's own stop.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, up, err := d.running(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return nil, fmt.Errorf("boat: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	case !up && sb.up():
		return nil, fmt.Errorf("boat: %s's guest is off: %w", inst.Name, machine.ErrNotRunning)
	case !up:
		return nil, fmt.Errorf("boat: %s is %s: %w", inst.Name, sb.State, machine.ErrNotRunning)
	}
	if sb.ArchiveAfter != nil {
		// Where Boat does not take it the VM runs on as it was.
		ttl := trialTTL
		_ = d.api.patch(ctx, sb.ID, change{TTL: &ttl, ExtendOnly: true})
	}
	return d.machine(sb.ID, inst.Name), nil
}

// Commit makes the stopped VM the committed VM, which is the same sandbox:
// Boat copies a stopped sandbox's disk whole, as often as asked, and a copy
// outlives it. Nothing records the commit. Its URL, if it had one, answers
// nothing while it is stopped, and a copy has another.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	sb, err := d.find(ctx, inst)
	if err != nil {
		return machine.Instance{}, err
	}
	if sb.State == stateArchiving {
		if sb, err = d.waitFor(ctx, sb.ID, "stopped", archived); err != nil {
			return machine.Instance{}, fmt.Errorf("boat: commit %s: %w", inst.Name, err)
		}
	}
	if sb.up() && d.off(ctx, sb) {
		return machine.Instance{}, fmt.Errorf("boat: commit %s: its guest powered itself off, so Boat did not save its disk: start it, and stop it from outside", inst.Name)
	}
	if err := committable(inst.Name, sb); err != nil {
		return machine.Instance{}, fmt.Errorf("boat: commit needs a stopped VM: %w", err)
	}
	return d.instance(sb), nil
}

// Upgrade is refused: replacing the root would discard the workspace.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("boat: replacing the root would discard the workspace; rebuild it in place: %w", machine.ErrUnsupported)
}

// View is unsupported: the driver opens no window on a guest's desktop.
func (*Driver) View(context.Context, machine.Instance, string) error { return errWindow() }

// ViewInstall is unsupported: there is no install.
func (*Driver) ViewInstall(context.Context, string, string, io.Writer) error { return errWindow() }

// IssueKey can't: the driver makes no Boat API key (DESIGN.md).
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("boat: issue a key: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("boat: it issues no keys: %w", machine.ErrCannotIssue)
}

// sandboxHealth is the kind of a report's one component.
const sandboxHealth = "boat.sandbox"

// Report is, while the sandbox runs, what Boat says of its health and why.
// The guest's init is the machine's own PID 1, which the driver does not
// run, so it reports no guest init.
func (d *Driver) Report(ctx context.Context, inst machine.Instance) (machine.Report, error) {
	sb, up, err := d.running(ctx, inst)
	if err != nil || !up {
		return machine.Report{}, err
	}
	c := machine.Component{Kind: sandboxHealth, Name: sb.ID, Summary: sb.HealthReason}
	switch sb.Health {
	case "ok":
		c.Health = machine.HealthOK
	case "degraded":
		c.Health = machine.HealthDegraded
	default:
		c.Health = machine.HealthUnknown
	}
	return machine.Report{Components: []machine.Component{c}}, nil
}

// PoolResources lists the pool's sandboxes: every VM, a committed one
// included, and a second one labeled as a VM that a create which lost to
// another left.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	all, err := d.api.sandboxes(ctx, d.poolLabels(""))
	if err != nil {
		return nil, fmt.Errorf("boat: list sandboxes: %w", err)
	}
	var out []machine.PoolResource
	for _, sb := range all {
		if d.ours(sb) {
			out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.ID,
				Name: sb.Labels[labelInstance], ProviderName: sb.Name, Status: sb.State})
		}
	}
	return out, nil
}
