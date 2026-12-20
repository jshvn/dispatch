# dispatch

Starts the workflows in my own repositories on UTC slots, from a systemd timer on a NixOS
host. A copy of katoptra/dispatch, which does the same for the katoptra mirrors.
`README.md` is for users; this file is the design.

## The files

- `schedules/` -- `Slot` (a bitmask of UTC hours, each at `HH:42`), the named aliases,
  `Latest`, `Job` and its jitter, and one file per jshvn repo registering its jobs. Routine
  changes touch only this directory.
- `tick.go` -- the state file, `Plan`, and `Tick`: lock, load, plan, write ahead, dispatch;
  then ask GitHub about unknown jobs and do the same for those.
- `github.go` -- App JWT, the account's installation, installation token, a workflow's last
  run, `workflow_dispatch`, retries. No SDK.
- `main.go` -- flags, credentials from `$CREDENTIALS_DIRECTORY`, the healthcheck ping, the
  exit code.
- `module.nix` -- the timer and the hardened oneshot. `flake.nix` -- package, module, checks.
- `Taskfile.yml`, `Dockerfile` -- every Go command runs in the toolbox image.

## Constraints

- It dispatches. It does not run work or watch outcomes; each workload pings its own
  healthcheck or says in its `schedules/` file what alerts instead.
- jshvn repositories only. The App is installed on the `jshvn` user account, and the
  installation is looked up with `/users/jshvn/installation`; an org would need `/orgs/`.
- Standard library only (`vendorHash = null`). Go 1.26, matching nixos-26.05's
  `buildGoModule`; the toolbox image pins the same.
- UTC throughout. No DST handling anywhere.
- No secrets in the repo, the store, or the state file. The module takes file paths.

## Must knows

- **At most once, by writing ahead.** `Tick` records every due slot in `state.json` before
  the first POST. A crash or a failed dispatch loses that slot; nothing retries it, the next
  slot is the retry. Only a boot looks again: GitHub is asked, and a slot it has no run for
  fires. Moving the write after the dispatch turns this into at-least-once, and
  `TestSlotIsRecordedBeforeTheDispatch` fails.
- **The token comes before the write.** `Dispatcher.Prepare` mints the installation token
  before anything is recorded, since minting starts no run. A GitHub or network outage there
  leaves the slots unrecorded and the next tick tries again, instead of losing a daily
  job's day. `TestPrepareFailureRecordsNothing` holds it.
- **The state lives in memory.** `state.json` is in `$RUNTIME_DIRECTORY`, under `/run`, and
  systemd keeps it between ticks. Nothing in a tick writes to disk: a disk that stalls for
  minutes would make the dispatch that much late. `PrivateTmp = "disconnected"` in
  `module.nix` is for the same reason; `true` has systemd make two directories on disk at
  every tick.
- **A boot rebuilds the state from GitHub.** The directory is empty after a boot and every
  job is unknown. `Tick` asks GitHub for each unknown job's newest `workflow_dispatch` run
  and records the slot it counts for, so a boot, a new host or a deleted `state.json` never
  fires a slot that already has a run. `TestBootDoesNotStartASlotThatHasARun` holds it.
- **An unknown job never fires.** `Plan` skips a job with no entry. A lookup that fails
  leaves that job unknown, asked again at the next tick. The zero time means GitHub has no
  run, and that job fires at once. `TestJobWithNoAnswerFromGitHubStaysUnknown` keeps an
  error from being read as "never ran".
- **One job's silence never delays a job the state holds.** Those are dispatched before
  anything is asked. An unknown job GitHub does answer for can wait behind the questions
  about the others, 30 seconds for each that gets no answer. `LastRun` is one request with no retry, and the job asked first
  changes every tick, so a request that hangs cannot eat every tick's time.
  `TestJobOfTheStateStartsBeforeTheQuestions`, `TestJobWithNoAnswerDoesNotStopADifferentJob`
  and `TestQuestionsStartAtADifferentJobAtEachTick` hold it.
- **`LastRun` takes only a whole answer:** the count, the list, a count the list agrees
  with, a time on every run. Anything else is an error; read as "no runs", it would fire
  every job again after a boot. `TestLastRunRejectsAnAnswerWithNoList` holds it.
- **`LastRun` takes the newest of the first five runs.** GitHub sends the newest first; its
  documentation does not promise that order.
- **A run counts for a slot if GitHub stamped it no more than a minute before the slot was
  due** (`clockSkew`). The run's time is GitHub's clock and the slot comes from the host's,
  so a host clock running ahead cannot fire a slot twice. A manual run in that minute counts
  for the slot too.
- **After a boot a manual run looks like the scheduler's.** Both are `workflow_dispatch`
  runs, so a manual run after a job's latest due slot stands in for it, on `main` or any
  other branch.
- **A boot can still give a slot a second run.** GitHub lists a new run a while after the
  dispatch; if the first tick after a boot comes before it does, that tick fires the slot
  again. So does a boot after someone deletes the run on GitHub, or changes the job's slots
  or jitter, inside the same slot.
- **`TestRandomHistories` plays the dispatch rules through random histories** of boots,
  manual runs, GitHub faults, clock difference and listing lag, jittered jobs included,
  against a model with its own slot arithmetic. `budget_test.go` covers a tick's time, with
  the real client.
- **Catch-up is `Plan`, not systemd.** The timer has no `Persistent=`. Every tick compares
  each job's latest slot with its recorded one, so any number of missed slots fire once.
  A timer per slot with `Persistent=true` would fire each missed slot instead.
- **A corrupt `state.json` stops everything.** It is never treated as empty: a record that
  cannot be read is not one to carry on from. Repair or delete it by hand; deleting it has
  the next tick ask GitHub.
- **A new job is unknown at the next tick**, because it has no entry. The tick asks GitHub
  and fires it unless a run already covers its latest due slot.
- **Jitter moves the fire, not the slot.** `Job.Due` is the latest slot whose `Wait` has
  passed, and `state.json` records that slot. `Wait` hashes the job and the slot rather
  than drawing at random, so every tick agrees on it and a crashed tick's successor does not
  pick a new one. It stays under an hour (`TestJobs`): a wait past the next slot would skip
  a slot. `TestDueWaitsOutTheJitter` holds it.
- **The timer is `*:02/5 UTC`.** It starts at :02 so `:42` is a tick; `UTC` because the
  jgrid.net hosts run in `America/Los_Angeles`. Changing `schedules.Minute` means changing
  the timer too.
- **Every dispatch is `ref: main`, empty inputs.** A repo whose default branch is not
  `main` answers 404, which is fatal.
- **Retries (10 s, 20 s, 40 s) depend on whether a repeat is harmless.** A 4xx other than
  408/429 is never retried. The two mint requests retry any 5xx, 408, 429 or network error.
  A dispatch POST retries only 408, 429 and a connection that never opened: a 5xx or a
  timeout can follow a dispatch GitHub already accepted, and a retry would be a second run.
- **GitHub gets two minutes a tick** (`githubBudget`), retries included; a retry that would
  pass the deadline is not made. The rest of `TimeoutStartSec=4min` is the ping's, so a
  failing tick still reaches `/fail`.
- **A tick short of time fires nothing.** The token and the questions spend the same two
  minutes as the dispatches, and a dispatch that runs out of time after its slot is recorded
  loses the slot. With under 35 seconds left (`dispatchTime`) the tick keeps what GitHub
  answered, fires nothing, and leaves the slots to the next tick.
  `TestTickWithLittleTimeRecordsNoSlot` holds it.
- **The binary is renamed in `postInstall`.** `buildGoModule` names it after the module
  path's last element, `dispatch`; the unit runs `jshvn-dispatch`. The `module` check
  fails if `ExecStart` is not an executable.
- **Journal priorities** (`<3>`, `<4>`) are written only when `JOURNAL_STREAM` is set, so
  a hand run prints plain lines.

## Verifying a change

`task check` is what CI runs: gofmt, go vet, go test, in the toolbox image.

`nix flake check` builds the package (its tests run in `checkPhase`) and renders the two
units from a minimal system. Without nix on the laptop:

    container run --rm --memory 4G -v "$PWD":/work -w /work nixos/nix sh -c \
      'git config --global --add safe.directory /work &&
       NIX_CONFIG="experimental-features = nix-command flakes" nix flake check'

Files must be `git add`ed for the flake to see them. Only the host proves the GitHub App
contract. A dry run given the credentials asks GitHub for each job's last run and starts
nothing:

    bin=$(systemctl show jshvn-dispatch.service -p ExecStart --value |
      sed -n 's/.*path=\([^ ;]*\).*/\1/p')
    sudo systemd-run --wait --pipe --collect -p DynamicUser=yes \
      -p RuntimeDirectory=jshvn-dispatch-check \
      -p LoadCredential=app-id:/run/secrets/jshvn-dispatch-app-id \
      -p LoadCredential=private-key:/run/secrets/jshvn-dispatch-private-key \
      "$bin" --dry-run

For a tick that can start runs, `sudo systemctl start jshvn-dispatch` and read the journal.
