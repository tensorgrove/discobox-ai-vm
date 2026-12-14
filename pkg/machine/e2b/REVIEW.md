# Reviewing pkg/machine/e2b

Each rule is one a change must keep: the failure behind it, and the test that
holds it. All are in this package, and run offline but for `TestLive*`, which
needs a key. Why each is so is in [DESIGN.md](DESIGN.md).

## State

- **A sandbox E2B calls running may be off.** A guest that powered itself off
  reads `running` for good, and its agent hangs. `power` asks the agent, and
  `stop` falls back to a pause with memory. `TestAGuestThatPoweredItselfOff`,
  `TestLivePoweroff`.
- **A failure to reach the agent is not a guest that is off.** Only a request
  that was sent and not answered counts (`answers`): read otherwise, a broken
  network here would have `Start` reboot every VM.
- **`paused` alone says nothing.** `pauseMode` tells stopped from paused, and
  is absent while a sandbox still pauses. `TestStoppedWhilePaused`,
  `TestConformanceFakeAPI` (its `pausing`).
- **No VM is handed over as E2B made it.** Every sandbox of a template has
  one machine ID and one boot ID. The ID is made on the host, never in the
  guest. `TestAMachineIDOfItsOwn`, `TestLiveCommit`.
- **A call that starts or pauses is bounded, and asked again after a read.**
  `TestAPauseThatNeverAnswers`, `TestCanceled`.

- **A run's end is a pause, with its memory, and only `Start` resumes it.**
  `autoPause`, `autoPauseMemory` and `autoResume` are always sent, and a
  longer run is asked for first. `TestThePlansLimits`, `TestLiveEndOfARun`.

## Names, listings, and what is left

- **A listing is asked twice and merged**, for a lookup, a create's election,
  and a destroy. `TestAListingThatMissesAVM`, `TestTwoCreatesOfAName`.
- **A create whose answer was lost is replayed and removed.**
  `TestACreateWhoseAnswerIsLost`, `TestACreateThatFailsLeavesNothing`.
- **Snapshots go before their sandbox**, so one that can't be deleted loses
  no VM. `TestDestroyOfACommittedVMInUse`.
- **A destroy by an old ID leaves the next VM of the name.**
  `TestDestroyLeavesTheNextVMOfTheName`.
- **A snapshot is a VM's only for the run it was taken in.** Compare starts
  with `sameStart`: E2B cuts nanoseconds once paused.
  `TestCommitIsOfTheDiskAsItIs`, `TestACommitCutShort`.

## Fences and URLs

- **Every fence sends `dnsServers: []`, and reads it back.** Without it a list
  of names opens 8.8.8.8 on every port. `TestAFence`, `TestLiveFence`.
- **No fence is taken that would not work**: a wildcard, IPv6, a range with
  host bits. `TestFencesRefused`.
- **`allowPublicTraffic` and `exposeLocalhostPorts` are always sent.** A
  project has a default of its own. `TestURLs`, `TestLiveURL`.

## Processes

- **The end of a stream is not an exit.** `TestACutStream`,
  `TestASilentStream`.
- **Don't resume a cut stream with envd's `Connect`**: output in between is
  lost with nothing to say so.
- **Only reads of the network are timed**, never the caller's writer.
  `TestASlowReaderLosesNothing`, `TestLiveGuest`.
- **A kill is of the session**, not the PID. `TestCloseKillsWhatTheCommandStarted`,
  `TestLiveGuest`.
- **A stdin call that failed kills the process**, unless it had ended.
  `TestAStdinThatFailed`, `TestAnExitWithStdinLeft`.

## Secrets

- **The key goes to the API's host alone**, and a guest's host is sent that
  sandbox's token. `TestTheKeyGoesWhereTheDefinitionSays`, `TestNoKey`.
- **No redirect is followed.** By code (`refuseRedirect`).
