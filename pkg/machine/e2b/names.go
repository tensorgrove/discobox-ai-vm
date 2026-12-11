package e2b

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM's sandbox carries its pool and name as metadata, which E2B filters
// a listing by. E2B keeps no metadata or name unique, so the oldest
// sandbox of a name, by labelCreated, is the VM.
const (
	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	// labelFrom is the committed VM a VM was made from.
	labelFrom = "ai.discobox.vm.from"
	// labelCreated is when the driver made the sandbox (RFC 3339): E2B's
	// startedAt moves with every start.
	labelCreated = "ai.discobox.vm.created"
)

// poolLabels are the metadata a listing of the pool's sandboxes filters
// by, a name's alone when name is not empty.
func (d *Driver) poolLabels(name string) map[string]string {
	l := map[string]string{labelPool: d.pool}
	if name != "" {
		l[labelInstance] = name
	}
	return l
}

// labels are a new sandbox's metadata.
func (d *Driver) labels(name, from string) map[string]string {
	l := d.poolLabels(name)
	l[labelCreated] = time.Now().UTC().Format(time.RFC3339Nano)
	if from != "" {
		l[labelFrom] = from
	}
	return l
}

// snapshotPrefix begins every snapshot name of the driver's: a committed
// VM's snapshot is dvm-<pool>--<name>. Neither a pool nor a VM name holds
// "--", so the name parses back.
const snapshotPrefix = "dvm-"

func (d *Driver) snapshotName(name string) string {
	return snapshotPrefix + d.pool + "--" + name
}

// snapshotOf is the VM name of a snapshot name of the pool's, if it is
// one.
func (d *Driver) snapshotOf(alias string) (string, bool) {
	return strings.CutPrefix(alias, snapshotPrefix+d.pool+"--")
}

// listed is the sandboxes with labels, from two listings in a row merged:
// E2B's listing flaps, missing a sandbox it listed a moment before (Dec 11,
// 2026), and a VM a lookup or a delete misses once is a VM lost or left.
func (d *Driver) listed(ctx context.Context, labels map[string]string) ([]sandbox, error) {
	first, err := d.api.sandboxes(ctx, labels)
	if err != nil {
		return nil, err
	}
	second, err := d.api.sandboxes(ctx, labels)
	if err != nil {
		return nil, err
	}
	for _, sb := range second {
		if !slices.ContainsFunc(first, func(o sandbox) bool { return o.ID == sb.ID }) {
			first = append(first, sb)
		}
	}
	return first, nil
}

// validName reports whether name is one a VM of the driver's can have.
func validName(name string) bool { return machine.ValidateName(name) == nil }
