# e2b driver design

Checked on Dec 11, 2026 against E2B's API (`api.e2b.app`) and envd 0.12, on a
hobby-plan team. Every claim below marked "seen" was probed by hand or by
the conformance suite on that date.

## API map

| disco-vm | E2B call |
|---|---|
| Check | `GET /v2/sandboxes` |
| Create | `POST /v2/sandboxes` with `Idempotency-Key`, `autoPause: true`, `autoPauseMemory: false`, metadata, network |
| Instance, Instances | `GET /v2/sandboxes?metadata=...&state=running,paused`, `GET /snapshots?name=...` |
| Stop, Shutdown, Kill | `POST /sandboxes/{id}/pause {memory: false}` |
| Pause | `POST /sandboxes/{id}/pause {memory: true}` |
| Start | `POST /v2/sandboxes/{id}/connect` (resumes a paused one), else `POST .../timeout` |
| Commit | resume, `sync`, `POST /sandboxes/{id}/snapshots`, then delete the sandbox |
| Destroy | `DELETE /templates/{alias}`, `DELETE /sandboxes/{id}` |
| SetEgress | `PUT /sandboxes/{id}/network {allowOut, denyOut}` |
| Service | `https://7302-<id>.<domain>`, the ingress and the pool URL, public (`allowPublicTraffic: true` at create) |
| Exec | envd `process.Process/Start` (a server stream), `SendInput`, `CloseStdin`, `SendSignal` |

## Seen on E2B

- `state` on a listing is one comma-joined value. Repeated, E2B answers 400
  ("not exploded").
- A sandbox just made can be read by ID and still be missing from a listing
  by its metadata for a moment. Create waits for the listing before its race
  check.
- A paused sandbox can't be snapshotted: E2B answers 404. Commit resumes it
  first.
- `DELETE /templates/{id}` with a namespaced ID (`team/alias`) is a 404 for
  the slash. The alias alone works.
- Deleting a snapshot a running sandbox was made from is a 400 ("running
  sandboxes"), read as `ErrInUse`.
- A sandbox's envd answers 502 while it is paused, read as `ErrUnreachable`.
- E2B's `base` template runs systemd as PID 1, and `systemctl
  is-system-running` reads `running` or `degraded` once it settles.
- A team can make its sandboxes' URLs private by default: the team checked
  on answered `403` ("traffic access token missing") to a sandbox made
  without `allowPublicTraffic`. Create always sends `true`, and a later
  `PUT` of the egress rules leaves it so. A port nothing listens on answers
  `502`.
- On the hobby plan a sandbox's timeout is at most 1 hour. A running VM is
  renewed to that on every Start and Attach, and E2B pauses it (with its disk
  alone) when it runs out.

## Not done

- A credentialed URL (`URLs.Credential`): E2B's traffic token is one per
  sandbox, the same on every call, and not revoked but with the sandbox, so
  it can't be a credential minted per `Service`. The URL is public, as
  boxd's is: the guest's service authenticates its own callers.
- Copy through the driver: the core copies over Exec.
- Sizes: E2B sizes a sandbox by its template, not per create.
- Keys (`IssueKey`): E2B issues none per VM.
