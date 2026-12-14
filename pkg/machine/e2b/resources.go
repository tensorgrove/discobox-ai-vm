package e2b

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// PoolResources lists all the pool has at E2B: its sandboxes, and the
// snapshots of its commits, those of a VM that is gone among them.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	sandboxes, err := d.api.sandboxes(ctx, d.meta(""))
	if err != nil {
		return nil, fmt.Errorf("e2b: list sandboxes: %w", err)
	}
	var out []machine.PoolResource
	for _, sb := range sandboxes {
		if name := d.ours(sb); name != "" {
			out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.ID, Name: name, ProviderName: sb.ID, Status: sb.State})
		}
	}
	snapshots, err := d.api.snapshots(ctx, d.snapshotPrefix(""))
	if err != nil {
		return nil, fmt.Errorf("e2b: list snapshots: %w", err)
	}
	for _, s := range snapshots {
		if name, _, _, ok := d.snapshotOf(s); ok {
			out = append(out, machine.PoolResource{Kind: machine.ResourceSnapshot, ID: s.ID, Name: name, ProviderName: s.name()})
		}
	}
	return out, nil
}
