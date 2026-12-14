package daytona

import (
	"bytes"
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

// guestMachine is a running sandbox. Nothing ties it to this process: Daytona
// runs it, and any number of processes may hold one (Attach). It watches the
// sandbox's state only once something asks whether it stopped.
type guestMachine struct {
	d        *Driver
	id, name string
	box      *toolbox

	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	ctx      context.Context
	stop     context.CancelFunc
	killed   atomic.Bool
}

var _ machine.Machine = (*guestMachine)(nil)

func (d *Driver) newMachine(sb sandbox, name string) *guestMachine {
	ctx, stop := context.WithCancel(context.Background())
	return &guestMachine{d: d, id: sb.ID, name: name, box: d.api.toolbox(sb), done: make(chan struct{}), ctx: ctx, stop: stop}
}

// Exec starts req in systemd's namespaces. The process is not bound to ctx,
// which only bounds starting it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("daytona: exec of nothing")
	}
	select {
	case <-m.done:
		return nil, fmt.Errorf("daytona: %s is stopped", m.name)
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
	p, err := m.box.start(ctx, script(enterScript, append([]string{dir, req.User}, req.Argv...)...), env, true, req.ExactOutput)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// CopyTo is unsupported: the core copies over Exec (Capabilities.Copy).
func (m *guestMachine) CopyTo(context.Context, string, io.Reader) error {
	return fmt.Errorf("daytona: copy in: %w", machine.ErrUnsupported)
}

// CopyFrom is unsupported, as CopyTo is.
func (m *guestMachine) CopyFrom(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("daytona: copy out: %w", machine.ErrUnsupported)
}

const infoScript = `uname -m; uname -n`

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	var out, stderr bytes.Buffer
	// infoScript only reads, so a lost connection runs it again.
	err := repeat(ctx, func() error {
		out.Reset()
		stderr.Reset()
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: script(infoScript)}, nil, &out, &stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
		}
		if err != nil && !errors.Is(err, machine.ErrUnavailable) {
			// Nothing that running it again would change.
			return &final{err}
		}
		return err
	})
	if f, ok := errors.AsType[*final](err); ok {
		err = f.err
	}
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("daytona: info: %w", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("daytona: info: the guest answered %q", out.String())
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown has systemd power the guest off in order, stopping its services,
// and returns once it has accepted: systemdScript then ends the VM, and Done
// closes when Daytona says it stopped. A guest whose systemd is gone has
// nothing to shut down and is stopped through Daytona. A reboot is
// Daytona's restart, and returns once the guest is up again.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	sb, err := m.d.api.sandbox(ctx, m.id)
	if err != nil {
		return fmt.Errorf("daytona: %s: %w", m.name, err)
	}
	if reboot {
		return m.reboot(ctx, sb)
	}
	if sb.Status == "running" {
		off, err := m.powerOff(ctx)
		if off || err != nil {
			return err
		}
		// No systemd, or one too broken to take it: Daytona's stop does.
	}
	m.box.haltQuietly(ctx)
	return m.d.askStop(ctx, m.id, m.name)
}

// powerOff has systemd power the guest off, and reports whether it took it.
// A guest can be gone before the toolbox answers how the command ended, and
// Daytona's proxy then holds its answer for ten seconds and more (Dec 13,
// 2026), so the sandbox's state is read beside it: one that runs no more has
// taken it too.
func (m *guestMachine) powerOff(ctx context.Context) (bool, error) {
	p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"systemctl", "poweroff"}})
	if err != nil {
		return false, ctx.Err()
	}
	took := make(chan bool, 1)
	go func() {
		code, err := p.Wait(nil, nil)
		took <- err == nil && code == 0
	}()
	for {
		select {
		case <-ctx.Done():
			_ = p.Close()
			return false, ctx.Err()
		case ok := <-took:
			return ok, nil
		case <-time.After(pollEvery):
		}
		if sb, err := m.d.api.sandbox(ctx, m.id); err == nil && (sb.Status == "stopping" || sb.Status == "stopped") {
			if p, ok := p.(*process); ok {
				p.abandon()
			}
			return true, nil
		}
	}
}

func (m *guestMachine) reboot(ctx context.Context, was sandbox) error {
	if was.Status != "running" {
		return fmt.Errorf("daytona: reboot %s, which is %s: %w", m.name, was.Status, machine.ErrNotRunning)
	}
	m.box.haltQuietly(ctx)
	if err := m.d.api.act(ctx, m.id, "restart"); err != nil {
		return fmt.Errorf("daytona: reboot %s: %w", m.name, err)
	}
	if _, err := m.d.waitFor(ctx, m.id, func(sb sandbox) bool { return sb.Status == "running" && sb.Started.After(was.Started) }); err != nil {
		return err
	}
	return m.d.bootGuest(ctx, m)
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// watchLimit is how long an API that answers nothing is asked before the
// machine is given up.
const watchLimit = 5 * time.Minute

// watch reads the sandbox's state until it is not running.
func (m *guestMachine) watch() {
	var failing time.Time
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		sb, err := m.d.api.sandbox(m.ctx, m.id)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("daytona: the sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > watchLimit {
				m.finish(fmt.Errorf("daytona: gave up on %s: %w", m.name, err))
				return
			}
			continue
		}
		failing = time.Time{}
		switch sb.Status {
		case "stopped":
			m.finish(nil)
			return
		case "failed", "lost", "deleted", "deleting":
			m.finish(fmt.Errorf("daytona: %s is %s: %s", m.name, sb.Status, sb.Error))
			return
		}
	}
}

func (m *guestMachine) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		m.stop()
		close(m.done)
	})
}

// Kill kills everything in the guest and stops the sandbox, with no shutdown
// of its services, and returns once Daytona says it stopped, or fails after
// waitLimit.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.killed.Store(true)
	if err := m.d.stopAndWait(ctx, m.id, m.name); err != nil {
		return err
	}
	m.finish(nil)
	return nil
}

// Pause pauses the sandbox through Daytona, which keeps its memory and every
// process, and returns once it says so.
func (m *guestMachine) Pause(ctx context.Context) error {
	for try := 1; ; try++ {
		sb, err := m.d.settled(ctx, m.id)
		switch {
		case err != nil:
			return fmt.Errorf("daytona: %s: %w", m.name, err)
		case sb.Status == "paused":
			return nil
		case sb.Status != "running":
			return fmt.Errorf("daytona: %s is %s: %w", m.name, sb.Status, machine.ErrNotRunning)
		}
		err = m.d.api.act(ctx, m.id, "pause")
		if err != nil && (!isConflict(err) && !errors.Is(err, machine.ErrUnavailable) || try == 3) {
			return fmt.Errorf("daytona: pause %s: %w", m.name, err)
		}
		if err != nil {
			// The state changed under the ask: read it again.
			continue
		}
		sb, err = m.d.waitFor(ctx, m.id, func(sb sandbox) bool { return sb.Status == "paused" || sb.Status == "stopped" })
		switch {
		case err != nil:
			return fmt.Errorf("daytona: pause %s: %w", m.name, err)
		case sb.Status != "paused":
			return fmt.Errorf("daytona: %s is %s, not paused: %w", m.name, sb.Status, machine.ErrNotRunning)
		}
		return nil
	}
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: a guest's port is reached only at a URL (Service).
func (m *guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("daytona: a guest port: %w", machine.ErrUnsupported)
}
