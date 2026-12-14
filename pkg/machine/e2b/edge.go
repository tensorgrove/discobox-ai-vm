package e2b

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// What the driver holds at E2B's edge, outside the guest: the fence, which
// the guest's root cannot loosen, and whether its ports have public URLs.

const everywhere = "0.0.0.0/0"

// namesAt is the address the guest's /etc/hosts gives every name a fence
// allows (prepareScript). Any will do: for an allowed name E2B connects by
// the name a request gives, whatever address it was sent to (Dec 14, 2026).
// This one is a documentation address (TEST-NET-3), so it is no host's.
const namesAt = "203.0.113.1"

// withFence is n with the egress rules of a fence; nil is none.
//
// The rules allow no DNS server. Left to itself, E2B opens its resolver,
// 8.8.8.8, on every port to a fence that allows a name: its HTTPS answered
// under a list that did not have it (Dec 14, 2026). So no name resolves
// beyond the guest, and those allowed are in its /etc/hosts.
func (n network) withFence(e *machine.Egress) network {
	if e == nil {
		return n
	}
	n.AllowOut = slices.Clone(e.Allow)
	n.DenyOut = []string{everywhere}
	n.DNSServers = &[]string{}
	return n
}

// fence is the fence a sandbox's network holds, nil for none.
func (n network) fence() *machine.Egress {
	if !slices.Contains(n.DenyOut, everywhere) {
		return nil
	}
	return &machine.Egress{Allow: slices.Clone(n.AllowOut)}
}

// holds reports whether the network is fenced as e asks, and no looser.
func (n network) holds(e *machine.Egress) bool {
	got := n.fence()
	if e == nil || got == nil {
		return e == nil && got == nil
	}
	named := len(fenceNames(e)) > 0
	return slices.Equal(got.Allow, e.Allow) && (!named || n.DNSServers != nil && len(*n.DNSServers) == 0)
}

var hostForm = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?(\.[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?)+$`)

// checkFence refuses a fence the driver can't hold, or can't make work:
// E2B's rules take IPv4 alone, and no name under a wildcard would resolve.
func checkFence(e *machine.Egress) error {
	if e == nil {
		return nil
	}
	for _, a := range e.Allow {
		if p, err := netip.ParsePrefix(a); err == nil {
			if !p.Addr().Is4() {
				return fmt.Errorf("e2b: a fence that allows %s: E2B's rules allow IPv4 alone: %w", a, machine.ErrUnsupported)
			}
			if p.Masked() != p {
				return fmt.Errorf("e2b: a fence that allows %s: a range has no host bits set (%s)", a, p.Masked())
			}
			continue
		}
		if ip, err := netip.ParseAddr(a); err == nil {
			if !ip.Is4() {
				return fmt.Errorf("e2b: a fence that allows %s: E2B's rules allow IPv4 alone: %w", a, machine.ErrUnsupported)
			}
			continue
		}
		if strings.Contains(a, "*") {
			return fmt.Errorf("e2b: a fence that allows %s: a fenced guest resolves only the names its fence lists, so list each host: %w", a, machine.ErrUnsupported)
		}
		if !hostForm.MatchString(a) {
			return fmt.Errorf("e2b: a fence that allows %q: not a host name in lower case, an IPv4 address, or an IPv4 range", a)
		}
	}
	return nil
}

// fenceNames are the host names a fence allows.
func fenceNames(e *machine.Egress) []string {
	if e == nil {
		return nil
	}
	var names []string
	for _, a := range e.Allow {
		if hostForm.MatchString(a) && !isAddress(a) {
			names = append(names, a)
		}
	}
	return names
}

func isAddress(a string) bool {
	_, err := netip.ParseAddr(a)
	_, perr := netip.ParsePrefix(a)
	return err == nil || perr == nil
}

// SetEgress replaces a running VM's fence in place: E2B's rules, read back,
// and then the names the guest resolves. E2B takes rules for a running
// sandbox alone. Its public URLs are not among what is replaced.
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("e2b: a fence that closes DNS: %w", machine.ErrUnsupported)
	}
	if err := checkFence(&egress); err != nil {
		return machine.Egress{}, err
	}
	sb, err := d.running(ctx, inst)
	if err != nil {
		return machine.Egress{}, err
	}
	if err := d.api.setNetwork(ctx, sb.ID, network{}.withFence(&egress)); err != nil {
		return machine.Egress{}, fmt.Errorf("e2b: fence %s: %w", inst.Name, err)
	}
	now, err := d.api.sandbox(ctx, sb.ID)
	if err != nil {
		return machine.Egress{}, fmt.Errorf("e2b: fence %s: read it back: %w", inst.Name, err)
	}
	if !now.Network.holds(&egress) {
		return machine.Egress{}, fmt.Errorf("e2b: fence %s: E2B holds %+v, not %+v", inst.Name, now.Network.fence(), egress)
	}
	if err := d.api.prepare(ctx, now, "", &egress); err != nil {
		return machine.Egress{}, fmt.Errorf("e2b: %s is fenced, and the names it allows may not resolve: %w", inst.Name, err)
	}
	return *now.Network.fence(), nil
}

// public is whether a VM asked for with r has public URLs. E2B has one
// setting for every port of a sandbox and everyone who reaches it, so the
// ingress URL and the pool URL are one, and asking strictly for one without
// the other is refused.
func public(r machine.URLRequests) (bool, error) {
	in, pool := r.Ingress, r.Pool
	if in.Strict && pool.Strict && in.Mode != pool.Mode {
		return false, fmt.Errorf("e2b: a VM's ingress URL and its pool URL are one, so one can't be on and the other off: %w", machine.ErrUnsupported)
	}
	for _, asked := range []machine.URLRequest{strictly(in), strictly(pool), in, pool} {
		if asked.Mode != machine.URLDefault {
			return asked.Mode == machine.URLOn, nil
		}
	}
	return true, nil
}

func strictly(r machine.URLRequest) machine.URLRequest {
	if r.Strict {
		return r
	}
	return machine.URLRequest{}
}

// Listen is guest.ServicePort on every address of the guest's: a port
// listened to on its loopback alone has no URL (newNetwork).
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// Service is the VM's public URL, for its caller and its peers alike, which
// stays the same for the sandbox's life, or none where it was asked off.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("e2b: %s's service: %w", inst.Name, err)
	}
	if sb.Network.AllowPublic == nil || !*sb.Network.AllowPublic {
		return machine.Service{}, nil
	}
	u := fmt.Sprintf("https://%d-%s.%s", guest.ServicePort, sb.ID, d.api.domain)
	return machine.Service{IngressURL: u, PoolURL: u}, nil
}

// RevokeCredential is unsupported: the URLs take no credential. E2B has one
// token for a sandbox's life, and none to mint per call.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("e2b: its URLs take no credential: %w", machine.ErrUnsupported)
}

// Reach is unsupported: the driver holds no pool's boundary.
func (*Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("e2b: a pool with a host: %w", machine.ErrUnsupported)
}
