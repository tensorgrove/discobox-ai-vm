# pkg/machine/e2b

Linux VMs as E2B sandboxes. How to use it is in
[docs/drivers/e2b.md](../../../docs/drivers/e2b.md), and the rules a change
must keep are in [REVIEW.md](REVIEW.md). What is said here of E2B was seen on
one account, on its free plan, on Dec 14, 2026, with envd 0.12.1, unless it
says otherwise.

| File | What |
|---|---|
| `e2b.go` | the driver: create, start, stop, commit, destroy, and the power states |
| `names.go` | which sandbox and which snapshot is a VM's |
| `edge.go` | fences and URLs, held outside the guest |
| `guest.go` | a running machine, and the script that prepares a guest |
| `envd.go` | processes in the guest, through E2B's agent |
| `api.go` | the control plane's client |
| `config.go` | settings, and where the key is sent |

## What is kept, and where

E2B keeps everything; the host keeps nothing.

- **A VM** is the sandbox whose metadata has `ai.discobox.vm.pool` and
  `ai.discobox.vm.instance`. `.from` is the VM it was copied from, and
  `.created` is when, by the clock of the host that made it: E2B's
  `startedAt` is the last start's. Its instance ID is the sandbox's, which
  never changes.
- **Its name** is not unique to E2B. Of two sandboxes of a name the VM is
  the older by `.created`, then by ID (`resolve`). Two exist only while two
  creates race.
- **Stopped** is `paused` with `pauseMode: filesystem`, E2B's pause with
  `memory: false`. **Paused** is `pauseMode: full`.
- **A commit** is a snapshot (`memory: false`) named
  `dvm-<pool>--<name>--<sandbox>-<start>`, where the start is the
  microsecond the run it was taken in began. A VM started since has another
  `startedAt`, so a snapshot that is no longer the VM's disk never matches.
  A name of 140 characters, the longest there is, was taken.
- **A fence** and whether ports are public are the sandbox's `network`. The
  names a fence allows are also in the guest's `/etc/hosts`.

There is no region: nothing in E2B's API names one, a project being in one.
So the driver has no such setting, and lists all its pool has in the project.

## Every method

| `Driver` | Calls | When one fails |
|---|---|---|
| `Check` | list the pool's sandboxes | the error; `ErrUnauthorized` for a bad key |
| `Create` | list by name; for a copy, read the source and list snapshots; create; read; list by name (the election); run `prepareScript`; pause with no memory; with `Start`, connect | deletes the sandbox it made, and waits until it is unlisted; the error names one it could not delete. A create whose answer was lost is asked again with its idempotency key, which answers the same sandbox, and that is deleted |
| `Instance` | list by name, read by ID | `ErrNotFound` where neither listing has it |
| `Instances` | list, read each by ID, four at a time | one gone by then is left out; any other error fails it |
| `Destroy` | list, read by ID, list snapshots, delete each, delete the sandbox, then read and list until it is gone | `ErrInUse` while a copy exists, after 10 s of asking, with the sandbox untouched |
| `Start`, `Boot` | read, ask envd's health; connect, with `memory: false` for a stopped one; read and ask health until it answers | one that may have started is stopped, or paused, again. `ErrCapacity` at the plan's cap. `Boot` of a paused one is `ErrPaused` |
| `State`, `Attach` | read, ask envd's health | a VM gone is stopped |
| `Commit` | read, list snapshots; connect; `sync`; snapshot; pause with no memory; list snapshots; delete older ones | the VM is stopped again, as it was |
| `SetEgress` | read, health, `PUT network`, read it back, `prepareScript` | an error, where E2B holds another fence than asked |
| `Service`, `Listen` | read; none | |
| `PoolResources` | list sandboxes, list snapshots | |
| `Report` | none | empty: `State` already says whether the guest answers |
| `Install`, `Upgrade`, `View`, `ViewInstall`, `Reach`, `RevokeCredential` | none | `ErrUnsupported` |
| `IssueKey`, `RevokeKey` | none | `ErrCannotIssue` |

| `Machine` | Calls |
|---|---|
| `Exec` | envd's `Start`; see [the guest channel](#the-guest-channel) |
| `Info` | a script: `uname` |
| `Shutdown` | read, health, `sync`, pause with no memory. Nothing is stopped in order: the guest's services see a power cut after a flush. A reboot is `ErrUnsupported` |
| `Kill` | pause with no memory |
| `Pause` | read, health, pause with memory, read |
| `Done` | read and health every two seconds, from the first time it is asked |
| `CopyTo`, `CopyFrom`, `Dial` | `ErrUnsupported` |

### A create always boots twice

E2B starts a sandbox from its template's saved memory, not from power-off:
sandboxes of one template had one boot ID and one `/etc/machine-id`, and so
whatever else a guest takes for random at boot. A VM is to have an identity
of its own, so the driver writes a machine ID made on the host, stops the
sandbox, and only a cold boot is ever handed over. That costs a create with
`Start` about 8 s.

### A commit runs the VM

E2B snapshots a running sandbox alone (a paused one answered 404), so a
commit boots the VM, flushes it, snapshots its disk, and stops it. The
guest's services start and are cut off once: what they write at boot is in
the snapshot. The sandbox stays and is the committed VM, so a commit cut
short at any call loses nothing, and one asked again finds the snapshot it
made.

The snapshot is E2B's, not a VM of the pool. It outlives its sandbox, so
`Destroy` deletes it first: a sandbox deleted with its snapshot left would be
a VM gone from every list but `PoolResources`. A snapshot left so is found
by its name, and `Destroy` of that name clears it.

## Capabilities

| Capability | | Why |
|---|---|---|
| `Commit` | yes | a snapshot, above |
| `Pause` | yes | E2B's own; processes are kept, and the clock was right at resume |
| `Egress` | `none`, `allow` | [below](#fences) |
| `URLs` | ingress and pool, optional | one public URL, [below](#urls) |
| `Keys` | none | the driver has no call that makes a narrower key |
| sizes | no | every `cpuCount` and `memoryMB`, the template's own too, was refused: 400 `sandbox_cpu_count_disabled` and `sandbox_memory_disabled` |
| `close-dns` | no | E2B's edge accepts every TCP connect, a resolver's on port 53 too, and then closes it, so the suite's probe finds a closed one open |
| `URLs.Credential` | no | E2B has a token for private ports, but one for the sandbox's life, so none can be minted for each call |
| `Copy` | no | envd takes files, and not a tar with its modes and links; the core copies over `Exec` |
| `Ports` | no | a guest port is reached at its URL alone |
| `AcrossPools` | no | a copy from another pool would work, and a forward would not |
| `Bare` | no | the guest has E2B's agent and variables; whether anything in it acts for the account was not checked, so nothing is claimed |
| `Networks`, `Members` | no | E2B has no network between sandboxes |
| `MaxRunning` | none | the plan's cap counts every pool and program of the project, so E2B enforces it: `ErrCapacity` |

A fresh VM's base is a template, with no `Format`: `debian:sid` answered 404.

## States, waits, and their bounds

| E2B says | It is |
|---|---|
| `running`, and envd answers `/health` | running |
| `running`, and envd is silent | **stopped**: the guest powered itself off |
| `running`, and envd can't be dialed | running: that says nothing of the guest |
| `paused`, `filesystem` | stopped |
| `paused`, `full` | paused |
| `paused`, `full`, `envdUnresponsiveAtPause` | stopped: only its disk starts again |
| `paused`, no `pauseMode` | still pausing: read again |

Silent is three tries, each a request that was sent and not answered within
5 s, or a 502 or 504; and then the sandbox read again, since it may have been
paused meanwhile. After `systemctl poweroff` and `poweroff -ff` E2B read
`running` for as long as it was watched, and each took 19 s to read as
stopped. A pause with no memory then answers 503, "guest agent is not
responding", for good. `stop` pauses it with memory, which E2B takes, marking
it unresponsive, and `connect` with `memory: false` boots its disk.

| Wait | Bound | Seen |
|---|---|---|
| one call to the control plane, its 429s too | 2 min | 1.4 s, nearly all of it the distance |
| one call that starts or pauses, asked again after | 1 min | 2 to 5 s |
| a sandbox to run, stop, or pause | 5 min | 2 to 5 s |
| a listing to drop a deleted sandbox | 2 min | at once |
| a snapshot still in use after its copy was deleted | 10 s | at once |
| a guest to take a kill, or answer `sync` | 30 s, 2 min | 2 s |
| a stream that says nothing | 90 s | 30 s between keepalives |
| `Done`, where E2B does not answer | 5 min | |

A run is as long as the plan allows. The driver asks for 24 hours, and E2B's
refusal says what it allows ("Timeout cannot be greater than 1 hours"), which
it then asks for, and remembers. The limit counts from the start: setting a
later timeout was answered 204 and changed nothing, so there is no renewal. A
sandbox at its end is paused with its memory (`autoPause`), and nothing but
`Start` resumes it (`autoResume` off).

## The guest channel

envd is a service of the guest's systemd, at `https://49983-<id>.<domain>`,
called with the sandbox's own token, read with the sandbox. The user is in a
Basic authorization with no password; envd gives the process that user's
`HOME` and `USER`. systemd is PID 1 in E2B's templates, so there is no
namespace to enter (ADR 26-11-20-447).

- `Start` is a streamed answer of messages: the PID, output in base64, the
  end. stdin and its close are calls of their own. Every byte value arrived
  both ways.
- A command runs as `setsid --wait -- ARGV`, which keeps envd's PID and leads
  a session. envd's own signal reached one process and left its children, so
  `Close` runs a second command that kills the session. What a command put
  in a session of its own is not the command's (ADR 26-12-09-731), and lives.
- A silent command of 10 minutes 30 seconds ended with its exit code. The
  driver asks for a keepalive every 30 s (`Keepalive-Ping-Interval`), and
  takes 90 s of nothing as a lost stream. Only its reads are timed, so a slow
  reader holds a command as long as it likes.
- A command ends once nothing holds its output: one that left `sleep 20` in
  the background holding it took 20 s.
- A stream that is cut leaves the command running. envd takes another reader
  (`Connect`), but gives it only what is written from then on, so output in
  between is lost with nothing to say so. So a cut stream is
  `ErrUnavailable`, never an exit.
- A stdin call answers once the process has read it, so a write has no bound
  but the process's life. One that fails kills the process. One to a process
  that ended is a 404, and not a failure.
- A token that is refused is read again, once.

It speaks HTTP/1.1: over HTTP/2 an output stream that is not read can hold
up every call on its connection.

## Fences

`network.allowOut` and `denyOut`, with everything denied. E2B holds them
outside the guest, and they outlast a stop.

What a list of names did at first: E2B then opens its resolver, 8.8.8.8, on
**every** port, and https://8.8.8.8/ answered a guest whose list had
`example.com` alone. `dnsServers: []` closes it. No name then resolves, but
for an allowed name E2B connects by the name in the request, whatever address
it was sent to. So the driver closes the resolver under every fence, and
writes each allowed name into `/etc/hosts` at 203.0.113.1, an address kept
for documents. That holds for HTTP on port 80 and TLS on port 443.

So a wildcard is refused (nothing would resolve below it), as is IPv6. A
fence is read back after it is set, its `dnsServers` too, and one that differs
fails the create or the change. `/etc/hosts` is the guest's own to edit, and
gains it nothing: E2B decides by its list.

`PUT network` replaces the egress rules alone; the URLs stay as they were.
E2B takes it for a running sandbox alone, so `SetEgress` of another is
`ErrNotRunning` or `ErrPaused`.

## URLs

`allowPublicTraffic` decides for every port of the sandbox, at create, for
good. It is always sent: E2B says newer projects default to private. On,
`https://<port>-<id>.<domain>` answers anyone; off, 403.
`exposeLocalhostPorts: false` is sent too, and a service of the loopback
alone answered 502. The URL is the same while the VM is stopped (502).

The caller and the pool's peers use the same URL, so the two requests are
one setting: a strict request decides over one that is not, then the ingress
one over the pool's, and two strict ones that differ are refused.

## Where each secret goes

| Secret | Goes to | In |
|---|---|---|
| the API key | `baseUrl`, all paths | `X-API-Key` |
| a sandbox's envd token | `49983-<id>.<domain>` | `X-Access-Token` |

No redirect is followed. No error, log line, or `--debug` line has either.

## Seen on E2B

All on Dec 14, 2026, but where it says.

- A listing missed a sandbox it had shown a moment before (Dec 11, 2026), so
  each is asked twice and merged.
- Pausing a paused sandbox is 409; a snapshot, a network, or a timeout of one
  is 404. Two connects at once both answer 201, and two pauses both 204.
- `startedAt` has nanoseconds while a sandbox runs, and microseconds once it
  is paused.
- A pause with memory, then a connect with `memory: false`, boots the disk
  and loses what was not flushed. A pause with no memory kept writes that
  were never flushed.
- A snapshot's ID has a `/` and a `:`, which its delete's path must escape.
  `GET /templates` never lists one.
- `cannot delete template` (400) for a snapshot with a copy, running or
  paused; its own source does not count.
- A bad envd token is 401; a guest port closed, or a sandbox stopped or gone,
  is 502.
- 429 for the plan's cap says "maximum number of concurrent E2B sandboxes".

`TestLive*` (`live_test.go`) holds on E2B what the shared suites don't ask: a
fence from inside the guest, over a stop and a change; a command as another
user; the child of a command killed; a reader slower than 90 s; a guest that
powered itself off, both ways; a run that reached its end; a staged copy; `SetEgress`; `PoolResources`; machine IDs; and
a URL on, off, and to the loopback.

## Not checked

- A paid plan: its 24 hour runs, its rate limits, and sizes of one's choosing
  (the driver would need to send them, and declare `Sizes`).
- A project in another region.
- A run left to last its whole hour: the end was seen with one cut to ten
  seconds (`TestLiveEndOfARun`).
- What E2B charges to keep a paused sandbox or a snapshot.
- A template that is not Debian, or whose PID 1 is not systemd.
- Whether the guest holds anything of the account (`Bare`).
