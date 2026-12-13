# boat driver (any host, Linux guest in Boat's cloud)

**Scope:** `pkg/machine/boat`. A VM is a sandbox of Boat's
(https://boat.dev, docs at https://docs.boat.dev), made through its REST API
and reached over SSH. How the driver works is in
[pkg/machine/boat/DESIGN.md](../../pkg/machine/boat/DESIGN.md), and what the
remote drivers share in [remote.md](remote.md). "Boat says" marks the
provider's own claim, read on Dec 13, 2026; the rest was seen on that date.

**Done means:**

1. `machinetest.Run` passes against Boat itself (`go tool task test:boat`),
   and against a fake API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=boat`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status on Dec 13, 2026: 1 and 2 pass but for what needs a hosted URL, and 3
is done. The key this was written with lacks Boat's `host` action, so on Boat
itself `TestConformance` fails in start-attach-and-stop (22 pass, 10 skip, 2
fail, its parent counted) and `internal/e2e` in TestURL (17 pass, 9 skip, 1
fail), both with `api_key_action_forbidden`. What those two check after the
URL is unproven there too: the report of a VM. A run with a key that has
`host` is what is left. Against the fake API all pass.

## What Boat is

Each sandbox is its own virtual machine, with its own kernel, disk and
address; sandboxes share no disk and no processes, and reach each other only
over the network (Boat says). A fresh one runs Ubuntu 24.04 on x86_64, and
boots systemd. Boat offers no choice of region.

Two of Boat's defaults are worth knowing. A sandbox's public IPv6 address is
open on any port a program in it opens, its SSH server's included, and the
driver leaves that so, since it comes in that way. And anyone with a shell
in a guest is root there.

## An account and a key

1. Sign in at https://boat.dev and choose a plan. The first has a 7-day
   trial, which asks for a card (Boat says). The trial runs two sandboxes at
   once, makes 25 an hour, and stops each after two hours.
2. In the dashboard open **API Keys** and create a key. Give it these
   actions: `sandbox.create`, `sandbox.read`, `sandbox.update`,
   `sandbox.stop`, `sandbox.resume`, `sandbox.fork`, `sandbox.delete`,
   `exec`, `network.write`, and `host`. The `evals` preset holds all but
   `sandbox.update` by its description (Boat says; not checked).
   - without `host`, all but `url` works;
   - with `sandbox.delete-own` in place of `sandbox.delete`, only what this
     key made can be removed.
3. Boat shows the key once. Put it in a file only you can read, such as
   `~/.boat.env`, as `BOAT_API_KEY=...`, and load it with
   `set -a; . ~/.boat.env; set +a`.
4. `disco-vm --driver boat info` prints `check:    ok` once the key works.

## Variables

The command line and `go tool task test:boat` read these. A program that
embeds the driver passes the same values in `machine.Config` instead.

| Variable | Flag | Required | Default | What it is, and where it goes |
|---|---|---|---|---|
| `BOAT_API_KEY` | | yes | | The key, sent as a bearer token to `https://boat.dev/api/v1/` alone. Never commit it. |
| `DISCO_VM_BASE` | | no | Boat's own image | The name or share code of a saved Boat snapshot that a fresh VM is made from, sent to Boat's API. Saving one needs the $100 plan, and using one the key's `snapshot.read` (Boat says). Not run against Boat. |
| `BOAT_BASE_URL` | `--boat-base-url` | no | `https://boat.dev` | Another API in place of Boat's, for a test. It is sent the key. |

The rest are every driver's: `DISCO_VM_DRIVER`, `DISCO_VM_POOL` and
`DISCO_VM_DEBUG` ([remote.md](remote.md)).

## A worked example

Run on Dec 13, 2026 with the key loaded, as above, in an empty directory.

```console
$ export DISCO_VM_DRIVER=boat DISCO_VM_POOL=docs-example
$ disco-vm run dev --cpus 2
dev
$ disco-vm exec dev -- sh -c 'systemctl is-system-running; nproc; . /etc/os-release; echo "$PRETTY_NAME"'
running
2
Ubuntu 24.04.4 LTS
$ echo hello > note.txt
$ disco-vm cp note.txt dev:/srv/
$ disco-vm exec dev cat /srv/note.txt
hello
$ disco-vm stop dev
dev
$ disco-vm ls -a
ID           NAME  FROM  OS     RELEASE  STATE    CREATED
bx_unweb5bh  dev   -     linux  -        stopped  just now
$ disco-vm start dev
dev
$ disco-vm exec dev cat /srv/note.txt
hello
$ disco-vm commit dev
disco-vm: dev: instance dev is running; stop it first
$ disco-vm stop dev
dev
$ disco-vm commit dev
dev
$ disco-vm run work --from dev --egress example.com
work
$ disco-vm exec work cat /srv/note.txt
hello
$ disco-vm exec work -- curl -sS -o /dev/null -w '%{http_code}\n' https://example.com
200
$ disco-vm exec work -- curl -sS -m 10 -o /dev/null https://www.iana.org
curl: (6) Could not resolve host: www.iana.org
$ disco-vm cp work:/srv/note.txt out.txt
$ disco-vm rm -f work
work
$ disco-vm rm dev
dev
$ disco-vm ls -a
ID  NAME  FROM  OS  RELEASE  STATE  CREATED
```

`cp` copies into a directory, so the file is `out.txt/note.txt` here.

`disco-vm url work` prints the URL of what the guest serves on
`0.0.0.0:7302`. The key this was run with lacks the `host` action, so it
answered this, and a URL that works is not yet seen:

```console
$ disco-vm url work
disco-vm: boat: work's service: host its port: machine: the key was refused: boat: This API key cannot perform host. (api_key_action_forbidden, 403)
```

The whole took five minutes from far away (about 400 ms to Boat and back).

## What it does, and what it refuses

| | |
|---|---|
| sizes | `--cpus` and `--memory` pick one of Boat's types: 2 vCPUs and 4 GiB, 4 and 8, 8 and 16, 16 and 32. With neither it is 4 and 8, and a copy keeps its source's |
| `stop`, `start` | keeps the disk, and nothing that ran. A start soon after a stop reboots the guest, since Boat kept its machine |
| `commit` | keeps the stopped sandbox. A VM made from it is a copy that lives on without it |
| `--egress none`, `--egress HOSTS` | held outside the VM by Boat, and kept across a stop. A name is allowed on 80 and 443, an address or range on every port |
| `url` | a public `https://...on.boat.dev` URL of the guest's 7302. **Anyone who has it reaches the service**, so the service must check its callers |

| Asked for | The error, each ending `machine: not supported by this driver` unless it says otherwise |
|---|---|
| a size Boat has not | `boat: a VM of 3 vCPUs and 0 MiB: Boat has 2 vCPUs and 4 GiB, 4 vCPUs and 8 GiB, ...` |
| a fence of a private address | `boat: a fence that allows 10.0.0.0/8: Boat's policy allows public addresses and ranges alone` |
| a fence of more than 100 hosts | `boat: a fence of 101 hosts: Boat's policy takes at most 100` |
| `--close-dns` | `driver boat cannot close DNS in an instance's fence` (Boat resolves the names a fence allows) |
| `--bare` | `driver boat cannot make an instance that holds nothing of its provider's account` |
| `--network` | `driver boat cannot place an instance on networks` |
| `--gui` | `driver boat has no display to show` |
| `install` | `driver boat installs nothing from media; create a fresh VM of its base instead` |
| `pause`, `upgrade`, `key issue`, a guest port | refused the same way |
| `url` of a stopped VM | `machine: the instance is not running` |
| `url` with a key that lacks `host` | `machine: the key was refused: boat: This API key cannot perform host. (api_key_action_forbidden, 403)` |

## Limits and costs

Prices and limits are Boat's, read on Dec 13, 2026.

| | |
|---|---|
| a running VM, an hour | $0.018 for 2 vCPUs, $0.036 for 4, $0.072 for 8, $0.20 for 16, by the second |
| a stopped or committed VM | nothing |
| a start | each create, copy and start counts; the $20 plan has 12 a minute, 60 an hour and 200 a day, and charges $0.03 to $0.07 past them |
| running at once | 2 on the trial, 100 on the $20 plan |
| the larger sizes | 8 vCPUs need the $100 plan, 16 the $250 one |
| a fence | the $500 plan, for an account made since December 2026 |
| a stopped VM's disk | **kept for 14 days at least. After that Boat may delete it**, a committed VM's too |

To keep a committed VM longer than 14 days, start it and stop it again, or
make a copy of it: that the 14 days run from the last stop is Boat's claim,
not checked.

What happens at each limit: past the sandboxes running at once a create or
start is refused as at capacity (`limit_reached`), and the driver leaves
nothing. A start past the plan's number, or a size or fence the plan lacks,
fails with Boat's message, which names the plan. A short rate limit is
waited out.

On a trial Boat stops a VM after two hours. Its disk is kept; each command
that attaches to it starts the two hours again.

**A guest that powers itself off is still billed.** Boat goes on running the
machine. After a minute or two `ls` shows the VM stopped: `start` brings it back, and `rm` ends
it. Stop a VM with `disco-vm stop`.

### What is left, and removing it

Nothing is kept on your host. `disco-vm --driver boat --pool POOL ls -a`
lists a pool's VMs, and `rm -f NAME` removes one. In Boat's dashboard they
are named `dvm-<pool>--<name>`. The tests use the pools `conformance`,
`conformance-<hex>` and `e2e`.

## Troubleshooting

Each of these was seen on Boat or, where it says so, on the driver's fake.

| Error | Cause | Fix |
|---|---|---|
| `boat: set BOAT_API_KEY to a Boat API key` | no key in this shell | load it, exported |
| `the key was refused: boat: unauthorized (401)` | a wrong, expired or revoked key | make another |
| `This API key cannot perform ... (api_key_action_forbidden, 403)` | the key lacks the action it names | make a key with it; Boat does not change one |
| `its guest powered itself off, so Boat did not save its disk` (fake) | a `commit` after `poweroff` in the guest | `start` it, then `stop` and `commit` |
| `Final snapshot failed; stop aborted to protect unsaved data` | Boat could not reach the guest to save it, such as one that powered itself off | `start` recovers one that is off; `rm -f` removes it whatever its state |
| `... limit_reached, 429` (fake) | as many run as the plan allows | stop one |
| `trial_auto_stop_required` | never shown: the driver asks again for two hours | |
| the first command after a start takes 10 s and more | the connection is far from Boat, or the guest is rebooting | later commands share the connection within one process |

## Running the tests

`go tool task test:boat` needs `BOAT_API_KEY` alone. On Dec 13, 2026 the
conformance suite took 25 minutes, `internal/e2e` 17, and `TestOnBoat`, what
neither checks (a fence replaced in place, a guest that powers itself off),
5. Together they make about 33 sandboxes, at most two running at once, which
is more than the 25 an hour Boat says a trial may make. Offline,
`go tool task test:driver DRIVER=boat` needs no key.
