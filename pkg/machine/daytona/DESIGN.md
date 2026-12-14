# pkg/machine/daytona

A VM is the oldest live Daytona sandbox its labels name, and nothing else is
kept (ADR 26-11-03-606). For someone using the driver:
[docs/drivers/daytona.md](../../../docs/drivers/daytona.md). For a reviewer:
[REVIEW.md](REVIEW.md).

Daytona runs Linux microVMs, which it calls sandboxes, behind a REST API at
`api.daytona.com`, and a daemon in each guest, the toolbox, behind a proxy of
the sandbox's region. The driver puts no agent in the guest and nothing on
the host. Everything below called seen was seen on Daytona on Dec 13, 2026
(project key, region `us`), and anything else is called Daytona's claim.

## A guest is a machine

A VM must have a kernel of its own. From inside one (seen):

- `uname -r` is `6.18.57`, `dmesg` starts with that kernel's own boot,
  `Hypervisor detected: KVM` and `kvm-clock`, and the kernel's threads
  (`kthreadd`, `kworker`) are in the process list outside systemd's
  namespaces.
- Its disks are virtio-mmio block devices, `/dev/vda` and up; its memory is
  the size asked for (1,985 MiB of 2,048 in `free`), and `nproc` two per core
  asked.
- `/proc/sys/kernel/random/boot_id` changes at each stop and start and each
  reboot, and not across a pause.
- A reset through `/proc/sysrq-trigger` ends that guest and no other.

Daytona says the hypervisor is Firecracker; the kernel command line's
`reboot=k pci=off` and virtio-mmio devices fit. PID 1 is Daytona's daemon.

## How a VM is kept

| Fact | Where |
|---|---|
| its pool and name | labels `ai.discobox.vm.pool` and `ai.discobox.vm.instance` |
| the VM it was copied from | label `ai.discobox.vm.from` |
| that its URL was asked off | label `ai.discobox.vm.url`, `off` |
| the image the driver imported for it | label `ai.discobox.vm.image`, carried to its copies |
| its size, creation, state | the sandbox: `cores_max`, `memory_max_mib`, `created_at`, `status` |
| its fence | the sandbox's network policy, `desired` |
| that it is committed | nowhere: the caller's to record |

- **The labels are the VM; the name is not.** Daytona lets two sandboxes have
  one name (seen: two made at once, both running). Of the live sandboxes
  labeled for a VM, the oldest is it, then the lowest ID (`vms`). A create
  that finds an older one once its own is made removes its own and is
  `machine.ErrExists`.
- **The name finds one thing:** a fork whose create was killed before it was
  labeled. Daytona gives a fork no labels and its fork call takes none, so for
  one call's time it has only its name, `dvm-<pool>--<name>`. Destroy and
  `PoolResources` count an unlabeled sandbox of that name as the VM's
  (`claims`); a listing of VMs doesn't.
- A sandbox's name is at most 128 characters (Daytona's 400 says so), so a
  pool and a name of 63 characters each are refused by the driver.
- **A pool is listed in its region alone** (`region_ids`). The region may be a
  group (`us`), which holds every place under it.
- **A search only says which sandboxes to read.** Daytona documents that its
  search index can lag, so each is then read by its ID (`everySandbox`), and a
  VM whose search finds nothing is read by the ID the caller has. No lag was
  seen.
- **Stopped** is the status `stopped`: a persistent sandbox keeps its disk
  across it. `stopping`, `failed` and `lost` read as stopped too. `queued`,
  `pending`, `assigned` and `booting` read as running: a start was taken, and
  nothing undoes it.

## Every method

A call that is safe to repeat is made up to four times while Daytona can't
serve it (no answer, 429 but for a plan's limit, 502, 503, 504), and each is
bounded by 45 seconds.

| Method | Calls | When it can't |
|---|---|---|
| `Check` | `GET /regions`, `GET /sandboxes/search` | no key, a bad one, or no such region, each naming the fix |
| `Create`, fresh | `POST /images` where a base is named, `POST /sandboxes`, the toolbox to install systemd, `PUT .../network-policy`, then `stop` | removes the sandbox and the image, and returns the error; what it could not remove is named |
| `Create`, `From` | `POST .../fork` with `memory: false`, `PUT .../labels`, `PUT .../network-policy` | the same; a source not stopped, or another size, is refused first |
| `Instance`, `Instances` | two searches, `GET /sandboxes/{id}` and `GET .../network-policy` for each | `ErrNotFound`; any other failure fails the whole listing |
| `Destroy` | `DELETE /sandboxes/{id}`, read until `deleted`, `DELETE /images/{id}` | one gone is no error; an image another VM uses stays |
| `Start` | `POST .../start`, or `resume` for a paused one, `PATCH .../lifecycle-policy`, the toolbox to run systemd | a VM it started and could not bring up is stopped again |
| `Boot` | as `Start` | a paused one is `ErrPaused` |
| `State`, `Attach` | the searches and `GET /sandboxes/{id}` | wakes nothing |
| `Commit` | `POST .../signed-preview-urls/revoke` | a VM not stopped is refused |
| `SetEgress` | `GET` and `PUT .../network-policy` with `If-Match` | asked again from the new revision when another set came between |
| `Service` | `POST .../ports/7302/signed-preview-urls` | `ErrNotRunning` or `ErrPaused` unless it runs; no URL at all where it was asked off |
| `Listen` | none | always `tcp:0.0.0.0:7302` |
| `Report` | the toolbox's record and log of `disco-vm-systemd`, and `systemctl` | each detail carries its own error |
| `PoolResources` | the searches and reads of a listing | |
| `Machine.Shutdown` | `systemctl poweroff` in the guest; `POST .../restart` for a reboot | a guest with no systemd is stopped by `POST .../stop` |
| `Machine.Kill` | systemd killed and writes flushed, then `POST .../stop` | a guest that doesn't answer is stopped all the same |
| `Machine.Pause` | `POST .../pause` | a conflict is decided by the state read after it |
| `Install`, `Upgrade`, `View`, `ViewInstall`, `Reach`, `RevokeCredential`, `Machine.Dial`, `CopyTo`, `CopyFrom` | none | `ErrUnsupported` |
| `IssueKey`, `RevokeKey` | none | `ErrCannotIssue` |

## Capabilities

Declared:

- **Commit.** A commit is the stopped sandbox with its signed URLs revoked. A
  copy is a fork of its disk alone, and outlives its source (seen: the source
  deleted, then the fork started), so nothing is `ErrInUse`. A fork of a
  stopped sandbox is stopped. It keeps its source's size, so another is
  refused, and its source's rules, which the driver replaces.
- **Pause.** Daytona keeps memory and processes: the boot ID and a running
  `sleep` were there after a resume, and the clock was within 0.2 s.
- **Egress**, `none` and `allow`; below.
- **URLs**, ingress and pool both optional with a credential: one signed URL
  is both, so a request with one strictly on and the other strictly off is
  refused.
- `Definition.Sizes`, and a base of `Format: OCIImage`.

Left out:

- **Copy:** the core copies over exec (ADR 26-12-10-283). The toolbox has a
  file API, but it writes outside systemd's mount namespace and its owner and
  mode handling were not held against the copy contract.
- **`EgressCloseDNS`:** a name a fence allows resolves in the guest (seen), so
  a resolver does answer. A fence that allows no name answers none.
- **Members:** a member reaches its host with DNS closed, and a host's URL
  here is a hostname that holds its token, which needs DNS.
- **Bare:** no credential was seen in a guest's environment, but
  Daytona reserves `DAYTONA_SANDBOX_TOKEN` in a guest's environment, and
  showing that a guest holds nothing would take trying what it holds. So
  `Bare` is refused.
- **Keys:** Daytona makes an API key only for a person signed in; no API key
  can make one.
- **AcrossPools:** a copy from another pool could be made, a forward to one
  could not, and half is not declared.
- **Ports, Display, View, Networks, SharedDirectories, Install, Agent:**
  Daytona has none for a Linux guest that meets the contract. It has a
  desktop, reached in a browser, not a window of the driver's.
- **MaxRunning, MaxMachines:** the limits are the plan's and the
  organization's, so they are not declared; a create or a start past one is
  `ErrCapacity` from Daytona's code `LIMIT_EXCEEDED` (its claim: not reached).

## The guest channel

- **Systemd** (`systemd.go`, ADR 26-11-20-447). Daytona's daemon is PID 1 and
  runs nothing of the image's. At every start the driver has the toolbox run
  `systemdScript` as the process `disco-vm-systemd`: systemd as PID 1 of PID
  and mount namespaces of its own. The toolbox refuses a second live process
  of a name, so a launch repeated, or of a VM already up, runs one systemd.
- **A base without systemd** gets it from apt at Create (2 to 3 s on Daytona's
  default image, seen), before the fence is set, so a VM fenced to nothing can
  still be made of one. Only the driver's own command runs in the guest then.
  A base with neither systemd nor apt fails Create, naming
  `/lib/systemd/systemd`.
- **An identity per sandbox.** `systemdScript` compares the sandbox's ID with
  the one its disk names, and on a new sandbox writes a machine ID and the
  VM's name as hostname before systemd runs.
- **Every operation enters systemd's namespaces** with `nsenter`
  (`enterScript`), then writes a marker the driver strips. A process that ends
  without the marker never ran its command: `ErrGuestNotRunning`, whatever it
  exited.
- **Output** is a server-sent event stream with a cursor. One cut is picked up
  after the last cursor read, six failures in a row with nothing read being
  the end of it: `ErrUnavailable`, and a kill. Daytona keeps about 8 MiB of a
  process's output and drops the oldest, and says so in a `warning` event
  (seen: 100 MB at full speed lost some, 20 MB did not). An `ExactOutput`
  process then fails at once and is killed; any other fails at its end.
- **Stdin** goes in 512 KiB requests, each answered once the guest's pipe took
  it, about 2.7 s at that size. One that fails may have been taken, so it is
  never repeated: it fails the process.
- **A kill** is the toolbox's SIGKILL, which reaches every process the command
  started, a `setsid` one too (seen).
- **No lease.** A client that dies leaves its command running in the guest
  until it ends or the VM stops, as the toolbox has no way to tie a process to
  its caller. Archil's driver has a lease for this; this one doesn't yet.
- **A power-off from inside** ends systemd with SIGINT, and `systemdScript`
  then syncs and resets the machine through sysrq `b`: Daytona reads `stopped`
  within 4 s. The kernel's own power-off (`poweroff -ff`, sysrq `o`) halts the
  guest, and Daytona went on reading `running` for over two and a half
  minutes. A VM a user halts that way is stopped with `stop` or `rm -f`.

## Fences

- Rules are set outside the guest, by revision: `If-Match: "np-<n>"`, refused
  428 without it. They are `pending`, and `applied` within about 1.5 s on a
  running sandbox; on a stopped one they stay pending and are applied as it
  starts. A start waits for `applied` before it runs systemd, so nothing of
  the image's runs unfenced. Between a fresh create and its fence, the only
  thing that runs is the driver's own install of systemd.
- The fence a VM reports is the policy's `desired`, read back after each set.
- With nothing allowed, no name resolved and no address was reached. With
  names allowed, those names resolve and connect, and no other does; a request
  with an allowed name in TLS and another in its `Host` header got 403, and
  `169.254.169.254` answered nothing.
- **TLS to an allowed name is opened by Daytona's proxy:** its certificate is
  from a CA of Daytona's, which the image is made to trust by variables such
  as `SSL_CERT_FILE`. A program with roots of its own fails to verify.
- **Where a fence lists a name, HTTPS to an address is refused, even one the
  fence allows**; other ports of that address work (seen).
- Refused by the driver before a call: a name of one label, IPv6, a range
  whose address isn't its first, an entry inside another, and more than 128.
- **An unfenced VM reaches the whole internet.** Other sandboxes were not
  looked for.

## URLs and secrets

| Secret | Goes to | Kept |
|---|---|---|
| the API key | `api.daytona.com` (or `baseUrl`), `Authorization: Bearer` | never |
| a toolbox token, an hour, for one sandbox | that sandbox's toolbox proxy | in this process |
| a signed URL's token, 24 hours | whoever asked `Service`, in the URL | nowhere |

- A signed URL is `https://7302-<token>.<domain>`. A wrong token is 404, a
  stopped VM 409, and nothing listening 502. None wakes a VM. Daytona signs one
  for a stopped sandbox too, but it opens nothing, so the driver doesn't ask.
- Daytona revokes all of a sandbox's signed URLs at once and none alone, and
  lists none, so the live suite proves a revoke by asking the URL. A
  credential has no ID, and `RevokeCredential` is `ErrUnsupported`. Commit
  revokes them. Destroy needs no revoke: a deleted sandbox's are 404 (seen).
- Daytona's header tokens for a port were not used: a rotation of their
  signing key left them working for at least 110 s, so nothing revokes them.

## States, waits and times

| Wait | Bound | Seen |
|---|---|---|
| a create to `running` | 5 min | 1.3 to 3 s |
| an image's import | 15 min | 2 s (`debian:13`) |
| a whole fresh create from the command line | | 16 s, systemd installed |
| `start` to `running` | 5 min | about 2 s |
| `stop` to `stopped` | 5 min | 1.3 to 2.5 s |
| a power-off from inside to `stopped` | the caller's | 4 to 6 s |
| `pause` | 5 min | 3 to 5 s |
| `resume` | 5 min | 2 to 4 s |
| a reboot to a guest that answers | 5 min and 1 | 9.5 s |
| rules to `applied` | 1 min | 1.5 s |
| systemd to take a command | 1 min | under 1 s |
| a delete to `deleted` | 5 min | 1 to 2 s |

- A session lasts at most 24 hours (`timeout_seconds` over 86,400 is 400).
  The driver has Daytona pause a VM then, which keeps its memory, and each
  start gives it the whole 24 hours again. `Start` resumes it.
- Nothing is deleted for being idle (`idle_expiry_seconds` -1), and no request
  wakes a VM (`wake_on_request` false).
- Daytona refuses to stop a paused sandbox, so a kill resumes it first;
  starting a paused one would drop its memory, and the writes in it.

## Images

Daytona boots only images it holds, so a base that is a reference is imported
at each fresh create, as an image with no name, into the first available
place of the region (Daytona refuses a group: "too broad for an image"). Its
ID is on the VM and its copies, and the last one destroyed deletes it: Daytona
refuses the delete while any sandbox uses it. One left behind, by a create
that was killed, expires an hour after its last use (asked for, and not waited
out); `GET /images/search` shows it only with `anonymous=true`. One past that hour with
only a stopped sandbox using it stayed, and the sandbox and its fork both
started (seen, with a one-minute expiry). A base that is an ID (`img_...`) is
used as it is, and never deleted.

## Seen on Daytona

Dec 13, 2026. What is above, and:

- `POST /sandboxes` needs an `idempotency_key`; the same key answers the same
  sandbox again. The driver sends one for a create and a fork.
- `GET /sandboxes` is 410: the listing is `GET /sandboxes/search`.
- An exec on a stopped or paused sandbox is 409 after about 3 s.
- A start asked while the sandbox was `stopping` was taken, and its boot ID
  changed.
- A command of eleven minutes with its stream open, with output and without,
  ended with its exit code; every byte value went in and out unchanged.
- A process's name is free again once it ends, and its record then is found by
  ID alone.
- A guest gone before the toolbox says how `systemctl poweroff` ended leaves
  the call hanging 10 s and more, so `Shutdown` reads the state beside it.

## Not checked

- `LIMIT_EXCEEDED`, the 24-hour pause itself, and an account with no credit.
- Whether an unfenced sandbox reaches another of the project's.
- A region outside the United States, arm64, GPU and spot sandboxes.
- A search that lags.
- What a credential Daytona may leave in a guest opens.
