# pkg/machine/daytona review notes

Each rule has the failure behind it, seen on Daytona on Dec 13, 2026 unless it
says otherwise, and the test that holds it.

- **The labels are the VM, never the name.** Daytona takes two live sandboxes
  of one name. The VM is the oldest labeled one, and `Destroy` and
  `PoolResources` cover every one (`TestTwoSandboxesOfOneName`).
- **An unlabeled sandbox is claimed by its name, a labeled one never is.** A
  fork has no labels until the driver's second call, so a create killed
  between the two leaves one that only its name finds. A sandbox with someone
  else's labels is left alone, whatever its name
  (`TestAForkKilledBeforeItsLabels`).
- **A search is never the last word.** It says which sandboxes to read, and a
  VM it doesn't list is read by its ID
  (`TestASandboxASearchDoesNotListYet`). That a search lags is Daytona's
  claim; no lag was seen.
- **Every listing filters by pool and by region**, so a driver never touches
  another pool's VMs (`TestPoolsAreKeptApart`).
- **Create and fork send an idempotency key, the same one at each retry.** An
  answer that is lost would otherwise make a second sandbox, billed and
  unnamed (`TestALostAnswerMakesOneSandbox`).
- **A failed create removes its sandbox and its image**, and goes on when the
  caller gave up (`cleanLimit`, `TestAFailedCreateLeavesNothing`).
- **An image goes with the last VM that uses it.** Daytona refuses the delete
  of one in use, which `Destroy` takes as "not yet", not as a failure
  (`TestACopyOutlivesItsSource`).
- **A delete is waited out through `deleting`.** The first live run failed
  both of its destroys, because the wait read `deleting` as a broken sandbox, and the
  fake went straight to `deleted`. The fake now shows `deleting` twice, so any
  test that removes a VM holds it.
- **Nothing of the image's runs before its fence is `applied`.** Rules set on
  a stopped sandbox stay pending until it boots. A start that can't read them
  stops the VM again (`TestAFenceIsHeldBeforeTheGuestRuns`).
- **A fork's fence is always set, to open too.** It keeps its source's rules
  (`TestACopyHasTheSpecsFence`).
- **Rules are set by revision.** A 412 is read and asked again, never forced
  (`TestACopyHasTheSpecsFence`).
- **Entries Daytona takes and then can't start with are refused first.** One
  range inside another is taken, and its docs say the start then fails
  (`TestFencesRefusedBeforeAnythingIsMade`).
- **A power-off is read from the sandbox's state too.** The guest can be gone
  before the toolbox says how `systemctl poweroff` ended; a shutdown that
  waited for the answer took 24 seconds. The fake's `mutePowerOff` never
  answers (`TestAPowerOffFromInsideReadsStopped`).
- **A guest that powers itself off resets through sysrq `b`.** With the
  kernel's own power-off Daytona read `running` for minutes
  (`TestAPowerOffFromInsideReadsStopped`).
- **A guest that doesn't answer is stopped all the same.** Nothing in `Kill`
  may wait on the guest without a bound (`TestAWedgedGuestStillStops`).
- **A paused VM is killed through a resume.** Daytona refuses its stop, and a
  plain start would drop the memory that holds its unflushed writes
  (`TestAPausedVMIsKilledThroughAResume`).
- **Output Daytona dropped is never passed as whole.** A fast process's oldest
  output is lost and it still exits 0. An `ExactOutput` process fails at the
  first loss, any other at its end (`TestOutputDroppedIsNeverPassedAsWhole`).
- **A cut stream is resumed from its cursor, not from the start**
  (`TestAStreamThatIsCutIsPickedUp`).
- **No marker means the command never ran**: `ErrGuestNotRunning`, whatever
  the exit code (`TestAProcessOfAStoppedVMIsLost`).
- **Stdin is never sent twice.** A request that fails may have been taken.
  Only the code says so; no test cuts one.
- **The key goes to the control plane alone.** The toolbox is sent a token of
  its own sandbox's (`TestTheToolboxNeverGetsTheKey`,
  `TestTheKeyGoesWhereTheDefinitionSays`). A region that isn't one is not
  quoted in its error, as it may be a pasted key (`TestRegion`).
- **A signed URL is a secret.** It is never in an error or a log, and a commit
  revokes them all. `Service` signs none for a VM that isn't running
  (`TestAURLOfAStoppedVMWakesNothing`).
- **The fake answers as Daytona was seen to, not as the driver expects.** The
  two bugs the live run found were both places where the fake was kinder than
  Daytona.
- **The driver's own live test is run when a guest operation changes.**
  `TestLive` covers what no shared suite does: a command as another user,
  `PoolResources`, `SetEgress` as the guest sees it, a reboot, and a killed
  command's children.
