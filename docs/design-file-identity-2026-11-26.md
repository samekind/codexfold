# Design: CodexFold owns every route; per-file identity (2026-11-26, rev 2)

Scope: docs/scope-file-identity-2026-11-26.md. Rev 2 incorporates the design reviews by Codex
(GPT-6.2 Astra) and Gemini 4 Carbon. Code references are from branch `feat/file-identity`.

## Problem

The resident service (`fs serve`), enrollment, interrupted-migration recovery, retirement and
rollback find a managed file's route by joining its id to Codex's `state_5.sqlite
threads.rollout_path`. Codex changes that row for its own reasons (continuation rollouts on
compaction/edit/revert/fork, `.zst` compression, archive). CodexFold followed it and on
2026-11-19 moved folded sessions onto Codex's new files. The join also hides a brand-new
enrollment until Codex lists it, makes `fs rollback` impossible for anything Codex doesn't list
(blocking uninstall), and makes every reload fatal when the DB is unreadable (fs.go 986–993,
1164).

## Principle

`<store>/fs/namespace.json` is the only route authority for managed files, and the daemon is
its only writer. A file's identity is its managed id; its route changes only through operations
on the mount (create, rename, unlink) or CodexFold's own enrollment and retirement, all executed
by the daemon under its namespace lock. `fs serve`, enrollment, recovery, retirement and rollback
never read Codex metadata. Codex-specific code that stays: the route guard
(`internal/sessionns/routing_guard.go`), native `.zst` folding, offline tools.

## 1. Namespace record (schema v2)

`managedName{Path, Origin, Pending}` gains `Last` (last non-empty Path before the entry was
hidden). `managedNamespace` gains:
- `Unresolved map[id]routeConflict` — legacy states whose route could not be proven (§3). An
  unresolved state is not mounted, is never treated as deleted (the hidden-entry cleaner and
  deletion paths skip it), and blocks `restore-all`/deactivate until resolved.
- `Complete bool` — true only when every live state (from state discovery, the managed registry
  and state issues) is in `Names` or `Unresolved`.

v1 is read and upgraded in memory. For v1 entries with `Path == ""` and no `Last`, `Last` comes
from the id's deletion tombstone route, else its `mounted.json` route, else `Origin`.

Entry lifecycle:
- Enrollment publishes `Pending` (reserves id and path) and later `Path` (§2).
- Rename: unchanged (`renameManagedLocked`); a displaced entry gets `Last`.
- Unlink: `Path = ""`, `Last = old path`; a legacy id without an entry gets one.
- Removed (same publish that drops the owner): retirement completion, interrupted-migration
  recovery, deletion purge, crashed enrollment cleanup (§2.5). Restart re-runs these idempotently:
  a terminal record (retired dir, purge record) with a lingering entry deletes the entry.

## 2. Enrollment

### 2.1 Candidates and stability
Walk `<nativeRoot>/sessions` and `<nativeRoot>/archived_sessions`: regular `*.jsonl`, no
symlinks, not `.nfs*`/AppleDouble/hidden. Exclude every path that is a non-empty `Names` Path, a
`Pending` entry's Origin, a key of `Native`/`Cleanup`, `Move.Source`/`Move.Target`, an
`Unresolved` candidate route, an xattr carrier, a fallback or private retained copy. `.jsonl.zst`
stays with the native-zst folder. Observations are keyed by relative path with `{dev, ino, size,
mtime, stable_since}`; an inode change resets stability. Eligible after `StableFor` (policy,
default 1h) across at least two passes, with budget/price checks (price cache keyed by path,
size, mtime, pack generation). `ArchivedOnly` means the path is under `archived_sessions/`. Order:
oldest mtime first. Enrollment is paused while `restore-all` runs.

### 2.2 Identity
Every new enrollment gets `file-<32 hex>`. Originals, continuations (`<thread>_<new>.jsonl`),
forks, subagent rollouts and re-created names are separate objects. Manifests record the path;
Codex thread/rollout ids parsed from the name are diagnostics only. Legacy UUID ids stay.

### 2.3 One transaction, the existing one
Generalize the proven `FoldNativeReplacements` transaction (managed_namespace.go:464) from the
`Native` map to planner candidates:
1. Daemon publishes `Names[id] = {Origin: route, Pending: true}`.
2. A child `fold --path <native> --id <id> --apply` writes the opaque manifest and loose objects
   (process isolation kept for large files). No `state.json` yet.
3. Daemon, outside the lock: retain the snapshot (hard link under `fs/snapshots/<id>`), open the
   session from the manifest.
4. Daemon, under `renameMu` + `mu`: re-`Lstat` the native file; publish only if `SameFile`, same
   size and mtime as observed in step 1, still `Pending`, and no writer (the mount's own
   `nativePathBusyLocked` plus the existing lsof/CreateFile probe for writers outside the mount).
   Publish `Names[id] = {Path: route, Origin: route}` + `Cleanup[route] = identity` in one
   namespace write, install the owner, write `mounted.json`, remove the native file by identity
   (replayed from `Cleanup` on restart).
5. Any failure before step 4's publish: delete the entry, the manifest and the snapshot. The native
   file was never touched.
`pack build`, `pack doctor`, native snapshot retirement and GC stay in maintenance, unchanged.
`fs migrate <thread-id>` remains for the legacy offline path only.

### 2.4 Removed Codex couplings
`buildEnrollmentPlan`, `revalidateEnrollmentDecision`, `addNamespaceManagedSessions`,
`normalizeEnrollmentAlias` (Windows SQLite alias rewrite), observations/prices keyed by Codex id,
`canonicalSessionRoutes`, `foldedRouteUnderContinuation`, all `LoadSessions`/`LoadSessionsByID`
calls in the reload.

### 2.5 Crash cleanup
On start, an entry still `Pending` (or with `Path == ""`, no state, no tombstone) is an aborted
enrollment: delete the entry, `manifests/<id>.json` and `fs/snapshots/<id>` if no state exists.
Never delete anything when a state exists.

## 3. One-time backfill of legacy routes

Runs in the daemon's first reload after deletion reconciliation, retirement recovery, state-issue
recovery and interrupted-migration recovery. Items those steps could not finish (busy lease,
pending request) stay on a persisted retry list and are not named until they finish. Legacy
transactions keep a validation path based on their own request, checkpoint, snapshot and native
target, not on `Names`.

For each live state with no entry, in this order:
1. Deletion tombstone exists → hidden entry `{Path: "", Origin, Last: tombstone route}`.
2. Candidate `M` = manifest route (`manifest.Session.RolloutPath` mapped to a route); candidate
   `A` = `mounted.json` route if its generation belongs to this state. A candidate is **free**
   when no native file exists at it and no other entry claims it.
3. `M` free → name at `M`. This covers the normal case and the 2026-11-19 case (`A` is a
   continuation path with a native file; `M` is the original path): the folded history moves
   back to its original path and Codex's native continuation becomes visible again.
4. Else `A` free and `A != M` → name at `A` (a rename the old code learned from Codex).
5. Else → `Unresolved[id]` with both candidates and what occupies them. Not mounted; any running
   owner is removed so it cannot keep shadowing a native file.
`Complete = true` once every live state is named or unresolved. `fs namespace backfill --dry-run
--json` prints the decision table for a store copy without changing it.

Interrupted-migration recovery: applies to legacy states (no entry, `Complete == false`) under
today's conditions, with source and route from `M` instead of Codex, and its commit fence
re-reading the manifest instead of `codex.LoadSession` (fs.go 2882). New enrollments never need it
(§2.3 never deletes a native file before publishing).

## 4. Retirement, rollback, deletion, uninstall

- Retirement checks compare `request.Route` with `Names[id].Path` in both the daemon (fs.go 1870)
  and recovery (fs_retirement_recovery.go 207, 243, 317, 513–536, 1285–1310, 1466–1487); legacy
  requests created before the upgrade validate against their own recorded route.
- `fs rollback <id>` / `--path`: target = nativeRoot + `Names[id].Path`. Refused when the entry is
  hidden or unresolved, or a native file already exists at the target. Runs through the daemon.
- Deletion: tombstone route = `Last`; purge removes the entry.
- `fs restore-all [--apply]`: pause enrollment and drain workers; finish deletions for hidden
  entries; refuse while `Unresolved` is non-empty (listing them); roll back every named id with the
  existing verified handoff; run `fs native-zst restore --all --apply`; check that `Names`,
  `Native`, `Cleanup`, `Move` and native-zst manifests are empty. Then `fs service stop` and
  `fs namespace deactivate` (which removes the route-guard triggers). The acceptance test reads
  both plain directories after the service is stopped and checks every file's hash against the
  recorded pre-uninstall hashes, and that deleted names are absent.

## 5. Operator commands (executed by the daemon)

The CLI never writes `namespace.json` while the daemon runs. Online commands drop a request file
in `fs/requests/` and wait for the daemon's result; with the daemon stopped, they take the store's
exclusive lock and act directly.
- `fs namespace backfill --dry-run --json`.
- `fs namespace resolve <id> --route <route> --apply`: only to a free route; publishes the entry,
  removes the id from `Unresolved`.
- `fs rollback`, `fs restore-all` as in §4.

## 6. Out of scope

Re-keying legacy ids, configurable roots/profiles, the ~40 hardcoded `/sessions/` and
`/archived_sessions/` checks, Claude support, SQLite-backed agents, the route guard, native `.zst`
folding internals.

## 7. Tests

Go tests:
1. Namespace v2: read/upgrade v1 (hidden entries get `Last`), unlink/displacement set `Last`,
   removal on retirement/purge/crash cleanup, idempotent restart after each, duplicate-path safety,
   unresolved entries never published as deletions.
2. Backfill: every rule, with fixtures for the 2026-11-19 state, an interrupted migration, a
   tombstoned session whose `.jsonl` became `.jsonl.zst`, a busy lease (retry, not named), a
   pending legacy retirement request, a state issue.
3. Enrollment: scan exclusions; inode change resets stability; original + continuation + fork
   enrolled as separate `file-*`; abort at every step leaves the native file untouched; append
   right after publish then kill before native cleanup, restart keeps the append and does not
   remove a same-name new inode.
4. Codex DB missing or locked: start, reload, enrollment, retirement, rollback, restore-all.
5. Rollback/restore-all for legacy ids, `file-*` ids, renamed files; refusal on unresolved, hidden,
   occupied target; deactivate afterwards.

Real machine (macOS FSKit, isolated `CODEX_HOME`, current Codex app-server):
6. Upgrade rehearsal on a copy of the user's store (dry-run table reviewed first).
7. Folded thread with a live writer: resume, compact, edit/revert, fork, archive round trip,
   delete; the continuation is enrolled later and continued again (`_new2`). No EIO; every path
   byte-exact; paginated history readable; appends only in the expected file.
8. `.bak` replacement with an old FD; Codex `.zst` compression then restart (no resurrection);
   daemon restart; live update; restore-all, stop, deactivate, hash check.
Then the user's machine; then Linux FUSE3 and Windows WinFsp testers.

## 8. Implementation order

1. Namespace v2 (`Last`, `Unresolved`, `Complete`, removal, daemon-only writes, request files).
2. Daemon routes from `Names`; backfill + dry-run; recovery gate; DB reads removed from reload.
3. Per-file enrollment transaction and scanning planner; path-based `fold` child; crash cleanup.
4. Retirement/rollback/restore-all on `Names`; deletion `Last`.
5. Remove dead couplings; tests 1–5; real machine 6–8.

## 9. Implementation status (branch feat/file-identity, uncommitted)

Done and green (`go test ./internal/...` passed after steps 1–2):
- Namespace v2: `Last`, `Unresolved`, `Complete`, `hideManagedName` (unlink, open-unlink, displacement),
  v1 hidden-entry upgrade, `ForgetManagedName`, aborted reservation drop + `StalePendingReservations`
  (internal/mountfs/managed_namespace.go, native_enrollment.go; tests managed_namespace_v2_test.go).
- Daemon reload no longer reads Codex: `managedRouteSessions*`, `managedRouteLoader`, `managedRouteOf`,
  `planRouteBackfill`/`applyRouteBackfill`/`reportRouteBackfill` (internal/cli/fs_managed_routes.go);
  routes from `ManagedNamespaceSnapshot`; unresolved owners removed; retirement recovery and
  interrupted-migration recovery use CodexFold records (tests fs_managed_routes_test.go; two
  "requires Codex snapshot" tests became "completes without Codex metadata").
- Enrollment transaction: `mountfs.EnrollNativeFile`, `EnrollmentExcludedRoutes`,
  `NativeFileIdentity`; request files `fs/requests/enroll/<id>.json` answered by
  `startEnrollmentRequests` in fs serve (internal/cli/fs_native_enrollment.go);
  `cleanupStaleEnrollments` at start; `fold --path`; scanner `scanEnrollmentCandidates`
  (internal/cli/fs_enroll_scan.go); `applyEnrollmentCycle` submits requests instead of
  `fold <thread>` + `fs migrate`.

In progress: rewrite the 17 enrollment tests in internal/cli (fs_test.go, fs_enroll_*_test.go,
fs_enrollment_reclaim_test.go) for the native-scan model (fake daemon via an injectable submit
function; candidates under fold-native/sessions; observations keyed by candidate key), plus a
real-filesystem integration test of processEnrollmentRequests + EnrollNativeFile.

Remaining: §4 rollback/restore-all on Names + `fs namespace backfill --dry-run`/`resolve`
commands (daemon-executed); deletion purge → ForgetManagedName; retirement completion →
ForgetManagedName; remove dead code (canonicalSessionRoutes, foldedRouteUnderContinuation,
revalidateEnrollmentDecision, normalizeEnrollmentAlias, addNamespaceManagedSessions, canonical
`fs migrate`); CHANGELOG; peer review of the diff (Astra, Gemini Carbon); real-machine tests §7.6–8.

### Status update (2026-11-26, later)
- Enrollment tests rewritten for the native-scan model; daemon integration tests added (commit,
  changed-file rejection, invalid rollout, fresh store with no pack, replay of a committed request).
- Gemini Carbon code review: 5 blockers + 4 should-fix + 2 nits, all addressed with regression
  tests (replay idempotency, stale reservations, refreshingObjectReader, content hash before
  commit, empty Windows object ids, RetryNativeCleanups, backfill hardening, ForgetNamesWithoutState,
  restore-all/deactivate/native-zst pause, migrate guard, submit timeout).
- Dead code removed (canonicalSessionRoutes, foldedRouteUnderContinuation, enrollment alias rewrite).
- `go test ./internal/...` passes; GOOS=linux/windows vet clean.
- Read-only backfill rehearsal on the user's real store: 2,494 legacy sessions all named at their
  folded-from path, none unresolved or deferred, complete in ~2 s.
- Pending: verification round by Carbon and a full review by Astra (route kedaya/gpt-6.2-astra;
  the codex/ route was out of credits) — outputs in the peer scratchpad (r2-astra.txt,
  r2-carbon.json); real-machine tests §7.6–8; commit/push/deploy need the user's approval.

### Status update (review rounds 2–3)
- Round 2 (Astra 6 blockers + 3 should-fix; Carbon partial fixes) and round 3 (Astra 2 new
  blockers + residuals; Carbon 2 blockers + should-fix) addressed with regression tests; see
  `.tmp/file-identity-20261126/reviews/` (local, not in git) for the reviews and the fix lists.
- New live test `TestFileIdentityOnARealFSKitMount` (CODEXFOLD_NAMESPACE_LIVE=1) passes on the
  installed FSKit extension: fold, append, continuation beside the folded file, archive rename,
  restart reload, unlink with deletion authority at the last path.
- Accepted risk: a process that opens a native rollout in fold-native directly (outside the
  mount) after the last writer probe and appends after the commit loses those appends. Codex
  writes only through the mount, nothing but CodexFold writes fold-native, and the previous
  enrollment flow had the same window.

### Status update (review rounds 4–6, real Codex read)
- Rounds 4–6 (Astra and Carbon) addressed with regression tests; Carbon found no blocker in
  round 6. Astra's round-6 points fixed:
  - A Codex .zst fold pass and restore-all are serialized by a cross-process gate
    (`internal/nativezst/gate.go`). The pass holds the gate and checks the restore marker only
    after taking it; restore-all writes the marker and then waits for the gate once.
  - Restore readiness no longer guesses from file sizes. `nativezst.FindOutstanding` counts every
    marked file under any name, and every converted file that lost its marker (found through the
    conversion journal). `restore --all` repairs lost markers first. A never-folded sparse file is
    ignored.
  - A first-mount demotion whose retirement request cannot be read stops the reload round.
  - A native path that cannot be inspected during backfill is deferred, not recorded as a
    conflict.
  - A discarded preparation is synced before its reservation is dropped.
- `TestRealCodexReadsAFoldedRolloutThroughFSKit` (live; inputs are copies, nothing under
  `~/.codex` is touched) has the installed Codex app-server read a legacy thread through an
  isolated FSKit mount. `thread/turns/list` with full items returns byte-identical output before
  and after the rollout is folded: 2 turns for a 230 KB rollout, and 55 turns (492 KB of turns)
  for a 5.4 MB one.
- Accepted risk: a directory fsync failure followed by a power loss can make a later startup treat
  a visible-but-unsynced enrollment as unpublished. Its state is set aside under `fs/retired`
  (recoverable), and the kept native file becomes visible again.

### Status update (review rounds 7–9)
- Converted Codex .zst files that lost their marker are recognized by the inode their conversion
  journaled. They must have the recorded size and released blocks, and read byte for byte as
  zero or as the original encoded content (compared against the store). The check runs on an
  open, non-blocking, no-follow handle, and the marker is written only to that handle. `Restore`
  reads the marker from the handle it writes.
- The service sweep reads every file's marker, whatever its name. A folded file renamed away
  from the Codex name keeps its manifest. A converted file that moved between scan and repair
  keeps its manifest until a later sweep finds it.
- Unreadable journal records fail restore readiness (and name the files). Leftover `.tmp-`
  journal files are ignored.
- Accepted risk: on APFS, writing into a punched file re-allocates the whole file. If a restore is
  interrupted and an outside tool then strips the file's extended attributes (the marker),
  the file has no holes and passes as restored. Detecting this would mean reading every restored
  file in full on every readiness check. It takes two independent faults, one of them an outside
  actor removing xattrs.
- Round 10: the scan also reads markers on "._" names, and indexes unmarked files by inode as a
  list, because the two trees may be separate filesystems with colliding inode numbers. The
  size probe opens files non-blocking and only if regular. Accepted risk: suppose a deleted
  folded file's inode is reused by a new sparse file of exactly the same size, holding nothing
  but the same zstd frame header, and the old journal record is still there. Repair then marks
  it, and restore writes the old content over it. That new file held no data of its own.

### Upgrade on the user's machine (2026-11-27)
- Live-updated with `fs service update-daemon-live`; the mount stayed up and Codex kept its open
  files. Before the update: a backfill dry run (2,568 named, 0 unresolved). The service also
  wrote the v1 namespace, managed registry, per-session state JSON and native-zst state to
  `~/Library/Application Support/CodexFold/Recovery/file-identity-candidate-20261127/`. The
  previous build rejects namespace v2. Rolling back therefore needs a stop, the v1
  namespace restored, the old binary swapped in, and a start (`rollback.sh` there).
- Result: `route backfill: named=2568 unresolved=0 deferred=0 complete=true`; mount listing
  6,959 → 6,960 files, a random 40 hash-identical. Two paths changed, both §3 rule 3:
  - `01a0471d`: the 66 MB history had sat on the 10/16 continuation name, beside Codex's own
    `.jsonl.zst` there. That 33 KB file paginates from `history_base` = the 08/29 rollout,
    which was not visible. Real Codex (isolated copies, `thread/resume` + `turns/list`)
    showed the 10/16 turn only after the upgrade.
  - `01a1e360`: the history moved from 11/19 back to 11/16, which exposed Codex's 24 KB native
    11/19 file. Codex's current rollout (11/21) reads 28 identical turns before and after.
- Pre-existing, repaired with the user's OK: `01a0471d`'s 08/29 rollout had 1,589 bytes at
  24,294–25,883 overwritten on 2026-10-16 10:17. They held Codex's two append records for its
  10/16 continuation, then 24,294 bytes long: a `<turn_aborted>` message and a `turn_aborted`
  event, ordinals 6404–6405. The old shadowed route sent them into the folded file. The
  original bytes came from `codexfold materialize` (base SHA verified). They were written back
  through the mount; the result is hash-identical to the expectation and persisted in
  `backing-…3`. Real Codex reads the thread. The two records stay out: the continuation reused
  ordinals 6404–6405 afterwards, and Codex already shows that turn as interrupted.
  Backups are in `Recovery/repair-01a0471d-20261127/`: the pre-repair file, the original base
  and the misplaced records.
- Same file, left as is: at 33,122,242, right after a copy-on-write of the overlay (09:07:10),
  there is a 2 MiB junk line. Its first 2,086,974 bytes are zero, and the remaining 10,178 bytes
  are bytes 2,086,974–2,097,152 of record 5251. Then comes a newline and record 5251 in full.
  Ordinals run 5250 → 5251, so nothing is lost. It cannot be removed: the continuation pages
  this file by byte offset (66,086,486). Codex skips the line.
- Found: every cycle since 2026-11-26 18:42 failed on `01a1ea73`. Codex's `.zst` compression
  removed its managed `.jsonl`, the old build treated that as a deletion and purged it. Then the
  old build re-migrated the 11/19 continuation under the same id. The deletion tombstone pins
  that new state's checkpoint lineage. Fix: maintenance filters deleted ids, as the daemon does.
  The half-made state (empty delta, snapshot hard-linked to the intact native file) is left in
  place.
- `update-daemon-live` no longer requires an idle folding phase. Turning folding off already
  cancels a cycle mid-step, so an update now takes that same path. Verified live:
  `file-identity.4` took over in 14 s during `reclaiming`, interrupting `pack retire-loose`.

### Store-wide integrity scan and repairs (2026-11-27, with the user's OK)
- Scanned all 2,915 overlay files (backing and delta) for zero runs and lines that fail to parse.
  For all 327 sessions with a backing, the base prefix was compared against `base_sha256`.
- 186 base mismatches: 184 are same-length `model_provider` renames in the first line, made by
  the user's provider-switch tool (for example `openai` → `magpie`; a batch at 2026-11-07
  05:22). They are legitimate. 2 hold daemon memory over base bytes, at page-aligned offsets:
  `01a1b45d` (16,384, 898 bytes) and `01a1e360` (65,536, 9,101 bytes). That memory includes Go
  heap pointers and CodexFold's own `internal/codex/discovery.go` query text.
  Both were restored from `codexfold materialize`.
- 6 torn appends in 5 sessions. In each, a record was cut short and the next record was
  appended with no newline in between (ordinals skip one). Each truncated tail is lost. In the 5
  places where the following record is whole, the last byte of the truncated part was changed
  to `\n`. That keeps the length, so byte offsets used by continuations still hold, and the
  whole record parses again. `01a07d48` (a truncated 1 MB `compacted` line on 10/16) has no
  glued record, so it was left alone.
- 3 junk 2 MiB lines. Each sits right after a copy-on-write: zeros, then the tail of the first
  2 MiB of the next record. They are left as is, because no record is missing.
- All 7 edits went through the mount with `pwrite`. Every file was cloned first, to
  `Recovery/repair-sessions-20261127/`; that directory also keeps the edits as JSON. The edited
  files are hash-identical to the plan on the mount and in the store. Real Codex reads
  `01a03c6c` with the same 83 turns before and after.
- Guard added: copy-on-write now checks the base prefix it read against `base_sha256` and
  refuses to publish a backing on mismatch (`TestCopyOnWriteRefusesABaseThatReadsBackWrong`).
- Root cause not yet established. Every frame payload is freshly allocated Go memory (zeroed),
  so daemon memory cannot reach a file through the write frames alone. The page alignment
  points at a page-level write-back, or at the shared read windows (mmap'd, recycled across
  handles, unmapped on close). Next step: date the two corruptions from APFS local snapshots,
  to tell copy-on-write time (11-07 12:45, 11-16 23:05) apart from a later write-back.
