package e2b

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM is the sandbox whose metadata names it: its pool's, its own name,
// the VM it was copied from, and when it was made, by the clock of the host
// that made it, which E2B keeps no record of once a sandbox has been started
// again. E2B keeps no metadata unique, so two creates at once can leave two
// sandboxes of a name until one gives way: the VM is the older (resolve).
const (
	metaPool     = "ai.discobox.vm.pool"
	metaInstance = "ai.discobox.vm.instance"
	metaFrom     = "ai.discobox.vm.from"
	metaCreated  = "ai.discobox.vm.created"
)

// A commit's snapshot is named dvm-<pool>--<name>--<sandbox>-<start>: the
// sandbox whose disk it is, and the start of the run it was taken in, in
// microseconds. A VM started since has another start, so a snapshot that is
// no longer its disk is never taken for it. E2B has taken names of 140
// characters, the longest there is (Dec 14, 2026).
const namePrefix = "dvm-"

func (d *Driver) meta(name string) map[string]string {
	m := map[string]string{metaPool: d.pool}
	if name != "" {
		m[metaInstance] = name
	}
	return m
}

// ours is the name of the pool's VM a sandbox is labeled as, or "".
func (d *Driver) ours(sb sandbox) string {
	name := sb.Metadata[metaInstance]
	if sb.Metadata[metaPool] != d.pool || machine.ValidateName(name) != nil {
		return ""
	}
	return name
}

func created(sb sandbox) time.Time {
	t, err := time.Parse(time.RFC3339Nano, sb.Metadata[metaCreated])
	if err != nil {
		return sb.Started
	}
	return t
}

// resolve picks the sandbox that is each VM of the pool: the oldest of its
// name, or of two as old the one whose ID sorts first.
func (d *Driver) resolve(all []sandbox) map[string]sandbox {
	vms := map[string]sandbox{}
	for _, sb := range all {
		name := d.ours(sb)
		if name == "" {
			continue
		}
		vm, ok := vms[name]
		if c := created(sb).Compare(created(vm)); !ok || c < 0 || c == 0 && sb.ID < vm.ID {
			vms[name] = sb
		}
	}
	return vms
}

// snapshotPrefix starts the names of a VM's snapshots; with no name, of the
// pool's. No name holds "--", so one VM's is never the start of another's.
func (d *Driver) snapshotPrefix(name string) string {
	p := machine.ResourcePrefix(namePrefix, d.pool)
	if name == "" {
		return p
	}
	return p + name + "--"
}

func (d *Driver) snapshotName(name string, sb sandbox) string {
	return fmt.Sprintf("%s%s-%d", d.snapshotPrefix(name), sb.ID, sb.Started.UnixMicro())
}

// snapshotOf takes a snapshot's name apart.
func (d *Driver) snapshotOf(s snapshotInfo) (name, sandboxID string, started time.Time, ok bool) {
	rest, found := strings.CutPrefix(s.name(), d.snapshotPrefix(""))
	name, run, cut := strings.Cut(rest, "--")
	i := strings.LastIndexByte(run, '-')
	if !found || !cut || i <= 0 || machine.ValidateName(name) != nil {
		return "", "", time.Time{}, false
	}
	us, err := strconv.ParseInt(run[i+1:], 10, 64)
	return name, run[:i], time.UnixMicro(us), err == nil
}

// sameStart is whether two readings of a start are of one: E2B gives a
// running sandbox's in nanoseconds and a paused one's in microseconds.
func sameStart(a, b time.Time) bool { return a.Sub(b).Abs() < time.Millisecond }

// committed is the snapshot that holds a stopped sandbox's disk as it is.
func (d *Driver) committed(all []snapshotInfo, sb sandbox) (snapshotInfo, bool) {
	i := slices.IndexFunc(all, func(s snapshotInfo) bool {
		_, id, started, ok := d.snapshotOf(s)
		return ok && id == sb.ID && sameStart(started, sb.Started)
	})
	if i < 0 {
		return snapshotInfo{}, false
	}
	return all[i], true
}
