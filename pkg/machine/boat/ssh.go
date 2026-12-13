package boat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A guest is reached over SSH, at its sshEndpoint, as root. Boat's own
// commands API answers output as text, so it loses any byte that is not
// UTF-8, and takes stdin whole: a copy needs both (DESIGN.md). It is used
// once for each driver, to let the driver's own key in: a key this process
// made, kept in memory alone, in a line of the guest's authorized_keys2 that
// expires.

// installScript lets the SSH key $1 in as root for an hour, removes the
// driver's lines that have expired, and prints the guest's host key, which
// Boat's API carries to the driver, so the connection is pinned to the
// guest. It is safe to run twice, and with another driver's at the same
// time. The expiry is by the guest's clock, which is the one that checks it.
const installScript = `set -e
umask 077
mkdir -p /root/.ssh
f=/root/.ssh/authorized_keys2
exec 9>/root/.ssh/.disco-vm.lock
flock 9
touch "$f"
now=$(date -u +%Y%m%d%H%MZ)
end=$(date -u -d '+60 minutes' +%Y%m%d%H%MZ)
awk -v now="$now" -v key="$1" '
index($0, key) { next }
/ disco-vm$/ && match($0, /expiry-time="[^"]*"/) {
	if (substr($0, RSTART + 13, RLENGTH - 14) <= now) next
}
{ print }' "$f" >"$f.disco-vm"
echo "restrict,expiry-time=\"$end\" $1 disco-vm" >>"$f.disco-vm"
mv "$f.disco-vm" "$f"
cut -d' ' -f1,2 /etc/ssh/ssh_host_ed25519_key.pub`

const (
	// keyRenew is how long an installed key is used for new connections:
	// less than the hour the guest takes it for. A connection already made
	// outlives it.
	keyRenew = 45 * time.Minute
	// sessionsEach is the most sessions put on one connection: the guest's
	// sshd takes 10 (MaxSessions, Dec 13, 2026), and one is left for a kill.
	sessionsEach = 8
	// dialTimeout bounds one try of a connection, its handshake included:
	// one took up to 11 s from far away (Dec 13, 2026).
	dialTimeout = 30 * time.Second
	// openTimeout bounds opening a session and starting its command on a
	// connection that may be dead.
	openTimeout = 20 * time.Second
	// idleLimit is how long a connection with no session is kept.
	idleLimit = 30 * time.Second
)

// keepalive is how often a connection is asked whether it is alive, and
// keepaliveLimit how long the answer may take: past it the connection is
// closed, and what ran on it is lost sight of. Tests shorten both.
var (
	keepalive      = 15 * time.Second
	keepaliveLimit = 45 * time.Second
)

// identity is the SSH key of this driver, made on first use.
type identity struct {
	once   sync.Once
	signer ssh.Signer
	err    error
}

func (i *identity) key() (ssh.Signer, error) {
	i.once.Do(func() {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			i.err = err
			return
		}
		i.signer, i.err = ssh.NewSignerFromKey(private)
	})
	return i.signer, i.err
}

// authorizedKey is a signer's public key as a line of authorized_keys has
// it: its type and its base64.
func authorizedKey(s ssh.Signer) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey())))
}

// guestSSH is a sandbox's guest as this process reaches it: every machine
// of the driver's for the sandbox shares its connections.
type guestSSH struct {
	api      *api
	dial     machine.DialFunc
	identity *identity
	id       string

	mu sync.Mutex
	// host is the guest's host key, and installed when the driver's key
	// was let in; zero is not yet, or no longer.
	host      ssh.PublicKey
	installed time.Time
	conns     []*sshConn
}

// sshConn is one connection.
type sshConn struct {
	client *ssh.Client
	done   chan struct{}
	// sessions counts those open, under guestSSH.mu, and full is set once
	// the guest refused one more.
	sessions int
	full     bool
	idle     *time.Timer
}

func (c *sshConn) dead() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// forget drops every connection and the host key: the guest's machine has
// changed, or is about to. What runs on them is lost sight of.
func (g *guestSSH) forget() {
	g.mu.Lock()
	g.host, g.installed = nil, time.Time{}
	g.mu.Unlock()
	g.disconnect()
}

// disconnect drops every connection alone: the guest is the same, booting
// again, and still takes the key.
func (g *guestSSH) disconnect() {
	g.mu.Lock()
	conns := g.conns
	g.conns = nil
	g.mu.Unlock()
	for _, c := range conns {
		_ = c.client.Close()
	}
}

// take is a connection with room for a session, or nil. The caller
// releases it.
func (g *guestSSH) take() *sshConn {
	g.mu.Lock()
	defer g.mu.Unlock()
	live := g.conns[:0]
	var found *sshConn
	for _, c := range g.conns {
		if c.dead() {
			continue
		}
		live = append(live, c)
		if found == nil && !c.full && c.sessions < sessionsEach {
			found = c
		}
	}
	g.conns = live
	if found != nil {
		g.holdLocked(found)
	}
	return found
}

func (g *guestSSH) holdLocked(c *sshConn) {
	c.sessions++
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
}

func (g *guestSSH) release(c *sshConn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c.sessions--
	c.full = false
	if c.sessions > 0 || c.dead() {
		return
	}
	c.idle = time.AfterFunc(idleLimit, func() {
		g.mu.Lock()
		unused := c.sessions == 0
		g.mu.Unlock()
		if unused {
			_ = c.client.Close()
		}
	})
}

// session is a new session on a connection, making one where none has
// room. Nothing has run in the guest when it fails: a guest that can't be
// reached is machine.ErrUnreachable, and one not running ErrNotRunning. The
// caller releases the connection once the session is over.
func (g *guestSSH) session(ctx context.Context) (ssh.Channel, <-chan *ssh.Request, *sshConn, error) {
	for {
		c := g.take()
		if c == nil {
			var err error
			if c, err = g.connect(ctx); err != nil {
				return nil, nil, nil, err
			}
		}
		ch, reqs, err := openSession(ctx, c.client)
		if err == nil {
			return ch, reqs, c, nil
		}
		g.release(c)
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if _, ok := errors.AsType[*ssh.OpenChannelError](err); ok {
			// The guest has no room on it (MaxSessions): another is made.
			g.mu.Lock()
			only := c.sessions == 0
			c.full = true
			g.mu.Unlock()
			if only {
				return nil, nil, nil, fmt.Errorf("boat: the guest refused an SSH session: %w: %w", machine.ErrUnreachable, err)
			}
			continue
		}
		// A connection that broke while nothing used it, or a guest that
		// stopped under it: it is dropped, and the next one is new, so this
		// ends, in a session or a connection that fails.
		_ = c.client.Close()
		<-c.done
	}
}

// openSession opens a session within openTimeout.
func openSession(ctx context.Context, client *ssh.Client) (ssh.Channel, <-chan *ssh.Request, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	type opened struct {
		ch   ssh.Channel
		reqs <-chan *ssh.Request
		err  error
	}
	got := make(chan opened, 1)
	go func() {
		ch, reqs, err := client.OpenChannel("session", nil)
		got <- opened{ch, reqs, err}
	}()
	select {
	case o := <-got:
		return o.ch, o.reqs, o.err
	case <-ctx.Done():
		// One opened too late is closed, whenever it comes.
		go func() {
			if o := <-got; o.err == nil {
				go ssh.DiscardRequests(o.reqs)
				_ = o.ch.Close()
			}
		}()
		return nil, nil, ctx.Err()
	}
}

// connect makes a connection to the guest, letting the driver's key in
// first where it is not, and again once where the guest no longer takes it,
// or has another host key: its machine was replaced. The connection is
// held for a session.
func (g *guestSSH) connect(ctx context.Context) (*sshConn, error) {
	sb, err := g.api.sandbox(ctx, g.id)
	switch {
	case isNotFound(err):
		return nil, fmt.Errorf("boat: sandbox %s is gone: %w", g.id, machine.ErrNotRunning)
	case err != nil:
		return nil, err
	case !sb.up():
		return nil, fmt.Errorf("boat: sandbox %s is %s: %w", g.id, sb.State, machine.ErrNotRunning)
	}
	addr := sb.sshAddr()
	if addr == "" {
		return nil, fmt.Errorf("boat: sandbox %s has no SSH address yet: %w", g.id, machine.ErrUnreachable)
	}
	for try := 1; ; try++ {
		host, fresh, err := g.install(ctx)
		if err != nil {
			return nil, err
		}
		client, err := g.handshake(ctx, addr, host)
		if err == nil {
			return g.keep(client), nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !refusedHandshake(err) || fresh || try > 1 {
			return nil, fmt.Errorf("boat: connect to the guest's SSH server: %w: %w", machine.ErrUnreachable, err)
		}
		g.mu.Lock()
		g.installed = time.Time{}
		g.mu.Unlock()
	}
}

// errHostKey is a guest whose host key is not the one its sandbox has.
var errHostKey = errors.New("the guest's host key changed")

// refusedHandshake is an SSH server that answered, and either did not take
// the driver's key or is not the guest the key was let into.
func refusedHandshake(err error) bool {
	return errors.Is(err, errHostKey) || strings.Contains(err.Error(), "unable to authenticate")
}

// install lets the driver's key in where it is not, or not for long enough
// any more, and answers the guest's host key, and whether it did so now.
func (g *guestSSH) install(ctx context.Context) (host ssh.PublicKey, fresh bool, err error) {
	g.mu.Lock()
	host, at := g.host, g.installed
	g.mu.Unlock()
	if host != nil && !at.IsZero() && time.Since(at) < keyRenew {
		return host, false, nil
	}
	signer, err := g.identity.key()
	if err != nil {
		return nil, false, err
	}
	at = time.Now()
	code, stdout, stderr, err := g.api.command(ctx, g.id, "sh -c "+quote(installScript)+" sh "+quote(authorizedKey(signer)))
	switch {
	case ctx.Err() != nil:
		return nil, false, ctx.Err()
	case hasCode(err, "machine_not_running"), hasCode(err, "sandbox_not_ready"):
		return nil, false, fmt.Errorf("%w: %w", machine.ErrNotRunning, err)
	case unserved(err):
		return nil, false, fmt.Errorf("boat: let an SSH key into the guest: %w: %w", machine.ErrUnreachable, err)
	case err != nil:
		return nil, false, fmt.Errorf("boat: let an SSH key into the guest: %w", err)
	case code != 0:
		return nil, false, fmt.Errorf("boat: let an SSH key into the guest: exit %d: %s", code, strings.TrimSpace(stderr))
	}
	host, _, _, _, err = ssh.ParseAuthorizedKey([]byte(stdout))
	if err != nil {
		return nil, false, fmt.Errorf("boat: the guest's SSH host key: %w", err)
	}
	g.mu.Lock()
	g.host, g.installed = host, at
	g.mu.Unlock()
	return host, true, nil
}

// handshake connects to the guest at addr, which must have the host key
// host, within dialTimeout.
func (g *guestSSH) handshake(ctx context.Context, addr string, host ssh.PublicKey) (client *ssh.Client, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "boat ssh %s", g.id) }()
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	signer, err := g.identity.key()
	if err != nil {
		return nil, err
	}
	conn, err := g.dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// The handshake takes no context: the connection is closed under it.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	changed := false
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User: "root", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyAlgorithms: []string{host.Type()},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if string(key.Marshal()) != string(host.Marshal()) {
				changed = true
				return errHostKey
			}
			return nil
		},
	})
	if !stop() && err == nil {
		_ = c.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		if changed {
			return nil, errHostKey
		}
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// keep records a new connection, held for one session, and watches it.
func (g *guestSSH) keep(client *ssh.Client) *sshConn {
	c := &sshConn{client: client, done: make(chan struct{})}
	go func() {
		_ = client.Wait()
		close(c.done)
	}()
	go c.watch()
	g.mu.Lock()
	g.conns = append(g.conns, c)
	g.holdLocked(c)
	g.mu.Unlock()
	return c
}

// watch asks the connection whether it is alive until it ends, and ends
// one that stops answering, as one whose machine was stopped under it does.
func (c *sshConn) watch() {
	tick := time.NewTicker(keepalive)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-tick.C:
		}
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			_, _, _ = c.client.SendRequest("keepalive@openssh.com", true, nil)
		}()
		limit := time.NewTimer(keepaliveLimit)
		select {
		case <-answered:
		case <-c.done:
		case <-limit.C:
			_ = c.client.Close()
		}
		limit.Stop()
	}
}
