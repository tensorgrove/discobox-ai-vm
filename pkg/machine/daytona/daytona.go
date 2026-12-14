// Package daytona is a driver for Daytona (https://www.daytona.com): Linux
// microVMs in the cloud, called sandboxes, behind Daytona's REST API. It runs
// on every host OS, because the hypervisor is not on the host (ADR
// 26-11-03-676).
//
// A VM is a persistent sandbox labeled for its pool and its name (names.go).
// A fresh one boots the driver's base, an OCI image Daytona imports
// (machine.Config.Base), or Daytona's default image. One made from another is
// a fork of that one's disk, which outlives its source. A committed VM is its
// stopped sandbox, which Daytona does not tell from any other: that it is
// committed is the caller's to record.
//
// Daytona's daemon is the guest's PID 1 and runs nothing of the image's, so
// the driver has it run systemd, as PID 1 of namespaces of its own, at every
// start (systemd.go, ADR 26-11-20-447). The guest's operations are the
// daemon's process API (toolbox.go), entering systemd's namespaces.
package daytona

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func init() {
	machine.Register("daytona", machine.Registration{
		New:        func(cfg machine.Config) (machine.Driver, error) { return New(cfg) },
		Definition: Definition(),
		Validate:   Validate,
	})
}

const (
	// waitLimit bounds each wait for a sandbox to change state.
	waitLimit = 5 * time.Minute
	// cleanLimit bounds the cleanup of a failed create or start, which goes
	// on though its caller gave up.
	cleanLimit = 5 * time.Minute

	defaultCPUs   = 2
	defaultMemory = 2 << 30
)

// pollEvery is the wait between two reads of a state that is changing.
var pollEvery = 500 * time.Millisecond

// Driver makes and runs VMs as Daytona sandboxes.
type Driver struct {
	api  *api
	pool string
	// base is the OCI image a fresh VM runs, or an image's ID; empty is
	// Daytona's default image.
	base string
}

var _ machine.Driver = (*Driver)(nil)

// New returns a driver for cfg's pool (machine.DefaultPool when empty) whose
// fresh VMs run cfg.Base, in the region its configuration names, and that
// calls Daytona with the key cfg.Keys answers on each call. It calls nothing
// until it is used.
func New(cfg machine.Config) (*Driver, error) {
	config, err := machine.Normalize("daytona", cfg.DriverConfig)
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
	return &Driver{api: newAPI(conf, cfg), pool: pool, base: cfg.Base}, nil
}

func (*Driver) Name() string { return "daytona" }

// Capabilities is what Daytona does. DESIGN.md says why each one left out is.
func (*Driver) Capabilities() machine.Capabilities {
	return machine.Capabilities{
		GuestOS: []machine.OS{machine.Linux},
		Keys:    machine.KeyCapabilities{Mode: machine.KeysNone},
		Commit:  true,
		Pause:   true,
		Egress:  []machine.EgressFence{machine.EgressNone, machine.EgressAllow},
		URLs:    machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLOptional, Credential: true},
	}
}

// Check asks Daytona for its regions, which needs a key, and for the pool's
// sandboxes, which needs one that may read them.
func (d *Driver) Check(ctx context.Context) error {
	regions, err := d.api.regions(ctx)
	if err != nil {
		return err
	}
	var ids []string
	for _, r := range regions {
		if r.ID == d.api.region {
			_, err := d.api.search(ctx, d.filter(""))
			return err
		}
		ids = append(ids, r.ID)
	}
	return fmt.Errorf("daytona: no region %q; set %s to one of: %s", d.api.region, RegionEnv, strings.Join(ids, ", "))
}

// Install is not offered: a fresh VM runs the driver's base instead.
func (*Driver) Install(context.Context, machine.InstallSpec, string) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: a fresh VM runs an OCI image instead: %w", machine.ErrUnsupported)
}

// starting reports a sandbox on its way to running.
func starting(sb sandbox) bool {
	switch sb.Status {
	case "queued", "pending", "assigned", "booting":
		return true
	}
	return false
}

// settling reports a sandbox whose state is changing.
func settling(sb sandbox) bool {
	return starting(sb) || sb.Status == "pausing" || sb.Status == "stopping"
}

// broken reports a sandbox that no wait brings to another state.
func broken(sb sandbox) bool {
	return sb.Status == "failed" || sb.Status == "lost" || !live(sb)
}

// waitFor reads a sandbox until it is as until says. One that broke is an
// error, unless that is what until says.
func (d *Driver) waitFor(ctx context.Context, id string, until func(sandbox) bool) (sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case err != nil:
			return sb, err
		case until(sb):
			return sb, nil
		case broken(sb):
			return sb, fmt.Errorf("daytona: sandbox %s is %s: %s", sb.Name, sb.Status, sb.Error)
		}
		select {
		case <-ctx.Done():
			return sb, fmt.Errorf("daytona: sandbox %s is still %s: %w", sb.Name, sb.Status, ctx.Err())
		case <-time.After(pollEvery):
		}
	}
}

func is(status string) func(sandbox) bool {
	return func(sb sandbox) bool { return sb.Status == status }
}

// settled reads a sandbox once its state is not changing.
func (d *Driver) settled(ctx context.Context, id string) (sandbox, error) {
	return d.waitFor(ctx, id, func(sb sandbox) bool { return !settling(sb) })
}

// actTries is how many times an action Daytona refused, because the sandbox's
// state changed under the ask, is asked again from the state it then has.
const actTries = 3

// transition brings a sandbox to the state want: next is the action that
// leads there from a settled state, or "" from one that none does. Daytona
// refuses an action the state does not allow as a conflict, changing nothing,
// and one whose answer was lost may have been taken: each time the state is
// read again and decides.
func (d *Driver) transition(ctx context.Context, id, want string, next func(status string) string) (sandbox, error) {
	for try := 1; ; try++ {
		sb, err := d.settled(ctx, id)
		if err != nil || sb.Status == want {
			return sb, err
		}
		action := next(sb.Status)
		if action == "" {
			return sb, fmt.Errorf("daytona: sandbox %s is %s: %s", sb.Name, sb.Status, sb.Error)
		}
		if err := d.api.act(ctx, id, action); err != nil {
			if (isConflict(err) || errors.Is(err, machine.ErrUnavailable) || statusOf(err) == 0) && try < actTries && ctx.Err() == nil {
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(try) * retryBackoff):
				}
				continue
			}
			return sb, err
		}
		// Accepted, which a read may not show yet: the state it had is
		// waited out, so it is not asked twice.
		if sb, err = d.waitFor(ctx, id, func(now sandbox) bool { return now.Status != sb.Status && !settling(now) }); err != nil {
			return sb, err
		}
		if sb.Status == want {
			return sb, nil
		}
		if try == actTries {
			return sb, fmt.Errorf("daytona: sandbox %s is %s, not %s, after its %s", sb.Name, sb.Status, want, action)
		}
	}
}

// askStop asks for a running sandbox's stop, and returns once Daytona took
// it.
func (d *Driver) askStop(ctx context.Context, id, name string) error {
	err := d.api.act(ctx, id, "stop")
	if err == nil {
		return nil
	}
	if sb, readErr := d.api.sandbox(ctx, id); readErr == nil && (sb.Status == "stopping" || sb.Status == "stopped") {
		return nil
	}
	return fmt.Errorf("daytona: stop %s: %w", name, err)
}

// stopAndWait stops a sandbox and waits until Daytona says it has. A running
// one has its systemd killed and its writes flushed first (haltScript), and
// is stopped all the same when its guest does not answer. Daytona stops no
// paused sandbox, so one is resumed first: its memory holds writes a stop
// must keep.
func (d *Driver) stopAndWait(ctx context.Context, id, name string) error {
	sb, err := d.transition(ctx, id, "stopped", func(status string) string {
		switch status {
		case "paused":
			return "resume"
		case "running":
			if sb, err := d.api.sandbox(ctx, id); err == nil {
				d.api.toolbox(sb).haltQuietly(ctx)
			}
			return "stop"
		}
		return ""
	})
	if err != nil && (sb.Status != "failed" && sb.Status != "lost") {
		return fmt.Errorf("daytona: stop %s: %w", name, err)
	}
	return nil
}

// everySandbox is each sandbox of the pool, or with a name of the VM it
// names, as Daytona has it now. A search can lag what it lists, so it only
// says which to read. A fork whose create was killed before it was labeled is
// found by its name alone.
func (d *Driver) everySandbox(ctx context.Context, name string) ([]sandbox, error) {
	var (
		wg                sync.WaitGroup
		labeled, named    []sandbox
		labelErr, nameErr error
	)
	wg.Go(func() { labeled, labelErr = d.api.search(ctx, d.filter(name)) })
	wg.Go(func() {
		named, nameErr = d.api.search(ctx, url.Values{"name_prefix": {d.sandboxName(name)}})
	})
	wg.Wait()
	if labelErr != nil {
		// Both fail alike without a key or a network: one is enough to read.
		return nil, labelErr
	}
	if nameErr != nil {
		return nil, nameErr
	}
	ids := map[string]bool{}
	for _, sb := range labeled {
		ids[sb.ID] = true
	}
	for _, sb := range named {
		if len(sb.Labels) == 0 {
			ids[sb.ID] = true
		}
	}
	all, err := each(ctx, slices.Sorted(mapKeys(ids)), func(ctx context.Context, id string) (*sandbox, error) {
		sb, err := d.api.sandbox(ctx, id)
		if isNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if claimed := d.claims(sb); !live(sb) || claimed == "" || name != "" && claimed != name {
			return nil, nil
		}
		return &sb, nil
	})
	slices.SortFunc(all, func(a, b sandbox) int {
		if older(a, b) {
			return -1
		}
		return 1
	})
	return all, err
}

func mapKeys(m map[string]bool) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// readers is how many reads of a listing run at once.
const readers = 8

// each reads every id, some at once, and returns what read answers that is
// not nil, or the first error.
func each[T any](ctx context.Context, ids []string, read func(context.Context, string) (*T, error)) ([]T, error) {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		out  []T
		fail error
		gate = make(chan struct{}, readers)
	)
	for _, id := range ids {
		wg.Go(func() {
			gate <- struct{}{}
			defer func() { <-gate }()
			got, err := read(ctx, id)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && fail == nil {
				fail = err
			}
			if got != nil {
				out = append(out, *got)
			}
		})
	}
	wg.Wait()
	if fail != nil {
		return nil, fail
	}
	return out, nil
}

// sandboxOf is the sandbox that is the VM now, read by its ID, or not found.
func (d *Driver) sandboxOf(ctx context.Context, inst machine.Instance) (sandbox, error) {
	all, err := d.everySandbox(ctx, inst.Name)
	if err != nil {
		return sandbox{}, err
	}
	if sb, ok := d.vms(all)[inst.Name]; ok {
		return sb, nil
	}
	if inst.ID != "" {
		// A search that does not list it yet: one just made.
		sb, err := d.api.sandbox(ctx, inst.ID)
		if err == nil && live(sb) && d.nameOf(sb) == inst.Name {
			return sb, nil
		}
		if err != nil && !isNotFound(err) {
			return sandbox{}, err
		}
	}
	return sandbox{}, &apiError{Status: http.StatusNotFound, Message: fmt.Sprintf("VM %s is gone", inst.Name)}
}

// found is err with a VM Daytona no longer has as machine.ErrNotFound.
func found(name string, err error) error {
	if isNotFound(err) {
		return fmt.Errorf("daytona: VM %s: %w", name, machine.ErrNotFound)
	}
	return err
}

// instance is a VM as its sandbox reports it, but for its fence.
func (d *Driver) instance(name string, sb sandbox) machine.Instance {
	return machine.Instance{
		ID: sb.ID, Name: name, Pool: d.pool, From: sb.Labels[labelFrom], GuestOS: machine.Linux,
		CPUs: cpusOf(sb), Memory: sb.MemoryMiB << 20, Created: sb.Created,
	}
}

// cpusOf is a sandbox's vCPUs: Daytona counts cores, each two of them.
func cpusOf(sb sandbox) int { return int(sb.Cores * 2) }

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if machine.ValidateName(name) != nil {
		return machine.Instance{}, fmt.Errorf("VM %q: %w", name, machine.ErrNotFound)
	}
	all, err := d.instances(ctx, name)
	if err != nil {
		return machine.Instance{}, err
	}
	if len(all) == 0 {
		return machine.Instance{}, fmt.Errorf("VM %q: %w", name, machine.ErrNotFound)
	}
	return all[0], nil
}

func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	return d.instances(ctx, "")
}

func (d *Driver) instances(ctx context.Context, name string) ([]machine.Instance, error) {
	all, err := d.everySandbox(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("daytona: list sandboxes: %w", err)
	}
	insts := map[string]machine.Instance{}
	var ids []string
	for n, sb := range d.vms(all) {
		insts[sb.ID] = d.instance(n, sb)
		ids = append(ids, sb.ID)
	}
	out, err := each(ctx, ids, func(ctx context.Context, id string) (*machine.Instance, error) {
		p, err := d.api.network(ctx, id)
		if isNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		inst := insts[id]
		inst.Egress = fenceOf(p)
		return &inst, nil
	})
	if err != nil {
		return nil, fmt.Errorf("daytona: read the pool's fences: %w", err)
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// checkSpec refuses what the driver can't make, before anything is asked of
// Daytona.
func (d *Driver) checkSpec(spec machine.InstanceSpec) error {
	if err := machine.ValidateName(spec.Name); err != nil {
		return err
	}
	caps := d.Capabilities()
	switch {
	case len(d.sandboxName(spec.Name)) > nameLimit:
		return fmt.Errorf("daytona: VM name %q is too long beside its pool %q: the sandbox would be named %s, and Daytona takes %d characters", spec.Name, d.pool, d.sandboxName(spec.Name), nameLimit)
	case spec.Start != nil && spec.Start.GUI:
		return fmt.Errorf("daytona: a window on the guest's display: %w", machine.ErrUnsupported)
	case spec.Bare:
		return fmt.Errorf("daytona: a bare VM: what a guest can learn of the account was not shown to be nothing: %w", machine.ErrUnsupported)
	case len(spec.Forwards) > 0:
		return fmt.Errorf("daytona: forwards: %w", machine.ErrUnsupported)
	case len(spec.Networks) > 0:
		return fmt.Errorf("daytona: networks: %w", machine.ErrUnsupported)
	case spec.From != nil && machine.OtherPool(spec.From.Pool, d.pool):
		return fmt.Errorf("daytona: a VM from another pool's (%s): %w", spec.From.Pool, machine.ErrUnsupported)
	case spec.From != nil && spec.From.GuestOS != "" && spec.From.GuestOS != machine.Linux:
		return fmt.Errorf("daytona: VM %s is %s, and daytona's are linux: %w", spec.From.Name, spec.From.GuestOS, machine.ErrUnsupported)
	case !caps.Fences(spec.Egress):
		return fmt.Errorf("daytona: a fence of %+v: %w", *spec.Egress, machine.ErrUnsupported)
	}
	if err := spec.URLs.Check(caps.URLs); err != nil {
		return fmt.Errorf("daytona: %w", err)
	}
	return checkURLs(spec.URLs)
}

// Create makes a sandbox of the base, or forks the one From names, and fences
// it. It is stopped when Create returns, unless spec.Start asks otherwise. A
// create that fails removes what it made.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if err := d.checkSpec(spec); err != nil {
		return machine.Instance{}, err
	}
	rules, err := rulesOf(spec.Egress)
	if err != nil {
		return machine.Instance{}, err
	}
	if _, err := d.sandboxOf(ctx, machine.Instance{Name: spec.Name}); err == nil {
		return machine.Instance{}, fmt.Errorf("daytona: a VM named %q: %w", spec.Name, machine.ErrExists)
	} else if !isNotFound(err) {
		return machine.Instance{}, err
	}
	made := &made{d: d}
	sb, err := d.make(ctx, spec, rules, made)
	if err != nil {
		if left := made.undo(); left != nil {
			return machine.Instance{}, fmt.Errorf("%w; and what was made for %q is left: %w", err, spec.Name, left)
		}
		return machine.Instance{}, err
	}
	inst := d.instance(spec.Name, sb)
	p, err := d.api.network(ctx, sb.ID)
	if err == nil {
		inst.Egress = fenceOf(p)
		return inst, nil
	}
	if left := made.undo(); left != nil {
		err = fmt.Errorf("%w; and what was made for %q is left: %w", err, spec.Name, left)
	}
	return machine.Instance{}, err
}

// made is what a create has made, to remove if it fails.
type made struct {
	d              *Driver
	sandbox, image string
}

func (m *made) undo() error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanLimit)
	defer cancel()
	if m.sandbox != "" {
		if err := m.d.remove(ctx, m.sandbox); err != nil {
			return fmt.Errorf("sandbox %s: %w", m.sandbox, err)
		}
	}
	if m.image != "" {
		return m.d.removeImage(ctx, m.image)
	}
	return nil
}

func (d *Driver) make(ctx context.Context, spec machine.InstanceSpec, rules networkRules, made *made) (sandbox, error) {
	labels := map[string]string{labelPool: d.pool, labelInstance: spec.Name}
	if urlOff(spec.URLs) {
		labels[labelURL] = "off"
	}
	var sb sandbox
	var err error
	if spec.From == nil {
		sb, err = d.makeFresh(ctx, spec, labels, made)
	} else {
		sb, err = d.makeCopy(ctx, spec, labels, made)
	}
	if err != nil {
		return sb, err
	}
	// Two creates of a name both found it free: the older sandbox is the
	// VM, and the other's create gives way.
	all, err := d.everySandbox(ctx, spec.Name)
	if err != nil {
		return sb, err
	}
	if vm, ok := d.vms(all)[spec.Name]; ok && vm.ID != sb.ID {
		return sb, fmt.Errorf("daytona: a VM named %q: %w", spec.Name, machine.ErrExists)
	}
	if spec.From == nil {
		// Before the fence, which may close the mirror apt reads. Nothing of
		// the image's runs yet but what this does: Daytona's init starts none
		// of it.
		if err := d.api.toolbox(sb).ensureSystemd(ctx, spec.Name); err != nil {
			return sb, err
		}
	}
	// A fork keeps its source's rules, so a copy with no fence has them
	// cleared.
	if _, err := d.fence(ctx, sb.ID, rules); err != nil {
		return sb, fmt.Errorf("daytona: fence %s: %w", spec.Name, err)
	}
	if spec.Start != nil {
		if _, err := d.run(ctx, spec.Name, sb.ID, *spec.Start); err != nil {
			return sb, err
		}
	} else if err := d.stopAndWait(ctx, sb.ID, spec.Name); err != nil {
		return sb, err
	}
	return d.api.sandbox(ctx, sb.ID)
}

// makeFresh makes a running sandbox of the driver's base.
func (d *Driver) makeFresh(ctx context.Context, spec machine.InstanceSpec, labels map[string]string, made *made) (sandbox, error) {
	cpus, memory := spec.CPUs, spec.Memory
	if cpus == 0 {
		cpus = defaultCPUs
	}
	if memory == 0 {
		memory = defaultMemory
	}
	imageID := d.base
	if d.base != "" && !strings.HasPrefix(d.base, "img_") {
		region, err := d.imageRegion(ctx)
		if err != nil {
			return sandbox{}, err
		}
		imageID, err = d.api.importImage(ctx, d.base, region, func(id string) { made.image = id })
		if err != nil {
			return sandbox{}, fmt.Errorf("daytona: the base %q: %w", d.base, err)
		}
		labels[labelImage] = imageID
	}
	cores := float64(cpus) / 2
	sb, err := d.api.create(ctx, createSandbox{
		Name: d.sandboxName(spec.Name), Image: imageID, RegionID: d.api.region, Labels: labels, User: "root", Persistent: true,
		CPU: cores, CoresMax: cores, MemoryMiB: memory >> 20, MemoryMaxMiB: memory >> 20, Lifecycle: lifecyclePolicy(),
	})
	if err != nil {
		return sb, fmt.Errorf("daytona: create %s: %w", spec.Name, err)
	}
	made.sandbox = sb.ID
	return d.waitFor(ctx, sb.ID, is("running"))
}

// makeCopy forks the disk of the stopped sandbox From names. The fork is
// stopped, of its source's size and with its source's rules, and has no
// label until it is given them.
func (d *Driver) makeCopy(ctx context.Context, spec machine.InstanceSpec, labels map[string]string, made *made) (sandbox, error) {
	src, err := d.sandboxOf(ctx, *spec.From)
	if err != nil {
		return src, found(spec.From.Name, err)
	}
	if src.Status == "stopping" {
		if src, err = d.settled(ctx, src.ID); err != nil {
			return src, err
		}
	}
	switch {
	case src.Status != "stopped":
		return src, fmt.Errorf("daytona: a VM is made from a stopped one; %s is %s", spec.From.Name, src.Status)
	case spec.CPUs != 0 && spec.CPUs != cpusOf(src), spec.Memory != 0 && spec.Memory>>20 != src.MemoryMiB:
		return src, fmt.Errorf("daytona: a VM made from %s has its size, %d CPUs and %d MiB: %w", spec.From.Name, cpusOf(src), src.MemoryMiB, machine.ErrUnsupported)
	}
	labels[labelFrom] = spec.From.Name
	if img := src.Labels[labelImage]; img != "" {
		labels[labelImage] = img
	}
	sb, err := d.api.fork(ctx, src.ID, d.sandboxName(spec.Name))
	if err != nil {
		return sb, fmt.Errorf("daytona: copy %s: %w", spec.From.Name, err)
	}
	made.sandbox = sb.ID
	if err := d.api.setLabels(ctx, sb.ID, labels); err != nil {
		return sb, fmt.Errorf("daytona: label %s: %w", spec.Name, err)
	}
	return d.waitFor(ctx, sb.ID, is("stopped"))
}

// imageRegion is where an image is imported to: the region new VMs are made
// in, or the first place in it, since Daytona imports none to a group of
// places. A sandbox boots an image from any.
func (d *Driver) imageRegion(ctx context.Context) (string, error) {
	regions, err := d.api.regions(ctx)
	if err != nil {
		return "", err
	}
	groups := map[string]bool{}
	for _, r := range regions {
		for _, p := range r.Parents {
			groups[p] = true
		}
	}
	for _, r := range regions {
		if r.Available && !groups[r.ID] && (r.ID == d.api.region || slices.Contains(r.Parents, d.api.region)) {
			return r.ID, nil
		}
	}
	return "", fmt.Errorf("daytona: region %q has no place to import an image to", d.api.region)
}

// Destroy deletes the VM's sandbox, running or not, and any other that
// claims its name, the VM's own last, then the image the driver imported for
// it, once no other VM uses it. A fork outlives its source, so none is in
// use.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	all, err := d.everySandbox(ctx, inst.Name)
	if err != nil {
		return fmt.Errorf("daytona: %s: %w", inst.Name, err)
	}
	if len(all) == 0 {
		if sb, err := d.sandboxOf(ctx, inst); err == nil {
			all = []sandbox{sb}
		} else if !isNotFound(err) {
			return fmt.Errorf("daytona: %s: %w", inst.Name, err)
		}
	}
	// The VM is the oldest: last, so a destroy that fails leaves it to be
	// found again.
	slices.Reverse(all)
	images := map[string]bool{}
	for _, sb := range all {
		if err := d.remove(ctx, sb.ID); err != nil {
			return fmt.Errorf("daytona: %s: %w", inst.Name, err)
		}
		if img := sb.Labels[labelImage]; img != "" {
			images[img] = true
		}
	}
	for img := range images {
		// One left expires by itself within imageLife of its last use.
		if err := d.removeImage(ctx, img); err != nil {
			return fmt.Errorf("daytona: %s is destroyed, but the image imported for it is left, until Daytona expires it: %w", inst.Name, err)
		}
	}
	return nil
}

// remove deletes a sandbox and waits until Daytona has. Its signed URLs and
// toolbox tokens open nothing from then on.
func (d *Driver) remove(ctx context.Context, id string) error {
	if err := d.api.deleteSandbox(ctx, id); err != nil {
		return fmt.Errorf("delete sandbox %s: %w", id, err)
	}
	// "deleting" for a second or so, and not broken: it is what was asked.
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		switch {
		case isNotFound(err), err == nil && sb.Status == "deleted":
			return nil
		case err != nil:
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sandbox %s is still %s after its delete: %w", id, sb.Status, ctx.Err())
		case <-time.After(pollEvery):
		}
	}
}

// removeImage deletes an image the driver imported, unless a sandbox still
// uses it.
func (d *Driver) removeImage(ctx context.Context, id string) error {
	for try := 1; ; try++ {
		err := d.api.deleteImage(ctx, id)
		switch {
		case err == nil:
			return nil
		case codeOf(err) == "SANDBOX_TRANSITION_IN_PROGRESS" && try < 10:
			// The last sandbox of it is still being deleted.
		case isConflict(err):
			return nil
		default:
			return fmt.Errorf("delete image %s: %w", id, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// run starts or resumes a sandbox, gives its session its whole life again,
// and has systemd run in it, under its fence. One it started and could not
// bring up is stopped again.
func (d *Driver) run(ctx context.Context, name, id string, opts machine.BootOptions) (machine.Machine, error) {
	was, err := d.settled(ctx, id)
	if err != nil {
		return nil, err
	}
	sb, err := d.transition(ctx, id, "running", func(status string) string {
		switch status {
		case "stopped", "failed", "lost":
			return "start"
		case "paused":
			return "resume"
		}
		return ""
	})
	if err != nil {
		return nil, fmt.Errorf("daytona: start %s: %w", name, err)
	}
	m := d.newMachine(sb, name)
	if err = d.api.setLifecycle(ctx, id); err != nil {
		err = fmt.Errorf("daytona: give %s's session its whole life: %w", name, err)
	} else {
		err = d.bootGuest(ctx, m)
	}
	if err != nil {
		if was.Status == "stopped" {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanLimit)
			defer cancel()
			_ = d.stopAndWait(stopCtx, id, name)
		}
		return nil, err
	}
	if opts.Console != nil {
		fmt.Fprintf(opts.Console, "daytona: %s (%s) is running\n", name, sb.ID)
	}
	return m, nil
}

// bootGuest has systemd run in a running sandbox, unless it does, and waits
// until guest operations answer. Nothing of the image's runs before Daytona
// says the guest is held to its fence.
func (d *Driver) bootGuest(ctx context.Context, m *guestMachine) error {
	if err := d.waitFenced(ctx, m.id); err != nil {
		return err
	}
	if err := m.box.launch(ctx, m.name); err != nil {
		return fmt.Errorf("daytona: start systemd in %s: %w", m.name, err)
	}
	return m.waitLaunched(ctx)
}

// Start boots a stopped VM, or resumes a paused one with its memory.
func (d *Driver) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("daytona: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, found(inst.Name, err)
	}
	return d.run(ctx, inst.Name, sb.ID, opts)
}

// Boot is Start, since Daytona runs the sandbox, but for a paused one, which
// is machine.ErrPaused: it is held, and Start resumes it.
func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if opts.GUI {
		return nil, fmt.Errorf("daytona: a window on the guest's display: %w", machine.ErrUnsupported)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return nil, found(inst.Name, err)
	}
	if sb.Status == "paused" || sb.Status == "pausing" {
		return nil, fmt.Errorf("daytona: %s is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	}
	return d.run(ctx, inst.Name, sb.ID, opts)
}

// State is the sandbox's, read without waking it. One on its way to running
// is running: a start was taken, and nothing undoes it.
func (d *Driver) State(ctx context.Context, inst machine.Instance) (machine.State, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case isNotFound(err):
		return machine.StateStopped, nil
	case err != nil:
		return "", err
	}
	return stateOf(sb), nil
}

func stateOf(sb sandbox) machine.State {
	switch {
	case sb.Status == "running", starting(sb):
		return machine.StateRunning
	case sb.Status == "paused", sb.Status == "pausing":
		return machine.StatePaused
	}
	return machine.StateStopped
}

// Attach is the running sandbox's machine. A paused one is left paused.
func (d *Driver) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	sb, err := d.sandboxOf(ctx, inst)
	switch {
	case isNotFound(err):
		return nil, fmt.Errorf("daytona: %s is gone: %w", inst.Name, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	}
	switch stateOf(sb) {
	case machine.StateRunning:
		return d.newMachine(sb, inst.Name), nil
	case machine.StatePaused:
		return nil, fmt.Errorf("daytona: %s is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	}
	return nil, fmt.Errorf("daytona: %s is %s: %w", inst.Name, sb.Status, machine.ErrNotRunning)
}

// Commit revokes the stopped sandbox's signed URLs and keeps its disk for
// forks. A URL wakes no stopped sandbox, but a committed VM has no service.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Instance{}, found(inst.Name, err)
	}
	if sb.Status == "stopping" {
		if sb, err = d.settled(ctx, sb.ID); err != nil {
			return machine.Instance{}, err
		}
	}
	if sb.Status != "stopped" {
		return machine.Instance{}, fmt.Errorf("daytona: commit needs a stopped VM; %s is %s", inst.Name, sb.Status)
	}
	if err := d.api.revokeURLs(ctx, sb.ID); err != nil {
		return machine.Instance{}, fmt.Errorf("daytona: revoke %s's URLs: %w", inst.Name, err)
	}
	return d.Instance(ctx, inst.Name)
}

// Upgrade is refused: the workspace is on the root it would replace.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("daytona: replacing the root would discard the workspace; rebuild it in place: %w", machine.ErrUnsupported)
}

// IssueKey can't: Daytona makes an API key only for a person signed in to its
// dashboard, never for a key.
func (*Driver) IssueKey(context.Context, machine.IssueRequest) (machine.Key, error) {
	return machine.Key{}, fmt.Errorf("daytona: a Daytona API key can't make another: %w", machine.ErrCannotIssue)
}

// IssuedKeys is none.
func (*Driver) IssuedKeys(context.Context, string) ([]machine.Key, error) { return nil, nil }

// RevokeKey has issued nothing to revoke.
func (*Driver) RevokeKey(context.Context, machine.Key) error {
	return fmt.Errorf("daytona: it issues no keys: %w", machine.ErrCannotIssue)
}

// Reach is unsupported: the driver holds no pool's member
// (Capabilities.Members).
func (*Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("daytona: a pool's host: %w", machine.ErrUnsupported)
}
