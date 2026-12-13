package vercel

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// What the driver holds at Vercel's edge, outside the guest (ADR
// 26-11-17-311): the fence, the sandbox's firewall, which the guest's root
// cannot loosen, and the service's URL.

const (
	modeAllowAll = "allow-all"
	modeDenyAll  = "deny-all"
	modeCustom   = "custom"
)

// policyOf is the firewall of an egress fence; nil is none. Vercel keeps
// names and ranges apart, and takes an address only as a range of one (a
// bare one is a 400, Dec 13, 2026).
func policyOf(e *machine.Egress) networkPolicy {
	switch {
	case e == nil:
		return networkPolicy{Mode: modeAllowAll}
	case len(e.Allow) == 0:
		return networkPolicy{Mode: modeDenyAll}
	}
	p := networkPolicy{Mode: modeCustom}
	for _, a := range e.Allow {
		if ip, err := netip.ParseAddr(a); err == nil {
			p.AllowedCIDRs = append(p.AllowedCIDRs, netip.PrefixFrom(ip, ip.BitLen()).String())
		} else if _, err := netip.ParsePrefix(a); err == nil {
			p.AllowedCIDRs = append(p.AllowedCIDRs, a)
		} else {
			p.AllowedDomains = append(p.AllowedDomains, strings.ToLower(strings.TrimSuffix(a, ".")))
		}
	}
	return p
}

// checkFence refuses a fence Vercel's firewall can't hold: an IPv6 address
// or range, or a range with host bits set, which Vercel refuses (400).
func checkFence(e *machine.Egress) error {
	if e == nil {
		return nil
	}
	for _, a := range e.Allow {
		if p, err := netip.ParsePrefix(a); err == nil {
			if !p.Addr().Is4() {
				return fmt.Errorf("vercel: a fence that allows %s: Vercel's firewall allows IPv4 ranges alone: %w", a, machine.ErrUnsupported)
			}
			if p.Masked() != p {
				return fmt.Errorf("vercel: a fence that allows %s: a range has no host bits set (%s)", a, p.Masked())
			}
		} else if ip, err := netip.ParseAddr(a); err == nil && !ip.Is4() {
			return fmt.Errorf("vercel: a fence that allows %s: Vercel's firewall allows IPv4 addresses alone: %w", a, machine.ErrUnsupported)
		}
	}
	return nil
}

// fenceOf is the fence a firewall holds: nil where it allows all. Its hosts
// are the allowed names and then the allowed addresses and ranges, since
// Vercel keeps them apart: a fence that mixed them reads back grouped. A
// mode the driver does not write is an error, never no fence.
func fenceOf(p *networkPolicy) (*machine.Egress, error) {
	if p == nil {
		return nil, nil //nolint:nilnil // no policy is no fence
	}
	switch p.Mode {
	case modeAllowAll:
		return nil, nil //nolint:nilnil // allow-all is no fence
	case modeDenyAll:
		return &machine.Egress{}, nil
	case modeCustom:
	default:
		return nil, fmt.Errorf("vercel: a firewall of mode %q, which the driver does not read", p.Mode)
	}
	e := &machine.Egress{}
	e.Allow = append(e.Allow, p.AllowedDomains...)
	for _, c := range p.AllowedCIDRs {
		if prefix, err := netip.ParsePrefix(c); err == nil && prefix.IsSingleIP() {
			c = prefix.Addr().String()
		}
		e.Allow = append(e.Allow, c)
	}
	return e, nil
}

// holds reports whether a firewall is the one asked for.
func (p networkPolicy) holds(got *networkPolicy) bool {
	return got != nil && got.Mode == p.Mode && slices.Equal(got.AllowedDomains, p.AllowedDomains) &&
		slices.Equal(got.AllowedCIDRs, p.AllowedCIDRs) && len(got.DeniedCIDRs) == 0
}

// checkHeld is the firewall a session holds, refused unless it is the one
// asked for.
func checkHeld(got *networkPolicy, want networkPolicy) error {
	if !want.holds(got) {
		return fmt.Errorf("vercel was asked for the firewall %+v, and holds %+v", want, got)
	}
	return nil
}

// fenceLimit bounds the wait for a session to show the firewall it was
// given. It showed it at once (Dec 13, 2026).
var fenceLimit = time.Minute

// SetEgress replaces a running VM's fence in place (ADR 26-12-08-374): its
// session's firewall is written, which Vercel also makes the one the VM's
// next starts have, and read back. Nothing else of the VM changes. A
// connection already open is not known to be cut.
//
// The VM must be running: a write of a stopped sandbox's firewall would be
// held by nothing until its next start. One stopped is ErrNotRunning, and
// is left as it was. A handle of a VM since removed and made again is
// ErrNotFound (sandboxOf).
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("vercel: fence VM %s: %w", inst.Name, machine.ErrUnsupported)
	}
	if err := checkFence(&egress); err != nil {
		return machine.Egress{}, err
	}
	if machine.OtherPool(inst.Pool, d.pool) {
		return machine.Egress{}, fmt.Errorf("vercel: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	v, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Egress{}, err
	}
	if v.Sandbox.Status != statusRunning {
		return machine.Egress{}, fmt.Errorf("vercel: VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	want := policyOf(&egress)
	if _, err := d.api.setNetwork(ctx, v.Session.ID, want); err != nil {
		return machine.Egress{}, fmt.Errorf("vercel: fence VM %s: %w", inst.Name, sessionOver(err))
	}
	waitCtx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		now, err := d.sandboxOf(waitCtx, inst)
		switch {
		case err != nil:
			return machine.Egress{}, fmt.Errorf("vercel: fence VM %s: %w", inst.Name, err)
		case now.Session.ID != v.Session.ID || now.Sandbox.Status != statusRunning:
			return machine.Egress{}, fmt.Errorf("vercel: VM %s stopped as it was fenced: %w", inst.Name, machine.ErrNotRunning)
		}
		err = checkHeld(now.Session.Network, want)
		if err == nil {
			err = checkHeld(now.Sandbox.Network, want)
		}
		if err == nil {
			got, err := fenceOf(now.Session.Network)
			if err != nil {
				return machine.Egress{}, err
			}
			return *got, nil
		}
		select {
		case <-waitCtx.Done():
			return machine.Egress{}, fmt.Errorf("vercel: fence VM %s: %w", inst.Name, err)
		case <-time.After(d.poll):
		}
	}
}

// Listen is guest.ServicePort on every address of the guest's. Vercel's
// proxy reaches a listener on the guest's loopback too (Dec 13, 2026).
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// opens reports whether a VM's service port has its URL, the one URL that
// is both its ingress and its pool URL, so it is given or withheld whole.
// What is asked strictly is met or refused; what is asked otherwise, the
// ingress URL's before the pool's, is met where the other's does not
// differ.
func opens(r machine.URLRequests) (bool, error) {
	in, pool := r.Ingress, r.Pool
	if in.Strict && pool.Strict && in.Mode != pool.Mode {
		return false, fmt.Errorf("vercel: a VM's ingress URL is its pool URL, so one is not on with the other off: %w", machine.ErrUnsupported)
	}
	first, second := in, pool
	if pool.Strict && !in.Strict || in.Mode == machine.URLDefault {
		first, second = pool, in
	}
	if first.Mode == machine.URLDefault {
		first = second
	}
	return first.Mode != machine.URLOff, nil
}

// ports are the ports a VM's sandbox opens.
func ports(open bool) []uint32 {
	if !open {
		return []uint32{}
	}
	return []uint32{guest.ServicePort}
}

// Reach is ErrUnsupported: the driver holds no pool's boundary
// (Capabilities.Members), so no pool of it has a host (ADR 26-12-01-532 §4).
func (*Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("vercel: a pool with a host: %w", machine.ErrUnsupported)
}

// Service is the VM's URL, https://sb-<id>.vercel.run, which is both its
// ingress and its pool URL, since Vercel gives sandboxes no path to each
// other. It is public: anyone who has it reaches the service, and the name
// is all there is to guess. It is the same across a stop and a start, so a
// stopped VM has it, answering 410 or 502, and waking nothing. A copy has
// one of its own. A VM whose URL was asked off has none.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	v, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("vercel: %s's service: %w", inst.Name, err)
	}
	for _, r := range v.Routes {
		if r.Port != guest.ServicePort {
			continue
		}
		if u, err := url.Parse(r.URL); err != nil || u.Scheme != "https" || u.Host == "" {
			return machine.Service{}, fmt.Errorf("vercel: %s's service: Vercel gave %q, which is no https URL", inst.Name, r.URL)
		}
		at := strings.TrimRight(r.URL, "/")
		return machine.Service{IngressURL: at, PoolURL: at}, nil
	}
	return machine.Service{}, nil
}

// RevokeCredential is ErrUnsupported: the URL needs none.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("vercel: its URLs need no credential: %w", machine.ErrUnsupported)
}
