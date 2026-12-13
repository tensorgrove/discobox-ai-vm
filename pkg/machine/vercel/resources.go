package vercel

import (
	"context"

	"github.com/discobox-ai/vm/pkg/machine"
)

// PoolResources lists the pool's sandboxes: every VM, a committed one
// included (a committed VM is its stopped sandbox). A sandbox's snapshot
// goes with it, so it is not listed apart.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	sandboxes, err := d.listed(ctx)
	if err != nil {
		return nil, err
	}
	var out []machine.PoolResource
	for _, sb := range sandboxes {
		out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.Name,
			Name: sb.Tags[tagInstance], ProviderName: sb.Name, Status: sb.Status})
	}
	return out, nil
}
