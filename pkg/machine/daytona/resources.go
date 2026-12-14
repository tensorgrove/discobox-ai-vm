package daytona

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// PoolResources lists every sandbox of the pool: each VM's, a second one of a
// VM's name that a create which lost has yet to remove, and a fork whose
// create was killed before it was labeled.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	all, err := d.everySandbox(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("daytona: list the pool's sandboxes: %w", err)
	}
	var out []machine.PoolResource
	for _, sb := range all {
		out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.ID, Name: d.claims(sb), ProviderName: sb.Name, Status: sb.Status})
	}
	return out, nil
}
