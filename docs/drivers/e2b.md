# e2b driver (any host, Linux guest in E2B's cloud)

**Scope:** `pkg/machine/e2b`: what it needs, how to use it, and what it
refuses. How it works is in
[pkg/machine/e2b/DESIGN.md](../../pkg/machine/e2b/DESIGN.md), and what every
remote driver shares in [remote.md](remote.md).

**Done means:**

1. `machinetest.Run` passes against E2B itself (`go tool task test:e2b`),
   and against a fake of its API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=e2b`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

What has passed, and when, is in the root
[DESIGN.md](../../DESIGN.md#what-is-proven-and-where)'s proof table. What
this page says of E2B was seen on one account on Dec 14, 2026, on its free
plan, unless it is called E2B's own claim, which its documents
(https://e2b.dev/docs) made that day.

## What E2B is

E2B (https://e2b.dev) runs sandboxes, each a Firecracker microVM with a
kernel of its own, which is what isolates one VM from another. A sandbox is
made from a *template*: a disk, a size, and a saved memory. The driver calls
E2B's REST API for the sandbox, and E2B's agent in the guest, `envd`, for
commands. No agent of disco-vm's is in the guest.

| disco-vm | E2B |
|---|---|
| a VM | a sandbox, labeled in its metadata with its pool and name |
| its base | a template, by name or ID; not an OCI image |
| stopped | paused with its disk alone, so a start is a cold boot |
| paused | paused with its memory too |
| committed | the stopped sandbox, and a snapshot of its disk |

E2B's own `base` template, the default, is Debian 12 with systemd as PID 1,
2 vCPUs, 512 MiB of memory, and a disk of about 22 GB.
`systemctl is-system-running` says `degraded` there: the template's own
`systemd-network-generator` fails at every boot.

## Getting a key

1. Make an account at https://e2b.dev. E2B says a new one gets $100 of
   credit once, and needs no card, though it asks some for a $5 payment.
2. Make a project for disco-vm alone: the pool's filter is all that keeps
   the driver from what else is in it.
3. In E2B's console (https://console.e2b.dev), on the project's API keys
   page, create a key.
4. Keep it out of the shell's history and of any repository, such as in a
   file only you can read:

   ```sh
   (umask 077; printf 'E2B_API_KEY=%s\n' 'PASTE IT HERE' > ~/.e2b.env)
   set -a; . ~/.e2b.env; set +a
   disco-vm --driver e2b ls -a
   ```

   An empty list, with its header, is a key that works.

## Settings

| Variable | Flag | Required | Default | What it is, and where it goes |
|---|---|---|---|---|
| `E2B_API_KEY` | | yes | | The project's API key. Sent to `E2B_API_URL` alone, in the header `X-API-Key`; never to a guest. |
| `DISCO_VM_BASE` | | no | `base` | The template a fresh VM runs: one of E2B's public ones, or the project's own. It sets the VM's size. |
| `E2B_DOMAIN` | `--e2b-domain` | no | `e2b.app` | The domain sandboxes are reached below. Each sandbox's own access token is sent to it. |
| `E2B_API_URL` | `--e2b-base-url` | no | `https://api.e2b.app` | E2B's API. It is sent the key, so it is `https`, or `http` to a loopback address. |
| `DISCO_VM_POOL` | `--pool` | no | `default` | The pool, in each sandbox's metadata and each snapshot's name. |

There is no region to set: a project is in one. E2B says a project in
another region has a domain and an API of its own; set both. The driver has
not been tried on one.

The driver needs `systemd` and `setsid` in the template, and for `cp` the
tools the core's copy uses (`tar`, `mktemp`, `dd`, `sha256sum`, `find`, and
the coreutils). `base` has them all. The driver builds no template: make one
with E2B's CLI, or make a VM, shape it, and commit it.

## A worked example

```console
$ export DISCO_VM_DRIVER=e2b DISCO_VM_POOL=demo
$ disco-vm create web
web
$ disco-vm start web
web
$ disco-vm exec web -- sh -c 'id -un; . /etc/os-release; echo "$PRETTY_NAME"; systemctl is-system-running'
root
Debian GNU/Linux 12 (bookworm)
degraded
$ echo '<h1>hello</h1>' > index.html
$ disco-vm cp index.html web:/srv/site
$ disco-vm exec web -- ls -l /srv/site
total 4
-rw-rw-r-- 1 root root 15 Dec 14 09:25 index.html
$ disco-vm exec web -- systemd-run --unit=site -p WorkingDirectory=/srv/site python3 -m http.server 7302
Running as unit: site.service
$ curl -s --retry 5 --retry-all-errors "$(disco-vm url web)/index.html"
<h1>hello</h1>
```

`disco-vm url web` prints `https://7302-SANDBOX.e2b.app`, which anyone can
open: see [URLs](#urls). A stop keeps the disk, and a pause the memory too:

```console
$ disco-vm stop web
web
$ disco-vm start web
web
$ disco-vm exec web -- cat /srv/site/index.html
<h1>hello</h1>
$ disco-vm pause web
web
$ disco-vm ls -a
ID            NAME  FROM  OS     RELEASE  STATE   CREATED
imcymoe8rt9c  web   -     linux  -        paused  1 minutes ago
$ disco-vm start web
web
$ disco-vm stop web
web
```

Commit it, and make a copy that reaches one host and no other:

```console
$ disco-vm commit web
web
$ disco-vm create web2 --from web --egress example.com
web2
$ disco-vm start web2
web2
$ disco-vm exec web2 -- cat /srv/site/index.html
<h1>hello</h1>
$ disco-vm exec web2 -- curl -s -o /dev/null -w '%{http_code}\n' https://example.com
200
$ disco-vm exec web2 -- curl -sS -m 8 https://8.8.8.8
curl: (35) OpenSSL SSL_connect: SSL_ERROR_SYSCALL in connection to 8.8.8.8:443
```

Remove the copy first: E2B keeps a snapshot while a sandbox made from it
exists, so `rm web` before this fails, and removes nothing.

```console
$ disco-vm rm -f web2
web2
$ disco-vm rm web
web
$ disco-vm ls -a
ID  NAME  FROM  OS  RELEASE  STATE  CREATED
```

From a host where a call to E2B takes 1.4 s, a create took 13 s, a start
12 s, a stop 10 to 12 s, a commit 21 s, a copy of a committed VM 16 s, and
an `exec` 7 s. `--debug` prints each call and its time.

## URLs

A VM's service is what listens on port 7302 of all its addresses, at
`https://7302-SANDBOX.e2b.app`. The URL is the same for the VM's life,
running or stopped, for you and for the pool's other VMs. E2B terminates its
TLS.

- It is **public**, and takes no credential: the service must authenticate
  its callers.
- It is one setting for the whole guest: **every** port a program listens on
  at all addresses has such a URL, SSH and databases included. Bind what is
  not for everyone to `127.0.0.1`, which has none.
- `--url ingress=off` makes a VM with no public port: E2B answers `403`. The
  ingress URL and the pool URL are one, so either asked off is both off.
- It is set at create, for good.

## Fences

| `--egress` | What the guest reaches |
|---|---|
| none given | all the internet, with E2B's resolver |
| `none` | nothing |
| addresses and ranges, IPv4 | those |
| host names | those, by HTTP and HTTPS on ports 80 and 443 alone |

E2B holds a fence outside the guest, where its root can't loosen it, and it
lasts across a stop and a start. A fenced guest has no resolver: the driver
writes each allowed name into its `/etc/hosts`, at an address that is no
host's, and E2B connects by the name the request gives. So a name works over
HTTP and HTTPS, and not over SSH or another protocol. No other name
resolves.

A connection that is refused is accepted first and then closed, so a tool
says `SSL_ERROR_SYSCALL` or `Empty reply`, not `Connection refused`.

## What it does not do

Each is refused before anything is made, with `machine.ErrUnsupported`
unless it says otherwise.

| Asked | Why |
|---|---|
| `--cpus`, `--memory` | A VM has its template's size. E2B refused every other on this plan, and even the template's own. |
| `--close-dns` | E2B accepts a TCP connect to a resolver before it closes it, so a closed one can look open. No fenced guest has a resolver all the same. |
| a fence of `*.example.com`, of IPv6, or of `192.0.2.7/24` | No name below a wildcard would resolve; E2B's rules are IPv4's; and a range has no host bits (a plain error). |
| one URL strictly on and the other strictly off | They are one. |
| `--network`, `--bare`, forwards, another pool's VM, `--gui`, an install | E2B has none, or the driver claims none. |
| keys (`key issue`) | `machine.ErrCannotIssue`: the driver makes no key narrower than the project's. |
| a reboot | Stop it and start it. |

## Limits, and what costs money

E2B's claims are from its pricing and limits pages.

| Limit | Free plan | Pro ($150 a month) | At the limit |
|---|---|---|---|
| one run of a VM | 1 hour (seen) | 24 hours (E2B's claim) | E2B pauses the VM with its memory. `ps` says `paused`, and `start` resumes it for another run. Nothing in a run extends it. |
| VMs running at once | 10 (seen) | 100 and up (E2B's claim) | `machine.ErrCapacity`; stop one. |
| creates | 1 a second (E2B's claim) | 5 a second (E2B's claim) | The driver waits and asks again. |

E2B says it bills a running sandbox by the second, for its vCPUs and memory,
and bills no compute for a paused one. A create and a commit run the VM for
some seconds. It says it keeps a paused sandbox with no limit on time, so a
VM stopped and forgotten stays; the pages read give no price for a paused
sandbox's or a snapshot's storage.

To find what is left, ask for the pool, and then for the whole project:

```sh
disco-vm --driver e2b --pool demo ls -a
curl -s -H "X-API-Key: $E2B_API_KEY" 'https://api.e2b.app/v2/sandboxes?state=running,paused'
curl -s -H "X-API-Key: $E2B_API_KEY" https://api.e2b.app/snapshots
```

A sandbox's `metadata` names its pool and VM (`ai.discobox.vm.*`), and a
snapshot is `PROJECT/dvm-POOL--VM--SANDBOX-TIME:default`. `disco-vm rm`
removes both. To remove one by hand, with the sandboxes made from a snapshot
first, and the snapshot's `/` and `:` written `%2F` and `%3A`:

```sh
curl -X DELETE -H "X-API-Key: $E2B_API_KEY" https://api.e2b.app/sandboxes/SANDBOX
curl -X DELETE -H "X-API-Key: $E2B_API_KEY" https://api.e2b.app/templates/PROJECT%2Fdvm-POOL--VM--SANDBOX-TIME%3Adefault
```

## Troubleshooting

| What it says | Why | What to do |
|---|---|---|
| `no key: set E2B_API_KEY` | None is in the environment. | Load the file it is in. |
| a 401, `machine.ErrUnauthorized` | The key is wrong or deleted. | Make another. |
| `template 'debian:sid' not found (404)` | `DISCO_VM_BASE` is an image. | Name a template. |
| `a VM has the size of the template it is made from` | `--cpus` or `--memory`. | Leave them out, or use a template of that size. |
| `you have reached the maximum number of concurrent E2B sandboxes` | The plan's cap. | Stop a VM, of any pool. |
| `the instance is paused; start it to resume it` | The run reached its longest, or someone paused it. | `disco-vm start VM`. |
| `a VM created from it still needs its disk` | `rm` of a committed VM that has copies. | Remove them first. |
| `has no snapshot of its disk as it is now: commit it first` | `--from` a VM never committed, or started since. | Stop it and commit it. |
| `its output stream ended before the process did, and it may still run` | The connection to the guest was cut, or went silent for 90 s. | Look in the guest before you run it again. |
| `exec` does not return, and its command has | A child it left in the background holds its output. | Send the child's to a file or `/dev/null`, or use `systemd-run`. |
| the URL answers `502` | Nothing listens on 7302 at all addresses, or the VM is stopped. | Start it; bind to `0.0.0.0`. |
| the URL answers `403` | It was asked off. | Make the VM again with it on. |
| a VM reads `stopped` that nobody stopped | Its guest powered itself off. E2B calls it running, and bills it, until it is started, stopped, or removed. | `disco-vm start VM`, or `rm`. |

A guest that is too busy to answer E2B's agent for 15 seconds also reads as
stopped, and a `start` then boots it again from its disk.

## Running the tests

`go tool task test:driver DRIVER=e2b` is offline. With `LIVE=1` and
`DISCO_VM_E2E_LASTING_URL=1` it runs on E2B too. `go tool task test:e2b` runs
those and the driver's own live tests (`TestLive*`). Both need `E2B_API_KEY`,
make sandboxes and snapshots, and remove them.
