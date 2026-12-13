package vercel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A vercel guest runs systemd, as every Linux guest of disco-vm's does (ADR
// 26-11-20-447), the way daytona's and archil's do. Vercel's agent is the
// VM's PID 1 and runs nothing of the image's, so the driver starts systemd
// itself as PID 1 of a PID and mount namespace of its own, at Create and
// after every start, and every guest operation enters its namespaces.

// systemdLog is systemd's console since it started, in the guest; the one
// before is beside it, named .1.
const systemdLog = "/var/lib/disco-vm/systemd.log"

const (
	// systemdScript runs systemd as PID 1 of new PID and mount namespaces,
	// for as long as systemd runs. A second one finds the first's lock and
	// ends. The guest's root is made shared first and systemd's mounts its
	// slaves, so a mount made outside after systemd starts reaches its
	// units. Its output, and how it ended, go to systemdLog, which the
	// report reads; the last one's is kept beside it. The log and the lock
	// are on the guest's disk, so they outlive a stop, as the files a dead
	// systemd's report needs do.
	systemdScript = `mkdir -p /var/lib/disco-vm || exit
exec 9>/var/lib/disco-vm/systemd.lock || exit
flock -n 9 || exit 0
[ ! -e /var/lib/disco-vm/systemd.log ] || mv -f /var/lib/disco-vm/systemd.log /var/lib/disco-vm/systemd.log.1
exec >/var/lib/disco-vm/systemd.log 2>&1 </dev/null
echo "systemd started at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
mount --make-rshared / || exit
unshare --pid --fork --mount-proc --propagation slave --kill-child /lib/systemd/systemd --system --unit=multi-user.target 9>&-
s=$?
echo "systemd ended at $(date -u +%Y-%m-%dT%H:%M:%SZ), exit $s"
exit "$s"`

	// findSystemd sets p to the PID of systemd, the process whose PID in
	// its own namespace is 1, or to nothing.
	findSystemd = `p=
for d in /proc/[0-9]*; do
	[ "$(cat "$d/comm" 2>/dev/null)" = systemd ] || continue
	grep -Eq '^NSpid:[[:space:]]+[0-9]+[[:space:]]+1$' "$d/status" 2>/dev/null || continue
	p=${d#/proc/}
	break
done
`

	// haltScript readies a running guest for Vercel's stop, outside
	// systemd's namespaces: it kills systemd, so every process under it ends
	// at once, with no shutdown, and nothing in the guest writes after the
	// flush that follows.
	haltScript = findSystemd + `[ -z "$p" ] || kill -KILL "$p" 2>/dev/null
sync
exit 0`

	// prepareScript readies the disk of a VM just made, fresh or a copy,
	// before systemd first runs on it. It gives the VM a machine ID of its
	// own: a copy would have its source's, and on a base with none, as
	// Vercel's Arch Linux image is, systemd-firstboot waits at a prompt for
	// good (Dec 13, 2026). Then it makes sure the guest can run systemd, and
	// fails naming what the base lacks. $1 is "fenced" for a VM whose egress
	// is fenced.
	//
	// systemd is installed where the base has none, with apt, under the
	// VM's fence: a VM that can't reach its base's mirror needs a base with
	// systemd. A fenced VM's install fails at the first fetch that fails
	// rather than retrying it; an open one keeps apt's retries.
	prepareScript = `rm -f /var/lib/disco-vm/systemd.log /var/lib/disco-vm/systemd.log.1
id() {
	rm -f /etc/machine-id &&
	tr -d - </proc/sys/kernel/random/uuid >/etc/machine-id &&
	chmod 444 /etc/machine-id || return 1
	if [ -f /var/lib/dbus/machine-id ] && [ ! -L /var/lib/dbus/machine-id ]; then cp -f /etc/machine-id /var/lib/dbus/machine-id; fi
}
id || { echo "writing /etc/machine-id failed" >&2; exit 1; }
need() {
	[ -x /lib/systemd/systemd ] || return 1
	for c in nsenter unshare setpriv runuser setsid flock mount; do command -v "$c" >/dev/null 2>&1 || return 1; done
}
need && exit 0
if ! command -v apt-get >/dev/null 2>&1; then
	echo "the base has no /lib/systemd/systemd, and no apt-get to install it: a vercel VM's base needs systemd and util-linux" >&2
	exit 3
fi
log=$(mktemp -p /var/tmp disco-vm-systemd.XXXXXX) || exit 1
apt=-q update=
if [ "$1" = fenced ]; then
	apt="$apt -o Acquire::Retries=0 -o Acquire::http::Timeout=15 -o Acquire::https::Timeout=15"
	update="-o APT::Update::Error-Mode=any"
fi
if ! { DEBIAN_FRONTEND=noninteractive apt-get $apt $update update && DEBIAN_FRONTEND=noninteractive apt-get $apt install -y --no-install-recommends systemd systemd-sysv dbus util-linux; } </dev/null >"$log" 2>&1 || ! need; then
	echo "the base has no /lib/systemd/systemd, and installing it failed (a VM fenced from its base's package mirror, as --egress none is, needs a base with systemd):" >&2
	tail -n 5 "$log" >&2
	rm -f "$log"
	exit 3
fi
rm -f "$log"`

	// enterScript runs a command in systemd's namespaces: $1 is the token
	// Kill finds it by, $2 its directory, $3 the account it runs as ("" is
	// root), and the rest its argv. setsid makes nsenter, which stays as
	// the command's parent with the token in its arguments, the leader of a
	// session of its own, which killScript ends whole: Vercel runs every
	// command in one session, its agent's. Should nsenter die, the command is
	// sent SIGTERM (setpriv's parent-death signal). Another account's
	// command, which runuser forks and a change of account clears it for, is
	// given its own, tied to runuser's.
	//
	// Once in systemd's namespaces, before anything of the request's, it
	// writes enteredMarker to stdout, which the driver strips. A process that
	// ends without it never ran a shell in systemd's namespaces: none runs
	// (it says so, and exits 125), nsenter lost one that exited between
	// being found and entered, or nsenter, setpriv or sh could not run
	// there. Its exit status could be a command's own, so the marker, not
	// the status, is what tells them apart.
	enterScript = findSystemd + `if [ -z "$p" ]; then echo "systemd is not running in the guest" >&2; exit 125; fi
unset SUDO_COMMAND SUDO_GID SUDO_HOME SUDO_UID SUDO_USER
exec setsid nsenter --target "$p" --all -- setpriv --pdeathsig TERM -- sh -c 'printf "\000disco-vm-entered\000"; cd -- "$2" || exit; u=$3; shift 3
if [ -z "$u" ]; then exec "$@"; fi
exec runuser -u "$u" -- setpriv --pdeathsig TERM -- env HOME="$(getent passwd "$u" | cut -d: -f6)" "$@"' sh "$@"`
	// enteredMarker is what enterScript writes once in systemd's
	// namespaces.
	enteredMarker = "\x00disco-vm-entered\x00"

	// killScript kills the command whose arguments hold the token $1$2, and
	// all it started that did not leave its session: the processes with the
	// token, those in a session one of them leads, and the children of
	// each. It runs outside systemd's namespaces, where all are seen, and
	// passes again until a pass finds none, for 10 s at most. sudo, which
	// Vercel runs a command under, has the token too and is spared: it ends
	// with the command, and says how. A token never seen is a command that
	// ended, once three passes say so.
	killScript = `t=$1$2 k=" " seen= n=0
while [ "$n" -lt 100 ]; do
	left=
	for f in $(printf '%s\n' "$t" | grep -laF -f - /proc/[0-9]*/cmdline 2>/dev/null); do
		d=${f%/cmdline}
		c=$(cat "$d/comm" 2>/dev/null) || continue
		left=1 seen=1
		[ "$c" = sudo ] || k="$k${d#/proc/} "
	done
	all=
	for d in /proc/[0-9]*; do
		{ read -r s <"$d/stat"; } 2>/dev/null || continue
		set -- ${s##*) }
		[ "$1" = Z ] || all="$all ${d#/proc/}:$2:$4"
	done
	more=1
	while [ -n "$more" ]; do
		more=
		for e in $all; do
			pid=${e%%:*} sid=${e##*:} ppid=${e#*:}
			ppid=${ppid%:*}
			case $k in *" $pid "*) continue ;; esac
			case $k in *" $ppid "* | *" $sid "*) k="$k$pid " more=1 ;; esac
		done
	done
	for e in $all; do
		case $k in *" ${e%%:*} "*) left=1; kill -KILL "${e%%:*}" 2>/dev/null ;; esac
	done
	n=$((n + 1))
	if [ -z "$left" ] && { [ -n "$seen" ] || [ "$n" -ge 3 ]; }; then exit 0; fi
	sleep 0.1
done
echo "processes of it still run:$k" >&2
exit 1`

	// reportScript answers the report: whether systemd runs ("running" or
	// "down"), and the tails of its log and of the one before, each after a
	// NUL. It changes nothing.
	reportScript = findSystemd + `if [ -n "$p" ]; then echo running; else echo down; fi
for f in /var/lib/disco-vm/systemd.log /var/lib/disco-vm/systemd.log.1; do
	printf '\000'
	[ ! -e "$f" ] || tail -c "$1" "$f" | tr -d '\000'
done`
)

// prepare readies the disk of a VM just made (prepareScript). fenced is a
// VM whose egress is fenced, whose install of systemd fails fast.
func (m *guestMachine) prepare(ctx context.Context, fenced bool) error {
	fence := ""
	if fenced {
		fence = "fenced"
	}
	if err := m.script(ctx, prepareScript, fence); err != nil {
		return fmt.Errorf("vercel: systemd in %s: %w", m.name, err)
	}
	return nil
}

// script runs one of the driver's scripts outside systemd's namespaces; an
// exit that is not 0 is an error, with what it said.
func (m *guestMachine) script(ctx context.Context, text string, args ...string) error {
	code, _, stderr, err := m.api.run(ctx, m.session, text, args...)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	return err
}

// launchSystemd starts systemdScript, unless it runs already, and waits
// until systemd's process runs (waitLaunched). The script's own lock keeps
// two from running, so a launch that was not answered is asked again.
func (m *guestMachine) launchSystemd(ctx context.Context) error {
	if err := m.api.launch(ctx, m.session, systemdScript); err != nil {
		return fmt.Errorf("vercel: start systemd in %s: %w", m.name, sessionOver(err))
	}
	return m.waitLaunched(ctx)
}

// halt runs haltScript in the guest: systemd killed, then its writes
// flushed, so the stop that follows loses nothing written.
func (m *guestMachine) halt(ctx context.Context) error {
	if err := m.script(ctx, haltScript); err != nil {
		return fmt.Errorf("vercel: flush %s: %w", m.name, err)
	}
	return nil
}

// launchLimit bounds a create's or start's wait for systemd to be
// launched.
var launchLimit = time.Minute

// waitLaunched waits until systemd's process runs in the guest, so a guest
// operation after Create or Start can enter its namespaces. It does not
// wait for systemd's boot to finish: as on any machine, systemd may still
// be booting when the guest is reached, and a caller that needs a unit up
// waits for that unit.
func (m *guestMachine) waitLaunched(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, launchLimit)
	defer cancel()
	last := ""
	for {
		var stderr bytes.Buffer
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, &stderr)
		switch {
		case err != nil && ctx.Err() == nil:
			last = err.Error()
		case err != nil:
		case code == 0:
			return nil
		default:
			last = strings.TrimSpace(fmt.Sprintf("exit %d: %s", code, stderr.String()))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("vercel: systemd was not launched in %s: %w (last: %s)", m.name, ctx.Err(), last)
		case <-time.After(m.poll):
		}
	}
}
