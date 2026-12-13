package vercel

import (
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM is the sandbox of its name, dvm-<region>-<pool>--<name>, which Vercel
// keeps unique in the project, so a VM is read by name and two creates of
// one name make one sandbox. Its tags say it is the pool's: a sandbox of the
// name without them is someone else's, and is never read as the VM or
// removed. A region has no hyphen, so no two pools share a prefix.

const (
	namePrefix = "dvm-"
	// maxSandboxName is the longest name Vercel's API document gives a
	// sandbox.
	maxSandboxName = 128
)

// The tags of a VM's sandbox. Vercel takes five, and filters a listing by
// one, so the region and the pool are one tag.
const (
	// tagPool is <region>/<pool>.
	tagPool     = "ai.discobox.vm.pool"
	tagInstance = "ai.discobox.vm.instance"
	// tagFrom is the committed VM it was created from.
	tagFrom = "ai.discobox.vm.from"
	// tagCreate is new for each create, so a create that was not answered
	// knows the sandbox it made from another's.
	tagCreate = "ai.discobox.vm.create"
)

// sandboxName is the sandbox of a VM.
func (d *Driver) sandboxName(name string) string {
	return machine.ResourcePrefix(namePrefix+d.region+"-", d.pool) + name
}

// checkName refuses a VM name whose sandbox's name would be longer than
// Vercel takes.
func (d *Driver) checkName(name string) error {
	if n := len(d.sandboxName(name)); n > maxSandboxName {
		return fmt.Errorf("vercel: VM name %q is too long for pool %s: its sandbox's name would be %d characters, at most %d", name, d.pool, n, maxSandboxName)
	}
	return nil
}

// poolTag is the value of tagPool of the pool's sandboxes.
func (d *Driver) poolTag() string { return d.region + "/" + d.pool }

// tags are the tags of the sandbox of a VM spec makes.
func (d *Driver) tags(spec machine.InstanceSpec) map[string]string {
	tags := map[string]string{tagPool: d.poolTag(), tagInstance: spec.Name, tagCreate: newCreateTag()}
	if spec.From != nil {
		tags[tagFrom] = spec.From.Name
	}
	return tags
}

// ours is a sandbox tagged as a VM of the pool's, in the region.
func (d *Driver) ours(sb sandbox) bool {
	return sb.Tags[tagPool] == d.poolTag() && machine.ValidateName(sb.Tags[tagInstance]) == nil && sb.Name == d.sandboxName(sb.Tags[tagInstance])
}
