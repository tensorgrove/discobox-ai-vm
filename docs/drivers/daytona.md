# daytona driver (any host, Linux guest in Daytona's cloud)

**Scope:** `pkg/machine/daytona`. How it works inside:
[DESIGN.md](../../pkg/machine/daytona/DESIGN.md). What ran and when: the root
[DESIGN.md](../../DESIGN.md#what-is-proven-and-where)'s proof table.

What is stated here was seen on Daytona on Dec 13, 2026, from a Linux host, in
region `us`, or is called Daytona's claim.

## What Daytona is

Daytona (https://www.daytona.com, docs at https://www.daytona.com/docs) runs
Linux virtual machines in its cloud, which it calls sandboxes. disco-vm talks
to its REST API from your host; nothing is installed on the host, and no
hypervisor is needed there.

**Each VM has a kernel of its own.** A guest shows Linux 6.18.57, its own boot
log with `Hypervisor detected: KVM`, virtio disks, and a boot ID that changes
at each start. Daytona says the hypervisor is Firecracker, and that a sandbox
can't read another's files or memory. An unfenced VM reaches the whole
internet; whether it reaches your other sandboxes was not tested.

## Get an account and a key

The steps in the dashboard are Daytona's documentation's: the key used here
was already made.

1. Sign up at https://app.daytona.com. An organization and a project are made
   for you.
2. Open https://app.daytona.com/dashboard/keys and choose the project.
3. Click **Create API Key**, name it, and choose an expiry date.
4. Select **Restricted**, then these scopes: `write:sandboxes`,
   `delete:sandboxes`, `write:images`, `delete:images`. Daytona says a write
   or delete scope includes the read. The image scopes are for a VM made from
   an image you name (`DISCO_VM_BASE`). This exact set was worked out from the
   calls the driver makes, and not tried.
5. Copy the key. Daytona shows it once.
6. Put it in a file only you can read:

```sh
touch ~/.daytona.env && chmod 600 ~/.daytona.env
"${EDITOR:-vi}" ~/.daytona.env
```

with these two lines:

```sh
DAYTONA_API_KEY=your-key
DAYTONA_REGION=us
```

Don't load that file under `sh -v` or `set -v`: the shell prints each line it
reads, the key with them.

## Configuration

| Variable | Flag | Required | Default | What it is, and where it goes |
|---|---|---|---|---|
| `DAYTONA_API_KEY` | none | yes | | The project's API key. Sent to `api.daytona.com` as `Authorization: Bearer`, and nowhere else |
| `DAYTONA_REGION` | `--daytona-region` | yes | | Where VMs are made, and the only place they are listed. Sent to the API |
| `DISCO_VM_BASE` | none | no | Daytona's default image | What a fresh VM runs: a public OCI image such as `debian:13`, or the ID of an image in your project (`img_...`). Sent to the API |
| `DAYTONA_BASE_URL` | `--daytona-base-url` | no | `https://api.daytona.com` | Another control plane, for a test. It is sent the key |

- **Regions:** `us-east-ash-1`, `us-east-bos-1`, `us-east-iad-1`,
  `us-east-iad-2` and `eu-central-fra-1` are places. `us`, `us-east`, `eu`,
  `eu-central` and `earth` are groups, and Daytona picks a place in one.
- **Change the region and you see another set of VMs.** Those of the old one
  keep running, and are billed.
- **Size:** 2 vCPUs and 2 GiB unless `--cpus` and `--memory` say otherwise.
  Daytona takes 256 MiB to 32 GiB, and counts a core as two vCPUs.
- **The base** needs systemd, or apt to install it. Daytona's default image is
  Debian 13 and gets it as the VM is made.

## A worked example

Run as written, from a clean shell in this repository, on Dec 13, 2026. It
takes about two minutes and removes what it makes.

```sh
go build -o build/disco-vm ./cmd/disco-vm
set -a && . ~/.daytona.env && set +a
export DISCO_VM_DRIVER=daytona DISCO_VM_POOL=example
alias dvm=build/disco-vm
```

Make a VM, change it, stop it, and commit it:

```console
$ dvm run stock
stock
$ dvm exec stock sh -c 'uname -r; systemctl is-system-running; mkdir -p /srv; echo hello > /srv/index.html'
6.18.57
running
$ echo 'from the host' > /tmp/note.txt
$ dvm cp /tmp/note.txt stock:/srv/note.txt
$ dvm stop stock
stock
$ dvm commit stock
stock
$ dvm ls -a
ID            NAME   FROM  OS     RELEASE  STATE    CREATED
sbx_CfLQPVNg  stock  -     linux  -        stopped  just now
```

Copy it, serve a page from the copy, and read the page at its URL. The URL
holds its token, so whoever has it can open it:

```console
$ dvm run --from stock web
web
$ dvm exec web systemd-run --unit=web python3 -m http.server 7302 --directory /srv
Running as unit: web.service; invocation ID: e840534a78fb4525a85ec51bd4eb676b
$ curl -s "$(dvm url web)"
hello
```

Pause it and start it again. The server is still running, as a pause keeps
memory:

```console
$ dvm pause web
web
$ dvm ls -a
ID            NAME   FROM   OS     RELEASE  STATE    CREATED
sbx_CfLQPVNg  stock  -      linux  -        stopped  1 minutes ago
sbx_Lm9tFVYc  web    stock  linux  -        paused   just now
$ dvm start web
web
$ dvm exec web systemctl is-active web
active
```

Make a copy that reaches one host. The second `curl` fails to resolve the
name, which is its exit code 6:

```console
$ dvm run --from stock --egress example.com fenced
fenced
$ dvm exec fenced curl -s -o /dev/null -w '%{http_code}\n' https://example.com
200
$ dvm exec fenced curl -s -m 10 https://www.iana.org
$ echo "exit $?"
exit 6
```

Remove everything:

```console
$ dvm rm -f web fenced
web
fenced
$ dvm rm stock
stock
$ dvm ls -a
ID  NAME  FROM  OS  RELEASE  STATE  CREATED
```

## What it supports

| | |
|---|---|
| Create, start, stop, reboot, remove | yes. The disk is kept while a VM is stopped |
| `exec`, as any user, with stdin | yes |
| `cp` | yes, over `exec` |
| `commit`, `--from` | yes. A copy outlives what it was made from |
| `pause` | yes: memory and processes are kept |
| `--egress none`, `--egress HOST,...` | yes, held outside the guest |
| `url` | yes: one signed HTTPS URL, for you and for the VM's peers |

Some behavior to know:

- **A URL** is new at each call, lasts 24 hours, and opens a running VM only.
  It can't be revoked alone: `commit` revokes all of a VM's, and `rm` ends
  them.
- **A VM runs at most 24 hours at a time.** The driver asks Daytona to pause it
  then, and `start` resumes it. The limit was seen, the pause was not waited
  for.
- **A program in a VM whose fence names hosts** gets TLS certificates signed
  by Daytona's own CA. Daytona's images trust it through variables such as
  `SSL_CERT_FILE`; a program with roots of its own fails to verify.
- **Such a fence refuses HTTPS to a bare address**, even one it allows. Other
  ports of an allowed address work.
- **A command outlives a client that dies.** If `disco-vm exec` is killed
  without a chance to clean up, its command runs until it ends or the VM
  stops.
- **Shut a guest down with `stop`, or `systemctl poweroff` inside it.** After
  `poweroff -ff` the guest halts, and Daytona shows it running for minutes
  more, billed. Use `stop` then.

What it refuses, each before anything is made unless the table says so:

| Asked | Error |
|---|---|
| `--bare` | `driver daytona cannot make an instance that holds nothing of its provider's account: machine: not supported by this driver` |
| `--close-dns` | `driver daytona cannot close DNS in an instance's fence: machine: not supported by this driver` |
| `--network n` | `driver daytona cannot place an instance on networks: machine: not supported by this driver` |
| `--egress localhost` | `a fence allows "localhost", not a hostname of two labels or more, *.HOSTNAME, an IPv4 address or a range` |
| `--egress 10.0.0.1/8` | `a fence allows 10.0.0.1/8, whose address is not the start of its range: use 10.0.0.0/8` |
| `--url ingress=on,strict --url pool=off,strict` | `one URL is both the ingress and the pool URL, so it can't be on for one and off for the other: machine: not supported by this driver` |
| `--from a --cpus 4`, where `a` has 2 | `a VM made from a has its size, 2 CPUs and 2048 MiB: machine: not supported by this driver` |
| `dial a 80` | `driver daytona reaches no guest port: machine: not supported by this driver` |
| `gui a` | `driver daytona has no display to show: machine: not supported by this driver` |
| `upgrade a` | `replacing the root would discard the workspace; rebuild it in place: machine: not supported by this driver` |
| `--memory 100MiB` | Daytona's own: `memory_max_mib 100 out of range [256, 32768] (BAD_REQUEST, 400)` |

A pool with a host (`--pool-host`), installs from media, shared directories
and API keys made by the driver are refused as unsupported too.

## Limits and costs

Daytona's published limits (its claim, Dec 13, 2026), but for the two marked
seen:

| Limit | Starter | Team | What happens there |
|---|---|---|---|
| sandboxes at once | 100 (seen in the API) | 5,000 | a create or a start fails as out of capacity, from Daytona's `LIMIT_EXCEEDED`; not reached here |
| one session | 24 hours (seen: more is refused) | 48 hours | the driver asks for 24 hours on every plan, and the VM is paused then |
| disk of one VM | 512 GiB | 1 TiB | not reached; a guest shows 251 GB |

What costs money, by Daytona's billing page:

- **A running VM:** cores and memory, per second.
- **A stopped or paused VM, a committed one too:** its disk beyond the image,
  and a paused one's saved memory.
- **An image the driver imported** for `DISCO_VM_BASE`: its size, until the
  last VM made from it is removed.

A new account has a one-time grant of credit (Daytona's claim). See
https://www.daytona.com/pricing for rates.

**Find and remove what is left.** Every VM costs something until it is
removed, so list each pool you used:

```sh
build/disco-vm --driver daytona --pool example ls -a
build/disco-vm --driver daytona --pool example rm -f NAME
```

In the dashboard, the driver's sandboxes are named `dvm-<pool>--<name>` and
labeled `ai.discobox.vm.pool`. An image it imported has no name, and one that
a killed create left behind expires an hour after its last use. Daytona's
image search leaves unnamed images out unless it is asked for them:

```sh
curl -s -H @- 'https://api.daytona.com/images/search?anonymous=true' <<EOF
Authorization: Bearer $DAYTONA_API_KEY
EOF
```

## Troubleshooting

Each of these came from a run:

| Error | Cause | Fix |
|---|---|---|
| `no key: set DAYTONA_API_KEY to a project API key from the Daytona dashboard` | the variable isn't in this shell | `set -a && . ~/.daytona.env && set +a` |
| `the key was refused: unauthorized (UNAUTHORIZED, 401)` | the key is wrong, revoked or expired | make a new one |
| `configuration: region is required` | `DAYTONA_REGION` is empty | set it, such as to `us` |
| `no region "mars"; set DAYTONA_REGION to one of: ...` (from `info`) | no such region | use one it lists |
| `a VM named "a": already exists` | the pool has one | another name, or `rm` it |
| `"nope": instance not found` | no such VM in this pool and region | check `--pool` and `DAYTONA_REGION` |
| `instance a is not running` | `exec`, `url`, `cp` and `pause` need it running | `start a` |

`--debug` prints each call to Daytona and how long it took. A create takes
about 16 seconds and a stop about 11, much of it 300 ms a call from the host
this was written on.

## Run the tests

```sh
go tool task test:driver DRIVER=daytona            # offline, no key
set -a && . ~/.daytona.env && set +a
LIVE=1 go tool task test:driver DRIVER=daytona     # makes about 30 VMs
go test -v -run '^TestLive$' ./pkg/machine/daytona # the driver's own live test
```
