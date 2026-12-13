# pkg/machine/vercel review notes

Rules a change here must not break. Each has the failure behind it and the
test that holds it.

- **The session is the address, not the sandbox.** Every guest operation
  names the session it was attached to. One that looked the sandbox's current
  session up would reach the VM after a stop and a start, so a late `Kill`
  would stop a VM someone just started
  (`TestACommandOfAStoppedVMIsErrNotRunning`).
- **A name alone is not the VM.** Vercel's names are unique in a project that
  other things use too. A sandbox is the VM's only with its tags, and an
  instance's only with its creation time (`sandboxOf`,
  `TestAnotherSandboxOfTheNameIsLeft`, `TestAVMMadeAgainIsAnother`).
- **A failed create removes only its own sandbox.** Its create tag tells it
  from one another create made under the name in the meantime. A create that
  was not answered is looked for, since Vercel may still be making it
  (`TestACreateThatMayHaveHappenedLeavesNothing`, `TestANameIsTaken`).
- **"Already exists" is read from words.** Vercel answers a taken name with
  the code of any bad request. If its message changes, a second create stops
  being `ErrExists` (`isTaken`, `TestANameIsTaken`, and `machinetest` live).
- **A stream that ends has not said how the command ended.** Vercel cut one
  at 341 s while its command ran on, with no error. Only a record with an
  exit code is an exit. Taking the end of a stream for one reports success
  for a command still running (`TestACutStreamIsPickedUp`).
- **No call that is safe twice may hold its caller for minutes.** Vercel did
  one thing it was asked and never answered, and a 30 s test took 335. A stop
  is read beside its call (`stopSession`), and reads, resumes, deletes and
  stdin writes have short tries (`TestAnAnswerThatNeverComes`).
- **A deleted VM's snapshot is Vercel's to remove.** It lags by many minutes.
  Deleting it by ID to hurry it could break a copy that runs from it.
- **The logs start over.** A stream picked up again replays everything, so
  what was passed on is skipped by count, for stdout and stderr apart. A
  change to how frames are read keeps that count in step with what was
  passed on (`TestACutStreamIsPickedUp`).
- **An end that is not known is `ErrUnavailable`, never an exit code.** The
  core's staged copy retries what wraps it
  (`TestACommandWhoseEndIsUnknownIsUnavailable`,
  `TestAStagedCopyOutlivesA502`).
- **A late answer to stdin is not a lost chunk.** A command often exits on
  the last chunk it asked for, and Vercel then answers that call 504 or 404.
  The fake run failed every copy out that way. Only a chunk that no call can
  have delivered fails the process (`process.stdin`,
  `TestStdinIsWrittenOnce`, `TestConformanceFakeAPI` with `slowStdin`).
- **Stdin that did not all arrive kills the process.** Closing it instead
  would let a copy succeed on half a file
  (`TestStdinThatDoesNotArriveFailsTheProcess`).
- **Vercel's kill is not used.** It ends the `sudo` above the command and
  leaves the command running. `killScript` kills the command's whole session:
  killing only its children left a grandchild whose parent had died
  (`TestKillScriptEndsTheWholeCommand` runs the script for real). Its token
  goes in two halves, or it would find and kill itself.
- **`enterScript` keeps `setsid`.** Vercel runs every command in one session,
  its agent's. Without a session of its own, killing one command would kill
  them all.
- **The fence is written to the session.** A `PATCH` of the sandbox changes
  what the next start holds and nothing now, so a running VM would report a
  fence it doesn't hold. Both are read back (`TestSetEgress`,
  `TestAFenceNotHeldFailsTheStart`).
- **A firewall mode the driver doesn't know is an error, not "no fence"**
  (`TestFenceRules`).
- **Every create keeps the disk for good.** Vercel's default deletes a
  snapshot after 30 days, and with it a stopped VM's disk
  (`TestEveryVMOutlivesAStop`).
- **Every create writes a machine ID.** Without one, two copies share an
  identity, and an image that ships none never finishes booting
  (`TestACopyHasItsOwnIdentity`).
- **The service's route is found by its port.** A resume's answer lists one
  of Vercel's own beside it (`TestTheURLIsTheSameAcrossAStop`).
- **A command's arguments are not private.** Vercel lists them to anyone with
  the project's key, so a request's environment goes in `env`, never in the
  script's arguments (`TestTheKeyGoesWhereTheDefinitionSays`).
- **The region is in the name and the tag.** Dropping it from either makes
  two regions' pools one, so one driver would remove the other's VMs
  (`TestPoolsAndRegionsKeepTheirOwnVMs`).
- **The client speaks HTTP/1.1 alone, and follows no redirect**
  (`TestTheClientSpeaksHTTP1`, `TestNoRedirectCarriesTheKey`).
