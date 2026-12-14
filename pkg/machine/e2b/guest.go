package e2b

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// prepareScript gives the guest its machine ID, $1, unless that is empty,
// and has its /etc/hosts name every name after it at namesAt, in place of
// those it named before. The ID is made on the host: E2B starts every
// sandbox of a template from one saved memory, so what a guest takes for
// random may be another's too.
const prepareScript = `set -e
id=$1; shift
if [ -n "$id" ]; then
	printf '%s\n' "$id" >/etc/machine-id
	if [ -f /var/lib/dbus/machine-id ] && [ ! -L /var/lib/dbus/machine-id ]; then printf '%s\n' "$id" >/var/lib/dbus/machine-id; fi
fi
new=$(sed '/ # disco-vm$/d' /etc/hosts 2>/dev/null || :)
{ [ -z "$new" ] || printf '%s\n' "$new"; for n; do printf '` + namesAt + ` %s # disco-vm\n' "$n"; done; } >/etc/hosts
sync`

const (
	infoScript = `uname -m; uname -n`
	syncScript = `sync`
)

// prepare runs prepareScript in a running sandbox.
func (a *api) prepare(ctx context.Context, sb sandbox, machineID string, fence *machine.Egress) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	code, out, err := a.run(ctx, sb, prepareScript, append([]string{machineID}, fenceNames(fence)...)...)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, out)
	}
	if err != nil {
		return fmt.Errorf("e2b: prepare the guest: %w", err)
	}
	return nil
}

// guestMachine is a running sandbox, which E2B runs: nothing ties it to this
// process. It watches the sandbox only once asked whether that stopped.
type guestMachine struct {
	d    *Driver
	name string
	id   string
	sb   atomic.Pointer[sandbox]

	watching sync.Once
	once     sync.Once
	done     chan struct{}
	err      error
	killed   atomic.Bool
}

var _ machine.Machine = (*guestMachine)(nil)

func (d *Driver) machine(sb sandbox, name string) *guestMachine {
	m := &guestMachine{d: d, name: name, id: sb.ID, done: make(chan struct{})}
	m.sb.Store(&sb)
	return m
}

// Exec starts req as a process of envd's, as root or req.User, whose login
// environment envd gives it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("e2b: exec of nothing")
	}
	select {
	case <-m.done:
		return nil, fmt.Errorf("e2b: %s: %w", m.name, machine.ErrNotRunning)
	default:
	}
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	env := map[string]string{}
	for _, kv := range req.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	p, err := m.d.api.start(ctx, *m.sb.Load(), req.User, dir, env, req.Argv)
	if errors.Is(err, machine.ErrUnauthorized) {
		// The sandbox's token is another since it was read.
		sb, rerr := m.d.api.sandbox(ctx, m.id)
		if rerr != nil || sb.Token == m.sb.Load().Token {
			return nil, err
		}
		m.sb.Store(&sb)
		p, err = m.d.api.start(ctx, sb, req.User, dir, env, req.Argv)
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// CopyTo is unsupported: envd's files API unpacks no tar, and the core
// copies over Exec (Capabilities.Copy).
func (*guestMachine) CopyTo(context.Context, string, io.Reader) error {
	return fmt.Errorf("e2b: copy in: %w", machine.ErrUnsupported)
}

// CopyFrom is unsupported, as CopyTo is.
func (*guestMachine) CopyFrom(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("e2b: copy out: %w", machine.ErrUnsupported)
}

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	code, out, err := m.d.api.run(ctx, *m.sb.Load(), infoScript)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, out)
	}
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("e2b: info: %w", err)
	}
	lines := strings.Fields(out)
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("e2b: info: the guest answered %q", out)
	}
	arch := lines[0]
	if a, ok := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[arch]; ok {
		arch = a
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown flushes the guest's writes and stops the sandbox, keeping its
// disk. Nothing in the guest is shut down in order. A flush that fails is
// an error, and stops nothing: the caller's fallback is Kill. A guest that
// powered itself off has none to flush. A reboot is refused: it would need
// a start that outlives this call.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		return fmt.Errorf("e2b: a reboot: %w", machine.ErrUnsupported)
	}
	sb, power, err := m.d.power(ctx, m.id)
	switch {
	case err != nil:
		return err
	case power == machine.StatePaused:
		return fmt.Errorf("e2b: %s: %w", m.name, machine.ErrPaused)
	case power == machine.StateRunning:
		if err := m.d.api.flush(ctx, sb); err != nil {
			return fmt.Errorf("e2b: flush %s: %w", m.name, err)
		}
	}
	return m.d.stop(ctx, m.id)
}

func (a *api) flush(ctx context.Context, sb sandbox) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	code, out, err := a.run(ctx, sb, syncScript)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, out)
	}
	return err
}

// Kill stops the sandbox with no flush, and returns once E2B says it has.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.killed.Store(true)
	if err := m.d.stop(ctx, m.id); err != nil && !isNotFound(err) {
		return fmt.Errorf("e2b: kill %s: %w", m.name, err)
	}
	m.finish(nil)
	return nil
}

// Pause pauses the sandbox with its memory. E2B answers once it has.
func (m *guestMachine) Pause(ctx context.Context) error {
	_, power, err := m.d.power(ctx, m.id)
	switch {
	case err != nil:
		return err
	case power == machine.StatePaused:
		return nil
	case power == machine.StateStopped:
		return fmt.Errorf("e2b: %s: %w", m.name, machine.ErrNotRunning)
	}
	perr := m.d.pause(ctx, m.id, true)
	_, power, err = m.d.power(ctx, m.id)
	switch {
	case err != nil:
		return errors.Join(perr, err)
	case power == machine.StatePaused:
		return nil
	case perr != nil:
		return fmt.Errorf("e2b: pause %s: %w", m.name, perr)
	}
	return fmt.Errorf("e2b: %s is %s, not paused", m.name, power)
}

func (m *guestMachine) Done() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

func (m *guestMachine) Err() error {
	<-m.Done()
	return m.err
}

// giveUp is how long E2B may fail to answer before a watch gives up.
const giveUp = 5 * time.Minute

// watch reads the sandbox until it stops. A paused one has not.
func (m *guestMachine) watch() {
	var failing time.Time
	for {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		_, power, err := m.d.power(ctx, m.id)
		cancel()
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("e2b: the sandbox of %s was deleted", m.name))
			return
		case err != nil && failing.IsZero():
			failing = time.Now()
		case err != nil && time.Since(failing) > giveUp:
			m.finish(fmt.Errorf("e2b: gave up on %s: %w", m.name, err))
			return
		case err == nil && power == machine.StateStopped:
			m.finish(nil)
			return
		case err == nil:
			failing = time.Time{}
		}
		select {
		case <-m.done:
			return
		case <-time.After(2 * m.d.api.poll):
		}
	}
}

func (m *guestMachine) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		close(m.done)
	})
}

// Dial is unsupported: a guest port is reached at its URL alone.
func (*guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("e2b: a guest port: %w", machine.ErrUnsupported)
}
