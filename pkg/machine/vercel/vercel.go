// Package vercel is a driver for Vercel Sandbox (https://vercel.com/sandbox):
// Linux VMs as Vercel's named sandboxes, every one a Firecracker microVM,
// behind its REST API (https://api.vercel.com). It runs on every host OS,
// because the hypervisor is not on the host (ADR 26-11-03-676).
//
// A VM is the persistent sandbox named dvm-<region>-<pool>--<name>, a name
// Vercel keeps unique in the project, and tagged with its pool (names.go).
// Vercel runs a sandbox in sessions: a stop ends one and keeps the disk as a
// snapshot, and a start begins another from it. No session lasts past a
// limit of the plan's, 45 minutes on Hobby, and Vercel then stops the VM. A
// committed VM is a stopped sandbox, which Vercel does not tell from any
// other: that it is committed is the caller's to record. A VM created from
// one is a sandbox of its snapshot, which stands on its own: the committed
// VM can be destroyed after.
//
// Vercel's agent is the VM's PID 1 and runs nothing of the image's, so the
// driver runs systemd as PID 1 of namespaces of its own, installed with apt
// at Create where the base has none, and started at every start (systemd.go,
// ADR 26-11-20-447). The guest's operations are the session's commands,
// entering systemd's namespaces (guest.go). See DESIGN.md for what Vercel
// does not offer.
package vercel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("vercel", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// pollEvery is how often a wait reads a sandbox again.
	pollEvery = time.Second
	// waitLimit bounds each wait for a sandbox to change status.
	waitLimit = 10 * time.Minute
	// listLimit bounds a wait for Vercel's listing to show a create or a
	// delete. It showed each at once (Dec 13, 2026).
	listLimit = 2 * time.Minute
	// undoLimit bounds taking back what a failed call made.
	undoLimit = 5 * time.Minute
)

// Driver is the vercel driver.
type Driver struct {
	api    *api
	pool   string
	region string
	// session is how long a VM runs before Vercel stops it.
	session time.Duration
	// base is the image a fresh VM runs; empty is Vercel's default.
	base string
	// poll is pollEvery, shorter in a test.
	poll time.Duration
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// whose fresh VMs run cfg.Base, in the region and the project its
// configuration (cfg.DriverConfig) names, and that calls Vercel with the key
// cfg.Keys answers on each call. It calls nothing until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("vercel", cfg.DriverConfig)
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
	return &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: pool, region: conf.Region, session: conf.session(), base: cfg.Base, poll: pollEvery}, nil
}

func (*Driver) Name() string { return "vercel" }

func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		// Vercel's firewall, outside the VM: deny-all for nothing, allowed
		// names and IPv4 ranges for a list (edge.go). Not close-dns: Vercel's
		// resolver answers an allowed name, and every name under a list of
		// ranges alone, and a TCP connect to any resolver is accepted before
		// it is cut (Dec 13, 2026).
		Egress: []machine.EgressFence{machine.EgressNone, machine.EgressAllow},
		// A committed VM is its stopped sandbox, and a copy a sandbox of its
		// snapshot.
		Commit: true,
		// No Pause: a stop keeps the disk and no memory.
		//
		// A sandbox's port has a public URL, or the port is not opened and
		// nothing reaches it: both scopes are that one URL.
		URLs: machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLOptional},
	}
}

// Check lists the pool's sandboxes, which needs the key, the team and the
// project.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, tagPool, d.poolTag())
	return err
}

// Install is not offered: a fresh VM runs the driver's base instead.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("vercel: a fresh VM runs an image instead: %w", machine.ErrUnsupported)
}

// Create makes the VM's sandbox, fresh from the base or from the snapshot
// of spec.From's, tagged as the VM, at its size, with its fence and its URL
// as asked from its first moment. Vercel makes a sandbox running, so a VM
// to be stopped runs first: its disk is readied (prepareScript) and kept by
// the stop. With spec.Start it is left running, systemd launched, as Start
// does. A create that fails removes what it made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	open, err := d.refuse(spec)
	if err != nil {
		return machine.Instance{}, err
	}
	body := createSandbox{
		Name: d.sandboxName(spec.Name), Region: d.region, TimeoutMS: d.session.Milliseconds(), Ports: ports(open),
		Persistent: true, KeepLast: keepLast{Count: 1, DeleteEvicted: true},
		Network: policyOf(spec.Egress), Tags: d.tags(spec),
	}
	var src *sandbox
	if spec.From != nil {
		from, err := d.source(ctx, *spec.From)
		if err != nil {
			return machine.Instance{}, err
		}
		src, body.Source = &from, &source{Type: "snapshot", SnapshotID: from.SnapshotID}
	} else {
		body.Image = d.base
	}
	if body.Resources, err = sizeOf(spec.CPUs, spec.Memory, src); err != nil {
		return machine.Instance{}, err
	}
	inst, err := d.create(ctx, spec, body)
	if err == nil || errors.Is(err, machine.ErrExists) {
		return inst, err
	}
	undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
	defer cancel()
	if uerr := d.unmake(undoCtx, body, err); uerr != nil {
		return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s may be left: %w)", err, body.Name, uerr)
	}
	return machine.Instance{}, err
}

// refuse refuses what the driver does not do, before anything is made, and
// says whether the VM's URL is given.
func (d *Driver) refuse(spec machine.InstanceSpec) (open bool, err error) {
	if err := machine.ValidateName(spec.Name); err != nil {
		return false, err
	}
	if err := d.checkName(spec.Name); err != nil {
		return false, err
	}
	caps := d.Capabilities()
	switch {
	case spec.Start != nil && spec.Start.GUI:
		return false, fmt.Errorf("vercel: a window on the guest's display: %w", machine.ErrUnsupported)
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return false, fmt.Errorf("vercel: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case spec.From != nil && spec.From.GuestOS != "" && spec.From.GuestOS != machine.Linux:
		return false, fmt.Errorf("vercel: VM %s is %s, and vercel's are linux: %w", spec.From.Name, spec.From.GuestOS, machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return false, fmt.Errorf("vercel: forwards: %w", machine.ErrUnsupported)
	case spec.Bare:
		return false, fmt.Errorf("vercel: a bare machine: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return false, fmt.Errorf("vercel: networks: %w", machine.ErrUnsupported)
	case !caps.Fences(spec.Egress):
		return false, fmt.Errorf("vercel: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	}
	if err := checkFence(spec.Egress); err != nil {
		return false, err
	}
	if err := spec.URLs.Check(caps.URLs); err != nil {
		return false, fmt.Errorf("vercel: %w", err)
	}
	return opens(spec.URLs)
}

// memoryPerCPU is the memory Vercel gives each vCPU, which it takes no
// other amount of (400, Dec 13, 2026).
const memoryPerCPU = 2 << 30

// sizeOf is the size a VM is asked to have: its source's, or Vercel's
// default (nil), where none is asked. Vercel ties memory to vCPUs, so
// either gives both, and a pair it has no size for is refused rather than
// rounded.
func sizeOf(cpus int, memory uint64, src *sandbox) (*resources, error) {
	switch {
	case cpus == 0 && memory == 0 && src == nil:
		return nil, nil //nolint:nilnil // nil is Vercel's default
	case cpus == 0 && memory == 0:
		return &resources{VCPUs: src.VCPUs, MemoryMiB: src.MemoryMiB}, nil
	case cpus == 0:
		cpus = int(memory / memoryPerCPU) //nolint:gosec // G115: checked against memory below
	case memory == 0:
		memory = uint64(max(cpus, 0)) * memoryPerCPU
	}
	if cpus < 1 || cpus > 1 && cpus%2 != 0 || memory != uint64(cpus)*memoryPerCPU {
		return nil, fmt.Errorf("vercel: a VM of %d vCPUs and %d MiB: Vercel's have 1 vCPU or an even number, and 2048 MiB for each: %w", cpus, memory>>20, machine.ErrUnsupported)
	}
	return &resources{VCPUs: cpus, MemoryMiB: memory >> 20}, nil
}

// source is the sandbox of the committed VM a VM is made from: stopped, its
// disk kept.
func (d *Driver) source(ctx context.Context, from machine.Instance) (sandbox, error) {
	v, err := d.settled(ctx, from)
	switch {
	case err != nil:
		return sandbox{}, err
	case v.Sandbox.Status != statusStopped:
		return sandbox{}, fmt.Errorf("vercel: a VM is made from a stopped one; %s is %s", from.Name, v.Sandbox.Status)
	case v.Sandbox.SnapshotID == "":
		return sandbox{}, fmt.Errorf("vercel: a VM is made from a stopped one's snapshot, and Vercel has none of %s", from.Name)
	}
	return v.Sandbox, nil
}

func (d *Driver) create(ctx context.Context, spec machine.InstanceSpec, body createSandbox) (machine.Instance, error) {
	v, err := d.api.create(ctx, body)
	if isTaken(err) {
		return machine.Instance{}, fmt.Errorf("vercel: a VM named %q: %w: %w", spec.Name, machine.ErrExists, err)
	}
	if err != nil {
		return machine.Instance{}, fmt.Errorf("vercel: create %s: %w", spec.Name, err)
	}
	if err := checkHeld(v.Session.Network, body.Network); err != nil {
		return machine.Instance{}, fmt.Errorf("vercel: fence %s: %w", spec.Name, err)
	}
	if v, err = d.running(ctx, v); err != nil {
		return machine.Instance{}, fmt.Errorf("vercel: create %s: %w", spec.Name, err)
	}
	m := newMachine(d.api, v.Session.ID, spec.Name, d.poll)
	// Under the fence: a base without systemd that can't reach its mirror
	// fails here.
	if err := m.prepare(ctx, spec.Egress != nil); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start == nil {
		if err := m.Shutdown(ctx, false); err != nil {
			return machine.Instance{}, err
		}
	} else {
		if err := m.launchSystemd(ctx); err != nil {
			return machine.Instance{}, err
		}
		if spec.Start.Console != nil {
			fmt.Fprintf(spec.Start.Console, "vercel: %s (%s) is running\n", spec.Name, body.Name)
		}
	}
	if err := d.waitListed(ctx, body.Name, true); err != nil {
		return machine.Instance{}, err
	}
	inst, err := d.Instance(ctx, spec.Name)
	if err != nil {
		return inst, err
	}
	if spec.Start == nil {
		if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
			return machine.Instance{}, errors.Join(fmt.Errorf("vercel: create %s: it is %s once stopped", spec.Name, state), err)
		}
	}
	return inst, nil
}

// running is a sandbox's view once its session runs.
func (d *Driver) running(ctx context.Context, v view) (view, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		switch {
		case v.Session.Status == statusRunning:
			return v, nil
		case v.Session.Status != statusPending:
			return v, fmt.Errorf("its session %s is %s, not running", v.Session.ID, v.Session.Status)
		}
		select {
		case <-ctx.Done():
			return v, fmt.Errorf("its session %s is still %s: %w", v.Session.ID, v.Session.Status, ctx.Err())
		case <-time.After(d.poll):
		}
		next, err := d.api.read(ctx, v.Sandbox.Name)
		if err != nil {
			return v, err
		}
		v = next
	}
}

// createSearch is how long a sandbox is looked for after a create that was
// not answered: Vercel may still be making it.
var createSearch = 20 * time.Second

// unmake removes the sandbox a create that failed with cause made, if it
// made it. The sandbox is known for its own by tagCreate, so one of the name
// that another create made is left.
func (d *Driver) unmake(ctx context.Context, body createSandbox, cause error) error {
	until := time.Now()
	if mayHaveHappened(cause) {
		until = until.Add(createSearch)
	}
	for {
		v, err := d.api.read(ctx, body.Name)
		switch {
		case err == nil && v.Sandbox.Tags[tagCreate] != body.Tags[tagCreate]:
			return nil
		case err == nil:
			return d.remove(ctx, body.Name)
		case !isNotFound(err) && !mayHaveHappened(err):
			return err
		case !time.Now().Before(until):
			if isNotFound(err) {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.poll):
		}
	}
}

// instance is a VM as its sandbox reports it.
func (d *Driver) instance(sb sandbox) (machine.Instance, error) {
	fence, err := fenceOf(sb.Network)
	if err != nil {
		return machine.Instance{}, fmt.Errorf("%w (sandbox %s)", err, sb.Name)
	}
	return machine.Instance{
		ID: sb.Name, Name: sb.Tags[tagInstance], Pool: d.pool, From: sb.Tags[tagFrom], GuestOS: machine.Linux,
		CPUs: sb.VCPUs, Memory: sb.MemoryMiB << 20, Created: sb.created(), Egress: fence,
	}, nil
}

// Instance reads the VM by its sandbox's name, which lags nothing.
func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	v, err := d.sandboxOf(ctx, machine.Instance{Name: name})
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(v.Sandbox)
}

func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	all, err := d.listed(ctx)
	if err != nil {
		return nil, err
	}
	var out []machine.Instance
	for _, sb := range all {
		inst, err := d.instance(sb)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// listed is the pool's sandboxes. A sandbox that a page repeats, as pages
// read while others are made may, is one.
func (d *Driver) listed(ctx context.Context) ([]sandbox, error) {
	all, err := d.api.sandboxes(ctx, tagPool, d.poolTag())
	if err != nil {
		return nil, fmt.Errorf("vercel: list sandboxes: %w", err)
	}
	byName := map[string]sandbox{}
	for _, sb := range all {
		if d.ours(sb) {
			byName[sb.Name] = sb
		}
	}
	return slices.Collect(maps.Values(byName)), nil
}

// waitListed waits until Vercel's listing of the pool has the sandbox, or
// does not (!want).
func (d *Driver) waitListed(ctx context.Context, name string, want bool) error {
	ctx, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	for {
		all, err := d.listed(ctx)
		if err != nil && !mayHaveHappened(err) {
			return err
		}
		if err == nil && slices.ContainsFunc(all, func(sb sandbox) bool { return sb.Name == name }) == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("vercel: waiting for Vercel's listing to show sandbox %s (%t): %w", name, want, errors.Join(ctx.Err(), err))
		case <-time.After(d.poll):
		}
	}
}

// sandboxOf is the VM's sandbox, read by its name, or machine.ErrNotFound.
// An instance whose sandbox was removed and made again under its name is
// another VM, told by when it was made.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (view, error) {
	gone := func() (view, error) {
		return view{}, fmt.Errorf("vercel: VM %q: %w", inst.Name, machine.ErrNotFound)
	}
	if machine.ValidateName(inst.Name) != nil || d.checkName(inst.Name) != nil || machine.OtherPool(inst.Pool, d.pool) {
		return gone()
	}
	v, err := d.api.read(ctx, d.sandboxName(inst.Name))
	switch {
	case isNotFound(err):
		return gone()
	case err != nil:
		return v, fmt.Errorf("vercel: VM %s: %w", inst.Name, err)
	case !d.ours(v.Sandbox) || v.Sandbox.Tags[tagInstance] != inst.Name:
		return gone()
	case !inst.Created.IsZero() && inst.Created.UnixMilli() != v.Sandbox.CreatedMS:
		return gone()
	}
	return v, nil
}

// settled is sandboxOf once the sandbox is not stopping.
func (d *Driver) settled(ctx context.Context, inst machine.Instance) (view, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		v, err := d.sandboxOf(ctx, inst)
		if err != nil || v.Sandbox.Status != statusStopping && v.Session.Status != statusSnapshotting {
			return v, err
		}
		select {
		case <-ctx.Done():
			return v, fmt.Errorf("vercel: %s is still %s: %w", inst.Name, v.Sandbox.Status, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// Destroy deletes the VM's sandbox, running or not, and returns once Vercel
// neither reads nor lists it. Its snapshot goes later: Vercel deletes one
// that nothing uses on its own time, many minutes after (Dec 13, 2026). The
// driver does not delete it itself, since a copy may run from it. A VM already gone is not
// an error, nor is one since made again under the name, which is left. A
// copy runs from a snapshot of its own once it has stopped, and Vercel keeps
// the one it runs from till then, so a committed VM is destroyed whatever
// was made from it.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	v, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrNotFound) {
		return nil
	}
	if err == nil {
		err = d.remove(ctx, v.Sandbox.Name)
	}
	if err != nil {
		return fmt.Errorf("vercel: destroy %s: %w", inst.Name, err)
	}
	return nil
}

// remove deletes a sandbox and waits until Vercel neither reads nor lists
// it. A delete that was not answered may have been done: the read says, and
// one still there is deleted again.
func (d *Driver) remove(ctx context.Context, name string) error {
	waitCtx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for asked := false; ; {
		if !asked {
			err := d.api.remove(waitCtx, name)
			if err != nil && !isNotFound(err) && !mayHaveHappened(err) {
				return err
			}
			asked = err == nil || isNotFound(err)
		}
		_, err := d.api.read(waitCtx, name)
		switch {
		case isNotFound(err):
			return d.waitListed(ctx, name, false)
		case err != nil && !mayHaveHappened(err):
			return err
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("sandbox %s is still there: %w", name, errors.Join(waitCtx.Err(), err))
		case <-time.After(d.poll):
		}
	}
}

// Start starts the stopped sandbox, waits until it runs, and has systemd
// run in it, waiting until it is launched, not for its boot to finish. One
// that runs already is left running, its systemd launched if it ended.
// Vercel runs the sandbox, so Boot is Start. A start that fails stops what
// it started. A committed VM is not refused: Vercel can't tell it from any
// stopped one, and the caller never starts one.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("vercel: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	before, err := d.settled(ctx, inst)
	if err != nil {
		return nil, err
	}
	name := before.Sandbox.Name
	started := before.Sandbox.Status != statusRunning
	if started && before.Sandbox.TimeoutMS != d.session.Milliseconds() {
		// Another driver's configuration may have made it.
		if err := d.api.setTimeout(ctx, name, d.session); err != nil {
			return nil, fmt.Errorf("vercel: %s's session limit: %w", inst.Name, err)
		}
	}
	m, err := d.start(ctx, name, inst.Name, before)
	if err == nil {
		if opts.Console != nil {
			fmt.Fprintf(opts.Console, "vercel: %s (%s) is running\n", inst.Name, name)
		}
		return m, nil
	}
	err = fmt.Errorf("vercel: start %s: %w", inst.Name, err)
	if !started {
		return nil, err
	}
	undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoLimit)
	defer cancel()
	if uerr := d.stopStarted(undoCtx, name, before.Session.ID); uerr != nil {
		return nil, fmt.Errorf("%w (and taking back the start failed, so sandbox %s may still run: %w)", err, name, uerr)
	}
	return nil, err
}

func (d *Driver) start(ctx context.Context, sandboxName, name string, before view) (machine.Machine, error) {
	v := before
	var err error
	if v.Sandbox.Status != statusRunning {
		// A resume asked twice starts it once.
		for try := 1; ; try++ {
			v, err = d.api.resume(ctx, sandboxName)
			if err == nil || !mayHaveHappened(err) || ctx.Err() != nil || try == readTries {
				break
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if v, err = d.running(ctx, v); err != nil {
		return nil, err
	}
	// The session holds the fence its sandbox does, or does not run.
	if v.Sandbox.Network != nil && before.Sandbox.Status != statusRunning {
		if err := checkHeld(v.Session.Network, *before.Sandbox.Network); err != nil {
			return nil, err
		}
	}
	m := newMachine(d.api, v.Session.ID, name, d.poll)
	if err := m.launchSystemd(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// stopStarted stops the session a start that failed began: any
// but the one the sandbox had before.
func (d *Driver) stopStarted(ctx context.Context, name, before string) error {
	v, err := d.api.read(ctx, name)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if v.Session.ID == before || v.Session.ended() {
		return nil
	}
	return newMachine(d.api, v.Session.ID, name, d.poll).stopSession(ctx)
}

// Boot is Start, since Vercel runs the sandbox.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	return d.Start(ctx, inst, opts)
}

// State is the sandbox's as Vercel has it: running, or else stopped, one
// stopping among them. A VM gone is stopped. Reading it wakes nothing.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	v, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return machine.StateStopped, nil
	case err != nil:
		return "", err
	case v.Sandbox.Status == statusRunning:
		return machine.StateRunning, nil
	}
	return machine.StateStopped, nil
}

// Attach is the running sandbox's machine. It does not hold off the end of
// the session: Vercel's limit is on the whole of a session, and each starts
// with the longest configured.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	v, err := d.sandboxOf(ctx, inst)
	switch {
	case errors.Is(err, machine.ErrNotFound):
		return nil, fmt.Errorf("vercel: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	case v.Sandbox.Status != statusRunning:
		return nil, fmt.Errorf("vercel: %s is %s: %w", inst.Name, v.Sandbox.Status, machine.ErrNotRunning)
	}
	if v, err = d.running(ctx, v); err != nil {
		return nil, fmt.Errorf("vercel: %s: %w", inst.Name, err)
	}
	return newMachine(d.api, v.Session.ID, inst.Name, d.poll), nil
}

// Commit makes the stopped VM the committed one: its sandbox as it is,
// whose snapshot a copy is made from. Nothing on Vercel changes, since
// nothing has to: the disk is already kept apart from any session, the VM's
// URL needs no credential an earlier holder could keep, and nothing records
// the commit (ADR 26-11-03-606). So two commits at once, or one cut short,
// leave the VM as it is.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	v, err := d.settled(ctx, inst)
	if err != nil {
		return machine.Instance{}, err
	}
	if v.Sandbox.Status != statusStopped {
		return machine.Instance{}, fmt.Errorf("vercel: commit needs a stopped VM; %s is %s", inst.Name, v.Sandbox.Status)
	}
	if v.Sandbox.SnapshotID == "" {
		return machine.Instance{}, fmt.Errorf("vercel: commit %s: Vercel has no snapshot of its disk", inst.Name)
	}
	return d.instance(v.Sandbox)
}

// Upgrade is refused: replacing the root would discard the workspace.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("vercel: replacing the root would discard the workspace; rebuild it in place: %w", machine.ErrUnsupported)
}

// View is unsupported: the driver opens no window on a guest's desktop.
func (*Driver) View(context.Context, machine.Instance, string) error {
	return fmt.Errorf("vercel: a window: %w", machine.ErrUnsupported)
}

// ViewInstall is unsupported: there is no install.
func (*Driver) ViewInstall(context.Context, string, string, io.Writer) error {
	return fmt.Errorf("vercel: a window: %w", machine.ErrUnsupported)
}

// IssueKey can't: a Vercel access token reaches a whole team or project, so
// none is a pool's alone.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("vercel: Vercel makes no key for one pool: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("vercel: it issues no keys: %w", machine.ErrCannotIssue)
}

// newCreateTag is a value of tagCreate.
func newCreateTag() string { return fsutil.RandomHex(16) }
