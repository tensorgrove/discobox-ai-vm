package boat

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// What the driver holds at Boat's edge, outside the guest: the fence, which
// is Boat's network policy, and the URL of the VM's service.

const (
	modeOpen  = "open"
	modeDeny  = "deny"
	modeAllow = "allow"
	// inboundOpen lets the driver reach the guest's SSH server. Boat's
	// other mode, boat-only, closes it to all but a list of addresses, and
	// a key needs account.read to learn its own caller's.
	inboundOpen = "open"
	// maxAllow is the most entries a policy takes.
	maxAllow = 100
)

// policyOf is the network policy of an egress fence; nil is none.
func policyOf(e *machine.Egress) networkWrite {
	switch {
	case e == nil:
		return networkWrite{Mode: modeOpen, Inbound: inboundOpen}
	case len(e.Allow) == 0:
		return networkWrite{Mode: modeDeny, Inbound: inboundOpen}
	}
	return networkWrite{Mode: modeAllow, Allow: e.Allow, Inbound: inboundOpen}
}

// fenceOf is the fence a policy holds: nil where it limits nothing.
func fenceOf(n network) *machine.Egress {
	switch n.Mode {
	case modeDeny:
		return &machine.Egress{}
	case modeAllow:
		return &machine.Egress{Allow: n.Allow}
	}
	return nil
}

// sameFence reports whether two fences hold the same: the order of the
// hosts, their case and a trailing dot make no difference.
func sameFence(a, b *machine.Egress) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return slices.Equal(hosts(a), hosts(b))
}

func hosts(e *machine.Egress) []string {
	var out []string
	for _, h := range e.Allow {
		out = append(out, strings.ToLower(strings.TrimSuffix(h, ".")))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// checkFence refuses a fence Boat's policy can't hold: more than maxAllow
// entries, or an address that is not a public IPv4 one (its spec), and a
// range with host bits set.
func checkFence(e *machine.Egress) error {
	if e == nil {
		return nil
	}
	if len(e.Allow) > maxAllow {
		return fmt.Errorf("boat: a fence of %d hosts: Boat's policy takes at most %d: %w", len(e.Allow), maxAllow, machine.ErrUnsupported)
	}
	for _, a := range e.Allow {
		p, err := netip.ParsePrefix(a)
		if err != nil {
			ip, err := netip.ParseAddr(a)
			if err != nil {
				continue
			}
			p = netip.PrefixFrom(ip, ip.BitLen())
		}
		ip := p.Addr()
		switch {
		case !ip.Is4():
			return fmt.Errorf("boat: a fence that allows %s: the driver allows IPv4 addresses and ranges alone: %w", a, machine.ErrUnsupported)
		case p.Masked() != p:
			return fmt.Errorf("boat: a fence that allows %s: a range has no host bits set (%s)", a, p.Masked())
		case p.Bits() == 0 || ip.IsPrivate() || !ip.IsGlobalUnicast():
			return fmt.Errorf("boat: a fence that allows %s: Boat's policy allows public addresses and ranges alone: %w", a, machine.ErrUnsupported)
		}
	}
	return nil
}

// fenceLimit bounds a wait for Boat to enforce a fence, which took up to a
// second or two (Dec 13, 2026).
const fenceLimit = 2 * time.Minute

// waitFence waits until Boat says it enforces the fence of a running
// sandbox, and returns it as Boat holds it, which must be want.
func (d *Driver) waitFence(ctx context.Context, id string, want *machine.Egress) (*machine.Egress, error) {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		if err != nil {
			return nil, err
		}
		got := fenceOf(sb.Network)
		switch {
		case !sb.up() && !sb.settling():
			return nil, fmt.Errorf("the sandbox is %s, and enforces no fence: %w", sb.State, machine.ErrNotRunning)
		case !sameFence(got, want):
			return nil, fmt.Errorf("boat: Boat holds the policy %s %v, and was asked for %s", sb.Network.Mode, sb.Network.Allow, policyOf(want).Mode)
		case sb.Network.Status == "enforced", got == nil && sb.Network.Status == "none":
			return got, nil
		}
		if !sleep(ctx, d.poll) {
			return nil, fmt.Errorf("boat: the fence is still %q, not enforced: %w", sb.Network.Status, ctx.Err())
		}
	}
}

// SetEgress replaces a running VM's fence in place, and returns the one
// Boat says it enforces, once it is the one asked for. Nothing else of the
// sandbox changes. A stopped VM is ErrNotRunning: Boat enforces nothing on
// one, so no read could show the fence held.
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("boat: fence VM %s: %w", inst.Name, machine.ErrUnsupported)
	}
	if err := checkFence(&egress); err != nil {
		return machine.Egress{}, err
	}
	sb, up, err := d.running(ctx, inst)
	switch {
	case err != nil:
		return machine.Egress{}, err
	case inst.ID != "" && sb.ID != inst.ID:
		return machine.Egress{}, fmt.Errorf("boat: VM %s is no longer sandbox %s: %w", inst.Name, inst.ID, machine.ErrNotFound)
	case !up:
		return machine.Egress{}, fmt.Errorf("boat: VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	if err := d.api.setNetwork(ctx, sb.ID, policyOf(&egress)); err != nil {
		return machine.Egress{}, fmt.Errorf("boat: fence VM %s: %w", inst.Name, err)
	}
	got, err := d.waitFence(ctx, sb.ID, &egress)
	if err != nil {
		return machine.Egress{}, fmt.Errorf("boat: fence VM %s: %w", inst.Name, err)
	}
	return *got, nil
}

// Listen is guest.ServicePort on every address of the guest's: Boat's proxy
// connects to the sandbox's own.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// Service hosts guest.ServicePort at a URL of Boat's proxy, which is the
// ingress URL and the pool URL, unless asked off; with the ingress URL off
// there is neither, since they are one URL. The URL is public: anyone who
// has it reaches the service. Boat's private one holds a token that never
// expires and is the same at every call, which is no credential as Service
// gives one (DESIGN.md). Hosting a port again answers the same URL.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, up, err := d.running(ctx, inst)
	switch {
	case err != nil:
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w", inst.Name, err)
	case !up:
		return machine.Service{}, fmt.Errorf("boat: %s's service: %w", inst.Name, machine.ErrNotRunning)
	case sb.Labels[labelIngress] == "off":
		return machine.Service{}, nil
	}
	raw, err := d.api.host(ctx, sb.ID, guest.ServicePort)
	if err != nil {
		return machine.Service{}, fmt.Errorf("boat: %s's service: host its port: %w", inst.Name, err)
	}
	// No error names the URL: one with a query would hold a token.
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return machine.Service{}, errors.New("boat: " + inst.Name + "'s service: Boat gave a URL that is no public https URL")
	}
	s := machine.Service{IngressURL: strings.TrimRight(u.String(), "/")}
	if sb.Labels[labelPoolURL] != "off" {
		s.PoolURL = s.IngressURL
	}
	return s, nil
}

// Reach is ErrUnsupported: the driver holds no pool's boundary.
func (*Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("boat: a pool with a host: %w", machine.ErrUnsupported)
}

// RevokeCredential is ErrUnsupported: Service gives none.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("boat: its URLs take no credential: %w", machine.ErrUnsupported)
}
