// Package e2b is a driver for E2B (https://e2b.dev): Linux VMs as E2B's
// sandboxes, every one a Firecracker microVM, behind its REST API
// (https://api.e2b.app). It runs on every host OS, because the hypervisor is
// not on the host (ADR 26-11-03-676).
//
// A VM is the sandbox whose metadata names its pool and itself (names.go). A
// fresh one is a sandbox of the driver's base, an E2B template, whose
// systemd is already PID 1, so the guest's operations are plain processes of
// E2B's agent, envd (envd.go, guest.go). E2B has no stop: a stopped VM is a
// sandbox paused with its disk alone, which E2B boots again, and a paused
// one is paused with its memory too. A committed VM is its stopped sandbox
// and a snapshot of its disk, which copies are made from. See DESIGN.md for
// what E2B does not offer.
package e2b

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("e2b", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// pollEvery is how often a wait reads again.
	pollEvery = time.Second
	// readsAtOnce is how many sandboxes a listing reads at a time: E2B's
	// lowest plan allows ten calls a second.
	readsAtOnce = 4
	// undoLimit bounds taking back what failed.
	undoLimit = 5 * time.Minute
)

var (
	// waitLimit bounds each wait for a sandbox to start, stop, or pause,
	// which took 2 to 5 seconds (Dec 14, 2026).
	waitLimit = 5 * time.Minute
	// changeTry bounds one call that starts or pauses a sandbox. Each is
	// safe to ask again, so one whose answer never comes costs no more.
	changeTry = time.Minute
	// listLimit bounds a wait for a listing to catch up with a delete.
	listLimit = 2 * time.Minute
	// inUseLimit is how long a snapshot may be refused its delete for a
	// copy that was itself just deleted.
	inUseLimit = 10 * time.Second
)

// Driver is the e2b driver.
type Driver struct {
	api  *api
	pool string
	// base is the template a fresh VM runs.
	base string
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// whose fresh VMs run the template cfg.Base, and that calls E2B with the key
// cfg.Keys answers on each call. It calls nothing until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("e2b", cfg.DriverConfig)
	if err != nil {
		return nil, err
	}
	conf, err := decode(config)
	if err != nil {
		return nil, err
	}
	d := &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: cfg.Pool, base: cfg.Base}
	if d.pool == "" {
		d.pool = machine.DefaultPool
	}
	if d.base == "" {
		d.base = defaultBase
	}
	return d, nil
}

func (*Driver) Name() string { return "e2b" }

func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		// E2B's egress rules, outside the VM (edge.go). Not close-dns: its
		// edge accepts every TCP connect before it closes a refused one, so
		// a resolver that is closed looks open to a guest that only
		// connects (Dec 14, 2026).
		Egress: []machine.EgressFence{machine.EgressNone, machine.EgressAllow},
		// A snapshot of a stopped VM's disk.
		Commit: true,
		// A pause with the memory.
		Pause: true,
		// One URL for both scopes, public or not there.
		URLs: machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLOptional},
	}
}

// Check lists the pool's sandboxes, which needs a key.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, d.meta(""))
	return err
}

// Install is not offered: a fresh VM runs the driver's base instead.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("e2b: a fresh VM runs an E2B template instead: %w", machine.ErrUnsupported)
}

// refuse refuses what the driver does not do, before any call is made.
func (d *Driver) refuse(spec machine.InstanceSpec) error {
	if err := machine.ValidateName(spec.Name); err != nil {
		return err
	}
	switch {
	case spec.Start != nil && spec.Start.GUI:
		return fmt.Errorf("e2b: a window on the guest's display: %w", machine.ErrUnsupported)
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return fmt.Errorf("e2b: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case spec.From != nil && spec.From.GuestOS != "" && spec.From.GuestOS != machine.Linux:
		return fmt.Errorf("e2b: VM %s is %s, and e2b's are linux: %w", spec.From.Name, spec.From.GuestOS, machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return fmt.Errorf("e2b: forwards: %w", machine.ErrUnsupported)
	case spec.Bare:
		return fmt.Errorf("e2b: a bare machine: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return fmt.Errorf("e2b: networks: %w", machine.ErrUnsupported)
	case spec.CPUs != 0 || spec.Memory != 0:
		return fmt.Errorf("e2b: a VM has the size of the template it is made from, and takes no other: %w", machine.ErrUnsupported)
	case !d.Capabilities().Fences(spec.Egress):
		return fmt.Errorf("e2b: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	}
	if err := checkFence(spec.Egress); err != nil {
		return err
	}
	if err := spec.URLs.Check(d.Capabilities().URLs); err != nil {
		return fmt.Errorf("e2b: %w", err)
	}
	_, err := public(spec.URLs)
	return err
}

// Create makes the VM's sandbox, of the base or of the snapshot of
// spec.From's disk, with its fence and its URLs as asked from its first
// instruction; gives its guest an identity of its own; and stops it, or
// with spec.Start starts it from its disk. E2B starts a sandbox from a
// memory all of its template's share, so one is never handed over as it was
// made. A create that fails removes what it made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.refuse(spec); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.sandboxOf(ctx, machine.Instance{Name: spec.Name}); err == nil {
		return machine.Instance{}, fmt.Errorf("e2b: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, err
	}
	template := d.base
	if spec.From != nil {
		s, err := d.source(ctx, *spec.From)
		if err != nil {
			return machine.Instance{}, err
		}
		template = s.ID
	}
	id, err := d.make(ctx, spec, template)
	if err == nil {
		var inst machine.Instance
		if inst, err = d.finish(ctx, spec, id); err == nil {
			return inst, nil
		}
	}
	if id != "" {
		undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
		defer cancel()
		if derr := d.remove(undoCtx, spec.Name, id); derr != nil {
			return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s may be left: %w)", err, id, derr)
		}
	}
	return machine.Instance{}, err
}

// source is the snapshot a copy of the committed VM from is made of.
func (d *Driver) source(ctx context.Context, from machine.Instance) (snapshotInfo, error) {
	sb, err := d.sandboxOf(ctx, from)
	if err != nil {
		return snapshotInfo{}, err
	}
	sb, power, err := d.powerOf(ctx, sb)
	if err != nil {
		return snapshotInfo{}, err
	}
	if power != machine.StateStopped {
		return snapshotInfo{}, fmt.Errorf("e2b: a VM is made from a stopped one, and %s is %s", from.Name, power)
	}
	all, err := d.api.snapshots(ctx, d.snapshotPrefix(from.Name))
	if err != nil {
		return snapshotInfo{}, err
	}
	s, ok := d.committed(all, sb)
	if !ok {
		return snapshotInfo{}, fmt.Errorf("e2b: %s has no snapshot of its disk as it is now: commit it first", from.Name)
	}
	return s, nil
}

// make makes the sandbox and returns its ID, with an error too where one was
// made and can't be the VM.
func (d *Driver) make(ctx context.Context, spec machine.InstanceSpec, template string) (string, error) {
	on, err := public(spec.URLs)
	if err != nil {
		return "", err
	}
	meta := d.meta(spec.Name)
	meta[metaCreated] = time.Now().UTC().Format(time.RFC3339Nano)
	if spec.From != nil {
		meta[metaFrom] = spec.From.Name
	}
	// Both are always said: a project may have its own default for either.
	// A service of the guest's loopback alone gets no URL.
	loopback := false
	body := newSandbox{
		Template: template, Metadata: meta,
		// At the end of the longest run the plan allows, the VM is paused,
		// and kept, and nothing but Start resumes it.
		AutoPause: true, AutoPauseMemory: true,
		Network: network{AllowPublic: &on, ExposeLocalhost: &loopback}.withFence(spec.Egress),
	}
	key := fsutil.RandomHex(16)
	sb, err := d.api.create(ctx, body, key)
	if err != nil {
		err = fmt.Errorf("e2b: create a sandbox of %s: %w", template, err)
		if !mayHaveHappened(err) {
			return "", err
		}
		// E2B may have made it all the same: the same create answers it.
		replayCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		made, rerr := d.api.create(replayCtx, body, key)
		if rerr != nil {
			return "", fmt.Errorf("%w (and a sandbox whose metadata names pool %s, VM %s may be left: %w)", err, d.pool, spec.Name, rerr)
		}
		return made.ID, err
	}
	// Two creates of a name may both have found it free. The one that made
	// its sandbox first has the name, or the one that is already done.
	own, err := d.api.sandbox(ctx, sb.ID)
	if err != nil {
		return sb.ID, err
	}
	all, err := d.api.sandboxes(ctx, d.meta(spec.Name))
	if err != nil {
		return sb.ID, err
	}
	for _, o := range all {
		if o.ID == own.ID || d.ours(o) != spec.Name {
			continue
		}
		if c := o.Started.Compare(own.Started); o.State == statePaused || c < 0 || c == 0 && o.ID < own.ID {
			return sb.ID, fmt.Errorf("e2b: a VM named %q: %w", spec.Name, machine.ErrExists)
		}
	}
	if !own.Network.holds(spec.Egress) {
		return sb.ID, fmt.Errorf("e2b: E2B holds a fence of %+v for %s, not %+v", own.Network.fence(), spec.Name, spec.Egress)
	}
	return sb.ID, nil
}

// finish makes the new sandbox a VM that boots from power-off.
func (d *Driver) finish(ctx context.Context, spec machine.InstanceSpec, id string) (machine.Instance, error) {
	sb, err := d.awaitRunning(ctx, id)
	if err != nil {
		return machine.Instance{}, err
	}
	if err := d.api.prepare(ctx, sb, fsutil.RandomHex(16), spec.Egress); err != nil {
		return machine.Instance{}, err
	}
	if err := d.stop(ctx, id); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start != nil {
		if _, err := d.start(ctx, id, true); err != nil {
			return machine.Instance{}, fmt.Errorf("e2b: start %s: %w", spec.Name, err)
		}
		report(spec.Start.Console, spec.Name, id)
	}
	if sb, err = d.api.sandbox(ctx, id); err != nil {
		return machine.Instance{}, err
	}
	return d.instance(sb), nil
}

func report(console io.Writer, name, id string) {
	if console != nil {
		fmt.Fprintf(console, "e2b: %s (sandbox %s) is running\n", name, id)
	}
}

// instance is a VM as a read by ID reports its sandbox.
func (d *Driver) instance(sb sandbox) machine.Instance {
	return machine.Instance{
		ID: sb.ID, Name: d.ours(sb), Pool: d.pool, From: sb.Metadata[metaFrom], GuestOS: machine.Linux,
		CPUs: sb.CPUs, Memory: sb.MemoryMB << 20, Created: created(sb), Egress: sb.Network.fence(),
	}
}

// sandboxOf is the sandbox that is the VM, read by its ID, which the
// instance holds or a listing by name finds, or machine.ErrNotFound.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (sandbox, error) {
	gone := fmt.Errorf("e2b: VM %q: %w", inst.Name, machine.ErrNotFound)
	if machine.ValidateName(inst.Name) != nil || machine.OtherPool(inst.Pool, d.pool) {
		return sandbox{}, gone
	}
	id := inst.ID
	if id == "" {
		all, err := d.api.sandboxes(ctx, d.meta(inst.Name))
		if err != nil {
			return sandbox{}, err
		}
		id = d.resolve(all)[inst.Name].ID
		if id == "" {
			return sandbox{}, gone
		}
	}
	sb, err := d.api.sandbox(ctx, id)
	switch {
	case isNotFound(err):
		return sandbox{}, gone
	case err != nil:
		return sandbox{}, err
	case d.ours(sb) != inst.Name:
		return sandbox{}, gone
	}
	return sb, nil
}

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	sb, err := d.sandboxOf(ctx, machine.Instance{Name: name})
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(sb), nil
}

// Instances lists the pool's VMs, each read by its ID, since a listing has
// no fence. One gone by then is left out.
func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	all, err := d.api.sandboxes(ctx, d.meta(""))
	if err != nil {
		return nil, fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		out   []machine.Instance
		errs  []error
		slots = make(chan struct{}, readsAtOnce)
	)
	for _, listed := range d.resolve(all) {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			sb, err := d.api.sandbox(ctx, listed.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case isNotFound(err):
			case err != nil:
				errs = append(errs, err)
			default:
				out = append(out, d.instance(sb))
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return nil, fmt.Errorf("e2b: list sandboxes: %w", errs[0])
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// Destroy deletes the VM's snapshots and then its sandbox, running or not.
// One that a copy was made from is machine.ErrInUse, since E2B keeps a
// snapshot while a sandbox made from it exists, and loses nothing: the
// sandbox goes last. It also clears what an interrupted call left under the
// name. A VM already gone is not an error, and another made since under its
// name is left alone.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	// A name no VM of the pool can have has nothing to destroy.
	if valid := machine.ValidateName(inst.Name) == nil; !valid || machine.OtherPool(inst.Pool, d.pool) {
		return nil
	}
	fail := func(err error) error { return fmt.Errorf("e2b: destroy %s: %w", inst.Name, err) }
	all, err := d.api.sandboxes(ctx, d.meta(inst.Name))
	if err != nil {
		return fail(err)
	}
	vm := d.resolve(all)[inst.Name]
	another := inst.ID != "" && vm.ID != "" && vm.ID != inst.ID
	var ids []string
	if inst.ID != "" {
		// The listing may miss it, so it is read by its ID.
		switch sb, err := d.api.sandbox(ctx, inst.ID); {
		case isNotFound(err):
		case err != nil:
			return fail(err)
		case d.ours(sb) == inst.Name:
			ids = append(ids, sb.ID)
		}
	}
	for _, sb := range all {
		if d.ours(sb) == inst.Name && !another && !slices.Contains(ids, sb.ID) {
			ids = append(ids, sb.ID)
		}
	}
	snapshots, err := d.api.snapshots(ctx, d.snapshotPrefix(inst.Name))
	if err != nil {
		return fail(err)
	}
	for _, s := range snapshots {
		if _, of, _, ok := d.snapshotOf(s); !ok || another && of != inst.ID {
			continue
		}
		if err := d.removeSnapshot(ctx, s); err != nil {
			return fail(err)
		}
	}
	for _, id := range ids {
		if err := d.remove(ctx, inst.Name, id); err != nil {
			return fail(err)
		}
	}
	return nil
}

// removeSnapshot deletes a snapshot, asking again for a moment while E2B
// says a sandbox uses it, which may be one just deleted.
func (d *Driver) removeSnapshot(ctx context.Context, s snapshotInfo) error {
	for until := time.Now().Add(inUseLimit); ; {
		err := d.api.deleteSnapshot(ctx, s)
		if !errors.Is(err, machine.ErrInUse) || time.Now().After(until) {
			return err
		}
		if err := d.sleep(ctx); err != nil {
			return err
		}
	}
}

// remove deletes a sandbox and returns once E2B neither reads nor lists it.
func (d *Driver) remove(ctx context.Context, name, id string) error {
	if err := d.api.delete(ctx, id); err != nil && !mayHaveHappened(err) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	for {
		_, err := d.api.sandbox(ctx, id)
		if isNotFound(err) {
			var all []sandbox
			all, err = d.api.sandboxes(ctx, d.meta(name))
			if err == nil && !slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == id }) {
				return nil
			}
		} else if err == nil {
			err = d.api.delete(ctx, id)
		}
		if err != nil && !mayHaveHappened(err) {
			return err
		}
		if serr := d.sleep(ctx); serr != nil {
			return errors.Join(fmt.Errorf("e2b: sandbox %s is still there: %w", id, serr), err)
		}
	}
}

func (d *Driver) sleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d.api.poll):
		return nil
	}
}

// power reads a sandbox and the state it is in (powerOf).
func (d *Driver) power(ctx context.Context, id string) (sandbox, machine.State, error) {
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return sb, "", err
	}
	return d.powerOf(ctx, sb)
}

// powerOf is the state of a sandbox just read. One E2B calls running whose
// envd does not answer is a guest that powered itself off, and is stopped;
// so is one paused with no memory, or while its envd did not answer. One
// still pausing is read until it has.
func (d *Driver) powerOf(ctx context.Context, sb sandbox) (sandbox, machine.State, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		silent := false
		switch {
		case sb.State == stateRunning:
			// An envd this host can't reach says nothing of the guest.
			up, err := d.api.answers(ctx, sb)
			if ctx.Err() != nil {
				return sb, "", ctx.Err()
			}
			if up || err != nil {
				return sb, machine.StateRunning, nil
			}
			silent = true
		case sb.State == statePaused && sb.PauseMode == pauseFull && !sb.Unresponsive:
			return sb, machine.StatePaused, nil
		case sb.State == statePaused && sb.PauseMode != "":
			return sb, machine.StateStopped, nil
		default:
			if err := d.sleep(ctx); err != nil {
				return sb, "", fmt.Errorf("e2b: sandbox %s is still %s: %w", sb.ID, sb.State, err)
			}
		}
		again, err := d.api.sandbox(ctx, sb.ID)
		if err != nil {
			return sb, "", err
		}
		// A silent one may have been paused since it was read.
		if silent && again.State == stateRunning && again.Started.Equal(sb.Started) {
			return again, machine.StateStopped, nil
		}
		sb = again
	}
}

// pause asks for a pause once, bounded (changeTry).
func (d *Driver) pause(ctx context.Context, id string, memory bool) error {
	ctx, cancel := context.WithTimeout(ctx, changeTry)
	defer cancel()
	return d.api.pause(ctx, id, memory)
}

// stop leaves the sandbox paused with its disk alone, whatever it was, and
// returns once E2B reads it so. It flushes nothing.
func (d *Driver) stop(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	var last error
	asked := false
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case err != nil && !mayHaveHappened(err):
			return err
		case err != nil:
			last = err
		case sb.State == statePaused && sb.PauseMode == "":
			// Still pausing.
		case sb.State == statePaused && (sb.PauseMode != pauseFull || sb.Unresponsive):
			return nil
		case sb.State == statePaused:
			// Its memory can't be dropped while it is paused: boot its disk.
			last = d.connect(ctx, id, true)
		default:
			last = d.pause(ctx, id, false)
			if says(last, "guest agent is not responding") {
				// A guest that powered itself off takes only a pause with its
				// memory, and E2B then starts it from its disk alone.
				last = d.pause(ctx, id, true)
			}
		}
		// A refusal that another caller's stop explains is read again.
		if s := statusOf(last); last != nil && !mayHaveHappened(last) && s != http.StatusConflict && s != http.StatusNotFound {
			return last
		}
		if last == nil && err == nil && sb.State == stateRunning && !asked {
			// E2B answers a pause once it is done.
			asked = true
			continue
		}
		if serr := d.sleep(ctx); serr != nil {
			return errors.Join(fmt.Errorf("e2b: sandbox %s did not stop: %w", id, serr), last)
		}
	}
}

// connect asks for a start once, bounded (changeTry).
func (d *Driver) connect(ctx context.Context, id string, cold bool) error {
	ctx, cancel := context.WithTimeout(ctx, changeTry)
	defer cancel()
	return d.api.connect(ctx, id, cold)
}

// start starts a paused sandbox, cold from its disk or else from its
// memory, and returns once its guest answers.
func (d *Driver) start(ctx context.Context, id string, cold bool) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		err := d.connect(ctx, id, cold)
		if err == nil {
			return d.awaitRunning(ctx, id)
		}
		if !mayHaveHappened(err) {
			return sandbox{}, err
		}
		if d.sleep(ctx) != nil {
			return sandbox{}, err
		}
	}
}

// awaitRunning reads a sandbox until its guest answers.
func (d *Driver) awaitRunning(ctx context.Context, id string) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		if err != nil {
			return sb, err
		}
		if sb.State == stateRunning {
			up, aerr := d.api.answers(ctx, sb)
			if up {
				return sb, nil
			}
			err = aerr
		}
		if serr := d.sleep(ctx); serr != nil {
			return sb, errors.Join(fmt.Errorf("e2b: the guest of sandbox %s does not answer: %w", id, serr), err)
		}
	}
}

// Start boots the VM's disk, or resumes a paused one's memory, and returns
// once its guest answers. E2B runs the sandbox, so it outlives this
// process, and its fence and URLs are E2B's to keep across both. A start
// that fails is taken back.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	return d.run(ctx, inst, opts, true)
}

// Boot is Start, but a paused VM is machine.ErrPaused.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	return d.run(ctx, inst, opts, false)
}

func (d *Driver) run(ctx context.Context, inst machine.Instance, opts machine.BootOptions, resume bool) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("e2b: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	sb, power, err := d.powerOf(ctx, sb)
	if err != nil {
		return nil, err
	}
	cold := power == machine.StateStopped
	switch {
	case power == machine.StatePaused && !resume:
		return nil, fmt.Errorf("e2b: %s: %w", inst.Name, machine.ErrPaused)
	case power != machine.StateRunning:
		if sb.State == stateRunning {
			// Powered off from inside: E2B boots it only once it is paused.
			if err := d.stop(ctx, sb.ID); err != nil {
				return nil, fmt.Errorf("e2b: start %s: %w", inst.Name, err)
			}
		}
		id := sb.ID
		if sb, err = d.start(ctx, id, cold); err != nil {
			err = fmt.Errorf("e2b: start %s: %w", inst.Name, err)
			if !mayHaveHappened(err) {
				return nil, err
			}
			undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
			defer cancel()
			if uerr := d.takeBack(undoCtx, id, cold); uerr != nil {
				return nil, fmt.Errorf("%w (and taking back the start failed, so sandbox %s may still run: %w)", err, id, uerr)
			}
			return nil, err
		}
	}
	report(opts.Console, inst.Name, sb.ID)
	return d.machine(sb, inst.Name), nil
}

// takeBack stops what a cold start started, or pauses again what a resume
// did, keeping its memory.
func (d *Driver) takeBack(ctx context.Context, id string, cold bool) error {
	if cold {
		return d.stop(ctx, id)
	}
	sb, err := d.api.sandbox(ctx, id)
	if err != nil || sb.State == statePaused {
		return err
	}
	return d.pause(ctx, id, true)
}

// State is the sandbox's power state (power). A VM gone is stopped.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err == nil {
		var power machine.State
		if _, power, err = d.powerOf(ctx, sb); err == nil {
			return power, nil
		}
	}
	if errors.Is(err, machine.ErrNotFound) || isNotFound(err) {
		return machine.StateStopped, nil
	}
	return "", err
}

// running is the VM's sandbox, which must run.
func (d *Driver) running(ctx context.Context, inst machine.Instance) (sandbox, error) {
	sb, err := d.sandboxOf(ctx, inst)
	power := machine.StateStopped
	if err == nil {
		sb, power, err = d.powerOf(ctx, sb)
	}
	switch {
	case errors.Is(err, machine.ErrNotFound) || isNotFound(err):
		return sb, fmt.Errorf("e2b: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return sb, err
	case power == machine.StatePaused:
		return sb, fmt.Errorf("e2b: %s: %w", inst.Name, machine.ErrPaused)
	case power != machine.StateRunning:
		return sb, fmt.Errorf("e2b: %s: %w", inst.Name, machine.ErrNotRunning)
	}
	return sb, nil
}

func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.running(ctx, inst)
	if err != nil {
		return nil, err
	}
	return d.machine(sb, inst.Name), nil
}

// Commit takes a snapshot of the stopped VM's disk, which its copies are
// made from; the sandbox stays, as the VM. E2B snapshots only a running
// sandbox, so the guest boots for it and is stopped again. The snapshot is
// named for that run (snapshotName), so a commit cut short leaves the VM as
// it was, one asked again finds what it made, and a VM started since is
// committed anew.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (_ machine.Instance, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("e2b: commit %s: %w", inst.Name, err)
		}
	}()
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Instance{}, err
	}
	sb, power, err := d.powerOf(ctx, sb)
	switch {
	case err != nil:
		return machine.Instance{}, err
	case power == machine.StatePaused:
		return machine.Instance{}, machine.ErrPaused
	case power != machine.StateStopped:
		return machine.Instance{}, errors.New("it is running: stop it first")
	}
	prefix := d.snapshotPrefix(inst.Name)
	all, err := d.api.snapshots(ctx, prefix)
	if err != nil {
		return machine.Instance{}, err
	}
	if _, ok := d.committed(all, sb); ok && sb.State == statePaused {
		return d.instance(sb), nil
	}
	if sb.State == stateRunning {
		if err := d.stop(ctx, sb.ID); err != nil {
			return machine.Instance{}, err
		}
	}
	serr := d.snapshot(ctx, inst.Name, sb.ID)
	// It is stopped again however that went.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
	defer cancel()
	if err := d.stop(stopCtx, sb.ID); err != nil {
		return machine.Instance{}, errors.Join(serr, fmt.Errorf("sandbox %s may still run: %w", sb.ID, err))
	}
	if serr != nil {
		return machine.Instance{}, serr
	}
	if sb, err = d.api.sandbox(ctx, sb.ID); err != nil {
		return machine.Instance{}, err
	}
	now, err := d.api.snapshots(ctx, prefix)
	if err != nil {
		return machine.Instance{}, err
	}
	if _, ok := d.committed(now, sb); !ok {
		return machine.Instance{}, errors.New("E2B lists no snapshot of its disk as it is now: commit it again")
	}
	// What an earlier commit left is of a disk the VM has no more. One a
	// copy still uses stays, until the VM is destroyed.
	for _, old := range all {
		_ = d.api.deleteSnapshot(ctx, old)
	}
	return d.instance(sb), nil
}

// snapshot boots a stopped sandbox and takes the snapshot of that run.
func (d *Driver) snapshot(ctx context.Context, name, id string) error {
	sb, err := d.start(ctx, id, true)
	if err != nil {
		return err
	}
	if err := d.api.flush(ctx, sb); err != nil {
		return err
	}
	if err := d.api.snapshot(ctx, id, d.snapshotName(name, sb)); err != nil && !mayHaveHappened(err) {
		return err
	}
	// One whose answer was lost is looked for with the rest.
	return nil
}

// Upgrade is refused: replacing the root would discard the workspace.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("e2b: replacing the root would discard the workspace; rebuild it in place: %w", machine.ErrUnsupported)
}

// View is unsupported: the driver opens no window on a guest's desktop.
func (*Driver) View(context.Context, machine.Instance, string) error {
	return fmt.Errorf("e2b: a window: %w", machine.ErrUnsupported)
}

// ViewInstall is unsupported: there is no install.
func (*Driver) ViewInstall(context.Context, string, string, io.Writer) error {
	return fmt.Errorf("e2b: a window: %w", machine.ErrUnsupported)
}

// IssueKey can't: the driver has no call that makes a key narrower than the
// project's own.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("e2b: a project's API key is all or nothing: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("e2b: it issues no keys: %w", machine.ErrCannotIssue)
}

// Report is empty: State already says whether the guest answers.
func (*Driver) Report(context.Context, machine.Instance) (machine.Report, error) {
	return machine.Report{}, nil
}
