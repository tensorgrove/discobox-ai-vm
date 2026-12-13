# vercel driver

A VM is one of [Vercel Sandbox](https://vercel.com/docs/sandbox)'s
persistent sandboxes, a Firecracker microVM in Vercel's cloud, reached
through Vercel's REST API (`https://api.vercel.com`) from any host. How to
use the driver is in [docs/drivers/vercel.md](../../../docs/drivers/vercel.md).
What a change must not break is in [REVIEW.md](REVIEW.md).

The driver keeps nothing on the host. It calls one API host with one key, and
no SDK: the official ones are for TypeScript and Python.

## How a VM is kept on Vercel

| disco-vm's | On Vercel |
|---|---|
| a VM | a sandbox with `persistent: true`, in the configured team and project |
| its name | the sandbox's name, `dvm-<region>-<pool>--<name>`, which Vercel keeps unique in the project |
| its pool | the tag `ai.discobox.vm.pool` = `<region>/<pool>`, which a listing filters by |
| what it was made from | the tag `ai.discobox.vm.from`, the source's name |
| the create that made it | the tag `ai.discobox.vm.create`, a random value, so a failed create removes its own sandbox alone |
| running | a session of the sandbox's that runs |
| stopped | the sandbox with no session; its disk is the sandbox's one snapshot |
| committed | a stopped sandbox, not told apart: that it is committed is the caller's to record |
| its fence | the sandbox's `networkPolicy` |
| its URL | the route of port 7302 |

Vercel runs a sandbox in **sessions**. A stop ends the session and snapshots
the disk; a start (`GET /v2/sandboxes/{name}?resume=true`) begins another
session from the snapshot. A session has an ID, and every guest operation
names it. So a machine attached before a stop never reaches the VM after its
next start: Vercel answers it 410, which is `ErrNotRunning`.

A name is at most 128 characters and a VM's is refused past that before any
call. A sandbox with the right name but not the VM's tags is someone else's:
it is not read, listed or removed, and a create over it is `ErrExists`.

A VM's identity is its name with its creation time. An instance whose sandbox
was removed and made again is another VM (`sandboxOf`).

## Every method, and what it does when a call fails

Paths are below `https://api.vercel.com`, and each call has `?teamId=`.

| Method | Calls | When one fails |
|---|---|---|
| `Check` | `GET /v2/sandboxes` by the pool's tag | the error; 401 and 403 are `ErrUnauthorized` |
| `Create` | `POST /v4/sandboxes`; then in the guest `prepareScript`; then a stop, or with `Start` `systemdScript`; then the listing until it shows the VM | the sandbox is removed, if its create tag is this create's. A create that was not answered is looked for for 20 s first. A removal that fails is in the error, with the sandbox's name |
| `Instance` | `GET /v2/sandboxes/{name}` | `ErrNotFound` for a 404 or a sandbox that isn't the VM's |
| `Instances`, `PoolResources` | the listing, to its last page | a cursor that comes back is an error, never a short list |
| `Start`, `Boot` | the read until it is not stopping; `PATCH` of the session limit if it differs; the resume; `systemdScript`, then `true` in systemd's namespaces until it answers | the session it started is stopped; one that ran before is left |
| `State` | the read | a VM gone is `stopped` |
| `Attach` | the read | `ErrNotRunning` unless it runs |
| `Shutdown` | `haltScript` in the guest, then `POST .../stop`, then the session until it is `stopped` | a flush that fails stops nothing; the caller then kills |
| `Kill` | the stop and the wait, with nothing in the guest | a session that ended `failed` or `aborted` is an error: its disk may be as it was at its last stop |
| `Exec` | `POST .../cmd`, its answer a stream | see "The guest channel" |
| `Commit` | the read alone | a running VM is refused |
| `Destroy` | `DELETE /v2/sandboxes/{name}?deleteOrphanSnapshots=true`; the read until 404; the listing until it is gone | asked again while the sandbox is still there |
| `SetEgress` | `POST .../network-policy` of the session; the read until the session and the sandbox both hold it | a stopped VM is `ErrNotRunning` |
| `Service` | the read | `ErrNotFound` for a VM gone; empty for a VM whose URL was asked off |
| `Report` | the read; `reportScript` in the guest | `unknown`, with the failure in the component |

A call Vercel refused is an error at once. One it never answered, or answered
5xx, may have been done: a stop, a delete, a resume and a stdin write are
asked again, since each is safe twice; a create is not, and is looked for. An
answer may never come at all: one call in the first full run was held for 5
minutes, and the session it had to do with had stopped. So the calls that are
safe twice are given up after 20 s or a minute, and the session is read beside
a stop rather than after it. A 502, 503 or 504 is `ErrUnavailable`. A 429 on a
create or a start whose code does not speak of a rate is `ErrCapacity`.

## Capabilities

| Capability | Declared | Why |
|---|---|---|
| `GuestOS` | linux | all Vercel runs |
| `Commit` | yes | a stopped sandbox's snapshot makes another sandbox, which stands alone |
| `Egress` | `none`, `allow` | Vercel's firewall, outside the VM |
| `Egress` `close-dns` | no | Vercel's resolver answers the allowed names, and every name under a list of ranges alone; and its proxy accepts a TCP connect to any resolver's port 53 before it cuts it |
| `URLs` | both scopes optional | one public URL is both, and a port not opened has none |
| `URLs.Credential` | no | Vercel's URL is public, with no token of its own |
| `Definition.Sizes` | yes | `resources` at create |
| `Copy` | no | Vercel's file calls write and read files with a size limit and none of the copy contract's modes, links and kept directories. The core copies over Exec |
| `Pause` | no | a stop keeps the disk and no memory |
| `Keys` | none | an access token reaches a whole team, so none is a pool's alone |
| `Bare` | no | not checked, see the end |
| `Networks`, `Members`, `HostAccount` | no | Vercel has no network between sandboxes that the driver could hold a pool's boundary with |
| `Ports` | no | a port is reached at its URL alone |
| `AcrossPools` | no | the capability is two things: a copy of another pool's committed VM, and a forward to another pool's instance. Vercel could do the first, within a project and a region. It has no path for the second, and the capability can't be declared by half |
| `MaxRunning`, `MaxMachines` | no | the plan caps sandboxes running at once (10 on Hobby, Vercel's claim) across the whole team, and no call reports the cap |
| `Install`, `View`, `Upgrade` | no | no media, no display, and a new root would discard the workspace |

## A machine

`POST /v4/sandboxes` sends the name, region, image or source snapshot, size,
session limit, port 7302, tags, firewall, and what becomes of the disk:
`persistent: true`, `snapshotExpiration: 0` (never) and one snapshot kept.
Vercel's own default deletes a snapshot after 30 days, which would lose a
stopped VM.

**Base.** An image of Vercel's registry (`vcr.vercel.com/...`), or Vercel's
default when empty. Vercel pulls from no other registry, so the definition
gives the base no format: an embedder that fills an "OCI image" base would
fill one Vercel can't run.

**Size.** Vercel ties memory to vCPUs at 2 GiB each, with 1 vCPU or an even
number. Either one gives both; a pair it has no size for is refused, not
rounded. Asked for none, a fresh VM has Vercel's default (2 vCPUs, 4 GiB) and
a copy has its source's. Past the plan's most vCPUs Vercel answers 400.

**The disk.** It is 64 GB, xfs, on every image and size seen.

**The session limit.** `sessionMinutes` (45 by default, Hobby's most). Vercel
stops the VM when it is reached, with no warning to the guest, and keeps its
disk. A start begins a new session with the whole limit. The limit is not
extended while a VM runs: Vercel refuses to go past the plan's most.

**The machine ID.** `prepareScript` writes a new `/etc/machine-id` at every
create. A copy would otherwise have its source's. Vercel's Arch image has
none at all, and there systemd's first boot waits at a prompt for good.

**systemd.** Vercel's own init is PID 1 and runs nothing of the image's, so
the driver runs systemd as every Linux guest of disco-vm's has it (ADR
26-11-20-447), as daytona does: `systemdScript`, a command of Vercel's that
lasts as long as systemd does, gives it a PID and a mount namespace of its
own. A base with no systemd has it installed with `apt-get` at create, under
the VM's fence. A lock keeps two from running. Its console is
`/var/lib/disco-vm/systemd.log`, with the last one's at `.1`.

## The guest channel

A guest operation is a command of the session's, as root with `sudo`, whose
script (`enterScript`) enters systemd's namespaces, writes a marker, and then
runs what was asked. Output before the marker is the script's own. A command
that ends with no marker never entered, and is `ErrGuestNotRunning`.

**Output.** The call that starts a command answers with a stream of CBOR
frames: the command's record, its output as it comes, and its record again
with the exit code. Vercel cuts a stream that lasts: one ended at 341 s, with
no error, while its command ran on. So a stream that ends without the exit
code is picked up from the command's logs, which start from the first byte;
what was passed on already is skipped, by count, for stdout and stderr each.
The logs end when the command does and do not say how, so the exit code is
then asked for (`?wait=true`). Five failures in a row with nothing new read
end the process with `ErrUnavailable`: how it ended is not known. So does a
VM that stopped under its command.

Vercel keeps all of a command's output, so a slow reader loses nothing. The
driver holds at most 2 MiB of it unread.

**Stdin.** 512 KiB a call, each with its offset, so a chunk sent twice is
written once. Vercel holds the call until the command reads, and answers 504
after 30 s: the driver keeps waiting while the command runs. Stdin that does
not all arrive kills the process and fails its `Wait`: an end of input after
half a file would look like success.

**Kill.** Vercel's own kill reaches the `sudo` it runs a command under, not
the command. `killScript` is a second command. It finds the first by a random
token in its arguments, and kills its session and the children of each
process in it, until a pass finds none. `Close` returns nil only once that
has answered. A process that left the command's session (`setsid`, or a unit
of systemd's) is not the command's.

**What Vercel can read.** It records each command's arguments, and lists
them to anyone with the project's key. The environment is sent apart and is
not in the listing.

## Fences

`none` is `deny-all`. A list is `custom`: names and wildcards as
`allowedDomains`, IPv4 addresses and ranges as `allowedCIDRs`, an address as
a range of one. Vercel keeps the two apart, so a mixed list reads back
grouped, names first. IPv6 is refused, and so is a range with host bits set.

The fence goes in the create, so it holds from the first moment, and what the
session reports is checked against it. A resumed session takes the sandbox's,
and is stopped if it doesn't hold it. `SetEgress` writes the session's, which
Vercel also makes the sandbox's. A `PATCH` of the sandbox changes only the
stored one, which a running VM would not hold.

A list of names holds by name: HTTPS to an allowed name works, and plain HTTP
to it is reset. A list of ranges holds by address, and resolves every name.

## URLs

One port, 7302, has a URL: `https://sb-<id>.vercel.run`. It is public: the
service in the guest must authenticate its callers. It is the same across a
stop and a start, and answers nothing useful while the VM is stopped. A copy
has another. Vercel's proxy reaches a listener on all the guest's addresses,
and one on loopback too; the service file says `tcp:0.0.0.0:7302`.

A request for the two scopes that differs is met for the strict one, or for
ingress where neither is. Both strict and different is refused.

## Where each secret goes

The key is the only secret. It goes in `Authorization` to `api.vercel.com`
alone, or to `baseUrl` in its place, and nowhere else: one host serves
sandboxes and what runs in them. The client follows no redirect. It speaks
HTTP/1.1 alone, since over HTTP/2 a command's stream that nobody drains would
hold up every other call. The key is never put in a guest, a command, a tag
or a log.

## States, waits and times

A session is `pending`, `running`, `stopping`, `snapshotting`, then
`stopped`, `failed` or `aborted`. A sandbox is `running`, `stopping` or
`stopped`. Every wait reads again each second.

| Wait | Bound | Measured Dec 13, 2026, `iad1` |
|---|---|---|
| a read's answer | 20 s, three tries | well under a second |
| a create's answer | 5 min | 1.4 s fresh, 1.5 s a copy; running at once |
| a create stopped (`create`) | | 6.9 s with Vercel's Arch image |
| a resume's answer | 1 min, three tries | 1.5 to 2 s |
| `start` to its return | 1 min for systemd to launch | 5.3 s |
| a stop, its disk kept | 10 min | 3.3 s |
| systemd's install on Vercel's default image | none but the caller's | about 6 s; 12 s for the whole create, started |
| a delete | 10 min, 1 min a try | 404 at the next read |
| Vercel's removal of a deleted VM's snapshot | none: not waited for | seconds to over 20 minutes |
| the listing after a create or a delete | 2 min | at once |
| a command's start | 1 min | well under a second |
| a kill | 45 s (the script's own is 10 s) | about a second |
| a silent output stream | 10 min, then picked up again | |

## Seen on Vercel

All on Dec 13, 2026, on a Hobby team in `iad1`.

- A taken name is a 400 `bad_request` whose message says "already exists",
  the same code as any bad request.
- `POST .../stop` with no body is a 415. The driver sends `{}`. A second stop
  is a 200.
- Memory that isn't 2 GiB a vCPU, more than 4 vCPUs, and a session past 45
  minutes are each a 400. An unknown image is a 404. A snapshot of another
  region is a 400 `snapshot_region_mismatch`.
- Vercel's resume answer lists a second route, port 26661, marked `system`.
  The service's is found by its port.
- A write not flushed survived a stop. `/run` is on the disk and survives one
  too. The hostname is the session's and changes at each start.
- A command on a session that stopped is a 410 `sandbox_stopped`.
- A stopped VM's URL answers 410 or 502, and does not start it. A running one
  with nothing listening answers 502.
- A copy kept its disk across a stop and a start after its source was
  deleted with its snapshots.
- A delete is done at once, and the VM's snapshot goes later, though it was
  asked for with the delete. Of eight waiting at 08:50:37, made from 08:40 on,
  four were gone by 09:05:00 with nothing done, and not in the order they were
  made; the last was gone by 09:10:31. They are in no listing of VMs. Vercel's reference says it deletes them
  asynchronously. The driver leaves them to it: deleting one by its ID could
  take the disk from under a copy that runs from it.
- A command's exit code is null in every read until one asked to wait.
- On Vercel's default image, systemd reads `degraded`: only
  `systemd-modules-load.service` fails, since the guest loads no kernel
  modules. On the Arch image it reads `running`.
- `SetEgress` on a running VM held for the next connection: a name open before
  it did not resolve after.
- A command that doesn't exist exits 1, `sudo`'s.
- 60 MB of output came whole to a slow reader, and whole again from the logs.
- A snapshot of the Arch image is about 360 MB, and of the default one 870.

## Not checked

- `Bare`: whether a sandbox holds anything of the account. The driver was
  built with one API key, and using any credential a guest holds was ruled
  out, so it is not declared.
- What a start past the plan's running sandboxes answers. Vercel documents a
  429; which code it has was not seen, and the fake's is made up.
- What a create answers once a month's quota is used.
- A plan other than Hobby: more than 4 vCPUs, and sessions past 45 minutes.
- Any region but `iad1`.
- Whether a fence put on a running VM cuts a connection already open.
- A stop of a disk with many gigabytes written.
- What a deleted snapshot does to a copy still running from it, once Vercel
  has really removed it. A copy had its disk after its source's delete, but
  only minutes after.
- How Vercel answers past its 1,000 requests a minute (Hobby). The driver
  doesn't wait such a 429 out: it is the call's error.
- A session reaching its limit while a command runs in it.
