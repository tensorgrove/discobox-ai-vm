// Package e2b is a driver for E2B (https://e2b.dev): Linux VMs as E2B's
// sandboxes, each a Firecracker microVM, behind its REST API
// (https://api.e2b.app). It runs on every host OS, because the hypervisor
// is not on the host (ADR 26-11-03-676).
//
// A VM is the sandbox whose metadata names its pool and its name
// (names.go). E2B's guest boots systemd as PID 1, so the driver runs
// nothing of its own in it: a guest operation is a process E2B's agent in
// the guest (envd) starts (envd.go). A stopped VM is a sandbox paused with
// its disk alone, which a start boots from; a paused one is paused with
// its memory. A committed VM is a persistent snapshot named for it, and
// its sandbox is removed: a VM created from it is a sandbox of that
// snapshot. See DESIGN.md for what was seen on E2B.
package e2b

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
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
	// waitLimit bounds each wait for a sandbox, or its guest, to settle.
	waitLimit = 5 * time.Minute
	// pollEvery is how often a wait reads again.
	pollEvery = time.Second
)

// Driver is the e2b driver.
type Driver struct {
	api  *api
	pool string
	// base is the template a fresh VM runs.
	base string
	// poll is pollEvery, shorter in a test.
	poll time.Duration
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty)
// whose fresh VMs run cfg.Base, E2B's base template where it is empty,
// and that calls E2B with the key cfg.Keys answers on each call. It calls
// nothing until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("e2b", cfg.DriverConfig)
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
	base := cfg.Base
	if base == "" {
		base = defaultTemplate
	}
	return &Driver{api: newAPI(conf, cfg.Keys, cfg.HTTPTransport()), pool: pool, base: base, poll: pollEvery}, nil
}

func (*Driver) Name() string { return "e2b" }

func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		// E2B's egress rules, outside the VM: every address denied but the
		// hosts and ranges allowed, read back as written, and replaced on
		// a running sandbox (Dec 11, 2026). Not close-dns: a fenced
		// sandbox still resolved a name it can't reach.
		// No allow fence: under a list E2B keeps the guest's resolver,
		// 8.8.8.8, reachable on every port, even denied by name (probed
		// Dec 11, 2026), so a list would let the guest out past it.
		Egress: []machine.EgressFence{machine.EgressNone},
		// A committed VM is a persistent snapshot, and a copy a sandbox of
		// it, which outlived the snapshot's delete (Dec 11, 2026).
		Commit: true,
		// A pause is E2B's with the sandbox's memory kept, and Start's
		// connect resumes it where it was.
		Pause: true,
		// E2B's edge serves every port of a running sandbox at
		// https://<port>-<id>.<domain>, to anyone (allowPublicTraffic, its
		// default): the one URL is the ingress and the pool URL, as boxd's
		// is. No credential: E2B's traffic token is the sandbox's, not one
		// minted per Service that a commit or a destroy revokes.
		URLs: machine.URLCapabilities{Ingress: machine.URLAlways, Pool: machine.URLAlways},
	}
}

// Check lists the pool's sandboxes, which needs a key.
func (d *Driver) Check(ctx context.Context) error {
	_, err := d.api.sandboxes(ctx, d.poolLabels(""))
	return err
}

// Install is not offered: a fresh VM runs the driver's base template.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("e2b: a fresh VM runs an E2B template instead: %w", machine.ErrUnsupported)
}

// Create makes the VM's sandbox, of the base template or of spec.From's
// snapshot, labeled as the VM, with its fence in place, waits for its
// guest, and stops it, or, with spec.Start, leaves it running. A create
// that fails removes what it made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.refuse(spec); err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.find(ctx, spec.Name); err == nil {
		return machine.Instance{}, fmt.Errorf("e2b: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !errors.Is(err, machine.ErrNotFound) {
		return machine.Instance{}, err
	}
	template, from := d.base, ""
	if spec.From != nil {
		src, err := d.find(ctx, spec.From.Name)
		switch {
		case err != nil:
			return machine.Instance{}, fmt.Errorf("e2b: VM %s to copy: %w", spec.From.Name, err)
		case src.snap == nil:
			return machine.Instance{}, fmt.Errorf("e2b: a VM is made from a committed one, and %s is not committed", spec.From.Name)
		}
		template, from = src.snap.ID, spec.From.Name
	}
	made := ""
	inst, err := d.create(ctx, spec, template, from, &made)
	if err != nil {
		if made != "" {
			undoCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
			defer cancel()
			if derr := d.api.deleteSandbox(undoCtx, made); derr != nil && !isNotFound(derr) {
				return machine.Instance{}, fmt.Errorf("%w (and its sandbox %s may be left: %w)", err, made, derr)
			}
		}
		return machine.Instance{}, err
	}
	return inst, nil
}

// refuse refuses what the driver does not do, before anything is made.
func (d *Driver) refuse(spec machine.InstanceSpec) error {
	if err := machine.ValidateName(spec.Name); err != nil {
		return err
	}
	caps := d.Capabilities()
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
	case !caps.Fences(spec.Egress):
		return fmt.Errorf("e2b: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	}
	if err := spec.URLs.Check(caps.URLs); err != nil {
		return fmt.Errorf("e2b: %w", err)
	}
	return nil
}

func (d *Driver) create(ctx context.Context, spec machine.InstanceSpec, template, from string, made *string) (machine.Instance, error) {
	labels := d.labels(spec.Name, from)
	body := newSandbox{
		TemplateID: template, Timeout: runLimit, AutoPause: true, AutoPauseMemory: false,
		Metadata: labels, Network: createNetwork(spec.Egress),
	}
	key := fsutil.RandomHex(16)
	sb, err := d.api.createSandbox(ctx, body, key)
	if err != nil {
		err = fmt.Errorf("e2b: create a sandbox of %s: %w", template, err)
		if !mayHaveHappened(err) {
			return machine.Instance{}, err
		}
		// E2B may have made it all the same. The same create, by its
		// idempotency key, answers the sandbox, so it can be removed.
		replayCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		again, rerr := d.api.createSandbox(replayCtx, body, key)
		if rerr != nil {
			return machine.Instance{}, fmt.Errorf("%w (and a sandbox of %s may be left: %w)", err, spec.Name, rerr)
		}
		*made = again.ID
		return machine.Instance{}, err
	}
	*made = sb.ID
	// Two creates of a name both passed their checks: the oldest sandbox is
	// the VM, and the other's create gives way. The listing lags a create,
	// and flaps after it (listed, then missed by the next listing, Dec 11,
	// 2026), so the race is decided from the one listing that shows it.
	all, err := d.waitListed(ctx, spec.Name, sb.ID)
	if err != nil {
		return machine.Instance{}, err
	}
	if snaps, err := d.api.snapshots(ctx, d.snapshotName(spec.Name)); err != nil {
		return machine.Instance{}, fmt.Errorf("e2b: list snapshots: %w", err)
	} else if len(snaps) > 0 || slices.MinFunc(all, olderFirst).ID != sb.ID {
		return machine.Instance{}, fmt.Errorf("e2b: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	m := d.machine(sb, spec.Name)
	if err := m.ready(ctx); err != nil {
		return machine.Instance{}, err
	}
	if spec.Start == nil {
		if err := d.stop(ctx, sb.ID); err != nil {
			return machine.Instance{}, err
		}
	} else if spec.Start.Console != nil {
		fmt.Fprintf(spec.Start.Console, "e2b: %s (%s) is running\n", spec.Name, sb.ID)
	}
	return d.read(ctx, spec.Name, sb.ID)
}

// listLimit bounds a wait for E2B's listing to show a new sandbox.
const listLimit = 2 * time.Minute

// waitListed reads the listing of a name's sandboxes until it shows id,
// within listLimit, and returns that listing.
func (d *Driver) waitListed(ctx context.Context, name, id string) ([]sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	for {
		all, err := d.listed(ctx, d.poolLabels(name))
		if err != nil {
			return nil, fmt.Errorf("e2b: list sandboxes: %w", err)
		}
		if slices.ContainsFunc(all, func(sb sandbox) bool { return sb.ID == id }) {
			return all, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("e2b: sandbox %s of %s was not listed within %s: %w", id, name, listLimit, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// vm is a VM as E2B has it: its sandbox, or, once committed, its
// snapshot.
type vm struct {
	ID   string
	sb   *sandbox
	snap *snapshot
}

// find is the pool's VM of a name: its oldest sandbox, or else its
// snapshot. A commit removes the sandbox once the snapshot is made, so a
// name with both is mid-commit, and its snapshot is the VM.
func (d *Driver) find(ctx context.Context, name string) (vm, error) {
	if machine.ValidateName(name) != nil {
		return vm{}, fmt.Errorf("e2b: VM %q: %w", name, machine.ErrNotFound)
	}
	snaps, err := d.api.snapshots(ctx, d.snapshotName(name))
	if err != nil {
		return vm{}, fmt.Errorf("e2b: list snapshots: %w", err)
	}
	if len(snaps) > 0 {
		return vm{ID: snaps[0].ID, snap: &snaps[0]}, nil
	}
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return vm{}, fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	if len(all) == 0 {
		return vm{}, fmt.Errorf("e2b: VM %s: %w", name, machine.ErrNotFound)
	}
	oldest := slices.MinFunc(all, olderFirst)
	return vm{ID: oldest.ID, sb: &oldest}, nil
}

// olderFirst orders sandboxes by when the driver made them, then by ID, so
// every reader picks the same one.
func olderFirst(a, b sandbox) int {
	if c := strings.Compare(a.Metadata[labelCreated], b.Metadata[labelCreated]); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// read is the VM of a sandbox, as E2B has it now, with its fence.
func (d *Driver) read(ctx context.Context, name, id string) (machine.Instance, error) {
	sb, err := d.api.sandbox(ctx, id)
	if err != nil {
		return machine.Instance{}, err
	}
	return d.instance(name, sb), nil
}

// instance is a VM as its sandbox reports it.
func (d *Driver) instance(name string, sb sandbox) machine.Instance {
	inst := machine.Instance{
		ID: sb.ID, Name: name, Pool: d.pool, From: sb.Metadata[labelFrom], GuestOS: machine.Linux,
		CPUs: sb.CPUs, Memory: sb.MemoryMiB << 20, Created: created(sb),
	}
	if sb.Network != nil && len(sb.Network.DenyOut) > 0 {
		inst.Egress = &machine.Egress{Allow: slices.Clone(sb.Network.AllowOut)}
	}
	return inst
}

// committed is a committed VM, as its snapshot reports it.
func (d *Driver) committed(name string, s snapshot) machine.Instance {
	return machine.Instance{ID: s.ID, Name: name, Pool: d.pool, GuestOS: machine.Linux}
}

func created(sb sandbox) time.Time {
	t, err := time.Parse(time.RFC3339Nano, sb.Metadata[labelCreated])
	if err != nil {
		return sb.Started
	}
	return t
}

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	v, err := d.find(ctx, name)
	if err != nil {
		return machine.Instance{}, err
	}
	if v.snap != nil {
		return d.committed(name, *v.snap), nil
	}
	// A listing carries no network: read the sandbox for its fence.
	return d.read(ctx, name, v.ID)
}

// Instances lists the pool's VMs: its sandboxes, the oldest of each name,
// and its committed VMs' snapshots.
func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	all, err := d.listed(ctx, d.poolLabels(""))
	if err != nil {
		return nil, fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	snaps, err := d.api.snapshots(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("e2b: list snapshots: %w", err)
	}
	vms := map[string]machine.Instance{}
	for _, s := range snaps {
		if name, ok := d.snapshotOf(s.alias()); ok {
			vms[name] = d.committed(name, s)
		}
	}
	byName := map[string][]sandbox{}
	for _, sb := range all {
		if name := sb.Metadata[labelInstance]; machine.ValidateName(name) == nil {
			byName[name] = append(byName[name], sb)
		}
	}
	for name, sbs := range byName {
		if _, ok := vms[name]; ok {
			continue
		}
		oldest := slices.MinFunc(sbs, olderFirst)
		inst, err := d.read(ctx, name, oldest.ID)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		vms[name] = inst
	}
	out := slices.Collect(func(yield func(machine.Instance) bool) {
		for _, v := range vms {
			if !yield(v) {
				return
			}
		}
	})
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// sandboxOf is a VM's sandbox: ErrCommitted for a committed one, and
// ErrNotFound for one gone.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (sandbox, error) {
	if inst.Pool != "" && inst.Pool != d.pool {
		return sandbox{}, fmt.Errorf("e2b: VM %s of pool %s: %w", inst.Name, inst.Pool, machine.ErrNotFound)
	}
	// An instance read before names its sandbox: read it by ID first, as
	// E2B's listing lags and flaps (Dec 11, 2026). A committed VM's ID is
	// its snapshot's, which has a slash, and a snapshot of the name wins.
	if inst.ID != "" && !strings.Contains(inst.ID, "/") && machine.ValidateName(inst.Name) == nil {
		sb, err := d.api.sandbox(ctx, inst.ID)
		switch {
		case err == nil && sb.Metadata[labelPool] == d.pool && sb.Metadata[labelInstance] == inst.Name:
			snaps, err := d.api.snapshots(ctx, d.snapshotName(inst.Name))
			if err != nil {
				return sandbox{}, fmt.Errorf("e2b: list snapshots: %w", err)
			}
			if len(snaps) > 0 {
				return sandbox{}, fmt.Errorf("e2b: VM %s is committed: %w", inst.Name, machine.ErrCommitted)
			}
			return sb, nil
		case err != nil && !isNotFound(err):
			return sandbox{}, err
		}
	}
	v, err := d.find(ctx, inst.Name)
	switch {
	case err != nil:
		return sandbox{}, err
	case v.snap != nil:
		return sandbox{}, fmt.Errorf("e2b: VM %s is committed: %w", inst.Name, machine.ErrCommitted)
	}
	sb, err := d.api.sandbox(ctx, v.ID)
	if isNotFound(err) {
		return sandbox{}, fmt.Errorf("e2b: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	return sb, err
}

// Destroy removes the VM: its snapshot, refused with ErrInUse while a
// running sandbox was made from it, and every sandbox of its name.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	// A VM of another pool, or of a name the driver never makes, is none of
	// the driver's: there is nothing to remove.
	if inst.Pool != "" && inst.Pool != d.pool || !validName(inst.Name) {
		return nil
	}
	snaps, err := d.api.snapshots(ctx, d.snapshotName(inst.Name))
	if err != nil {
		return fmt.Errorf("e2b: list snapshots: %w", err)
	}
	for _, s := range snaps {
		if err := d.api.deleteSnapshot(ctx, s.alias()); err != nil && !isNotFound(err) {
			if statusOf(err) == 400 && strings.Contains(err.Error(), "running sandboxes") {
				return fmt.Errorf("e2b: VM %s: a running VM was made from it: %w", inst.Name, machine.ErrInUse)
			}
			return fmt.Errorf("e2b: delete %s's snapshot: %w", inst.Name, err)
		}
	}
	all, err := d.listed(ctx, d.poolLabels(inst.Name))
	if err != nil {
		return fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	for _, sb := range all {
		if err := d.api.deleteSandbox(ctx, sb.ID); err != nil && !isNotFound(err) {
			return fmt.Errorf("e2b: delete %s's sandbox %s: %w", inst.Name, sb.ID, err)
		}
	}
	// Read back: a delete that answered may not have landed.
	left, err := d.listed(ctx, d.poolLabels(inst.Name))
	if err != nil {
		return fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	if len(left) > 0 {
		return fmt.Errorf("e2b: VM %s: its sandbox %s is still listed after its delete", inst.Name, left[0].ID)
	}
	return nil
}

// stop pauses a running sandbox with its disk alone, so a start boots it,
// and waits until E2B reads it so.
func (d *Driver) stop(ctx context.Context, id string) error {
	if err := d.api.pause(ctx, id, false); err != nil && !isConflict(err) {
		return fmt.Errorf("e2b: stop %s: %w", id, err)
	}
	_, err := d.waitFor(ctx, id, func(sb sandbox) bool { return sb.State == statePaused && sb.PauseMode != "" })
	return err
}

func isConflict(err error) bool { return statusOf(err) == 409 }

// waitFor reads a sandbox until ok, within waitLimit.
func (d *Driver) waitFor(ctx context.Context, id string, ok func(sandbox) bool) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		if err != nil {
			return sb, err
		}
		if ok(sb) {
			return sb, nil
		}
		select {
		case <-ctx.Done():
			return sb, fmt.Errorf("e2b: sandbox %s is %s (%s) after %s: %w", id, sb.State, sb.PauseMode, waitLimit, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// Start boots a stopped VM, or resumes a paused one, and returns once its
// guest answers and systemd has settled. Every start restarts the
// sandbox's countdown to its pause (runLimit).
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("e2b: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, err
	}
	if sb.State != stateRunning {
		if sb, err = d.api.connect(ctx, sb.ID); err != nil {
			return nil, fmt.Errorf("e2b: start %s: %w", inst.Name, err)
		}
	} else if err := d.api.renew(ctx, sb.ID); err != nil {
		return nil, fmt.Errorf("e2b: %s's timeout: %w", inst.Name, err)
	}
	if sb, err = d.waitFor(ctx, sb.ID, func(sb sandbox) bool { return sb.State == stateRunning }); err != nil {
		return nil, err
	}
	m := d.machine(sb, inst.Name)
	if err := m.ready(ctx); err != nil {
		return nil, err
	}
	if opts.Console != nil {
		fmt.Fprintf(opts.Console, "e2b: %s (%s) is running\n", inst.Name, sb.ID)
	}
	return m, nil
}

// Boot is Start: the sandbox outlives this process either way.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("e2b: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	if st, err := d.State(ctx, inst); err != nil {
		return nil, err
	} else if st == machine.StatePaused {
		return nil, fmt.Errorf("e2b: VM %s is paused: %w", inst.Name, machine.ErrPaused)
	}
	return d.Start(ctx, inst, opts)
}

// State reads the VM's sandbox: running, paused with its memory, or
// stopped (paused with its disk alone, or committed).
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrCommitted) {
		return machine.StateStopped, nil
	}
	if err != nil {
		return "", err
	}
	// A pause not yet finished says nothing of what it keeps: read again.
	if sb.State == statePaused && sb.PauseMode == "" {
		if sb, err = d.waitFor(ctx, sb.ID, func(sb sandbox) bool { return sb.State != statePaused || sb.PauseMode != "" }); err != nil {
			return "", err
		}
	}
	return stateOf(sb), nil
}

func stateOf(sb sandbox) machine.State {
	switch {
	case sb.State == stateRunning:
		return machine.StateRunning
	case sb.PauseMode == pauseFull:
		return machine.StatePaused
	}
	return machine.StateStopped
}

// Attach returns the running machine of the VM, ErrNotRunning, or
// ErrPaused, leaving a paused one paused. It restarts the countdown to
// its pause.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrCommitted) {
		return nil, fmt.Errorf("e2b: VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	if err != nil {
		return nil, err
	}
	switch stateOf(sb) {
	case machine.StatePaused:
		return nil, fmt.Errorf("e2b: VM %s: %w", inst.Name, machine.ErrPaused)
	case machine.StateStopped:
		return nil, fmt.Errorf("e2b: VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	if err := d.api.renew(ctx, sb.ID); err != nil {
		return nil, fmt.Errorf("e2b: %s's timeout: %w", inst.Name, err)
	}
	if sb.EnvdToken == "" {
		// A listing's read carries no token; a connect of a running
		// sandbox answers it, and only extends its timeout.
		if sb, err = d.api.connect(ctx, sb.ID); err != nil {
			return nil, fmt.Errorf("e2b: attach %s: %w", inst.Name, err)
		}
	}
	return d.machine(sb, inst.Name), nil
}

// Commit freezes a stopped VM as a persistent snapshot named for it, of
// its disk alone, and removes its sandbox. E2B snapshots only a running
// sandbox, so the VM is booted for the snapshot, which is taken once its
// guest answers.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrCommitted) {
		v, ferr := d.find(ctx, inst.Name)
		if ferr != nil {
			return machine.Instance{}, ferr
		}
		// A commit that made its snapshot and was cut short before it
		// removed the sandbox: finish it.
		if err := d.removeSandboxes(ctx, inst.Name); err != nil {
			return machine.Instance{}, err
		}
		return d.committed(inst.Name, *v.snap), nil
	}
	if err != nil {
		return machine.Instance{}, err
	}
	if stateOf(sb) != machine.StateStopped {
		return machine.Instance{}, fmt.Errorf("e2b: VM %s is %s; a VM is committed stopped", inst.Name, stateOf(sb))
	}
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		return machine.Instance{}, err
	}
	// Flush the guest's writes before E2B reads its disk.
	_, _ = machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sync"}}, nil, io.Discard, io.Discard)
	snap, err := d.api.takeSnapshot(ctx, sb.ID, d.snapshotName(inst.Name), fsutil.RandomHex(16))
	if err != nil {
		err = fmt.Errorf("e2b: snapshot %s: %w", inst.Name, err)
		if serr := d.stop(context.WithoutCancel(ctx), sb.ID); serr != nil {
			return machine.Instance{}, fmt.Errorf("%w (and it may be left running: %w)", err, serr)
		}
		return machine.Instance{}, err
	}
	if err := d.removeSandboxes(ctx, inst.Name); err != nil {
		return machine.Instance{}, err
	}
	return d.committed(inst.Name, snap), nil
}

func (d *Driver) removeSandboxes(ctx context.Context, name string) error {
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	for _, sb := range all {
		if err := d.api.deleteSandbox(ctx, sb.ID); err != nil && !isNotFound(err) {
			return fmt.Errorf("e2b: remove %s's sandbox %s: %w", name, sb.ID, err)
		}
	}
	return nil
}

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

// Listen is where the guest's service listens: every address of the guest
// at guest.ServicePort.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// Service is a running VM's service at E2B's edge,
// https://<ServicePort>-<id>.<domain>: its ingress URL and its pool URL.
// A VM not running is ErrNotRunning: the edge does not wake a paused
// sandbox (autoResume off), and a committed VM has no sandbox.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrCommitted) {
		return machine.Service{}, fmt.Errorf("e2b: VM %s is committed: %w", inst.Name, machine.ErrNotRunning)
	}
	if err != nil {
		return machine.Service{}, err
	}
	if st := stateOf(sb); st != machine.StateRunning {
		return machine.Service{}, fmt.Errorf("e2b: VM %s is %s: %w", inst.Name, st, machine.ErrNotRunning)
	}
	url := d.api.portURL(sb, guest.ServicePort)
	return machine.Service{IngressURL: url, PoolURL: url}, nil
}

// IssueKey can't: E2B makes API keys in its dashboard alone.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("e2b: E2B makes keys in its dashboard alone: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("e2b: it issues no keys: %w", machine.ErrCannotIssue)
}

// Reach is unsupported: the driver holds no pool's boundary for a member.
func (*Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("e2b: a pool with a host: %w", machine.ErrUnsupported)
}

// RevokeCredential is unsupported: the driver mints no credential.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("e2b: it mints no credentials: %w", machine.ErrUnsupported)
}

// SetEgress replaces a running VM's fence in place (ADR 26-12-08-374), by
// E2B's network update, and returns the fence read back. A stopped or
// paused VM is refused with its fence kept: E2B updates a running
// sandbox's alone. An empty Allow reaches nothing.
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("e2b: fence VM %s: %w", inst.Name, machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrCommitted) {
		return machine.Egress{}, fmt.Errorf("e2b: fence VM %s: %w", inst.Name, machine.ErrUnsupported)
	}
	if err != nil {
		return machine.Egress{}, err
	}
	if sb.State != stateRunning {
		return machine.Egress{}, fmt.Errorf("e2b: fence VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	if err := d.api.setNetwork(ctx, sb.ID, *rulesOf(&egress)); err != nil {
		return machine.Egress{}, fmt.Errorf("e2b: fence VM %s: %w", inst.Name, err)
	}
	after, err := d.api.sandbox(ctx, sb.ID)
	if err != nil {
		return machine.Egress{}, err
	}
	got := d.instance(inst.Name, after).Egress
	if got == nil || !slices.Equal(got.Allow, egress.Allow) {
		return machine.Egress{}, fmt.Errorf("e2b: fence VM %s: E2B read back %+v, not %+v", inst.Name, got, egress)
	}
	return *got, nil
}

// createNetwork is a new sandbox's network: its fence's rules, and its URLs
// open to every request whatever the team's default (Capabilities.URLs).
func createNetwork(e *machine.Egress) *networkConfig {
	n := rulesOf(e)
	if n == nil {
		n = &networkConfig{}
	}
	public := true
	n.AllowPublicTraffic = &public
	return n
}

// rulesOf is the egress rules of a fence: nil for none, and otherwise every
// address denied but Allow's.
func rulesOf(e *machine.Egress) *networkConfig {
	if e == nil {
		return nil
	}
	return &networkConfig{AllowOut: slices.Clone(e.Allow), DenyOut: []string{denyAll}}
}

// Report says whether the guest's systemd answers.
func (d *Driver) Report(ctx context.Context, inst machine.Instance) (machine.Report, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if errors.Is(err, machine.ErrCommitted) {
		return machine.Report{}, nil
	}
	if err != nil {
		return machine.Report{}, err
	}
	// A VM not running has no guest init running to report.
	if stateOf(sb) != machine.StateRunning {
		return machine.Report{}, nil
	}
	c := machine.Component{Kind: machine.ComponentGuestInit, Name: "systemd", Health: machine.HealthUnknown}
	// A guest that can't be reached is reported so, not failed: the report
	// is how a caller learns it.
	m, attachErr := d.Attach(ctx, inst)
	gm, ok := m.(*guestMachine)
	if attachErr != nil || !ok {
		c.Summary = fmt.Sprint("attach: ", attachErr)
		return machine.Report{Components: []machine.Component{c}}, nil
	}
	state, err := gm.systemState(ctx)
	switch {
	case err != nil:
		c.Summary = err.Error()
	case state == "running":
		c.Health, c.Summary = machine.HealthOK, state
	case state == "degraded":
		c.Health, c.Summary = machine.HealthDegraded, state
	default:
		c.Health, c.Summary = machine.HealthDown, state
	}
	return machine.Report{Components: []machine.Component{c}}, nil
}
