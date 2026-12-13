# pkg/machine/boat review notes

Rules a change must not break, each with what went wrong without it and the
test that holds it. Dates are in 2026.

- **A start must end what ran before the stop.** Boat keeps a stopped
  sandbox's machine for a while, and a resume then finds its processes and
  `/tmp` alive (by hand, Dec 13). `Start` reboots a guest whose resume
  answered `running`, and waits for another boot ID
  (`TestAStartIsABoot`, and `TestOnBoat` on
  Boat itself). No shared test catches it.
- **Boat's `idle` does not mean a guest runs.** One that powered itself off
  reads `idle` for good, and is billed. `degraded` does not mean it is off
  either: a recovered guest that worked still read it. `off` asks the SSH
  server, for longer than a reboot takes, so a guest rebooting is not taken
  for one that is off (`TestAGuestThatPoweredOff`,
  `TestOnBoat`).
- **A forced stop loses data, so only `Kill` asks one**, and only once Boat
  says the plain one failed (`TestKillOfAGuestThatPoweredOff`).
- **Command output never goes through Boat's command API.** It answers text
  and loses bytes that are not UTF-8. It carries the SSH key in, and nothing
  else (`TestOutputIsExact`, over SSH; the fake runs no other command).
- **An exit is not the end of the output, and the end of the output is not
  waited for without a bound.** sshd sends the exit first and holds the
  session while a child left behind has its output; waiting on the session
  hung for as long as the child (`TestOutputIsExact`).
- **Never signal over SSH, and never take a closed session for a dead
  process.** Boat's sshd ignores `signal` for root and closing kills
  nothing: a kill finds the processes by their token (`machinetest`'s
  `checkClose`).
- **A connection holds 10 sessions.** The next open is refused, not queued
  (`TestMoreCommandsThanAConnectionTakes`).
- **A command whose exit was not heard is `ErrUnavailable`, and is never run
  again** (`TestAnExitNotHeardIsUnavailable`).
- **Every create and fork carries an idempotency key, one for each body.**
  An answer that was lost is learned by sending the same request again, and
  its sandbox removed; with a new key that makes a second
  (`TestACreateThatMayHaveHappenedLeavesNothing`).
- **The listing is read twice wherever a missed sandbox would do harm**: the
  check before a create, the election after it, and a destroy. With one
  listing, one that missed the older sandbox had two creates of a name both
  succeed (`TestTwoCreatesOfAName`, on the fake, whose listing misses; Boat's
  was not seen to).
- **A fork is sent everything**: its labels, its fence, `noEnv`, its stop.
  Boat gives it its source's fence, none of its labels, and (it says) a
  stop after an hour (`TestASandboxRunsUntilStopped`).
- **A VM is not handed over before Boat reads its fence `enforced`.** Boat
  answers `pending` at first, after a create, a `PUT` and a resume
  (`TestSetEgress`, `machinetest` a-fenced-instance and
  created-started-fenced).
- **`Service` alone hosts a port, and hosts it public.** A private URL's
  token never expires and is in the URL, so it must reach no error, log or
  `Service` (`TestTheServiceURL`). Hosting at create would fail every VM of
  a key without `host`.
- **The sandbox struct leaves out who made it.** Boat's answers name a
  person; nothing here reads, prints or keeps that.
- **The key goes to Boat's API alone**, through the embedder's dialer, over
  no redirect (`secret_test.go`).
