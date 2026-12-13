# pkg/machine/boat

A VM is the live sandbox its labels name, and nothing is kept on the host.
See [docs/drivers/boat.md](../../../docs/drivers/boat.md) for using the
driver, and [REVIEW.md](REVIEW.md) for what a change must not break. "Boat
says" marks the provider's own claim, from its docs read on Dec 13, 2026;
the rest was seen on that date.

Boat's sandbox is a whole Linux machine: its own kernel, disk, systemd and
network, behind a REST API. Its guest is reached over SSH.

## How a VM is kept

- **A VM is the sandbox labeled with its pool and its name**
  (`ai.discobox.vm.pool`, `ai.discobox.vm.instance`), found by Boat's label
  filter, which ANDs. `ai.discobox.vm.from` is the VM it was copied from,
  and `ai.discobox.vm.ingress` and `ai.discobox.vm.pool-url` are `off` where
  that URL was asked off.
- **Its name, `dvm-<pool>--<name>`, is for a person** reading Boat's
  dashboard, and is never read. Boat takes 120 characters, and a pool and
  name over that are refused before any call.
- **The oldest sandbox of a VM's labels is the VM**, then the lowest ID:
  Boat keeps no name unique. A create that finds an older one once its own
  is listed removes its own and is `ErrExists`.
- **A fresh VM is made from Boat's own image**, or, with a base configured,
  from the saved snapshot of that name or share code (`from`). `noEnv` then
  has Boat remove credential files from its disk (Boat says).
- **No region.** Boat offers no choice of one, so the configuration has no
  region field: a key and a pool see all the pool's sandboxes.
- **Stopped** is Boat's `archived`. A VM being stopped (`archiving`) reads
  stopped too, and what needs its disk waits for the end. A sandbox Boat
  runs whose guest powered itself off reads stopped (below).
- **A committed VM is its stopped sandbox**, the same ID. Boat does not
  tell it from another, so that it is committed is the caller's to record.
- **Boat stops no VM on its own**: `ttlSeconds` is `null` on every create,
  fork and resume. A trial account refuses that (Boat says
  `trial_auto_stop_required`), and then gets Boat's longest, two hours,
  which an attach puts off again.
- **Boat may delete a stopped sandbox's disk after 14 days** (Boat says; it
  also says the job only reports for now). `dataExpiredAt` then marks it,
  and a start, a commit or a copy of it says so. A committed VM is not
  spared, and only a saved snapshot would be, which needs a larger plan and
  an action most keys lack.

## Every method

| Method | What it calls | When Boat can't, or fails |
|---|---|---|
| `Check` | the pool's listing | the error, `ErrUnauthorized` for a bad key |
| `Install`, `View`, `ViewInstall`, `Upgrade`, `Reach`, `RevokeCredential` | nothing | `ErrUnsupported` |
| `IssueKey`, `IssuedKeys`, `RevokeKey` | nothing | `ErrCannotIssue`, none, `ErrCannotIssue` |
| `Create` | refusals first; lists the VM; `POST /sandboxes`, or `/fork` and a `PATCH` for its name; lists until it shows; reads until it runs and its fence is enforced; then the guest's first command, or a stop | removes what it made, or names it. A create whose answer is lost is asked again by its idempotency key, so its ID is learned and it is removed |
| `Instance`, `Instances` | the listing; `Instance` reads by ID after | `ErrNotFound` |
| `Destroy` | two listings and the instance's ID, `DELETE` each, reads until it is neither read nor listed | an error naming the sandbox; nothing found is no error |
| `Start`, `Boot` | reads; `POST /resume`, or `/recover` for a guest that is off; reads until it runs with its fence enforced; the guest's first command; a reboot where the resume was warm | stops it again, or says it may still run |
| `State` | reads, and asks the SSH server of a `degraded` one | gone is stopped |
| `Attach` | as `State`; on a trial a `PATCH` of its stop | `ErrNotRunning` |
| `Commit` | reads, waits out a stop | an error for one not stopped |
| `SetEgress` | `PUT /network`, reads until enforced | `ErrNotRunning` stopped, `ErrUnsupported` for a fence Boat can't hold, an error if the read differs |
| `Listen` | nothing | `tcp:0.0.0.0:7302` |
| `Service` | `POST /host` | `ErrNotRunning` stopped; `ErrUnauthorized` for a key without `host`; both URLs empty where asked off |
| `Report` | reads | empty where stopped |
| `PoolResources` | the listing | the error |
| `Machine.Exec`, `Info` | SSH | `ErrUnreachable` before the command is sent, `ErrUnavailable` where its end is unknown |
| `Machine.Shutdown` | `sync` in the guest, then `POST /stop` with `exact`; a reboot is the guest's own | the error; no stop is asked after a flush that failed |
| `Machine.Kill` | `POST /stop`, forced once Boat says it can't save the disk | says what Boat last read |
| `Machine.Pause`, `Dial`, `CopyTo`, `CopyFrom` | nothing | `ErrUnsupported` |

## Capabilities

Declared:

- **`GuestOS` linux, `Commit`, `Definition.Sizes`.** Boat sizes a machine by
  type alone: `small` 2 vCPUs and 4 GiB, `default` 4 and 8, `large` 8 and
  16, `xlarge` 16 and 32. One of the two given picks the type that has it. A
  size no type has is refused, never rounded.
- **`Egress` `none` and `allow`**: Boat's network policy (below).
- **`URLs`**: ingress and pool, both `URLOptional`. They are one URL, so a
  strict pool URL with the ingress off is refused, and one that isn't
  strict is empty.

Left out, with why:

- **`EgressCloseDNS`**: Boat resolves an allowed name for the guest, and a
  TCP connect to port 53 of any address is accepted.
- **`Copy`**: Boat's file API writes one file at a time; the core copies
  over Exec, which is exact here.
- **`Pause`**: Boat has only a stop. Its machine stays warm a while after
  one (below), and Boat promises no more than that.
- **`Bare`**: not checked (below).
- **`URLs.Credential`**: a private URL of Boat's holds a token that never
  expires and is the same at each call (Boat says), so `Service` could mint
  none, and `RevokeCredential` could end none but by opening the URL first.
- **`Keys`**: Boat makes scoped, expiring keys through
  `POST /api-keys/scoped`, but only for a key with `account.admin`, which
  this one lacks, and bounded to sandboxes that exist, so none could create
  in a pool.
- **`Ports`**: Boat opens no port to the host alone; its SSH could carry
  one, which the line the driver writes forbids (`restrict`), and peers
  could not use it.
- **`Networks`, `Members`, `Agent`, `Install`, `Display`, `View`,
  `SharedDirs`**: Boat has nothing for them, or the guest needs none. Boat
  has a desktop stream, whose window this driver does not open.
- **`AcrossPools`**: a copy from another pool's VM would be possible, but
  the capability also promises a forward to one, which needs `Ports`.
- **`MaxRunning`, `MaxMachines`**: the plan's cap is in `GET /limits`, which
  needs `account.read`. Boat's refusal (`limit_reached`) is `ErrCapacity`.

## The guest channel

Boat's command API answers output as text and loses any byte that is not
UTF-8, so a copy over it would be wrong. It is used once for each driver
and guest, to let a key in; the rest is SSH.

- The key is an ed25519 one each `Driver` makes and keeps in memory. A line
  in root's `authorized_keys2` takes it for an hour, with `restrict`, and is
  renewed after 45 minutes; expired lines of the driver's are removed as a
  new one is written. `authorized_keys` is Boat's and is left alone.
- The guest's host key comes back through Boat's API with that call, and
  the connection is pinned to it.
- A command runs as root by `env -C DIR -- VARS DISCO_VM_EXEC=<token> ARGV`,
  another user's through `setpriv`. Boat's sshd delivers no signal to a
  session of root's, and closing a session kills nothing, so `Close` finds
  the processes holding the token in their environment and kills them.
- sshd says how a command exited at once, but holds the session open while
  anything it left has its output. `Wait` returns the exit 5 seconds after
  it, its output read that far.
- A connection takes 10 sessions; 8 are used, then another is dialed. One
  with nothing on it is closed after 30 seconds, and one that does not
  answer a keepalive for 45 is dropped, its commands `ErrUnavailable`.
- A command is never run twice. Only what was never sent is tried again.

Boat's sshd is on a public address. Boat's inbound policy `boat-only` would
close it, to the driver too, unless the caller's address is listed, which a
key needs `account.read` to learn.

## Fences

The fence is Boat's network policy, held outside the guest (Boat says: on
the node): `deny`, or `allow` with up to 100 hosts. It is given at create,
to a copy as well, and always said, `open` included, so no default of the
account's environment applies. A VM is handed over only once Boat reads
`enforced`. Boat keeps it across a stop, and reads it `pending` for about a
second after a resume, which Start waits out.

A domain is allowed on 443 by the TLS name and on 80 by `Host`; an address
or range on every port. Private, loopback and link-local addresses are
refused (Boat says `invalid_network_policy`), as are IPv6 ones here: `Egress`
has none. What a fence leaves open is in "Seen on Boat".

A `deny` or `allow` policy needs a plan with network controls (Boat says:
the $500 one for accounts made since December 2026), and changing one the
`network.write` action. Below it Boat answers `plan_required`.

## URLs

`Service` hosts port 7302 and gives `https://<name>-7302.on.boat.dev`,
public: anyone who has the URL reaches the service, and its name is the
only thing unguessable. It is hosted at the first `Service` and not before,
so a key without the `host` action fails there alone. Boat hosts a port
again at the same URL, and keeps it across a stop. An answer whose URL has
a query is refused and not printed, since it would hold a token.

With the ingress off nothing is hosted, but the guest's root can host the
port itself, or open one on the sandbox's own IPv6 address, as Boat's
inbound policy is left open for SSH.

## Where the key goes

Boat's API key goes to `https://boat.dev/api/v1/` alone, or `baseUrl`'s, as
`Authorization: Bearer`; a redirect is refused. It never reaches a guest. A
sandbox is made with `noEnv`, so the account's environment variables,
files and credentials are not put in it (Boat says).

## States, waits and bounds

| Wait | Bound | Measured |
|---|---|---|
| one API call | 2 min, 4 tries of one safe to repeat | 1.2 to 1.6 s |
| a create or resume to run | 10 min | about 1 s |
| a fence to be enforced | 2 min | 1 to 2 s |
| a stop to end | 10 min (Boat fails one after 5, it says) | about 5 s |
| a guest's first command | 3 min | 5 to 15 s; a reboot 10 to 15 s |
| a guest that does not answer to read off | 30 s | 1 min 38 s from its `poweroff`, until Boat read it `degraded` and the 30 s were up |
| Boat to bring one back | 8 min | 1 min 27 s for the whole `Start`, and under 3 min by hand |
| a listing to show a create, or lose a delete | 2 min | at once |
| a `rate_limited` answer | waited out up to 75 s, else an error | never seen |

`idle` and `ready` are running, and Boat flips between them.
`provisioned`, `provisioning`, `forking` and the like are on their way up.

**A resume may not be a boot.** For about ten minutes after a stop Boat
keeps the machine (it says), and a resume then answers `200 running` with
the same boot ID, processes and `/tmp`, after an exact stop too. A stop
must end what ran, so `Start` reboots such a guest and waits for another
boot ID.

**A guest that powers itself off** reads `idle` for good, `health:
degraded`, and goes on being billed. Boat's stop of it ends `failed`
("Final snapshot failed"), and a forced one was still pending after three
minutes. `health` may stay `degraded` on a guest that works, so one is off
only when its SSH server gives no greeting for 30 seconds. It is then
stopped to a caller, and `Start` has Boat recover it, which restarts the
machine with its disk and its fence (`TestOnBoat`). A commit of it is refused: Boat has not saved its
disk.

## Seen on Boat (Dec 13, 2026)

- The key used lacks `account.read`, `snapshot.read` and `host`
  (`403 api_key_action_forbidden`), so nothing here about a URL was seen.
- Each of two full live runs of the suites made about 32 sandboxes in 42
  minutes: 19 in the conformance suite, counted on the fake, and about a
  dozen in `internal/e2e`, creates and forks together. None was refused. The
  answers' rate headers give this account 75 starts a minute, 1000 an hour
  and 8000 a day, which are Boat's $500 plan's. A trial's are 5, 25 and 75
  (Boat says), so a full run would pass its hour's.
- A fresh VM is Ubuntu 24.04 on x86_64 with systemd, python3 and
  `setpriv`; a create took 1.6 to 2.7 s.
- The same create, sent again with its idempotency key, answers the same
  sandbox as it is now.
- A fork starts running, whatever its source is, named `<source> fork`,
  with only the labels sent, its source's fence and whole disk, and its own
  machine ID and host key. It works on after its source is deleted.
- `DELETE` needs the header `X-Ascii-Confirm-Delete`; the sandbox is then
  gone from reads and listings at once, whatever state it was in.
- Under `allow [example.com]`: example.com answered, other names did not
  resolve, www.example.com among them, and `https://1.1.1.1` and
  `https://8.8.8.8` were refused. A TLS connection to another address that
  named example.com was answered, so a name is matched, not where it leads.
  Under `deny` no name resolved. Under either, Boat's own API stays
  reachable from the guest at a link of the node's.
- A policy put on a stopped sandbox is taken (`200`, `pending`) and
  enforced as it starts.

## Not checked

- **Hosting a port, from end to end**: the key can't (`403`). The request,
  the answer and the URL's form are from Boat's spec, on the fake alone.
- **`Report`** on Boat: the shared suite reads it after the URL, where this
  key fails it.
- **`Bare`**: whether a sandbox made with `noEnv` holds anything of the
  account. Boat leaves a credential file of its own in the guest. Only its
  fields' names and lengths were looked at, and it was never used, so what
  it reaches is not known. So it is not declared.
- A trial account's refusal and two-hour stop, which this account did not
  show; on the fake alone.
- A base: the key lacks `snapshot.read`, so a saved snapshot is on the fake
  alone, and the error for one Boat doesn't have is the fake's own.
- A resume answered `202 resuming` that kept its machine all the same.
- The `large` and `xlarge` types, a disk Boat deleted, and any rate limit.
- Whether a sandbox's address is ever IPv4 of its own, with no
  `sshEndpoint`: the driver then dials port 22 of it.
