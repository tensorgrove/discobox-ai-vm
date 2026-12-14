package daytona

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// maxRules is the most entries Daytona takes in a fence.
const maxRules = 128

// rulesOf is a fence as Daytona's outbound rules; nil is open egress. It
// refuses what Daytona would, before anything is made, and a range inside
// another, which Daytona takes and then starts no sandbox with.
func rulesOf(e *machine.Egress) (networkRules, error) {
	if e == nil {
		return networkRules{}, nil
	}
	rules := networkRules{BlockAll: true}
	var ranges []netip.Prefix
	for _, a := range e.Allow {
		prefix, isRange := netip.Prefix{}, false
		if addr, err := netip.ParseAddr(a); err == nil {
			prefix, isRange = netip.PrefixFrom(addr, addr.BitLen()), true
		} else if p, err := netip.ParsePrefix(a); err == nil {
			prefix, isRange = p, true
		}
		if !isRange {
			host := strings.TrimPrefix(strings.ToLower(a), "*.")
			if !strings.Contains(strings.Trim(host, "."), ".") || strings.ContainsAny(host, "*/: ") {
				return rules, fmt.Errorf("daytona: a fence allows %q, not a hostname of two labels or more, *.HOSTNAME, an IPv4 address or a range", a)
			}
			if rule := strings.TrimSuffix(strings.ToLower(a), "."); !slices.Contains(rules.AllowDomains, rule) {
				rules.AllowDomains = append(rules.AllowDomains, rule)
			}
			continue
		}
		switch {
		case !prefix.Addr().Is4():
			return rules, fmt.Errorf("daytona: a fence allows %s: Daytona's guests have IPv4 alone: %w", a, machine.ErrUnsupported)
		case prefix.Masked() != prefix:
			return rules, fmt.Errorf("daytona: a fence allows %s, whose address is not the start of its range: use %s", a, prefix.Masked())
		case slices.Contains(rules.AllowCIDRs, a):
			continue
		}
		for _, other := range ranges {
			if prefix.Overlaps(other) {
				return rules, fmt.Errorf("daytona: a fence allows both %s and %s, one inside the other, which Daytona starts no VM with: name the wider alone", other, a)
			}
		}
		ranges = append(ranges, prefix)
		rules.AllowCIDRs = append(rules.AllowCIDRs, a)
	}
	if n := len(rules.AllowCIDRs) + len(rules.AllowDomains); n > maxRules {
		return rules, fmt.Errorf("daytona: a fence of %d entries: Daytona takes %d", n, maxRules)
	}
	return rules, nil
}

// fenceOf is the fence Daytona holds a sandbox to, whether or not its guest
// runs: hostnames first, then addresses. Nil is none.
func fenceOf(p networkPolicy) *machine.Egress {
	if p.Desired == nil || !p.Desired.BlockAll {
		return nil
	}
	return &machine.Egress{Allow: append(slices.Clone(p.Desired.AllowDomains), p.Desired.AllowCIDRs...)}
}

// rules are the rules a sandbox is meant to have: none, open, where none were
// ever set or they were cleared.
func (p networkPolicy) rules() networkRules {
	if p.Desired == nil {
		return networkRules{}
	}
	return *p.Desired
}

func sameRules(a, b networkRules) bool {
	return a.BlockAll == b.BlockAll && slices.Equal(a.AllowCIDRs, b.AllowCIDRs) && slices.Equal(a.AllowDomains, b.AllowDomains)
}

// fence gives a sandbox the rules, where it has others, and returns the fence
// read back. Daytona gives a stopped sandbox's to its guest when it starts.
func (d *Driver) fence(ctx context.Context, id string, rules networkRules) (*machine.Egress, error) {
	for try := 1; ; try++ {
		p, err := d.api.network(ctx, id)
		if err != nil {
			return nil, err
		}
		if sameRules(p.rules(), rules) {
			return fenceOf(p), nil
		}
		// A repeat of a set whose answer was lost, or that Daytona refused
		// while it was applying another, reads the rules again first.
		_, err = d.api.setNetwork(ctx, id, p.DesiredRevision, rules)
		if err != nil && try < callTries && (again(err) || isConflict(err) || statusOf(err) == 412) {
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(time.Duration(try) * retryBackoff):
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if p, err = d.api.network(ctx, id); err != nil {
			return nil, err
		}
		if now := p.rules(); !sameRules(now, rules) {
			return nil, errors.New("daytona: it holds other outbound rules than the ones it was given")
		}
		return fenceOf(p), nil
	}
}

// fenceLimit bounds the wait for a running guest to have its rules, which
// took about a second (Dec 13, 2026).
const fenceLimit = time.Minute

// waitFenced waits until a running sandbox's guest has the rules it is meant
// to have.
func (d *Driver) waitFenced(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		p, err := d.api.network(ctx, id)
		switch {
		case err != nil:
			return err
		case p.Desired == nil && p.DesiredRevision == 0:
			return nil
		case p.AppliedRevision != nil && *p.AppliedRevision == p.DesiredRevision && p.Status == "applied":
			return nil
		case p.Status == "failed":
			return fmt.Errorf("daytona: it could not apply the VM's outbound rules: %s", p.Error)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: the VM's outbound rules are still %s (%s): %w", p.Status, p.Error, ctx.Err())
		case <-time.After(pollEvery):
		}
	}
}

// SetEgress replaces a VM's fence, running or not.
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("daytona: fence VM %s: %w", inst.Name, machine.ErrUnsupported)
	}
	rules, err := rulesOf(&egress)
	if err != nil {
		return machine.Egress{}, err
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Egress{}, found(inst.Name, err)
	}
	got, err := d.fence(ctx, sb.ID, rules)
	if err != nil {
		return machine.Egress{}, fmt.Errorf("daytona: fence VM %s: %w", inst.Name, err)
	}
	if sb, err = d.api.sandbox(ctx, sb.ID); err != nil {
		return machine.Egress{}, err
	}
	if sb.Status == "running" {
		if err := d.waitFenced(ctx, sb.ID); err != nil {
			return machine.Egress{}, err
		}
	}
	return *got, nil
}

// Listen is guest.ServicePort on every address of the guest's: Daytona's
// proxy dials it from outside.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// urlLife is how long a URL Service signs opens the port. A holder asks
// Service again well before it ends.
const urlLife = 24 * time.Hour

// Service signs a URL for guest.ServicePort: both the ingress and the pool
// URL, since sandboxes share no network. Its token is in its hostname, a new
// one each call, and it opens a running VM alone: Daytona answers for a
// stopped one, which it does not wake, so none is signed for one. A VM asked
// for with no URL has none.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, found(inst.Name, err)
	}
	if sb.Labels[labelURL] == "off" {
		return machine.Service{}, nil
	}
	switch stateOf(sb) {
	case machine.StatePaused:
		return machine.Service{}, fmt.Errorf("daytona: %s's service: it is %s: %w", inst.Name, sb.Status, machine.ErrPaused)
	case machine.StateStopped:
		return machine.Service{}, fmt.Errorf("daytona: %s's service: it is %s: %w", inst.Name, sb.Status, machine.ErrNotRunning)
	}
	u, err := d.api.signURL(ctx, sb.ID, int(guest.ServicePort), urlLife)
	if err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
	}
	if u.Token == "" || !strings.HasPrefix(u.URL, "https://") || !strings.Contains(u.URL, u.Token) {
		// The URL is a secret: what it was is not said.
		return machine.Service{}, fmt.Errorf("daytona: %s's service: Daytona signed no https URL that holds its token", inst.Name)
	}
	at := strings.TrimRight(u.URL, "/")
	return machine.Service{IngressURL: at, PoolURL: at, Credential: &machine.Credential{Token: u.Token, Expires: u.Expires}}, nil
}

// RevokeCredential can't revoke one URL: Daytona revokes all of a sandbox's
// together, which Commit does.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("daytona: revoke one signed URL: %w", machine.ErrUnsupported)
}

// checkURLs refuses a request for the URLs that Daytona's one can't meet: on
// for one scope and off for the other, both strictly.
func checkURLs(r machine.URLRequests) error {
	strict := func(q machine.URLRequest, m machine.URLMode) bool { return q.Strict && q.Mode == m }
	if strict(r.Ingress, machine.URLOn) && strict(r.Pool, machine.URLOff) || strict(r.Ingress, machine.URLOff) && strict(r.Pool, machine.URLOn) {
		return fmt.Errorf("daytona: one URL is both the ingress and the pool URL, so it can't be on for one and off for the other: %w", machine.ErrUnsupported)
	}
	return nil
}

// urlOff reports whether a VM asked for with r has no URL. A strict ask wins;
// of two others, the ingress one, since what it guards is the internet.
func urlOff(r machine.URLRequests) bool {
	for _, q := range []machine.URLRequest{r.Ingress, r.Pool} {
		if q.Strict && q.Mode != machine.URLDefault {
			return q.Mode == machine.URLOff
		}
	}
	if r.Ingress.Mode != machine.URLDefault {
		return r.Ingress.Mode == machine.URLOff
	}
	return r.Pool.Mode == machine.URLOff
}
