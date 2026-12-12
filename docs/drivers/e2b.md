# e2b driver (any host, Linux guest in E2B's cloud)

**Scope:** `pkg/machine/e2b`. No agent of disco-vm's runs in an e2b guest:
its operations (`machine.Guest`) are processes of envd, E2B's in-guest
daemon, reached over its Connect API.

**Done means:**

1. `machinetest.Run` passes against E2B itself: `TestConformance` with
   `E2B_API_KEY` set (`go tool task test:e2b`), and against a fake API
   everywhere.
2. `internal/e2e` passes with `DISCO_VM_DRIVER=e2b`.
3. A fresh VM is shaped through `exec`, stopped, and committed, and a VM
   created from it runs.

Status: written on Dec 11, 2026 with the new-driver skill
(`.agents/skills/new-driver`). See
[pkg/machine/e2b/DESIGN.md](../../pkg/machine/e2b/DESIGN.md) for what it does,
what was seen on E2B, and what is not done.

## Environment

The command line and `go tool task test:e2b` read these. A program that embeds
the driver passes the same values in `machine.Config` instead (ADR
26-11-11-215).

| Variable | Flag | Required | What it is |
|---|---|---|---|
| `E2B_API_KEY` | | yes | A key of the E2B team to run VMs in. Sent to `api.e2b.app` alone. |
| `DISCO_VM_BASE` | `--base` | no | The template a fresh VM is made of. E2B's `base` where empty. |
| `E2B_BASE_URL` | | no | E2B's API, `https://api.e2b.app` where empty. Privileged: the key is sent there. |
| `E2B_DOMAIN` | | no | The domain a sandbox's envd is at, `e2b.app` where empty. Privileged: guest data is sent there. |

## What a VM is

| disco-vm | E2B |
|---|---|
| A VM, running | A sandbox, running, with metadata `ai.discobox.vm.pool` and `ai.discobox.vm.instance` |
| Stopped | Paused with its disk alone (`pauseMode: filesystem`) |
| Paused | Paused with its memory (`pauseMode: full`) |
| Committed | A snapshot named `dvm-<pool>--<name>`, with no sandbox |
| A copy of a committed VM | A sandbox made from that snapshot |
| Service URL | `https://7302-<id>.<domain>`, public, the ingress and the pool URL |
| Egress fence | `none` only: the sandbox's network with `denyOut: 0.0.0.0/0`. A list is refused: under `allowOut` E2B keeps the guest's resolver, 8.8.8.8, reachable on every port, even with `denyOut: 8.8.8.8/32` (probed Dec 11, 2026) |
