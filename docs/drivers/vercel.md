# vercel driver (any host, Linux guest in Vercel's cloud)

**Scope:** `pkg/machine/vercel`. No agent of disco-vm's runs in a vercel
guest: its operations (`machine.Guest`) are commands Vercel runs in the
sandbox as root, each entering the guest's systemd.

**Done means:**

1. `machinetest.Run` passes against Vercel itself (`go tool task
   test:vercel`), and against a fake API everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=vercel`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

How it works inside, what was seen on Vercel and what is not checked is in
[pkg/machine/vercel/DESIGN.md](../../pkg/machine/vercel/DESIGN.md). What ran,
and when, is in the root
[DESIGN.md](../../DESIGN.md#what-is-proven-and-where)'s proof table. What all
remote drivers share is in [remote.md](remote.md).

## What Vercel Sandbox is

[Vercel Sandbox](https://vercel.com/docs/sandbox) runs Linux microVMs behind
a REST API at `https://api.vercel.com`. By Vercel's account, each sandbox is a
Firecracker microVM with a kernel of its own, and that boundary is what keeps
one from another and from the host.

A VM of disco-vm's is a *persistent* sandbox, named and tagged with its pool
and its region. Vercel runs it in sessions: a stop ends the session and keeps
the disk as a snapshot, and a start begins another session from it. **A
session has a longest length, 45 minutes on Hobby, and Vercel stops the VM
when it is reached.** The disk is kept, and `start` gives it a new session.

## An account and a key

1. Make a Vercel account, at https://vercel.com. The Hobby plan needs no
   card.
2. Make a project for the VMs and nothing else. An empty one will do.
3. Copy the team's ID (`team_...`) from the team's settings, and the
   project's (`prj_...`) from the project's.
4. Make an access token in the account's settings, scoped to that team, with
   an expiry. It is the key. It reaches everything in its scope, not only
   sandboxes, so keep it as you would a password.
5. Put the four in a file only you can read, and load it in the shell:

```sh
# ~/.vercel.env
VERCEL_API_KEY=<the token>
VERCEL_TEAM_ID=team_...
VERCEL_PROJECT_ID=prj_...
VERCEL_REGION=iad1
```

```sh
chmod 600 ~/.vercel.env
set -a && . ~/.vercel.env && set +a
disco-vm --driver vercel info
```

## Environment

The command line and `go tool task test:vercel` read these. A program that
embeds the driver passes the same values in `machine.Config` (ADR
26-11-11-215).

| Variable | Flag | Required | Default | What it is, and where it is sent |
|---|---|---|---|---|
| `VERCEL_API_KEY` | none | yes | | The access token. Sent in `Authorization` to `api.vercel.com` alone. |
| `VERCEL_TEAM_ID` | `--vercel-team-id` | yes | | The team the project is in. Sent with every call. |
| `VERCEL_PROJECT_ID` | `--vercel-project-id` | yes | | The project the sandboxes are in. Sent with the calls that need it. |
| `VERCEL_REGION` | `--vercel-region` | yes | | Where sandboxes run, such as `iad1`. Sent at create, and in each sandbox's name and tag: a driver sees its own region's VMs alone. |
| `VERCEL_SESSION_MINUTES` | `--vercel-session-minutes` | no | `45` | How long a VM runs after a start before Vercel stops it. Vercel takes at most 45 on Hobby, and by its account 1440 on Pro. Sent at create, and at a start where it differs. |
| `DISCO_VM_BASE` | none | no | Vercel's `universal` image | The image a fresh VM runs. Vercel pulls only from its own registry, `vcr.vercel.com`. Sent at create. |
| `VERCEL_BASE_URL` | `--vercel-base-url` | no | `https://api.vercel.com` | Another API, for a test. **It is sent the key.** `https`, or `http` to a loopback address. |

**Which base.** Every VM runs systemd. `vcr.vercel.com/vercel/sandbox/arch:latest`
has it. Vercel's Ubuntu images, its default among them, don't: the driver
installs it at create, which took about 6 s, and can't for a VM fenced from
Ubuntu's mirror. An image with neither systemd nor `apt-get`, as an Amazon
Linux one has no `apt-get`, is refused. An image of your own goes in Vercel's
registry first.

## A worked example

Run from a clean shell on Dec 13, 2026, with the file above loaded and these
set. IDs and URLs are that run's, and its VMs are gone.

```sh
export DISCO_VM_DRIVER=vercel DISCO_VM_POOL=demo
export DISCO_VM_BASE=vcr.vercel.com/vercel/sandbox/arch:latest
```

Create, copy in, and run commands:

```console
$ disco-vm run web
web
$ echo 'hello from vercel' > index.html
$ disco-vm cp index.html web:/srv/
$ disco-vm exec web -- cat /srv/index.html
hello from vercel
```

Serve something at the VM's URL. The service listens on port 7302. **The URL
is public**: anyone who has it reaches the service.

```console
$ disco-vm exec web -- systemd-run --unit=web --working-directory=/srv python3 -m http.server 7302
Running as unit: web.service; invocation ID: b8ce791140694caeafe53aaf3debdb8f
$ curl -s --retry 5 --retry-all-errors "$(disco-vm url web)/index.html"
hello from vercel
```

Stop it, start it, and commit it:

```console
$ disco-vm stop web
web
$ disco-vm ls -a
ID            NAME  FROM  OS     RELEASE  STATE    CREATED
dvm-iad1-dem  web   -     linux  -        stopped  just now
$ disco-vm start web
web
$ disco-vm stop web
web
$ disco-vm commit web
web
```

Make another from it, larger, and fenced to two hosts:

```console
$ disco-vm create api --from web --cpus 2 --egress example.com,1.1.1.1
api
$ disco-vm start api
api
$ disco-vm exec api -- cat /srv/index.html
hello from vercel
$ disco-vm exec api -- curl -sS -o /dev/null -w '%{http_code}\n' https://example.com
200
$ disco-vm exec api -- curl -sS -m 10 https://vercel.com
curl: (6) Could not resolve host: vercel.com
```

Remove both. A committed VM can go before the VMs made from it:

```console
$ disco-vm rm -f web api
web
api
$ disco-vm ls -a
ID  NAME  FROM  OS  RELEASE  STATE  CREATED
```

## What it supports

Fresh VMs and copies of committed ones; exec, with stdin, as any user of the
guest's; copy in and out; sizes; fences by name, wildcard, IPv4 address and
range, at create and on a running VM; one URL; and several regions and pools
in one project, kept apart.

| Not supported | What it says |
|---|---|
| a size Vercel has none of (1 vCPU or an even number, 2 GiB for each) | `a VM of 3 vCPUs and 6144 MiB: Vercel's have 1 vCPU or an even number, and 2048 MiB for each` |
| a fence of IPv6 addresses | `Vercel's firewall allows IPv4 ranges alone` |
| `--close-dns` | `driver vercel cannot close DNS in an instance's fence` |
| an ingress URL with no pool URL, or the other way, both strict: they are one | `a VM's ingress URL is its pool URL, so one is not on with the other off` |
| `--bare` | `driver vercel cannot make an instance that holds nothing of its provider's account` |
| `--network` | `driver vercel cannot place an instance on networks` |
| `pause` | `driver vercel cannot pause a VM` |
| `dial` | `driver vercel reaches no guest port` |
| `gui` | `driver vercel has no display to show` |

Each ends with `machine: not supported by this driver`, which is
`machine.ErrUnsupported` to a program. `install`, `upgrade` and `key issue`
are refused too. The reasons are in the driver's DESIGN.md.

A fence by name lets HTTPS through to the names it lists. Plain HTTP to them
is cut.

## Limits and costs

Vercel's own figures, read Dec 13, 2026 at
`https://vercel.com/docs/sandbox/pricing`, except where a run is named.

| Limit | Hobby | Pro | What happens at it |
|---|---|---|---|
| a session | 45 min | 24 h | The VM stops, its disk kept. `start` begins another. Asking for more is a 400 (seen) |
| VMs running at once, in the team | 10 | 10,000 | Vercel documents a 429, which the driver calls `ErrCapacity` (not seen) |
| vCPUs a VM | 4 | 8 | A 400 that names the limit (seen) |
| active CPU a month | 5 h, then no new sandbox | $0.128 an hour | Not seen |
| memory a month | 420 GB-hours | $0.0212 a GB-hour | Not seen |
| sandboxes made a month | 5,000 | $0.60 a million | Not seen |
| snapshots kept | 15 GB | $0.08 a GB-month | Not seen |

A running VM costs its memory even when idle. A stopped one costs its
snapshot: about 360 MB for the Arch base, and 870 MB for the default one
(seen). A committed VM is a stopped one, and costs the same.

Nothing expires. The driver asks Vercel to keep a stopped VM's disk for good,
where Vercel's default is 30 days. So what isn't removed stays, and on Pro is
billed.

**Finding what is left.** Each pool and region is listed by itself:

```sh
disco-vm --driver vercel --pool demo ls -a
disco-vm --driver vercel --pool demo rm -f <vm>
```

A removed VM's snapshot goes some time after the VM: from seconds to more than
20 minutes on Dec 13, 2026. Until then Vercel lists it as `created`, and
`ls -a` doesn't show it.

Vercel's dashboard lists every sandbox of the project. The driver's are named
`dvm-<region>-<pool>--<name>`.

## Troubleshooting

Each of these came from a real run on Dec 13, 2026.

| What it says | Why | What to do |
|---|---|---|
| `configuration: region is required` | no `VERCEL_REGION`; the team and project say the same | set it |
| `no key: set VERCEL_API_KEY ...` | the file isn't loaded | `set -a && . ~/.vercel.env && set +a` |
| `Could not find project: prj_... (not_found, 404)` | the project isn't in the team, or the ID is wrong | copy both IDs again |
| `region should be equal to one of the allowed values ...` | not one of Vercel's regions | pick one it lists |
| `Image not found. (not_found, 404)` | the base isn't in Vercel's registry. `debian:trixie` says this too | use a `vcr.vercel.com/...` image |
| `the base has no /lib/systemd/systemd, and installing it failed ... Temporary failure resolving` | a VM fenced at create, from a base without systemd | use the Arch image, or make an open VM, commit it, and copy that with the fence |
| `timeout restricted to <= 45m on Hobby plans` | `VERCEL_SESSION_MINUTES` is past the plan's | lower it |
| `resources.vcpus should be <= 4` | past the plan's largest VM | ask for less |
| `a VM named "e": already exists` | a VM of that name is in the pool and region, stopped ones too | `ls -a`, then `rm` it or pick another name |
| `instance e has no ingress URL` | it was made with `--url ingress=off` | make it again without |
| `Could not resolve host`, in the guest | the fence doesn't list that name | add it to `--egress` |
| a 502 at the URL | nothing listens on port 7302 in the guest | `disco-vm exec <vm> -- ss -ltn` |
| a 410 at the URL | the VM is stopped, perhaps by its session's end | `disco-vm start <vm>` |

`cp` and `exec` go through Vercel's API, so they are slow for large files:
25 MB took 90 s in and 33 s out on Dec 13, 2026. For
more than that, have the guest download it.

## Running the tests against Vercel

```sh
set -a && . ~/.vercel.env && set +a
export DISCO_VM_BASE=vcr.vercel.com/vercel/sandbox/arch:latest
go tool task test:vercel
```

It makes VMs in pools `conformance` and `e2e` and removes them. The base needs
systemd, since the suite fences a fresh VM to nothing.
