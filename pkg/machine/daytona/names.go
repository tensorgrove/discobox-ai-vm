package daytona

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM is the live sandbox its labels name: its pool's and its own. The
// sandbox is also named dvm-<pool>--<name>, for a person reading the
// dashboard and to find a fork whose create was killed before it was
// labeled. Daytona lets two sandboxes have one name, so the name is never
// what a VM is found by. Nothing else is kept: Daytona holds every fact the
// driver reports.
const (
	namePrefix = "dvm-"
	// nameLimit is the longest sandbox name Daytona takes (Dec 13, 2026).
	nameLimit = 128

	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	// labelFrom is the committed VM a fork was made from.
	labelFrom = "ai.discobox.vm.from"
	// labelURL is "off" on a VM asked for with no URL.
	labelURL = "ai.discobox.vm.url"
	// labelImage is the image the driver imported for a VM, carried by its
	// forks, which use it too: the last one destroyed has it deleted.
	labelImage = "ai.discobox.vm.image"
)

func (d *Driver) sandboxName(name string) string {
	return machine.ResourcePrefix(namePrefix, d.pool) + name
}

// byLabels is a search's filter for the sandboxes that carry labels.
func byLabels(labels map[string]string) url.Values {
	raw, err := json.Marshal(labels)
	if err != nil {
		panic(fmt.Sprintf("daytona: labels: %v", err))
	}
	return url.Values{"labels": {string(raw)}}
}

// filter finds the sandboxes of a VM, or with name "" of the pool.
func (d *Driver) filter(name string) url.Values {
	labels := map[string]string{labelPool: d.pool}
	if name != "" {
		labels[labelInstance] = name
	}
	return byLabels(labels)
}

// live is a sandbox not deleted, nor being deleted.
func live(sb sandbox) bool { return sb.Status != "deleted" && sb.Status != "deleting" }

// nameOf is the VM of the pool a sandbox is, or "".
func (d *Driver) nameOf(sb sandbox) string {
	name := sb.Labels[labelInstance]
	if sb.Labels[labelPool] != d.pool || machine.ValidateName(name) != nil {
		return ""
	}
	return name
}

// claims is the VM of the pool a sandbox is, or, for one with no label, the
// VM a create was making it as: its name's. It is "" for any other.
func (d *Driver) claims(sb sandbox) string {
	if len(sb.Labels) > 0 {
		return d.nameOf(sb)
	}
	name, ok := strings.CutPrefix(sb.Name, d.sandboxName(""))
	if !ok || machine.ValidateName(name) != nil {
		return ""
	}
	return name
}

// vms picks the sandbox that is each VM from those listed: of the live ones
// labeled for it, the oldest.
func (d *Driver) vms(all []sandbox) map[string]sandbox {
	vms := map[string]sandbox{}
	for _, sb := range all {
		name := d.nameOf(sb)
		if name == "" || !live(sb) {
			continue
		}
		if cur, ok := vms[name]; !ok || older(sb, cur) {
			vms[name] = sb
		}
	}
	return vms
}

// older reports whether a was made before b, or with b and an ID before it.
func older(a, b sandbox) bool {
	if c := a.Created.Compare(b.Created); c != 0 {
		return c < 0
	}
	return a.ID < b.ID
}
