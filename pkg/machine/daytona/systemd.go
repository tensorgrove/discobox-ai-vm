package daytona

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A daytona guest runs systemd, as every Linux guest of disco-vm's does (ADR
// 26-11-20-447). Daytona's daemon is the sandbox's PID 1 and runs nothing of
// the image's, so the driver has the toolbox run systemd as a process, at
// every start: PID 1 of a PID and mount namespace of its own, which every
// guest operation enters.

// systemdProcess is the name of the toolbox's process that runs systemd. The
// toolbox refuses a second live process of a name.
const systemdProcess = "disco-vm-systemd"

const (
	// ensureScript makes the guest one that can run systemd, at Create: it
	// installs it with apt where the image has none, and fails naming what
	// the image lacks.
	ensureScript = `need() {
	[ -x /lib/systemd/systemd ] || return 1
	for c in nsenter unshare setpriv runuser mount; do command -v "$c" >/dev/null 2>&1 || return 1; done
}
need && exit 0
if ! command -v apt-get >/dev/null 2>&1; then
	echo "the base has no /lib/systemd/systemd, and no apt-get to install it: a daytona VM's base needs systemd and util-linux" >&2
	exit 3
fi
log=$(mktemp -p /var/tmp disco-vm-systemd.XXXXXX) || exit 1
if ! { DEBIAN_FRONTEND=noninteractive apt-get -q update && DEBIAN_FRONTEND=noninteractive apt-get -q install -y --no-install-recommends systemd systemd-sysv dbus util-linux; } >"$log" 2>&1 </dev/null || ! need; then
	echo "the base has no /lib/systemd/systemd, and installing it with apt failed:" >&2
	tail -n 5 "$log" >&2
	rm -f "$log"
	exit 3
fi
rm -f "$log"`

	// systemdScript runs systemd as PID 1 of new PID and mount namespaces.
	// $1 is the sandbox's ID and $2 the VM's name.
	//
	// A sandbox whose disk names another, or none, is at its first boot: it
	// is fresh, or a fork, whose disk is its source's. It gets a machine ID
	// of its own, since systemd's first boot with none may wait at a prompt
	// and a fork's is its source's, and its VM's name as its hostname.
	//
	// The guest's kernel has no modules to load, so the unit that loads them
	// is masked: it failed every boot and left the system degraded.
	//
	// A guest that powers itself off ends systemd with SIGINT, as the kernel
	// has a PID namespace's init end at a power-off, and one that reboots
	// with SIGHUP. Neither reaches Daytona, so a power-off is made one here:
	// a reset of the machine, its writes flushed, which ends the VM, and
	// Daytona reads it stopped within seconds. Its kernel's own power-off
	// (poweroff -ff, sysrq o) halts it and leaves Daytona reading it running,
	// for minutes (seen Dec 13, 2026). A reboot runs systemd again.
	systemdScript = `exec </dev/null
if [ "$(cat /etc/disco-vm-sandbox 2>/dev/null)" != "$1" ]; then
	id=$(tr -d - </proc/sys/kernel/random/uuid) || exit
	rm -f /etc/machine-id
	printf '%s\n' "$id" >/etc/machine-id || exit
	[ -L /var/lib/dbus/machine-id ] || rm -f /var/lib/dbus/machine-id
	printf '%s\n' "$2" >/etc/hostname
	printf '%s\n' "$1" >/etc/disco-vm-sandbox || exit
fi
mount --make-rshared / || exit
mkdir -p /run/systemd/system && ln -sfn /dev/null /run/systemd/system/systemd-modules-load.service
u=
trap '[ -z "$u" ] || kill -KILL "$u"; exit 143' TERM INT HUP
while :; do
	unshare --pid --fork --mount-proc --propagation slave --kill-child /lib/systemd/systemd --system --unit=multi-user.target &
	u=$!
	wait "$u"
	r=$?
	echo "systemd ended: $r"
	case $r in
	130) sync; echo b >/proc/sysrq-trigger; exit 130 ;;
	129) ;;
	*) exit "$r" ;;
	esac
done`

	// findSystemd sets p to systemd's PID, outside its namespaces: the
	// process whose PID in its own is 1.
	findSystemd = `p=
for d in /proc/[0-9]*; do
	[ "$(cat "$d/comm" 2>/dev/null)" = systemd ] || continue
	grep -Eq '^NSpid:[[:space:]]+[0-9]+[[:space:]]+1$' "$d/status" 2>/dev/null || continue
	p=${d#/proc/}
	break
done
`

	// haltScript readies a running guest for Daytona's stop: it kills
	// systemd, and so everything under it, at once, then flushes what the
	// guest wrote.
	haltScript = findSystemd + `[ -z "$p" ] || kill -KILL "$p" 2>/dev/null
sync`

	// enterScript runs a command in systemd's namespaces: $1 is its
	// directory, $2 the account it runs as ("" is root), and the rest its
	// argv. Daytona's kill reaches every process its process started,
	// whatever namespace or session it is in (seen Dec 13, 2026).
	//
	// Once in systemd's namespaces, before anything of the request's, it
	// writes enteredMarker to stdout, which the driver strips. One that ends
	// without it never ran the command: its exit status could be a command's
	// own, so the marker, not the status, tells them apart.
	enterScript = findSystemd + `if [ -z "$p" ]; then echo "systemd is not running in the guest" >&2; exit 125; fi
exec nsenter --target "$p" --all -- setpriv --pdeathsig TERM -- sh -c 'printf "\000disco-vm-entered\000"; cd -- "$1" || exit; u=$2; shift 2
if [ -z "$u" ]; then exec "$@"; fi
exec runuser -u "$u" -- setpriv --pdeathsig TERM -- env HOME="$(getent passwd "$u" | cut -d: -f6)" "$@"' sh "$@"`
	enteredMarker = "\x00disco-vm-entered\x00"
)

// script is the argv that runs a script with sh, with args after it as $1
// and on.
func script(text string, args ...string) []string {
	return append([]string{"sh", "-c", text, "sh"}, args...)
}

// ensureSystemd makes a fresh sandbox's guest one that can run systemd.
func (t *toolbox) ensureSystemd(ctx context.Context, name string) error {
	code, _, stderr, err := t.run(ctx, script(ensureScript)...)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
	}
	if err != nil {
		return fmt.Errorf("daytona: systemd in %s: %w", name, err)
	}
	return nil
}

// launch has the toolbox run systemd, unless it does. Its name makes a
// repeat of a launch whose answer was lost safe.
func (t *toolbox) launch(ctx context.Context, name string) error {
	spec := processSpec{Argv: script(systemdScript, t.id, name), Name: systemdProcess, Cwd: "/", Stdin: "closed", KeepLogs: "until_cleanup"}
	err := repeat(ctx, func() error { return t.call(ctx, http.MethodPost, "/processes", spec, nil) })
	if codeOf(err) == "NAME_CONFLICT" {
		return nil
	}
	return err
}

// launchLimit bounds the wait for systemd to run.
var launchLimit = time.Minute

// waitLaunched waits until a command enters systemd's namespaces. It does not
// wait for systemd's boot to finish: as on any machine, a caller that needs a
// unit up waits for that unit.
func (m *guestMachine) waitLaunched(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, launchLimit)
	defer cancel()
	last := ""
	for {
		var stderr bytes.Buffer
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, &stderr)
		switch {
		case err == nil && code == 0:
			return nil
		case err == nil:
			last = strings.TrimSpace(fmt.Sprintf("exit %d: %s", code, stderr.String()))
		case ctx.Err() == nil:
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: systemd did not start in %s: %w (last: %s)", m.name, ctx.Err(), last)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// haltLimit bounds the halt before a stop, which goes on whether or not it
// worked.
const haltLimit = 20 * time.Second

// haltQuietly kills systemd and flushes the guest's writes before a stop that
// goes on regardless.
func (t *toolbox) haltQuietly(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, haltLimit)
	defer cancel()
	_, _, _, _ = t.run(ctx, script(haltScript)...)
}
