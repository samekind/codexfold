# Changelog

All notable changes to CodexFold are recorded here. The project follows
[Semantic Versioning](https://semver.org/spec/v2.0.0.html) while it remains
pre-1.0, so a minor version may contain compatibility changes.

## [Unreleased]

### Added

- The Linux archive can mount: it is built with FUSE3 support and loads
  libfuse3 only when a mount starts. The Windows archive carries the WinFsp
  mount, the tray, the folding service and the setup scripts.
- `scripts/build-macos.sh` builds the helper and the signed App from source with
  any paid Apple developer team. Teams other than the maintainer's get their own
  identifiers, because Apple ties each one to the first team that registers it.
- `<codex-home>/.codexfold-roots.json` lists the folders to fold. Without it they
  are `sessions` and `archived_sessions`.
- Files in any format fold. A format CodexFold has never seen is stored as
  chunks of bytes; before, such a file stayed unfolded.
- A Chinese README. Platform test evidence and the commands that work without
  the mount moved to `docs/platform-status.md` and `docs/command-line.md`.

### Fixed

- Damaged records in folded sessions. macOS writes whole pages. When a folded
  file ended exactly on a 16 KiB page boundary and that page was sent again, it
  consisted of complete JSON lines starting at the last append offset. The write
  path took it for an append with a stale offset and put it at the end of the
  file, and the next record was written on top of it. Unfolded files had a guess
  of their own, which held appends in memory and dropped them at fsync when they
  were not complete JSON lines. Every write now goes to the offset it came with.
- Starting the service no longer checks session files or rewrites them. Repair
  runs only through `fs validate-native --repair`.
- The "backend is recovering" alerts on a busy or sleeping Mac. The supervisor
  ran at the lowest CPU priority with a two-second limit, and 280 of 287 reports
  in one week came while files were being served normally. Running out of time
  now counts only after ten seconds in a row, time asleep does not count, and
  the supervisor runs at normal priority.
- "Background session refresh is taking longer than usual" on an idle service. A
  check that finds nothing to refresh now counts as a completed one.

- Automatic folding can be stopped, and a full disk stops it. Turning it off
  while a pack was being written killed the work and left the partial pack on
  disk until the service restarted. Free space was only looked at before a step
  began. Now a stop takes effect at once and removes what was half written. A
  running fold or pack build checks the disk every second and gives its space
  back when less than half the reserve (2.5 GiB by default) is left. Old
  generations are still collected when there is no room for a new one.
- A cleanup that was killed while it removed an old generation left it in a
  hidden folder for good. The next start finishes the removal or undoes it.
- A manifest that vanished while the store was being listed ended the list as if
  it were complete. That is now an error.

### Changed

- A folding cycle takes about a minute instead of about 25. Every
  step used to read the whole store again to check it, about 18 times per cycle.
  Now a step reads back only what is new, a record next to the store says which
  files were already checked, and older ones are reread a little per cycle so
  that all of them are checked again about monthly. `pack doctor` and `doctor`
  still read everything. Measured on a copy of a store with 13 GB of packs,
  2 million objects and 5,500 files, a whole cycle took 38 s on an idle Mac
  and 91 s on a busy one, with 20–29 s of CPU and 210 MB of memory. The first
  check after this update reads the whole store once.
- Automatic folding runs below everything else: low CPU and disk priority on
  macOS and Linux, below-normal priority on Windows, and two threads.
- CodexFold no longer keeps triggers in Codex's database. The service removes
  the two that earlier versions added. Paths Codex saved inside the mount keep
  working after deactivation, through links left in its place.
- Folded sessions open about four times faster. On real sessions of 20–200 MB an
  open went from 9.2 ms to 2.3 ms (median), and the first and last 64 KiB from
  13 and 9.7 ms to about 1 ms. Read leases no longer flush the disk, a first read
  fetches what was asked for instead of a 12 MiB block, and large reads decode
  in parallel.
- Folded files no longer hand the macOS extension a shared read window. Earlier
  extensions keep working with the new service.
- The service no longer redoes its whole store every few seconds when
  nothing changed. On a machine with 2,766 managed sessions and 1,521
  deleted ones, the daemon spent 21–28 s of CPU per minute while Codex was
  idle or lightly used, about 2 million file calls every 30 s; it now spends
  about 2.4 s and 30,000 calls. Specifically:
  - The managed reload skips its full pass while a cheap fingerprint of the
    store (directory times and the namespace version) is unchanged and the
    last pass left nothing pending; it still runs at least every 5 minutes,
    and at once on any change or wake.
  - A deletion whose purge already completed is not proven again on every
    pass while its tombstone is unchanged, and its extra rediscovery is
    skipped.
  - Session discovery looks entries up relative to the sessions directory
    and skips initial-publication lock files without a lookup.
  - Status heartbeats whose content did not change, and enrollment progress,
    are no longer fsynced each second; any real change is still durable.
  - The storage status and maintenance reports reuse what they read from
    unchanged manifests: a storage scan went from 7–11 s to about 1.4 s.
  - A folded Codex `.zst` held open is no longer re-proven (read and hashed
    in full) every 30 s, and a native replacement whose fold failed is
    retried after 10 minutes or when it changes, not every 10 s.
- A volume sync flushes only files written through the mount since their
  last sync. FSKit asks for one often while Codex works, at times about 160
  a second, and each fsynced every open writer even with nothing new to
  write. Go's fsync on macOS is `F_FULLFSYNC`, which flushes the whole drive
  cache: five open Codex rollouts made 7,188 full flushes in 9 s.
- Reads of packed sessions look objects up far more cheaply. Opening a pack
  generation validated its 2 million index records one small read at a
  time, 2.5 s on every resolver open; it now streams the index in 4 MiB
  chunks, 58 ms, and keeps every 64th digest so a lookup reads one short
  run instead of binary-searching the file (about 21 reads). Lookups made
  while reading are remembered (16,384 objects), and an object's block
  records are read together instead of one read each.
- Codex `.zst` files that do not fold are remembered across restarts until
  they change (or for 7 days), instead of being decoded again after every
  daemon start.
- The service holds about half the memory. Every managed session kept its
  whole decoded manifest to serve reads, including each part's kind, JSON
  path and hex digest string: 340 MB of the daemon's 383 MB heap for 2.5
  million parts. A session now keeps 48 bytes a part (digest and stored
  size; raw sizes come from the end offsets it already kept). On one
  machine the daemon's physical footprint went from 615 MB to 342 MB and its
  startup peak from 1.4 GB to under 1 GB.
- A service start does about a third less work (25 s to 17 s of CPU in its
  first minute on one machine):
  - Opening a session no longer re-hashes its active delta or backing file
    when the file's size matches its checkpoint and it has not changed
    since that checkpoint was written (by its inode change time). Every
    start had re-read 5.4 GB of backing files to find them unchanged.
  - The storage status report, the enrollment report and the inventory
    that prices foreground copy-on-write share one manifest cache, kept in
    `<store>/service/cache` across restarts. Each used to decode every
    manifest on its own, the pricing inventory every 2 minutes while Codex
    wrote, and every start decoded all 1.2 GB again: the first scan after a
    start went from 6.7 s to 1.3 s.
- `kill -USR1 <daemon pid>` writes heap and goroutine profiles of the
  running service to `<store>/service/logs` for `go tool pprof`,
  `kill -USR2 <daemon pid>` a CPU profile of the next 30 s, and a file
  named `startup-cpu-profile.request` in that directory makes the next
  start record a CPU profile of its first minute there.

## [0.4.0-beta.3] - 2026-12-09

### Added

- Windows WinFsp drive hosting, persistent SCM folding service, native tray with
  a WebView2 dashboard, policy controls, batch progress, measured space accounting,
  aggregate history and diagnostics. Activation and ordinary-storage recovery
  scripts retain the original namespace and verified recovery materials.
- Windows resident-frontend/storage-engine separation with paused-policy and
  open-handle checks, verified candidate images and failed-candidate rollback.
  Legacy installations need an offline upgrade before live engine replacement;
  frontend updates still require an offline operation.
- Windows CI now executes the focused adapter, service, worker, tray and shared
  integration tests in addition to compiling every package. The required check
  keeps its existing `windows-compile` name. This is not a full Desktop GUI or
  power-loss qualification.
- Codex-compressed rollouts are folded too. Codex now compresses every rollout
  idle for seven days to a sibling `rollout-*.jsonl.zst` (zstd level 3) and
  deletes the `.jsonl`, which pulled sessions out of the store one by one: on
  a real machine 1,288 managed sessions left this way, the saved figure fell
  from 69% to 38%, and 3,623 `.zst` files held 24.2 GB that CodexFold never
  touched. The service now folds each settled `.zst` in place: it proves that
  libzstd 1.5.7 (the version Codex links, built in through
  `github.com/DataDog/zstd`) re-encodes the decoded content to the file's exact
  bytes, folds the content into the store, writes a marker attribute and
  releases the file's data blocks with a hole punch. Path, inode, size, mode,
  times and other attributes stay. The mount re-encodes the original bytes on
  read, refuses writes, hides the marker, and fails with EIO rather than serve
  the empty blocks if it cannot. All 3,623 real files reproduced byte for byte.
  On the same 3,280 sessions the store needs 12.5 GB where Codex's per-file
  zstd needs 18.2 GB, because forks and subagents repeat long prefixes.
  A dry run prices every file first, and a file is folded only when that
  costs under 80% of its `.zst`: a rollout that shares nothing with the store
  folds larger than Codex's own zstd (one real 205 MB rollout: 83.5 MB folded
  against a 68.6 MB `.zst`), so it stays as it is. Folding follows the
  automatic-folding policy and never runs alongside an enrollment cycle. Manifests whose file Codex deleted are released only after
  two scans fifteen minutes apart; a file that lost its marker is found again by
  inode and re-marked instead.
- `fs native-zst status` reports folded and unfolded files. `fs native-zst
  restore --all --apply` writes the original bytes back; run it, with
  automatic folding disabled, before installing a CodexFold build without this
  support, which would otherwise serve the empty blocks.

### Changed

- The storage figures (`storage.json`, the saved percentage) now count the
  native session tree as well as the store: logical bytes are all session
  content, decoded, and physical bytes are everything on disk. Before, native
  `.jsonl` and `.zst` files were left out, which hid how much space Codex's
  sessions really used.

### Fixed

- CodexFold no longer reads Codex's thread index to decide where a folded file
  lives. Codex repoints a thread at a new rollout file when it compacts the
  context, or when a message is edited, reverted or forked, and it compresses
  idle rollouts to `.jsonl.zst`. The service used to follow that pointer. On a
  real machine it moved folded history onto Codex's new files, which hid them,
  made Codex's open writer fail with EIO and removed the original path. Codex
  then showed "thread not found", "Failed to edit message" or "Compaction
  interrupted", and wrote its next turns into the wrong file.
  - Routes now come only from CodexFold's own namespace, which records every
    create, rename and unlink made through the mount.
  - Each file is folded as its own object with a random `file-` id: originals,
    continuation rollouts, forks and subagent rollouts alike. Enrollment scans
    the native directories instead of Codex's database. The daemon folds each
    file in one transaction and never removes the native file before
    publishing its route.
  - On first start, existing folded sessions are named from the path they were
    folded from. A session whose path is now occupied by another file is left
    unmounted and listed for `fs namespace resolve`, instead of being guessed.
  - `fs rollback` works for every managed file, including ones Codex does not
    list, and refuses to overwrite a different native file.
  - New `fs restore-all` turns every folded file back into an ordinary file as
    the first step of an uninstall. `fs namespace backfill` shows the naming
    decision for each legacy session without changing anything.
  - The daemon, recovery and rollback keep working when `state_5.sqlite` is
    missing or locked.
  - On a real machine the first start named all 2,568 existing sessions in
    about a second. Two threads that Codex had continued in new files got
    their folded history back at its original path. One of them had a turn
    hidden behind the folded copy, and Codex now shows it.
- Automatic folding no longer fails every cycle on a session id that was
  deleted and then reused. An older build gave a later file the same id as a
  deleted session. That state stayed tied to the deletion record, and every
  cycle failed trying to clean up its original. Cleanup now skips deleted
  ids, as the service already does. On one machine every cycle had failed
  for 9 hours, and the status stayed in "reclaiming".
- `fs service update-daemon-live` no longer waits for a folding cycle to
  finish. It interrupts the cycle the way turning folding off does, and the
  new daemon resumes it. A failing cycle had held an update back for hours.
  The result names the interrupted phase.
- Session management no longer stays at "recovering" after a fold was
  rejected or cut off. A reload registers the prepared state of a fold in
  progress. When the fold was rejected because the file changed, or a restart
  set it aside, its name went away but its registry entry stayed, and every
  later reload reported that session as missing. The mount kept working, but
  the status never became healthy and the menu bar kept reporting it. On a
  real machine this followed a restart that interrupted a fold. The registry
  now drops an entry that has no state, is not mounted, and is neither named
  nor unresolved in a complete namespace.
- The service is usable sooner after a login or a restart. The first storage
  pass verified every packed session before it could remove an old pack
  generation, and it ran right away, on several cores, while Codex and other
  readers were loading their sessions through the mount. It now waits 15
  minutes.
- Pack builds cut off by a restart no longer leave gigabytes behind. A killed
  build left its staging generation (`packs/.generation-*`) and its reference
  index (`.pack-references-*`), and maintenance never removed them. On a real
  machine three such generations and four indexes held about 3.2 GB of their
  own. The storage pass now removes them while it holds the objects lock that
  every build takes first, so a running build keeps its directories.
- Reading a status file no longer fails when its publisher replaces it at the
  same moment. Every status write renames a complete file into place, about
  once a second per component, and a read that overlapped a rename reported
  that the status had changed. The live-update takeover check and the Windows
  tray read these files. A read now starts over, up to eight times.
- Old pack generations are removed while Codex has folded threads open. Removal
  waited until no folded session had a reader or writer. Codex keeps the
  threads it shows open, so that point rarely came. Each enrollment cycle still
  published a generation with about 0.55 GB of its own indexes and recovery
  archive. On a real machine, 26 superseded generations, 15.6 GB, built up in
  two days and filled the disk, and folding stopped for want of space.
  Removal now relies on generation leases: a session's resolver holds the
  generation it reads until it closes, and a leased generation is never
  removed. The proof that every manifest reads back from loose objects and the
  current pack still runs. It now runs once per pass while CURRENT, the
  manifests and the managed references are unchanged, instead of twice for
  every generation removed.
- Foreground session opens can ask registered background maintenance to yield
  and retry without bypassing writer locks. Copy-on-write budget checks reuse
  a shared inventory instead of scanning the store while holding file locks;
  current free space is still checked for each operation.
- A failed deletion cleanup no longer blocks unrelated managed-session reloads.
  macOS provenance-only metadata changes are accepted only when the original
  deletion proof recorded that metadata form; unknown materials remain intact.
- Transport health probes have one bounded deadline. Slow inventory refreshes
  no longer manufacture a session-access outage; actual outstanding FSKit file
  requests retain the ten-second incident threshold and bounded diagnostics.
- Failed or short appends roll back only that append, and storage budget errors
  map to ENOSPC. A verified 256 KiB read-lease reserve can be released under
  disk pressure without bypassing reader/collector coordination.
- macOS incidents use quiet, deduplicated system notifications instead of
  automatically activating a fault window. Recovery removes notifications;
  denied permission does not fall back to a modal window. Read-only disk-space
  monitoring still works when status files cannot be written.
- Daemon live updates accept a bounded `--takeover-timeout` for slower stores;
  the default remains nine seconds and failed takeovers retain rollback.
- Replacement-file background folding follows the effective external-worker
  policy on Windows, including the fresh paused-builtin acknowledgement. Native
  repair readers allow delete sharing there, and the read reserve recognizes
  Windows writable file modes while retaining identity and exact-content checks.
- Canonical managed rollouts now support same-namespace backup renames and
  native temporary-file replacement used by `jstarctl codex rebind`. Durable
  names preserve backups and old readers across replacement/reload; stable
  replacements fold in the background, respect the automatic-folding policy,
  and do not get enrolled again under their logical Codex thread ID.
- A damaged active rollout no longer keeps the mount down. After the disk
  filled, about 10 KB of binary memory was left inside one rollout; the
  startup preflight rejected the file, `fs serve` exited, and launchd restarted
  it every two seconds with no mount, so Codex hung on a dead
  `~/.codex/sessions`. The startup preflight now repairs such files: damaged
  records and an unfinished final record are moved to
  `<native-root>/.codexfold-native-quarantine/` with a manifest that records
  their offsets and SHA-256, and the rollout is rewritten through an atomic
  rename of a clone (APFS clones share unchanged blocks, so this needs little
  free space). Mode and modification time are kept. A complete final record
  that only lacks its newline gets the newline. Anything that cannot be
  repaired is logged and served unchanged instead of aborting startup.
- `fs validate-native --repair` applies the same repair by hand while the
  filesystem service is stopped. Without the flag the command stays read-only.
- Deleting sessions now shrinks the store. Maintenance only rebuilt the pack
  when a top-level manifest was newer than it, so a session Codex or the user
  deleted kept its objects in the pack indefinitely. A manifest the published
  pack still carries but the store no longer has now triggers a compacting
  build, and nested manifests count as new.
- Folding works on a nearly full disk. Every operation must leave the 5 GiB
  free-space reserve at its peak, and space it frees only counts afterwards,
  so pessimistic peaks blocked the very work that frees space:
  - A Codex `.zst` is folded straight from its decoder instead of staging its
    decoded content (up to 2.7 GB for one real rollout). When space is short a
    dry run prices the fold exactly, so a file whose content the store already
    holds costs almost nothing. Such a fold may run below the reserve, down to
    1 GiB free, when its peak is under 64 MiB and it frees at least four times
    that; files that do not fit yet are retried, not given up.
  - A pack build no longer copies the whole pack when objects were dropped.
    It rewrites only the old pack files whose dead and raw blocks make it
    worthwhile, best payoff per copied byte first and only as many as fit the
    free space, and hard-links the rest. A file with no live block is dropped
    without copying anything. Dead pack bytes trigger another build once there
    is room to make progress.
  - Session enrollment priced every rollout at three times its raw size, so
    on a tight disk a large session was never enrolled even when it was a
    fork whose content the store already held. When that price does not fit,
    the planner now asks for the exact price: a dry-run fold that writes
    nothing, cached by file identity and pack generation, charged twice (loose
    objects and the next pack). `codexfold fold --apply` measures the same way
    when space is short, and pack builds price loose objects by their
    compressed size on disk instead of their raw size.
- Loose objects are compressed at the pack builder's level through one shared
  encoder instead of a new encoder, with its own worker goroutines and
  window, per object.
- Pack builds entropy-code small blocks. `SpeedDefault` gave up on blocks whose
  only redundancy is entropy (base64 payloads, encrypted reasoning) and a 2:1
  cut-off kept other small blocks raw: 7.07 GB of a real 14.83 GB pack. Builds
  use `SpeedBetterCompression`, keep a block raw only when compression does not
  shrink it, and recompress raw blocks during compaction; about 2.1 GB of that
  pack goes away. Decoding cost is unchanged.
- Mount reads no longer fail with "Too many open files" while several folded
  `.zst` files are read at once. The FSKit extension ran at launchd's
  256-descriptor limit, and a folded file used about fourteen of them because
  it was handed a shared read window that primed nine prefetch channels on
  open. Folded files now get no shared window. The extension raises its
  descriptor limit at start (1,200 files held open through a real mount put
  1,438 descriptors on it without an error) and caps prefetch channels at 48
  across all open files. The extension change needs the App build 117 install,
  not just a daemon live update.
- A folded `.zst` from which APFS kept a few extents allocated was re-proved
  and re-punched every thirty seconds. It is now left alone until it changes,
  and only bytes actually released are counted as freed.
- A managed session's native snapshot left behind after deletion no longer
  blocks readiness. The mount hides that path on purpose, but the canonical
  readiness probe waited for it. As a result, automatic enrollment reported
  `mount-warming` for every session (1,626 on a real machine) and enrolled
  nothing, and `fs service start` failed its health gate. The probe now skips
  the routes of deletion tombstones. A failed native FSKit start also left the
  mount attached with no backend, so every read in it failed; it now reclaims
  the mount the way an explicit stop does.
- A slow daemon reply no longer leaves the mount answering "Protocol error"
  to every lookup. When a request timed out, the extension kept the
  connection, read the late reply as the answer to its next request, and
  failed that request's ID check. Recovery ignored the resulting EPROTO, so
  every later request failed the same way until the daemon restarted. Open
  files kept working through their own connections, which hid the fault until
  Codex restarted and could not resolve any rollout. Any failure between
  sending a request and consuming its reply now closes the connection, so the
  next request recovers on a fresh one. This needs App build 118.
- Codex-compressed rollouts (`rollout-*.jsonl.zst` recorded by Codex) are no
  longer picked for JSONL enrollment. Validating their zstd bytes as JSONL
  failed and aborted every enrollment cycle; the `.zst` folder handles them.

## [0.4.0-beta.2] - 2026-10-01

### Added

- `fs service update-daemon-live` replaces only the filesystem daemon. Codex,
  the supervisor and the FSKit mount all stay up, so a fix no longer costs a
  maintenance window. The candidate must answer `fs serve --help` with the
  required backend flags before the running daemon is signalled, and a
  replacement that does not take over within nine seconds is rolled back to the
  previous binary. This does not cover App or FSKit extension updates.
- A signing-team preflight on every service binary update. macOS refuses to let
  the Team-signed launcher exec a binary carrying a different team, and kills it
  with an invalid code signature about a second after launch, before it can
  write a line of its own log. An ad-hoc `go build` output passes
  `codesign --verify` and runs from a shell, so the failure was invisible until
  the mount stayed down; it is now refused with the command to sign it
  correctly.

### Fixed

- Reclamation no longer blocks itself. The writer lease is held only for
  recovery mutual exclusion rather than for the life of the daemon, so the
  cleanup that must lock every managed session can actually run. On the
  maintainer's 2,435-session store this took retained pack generations from
  four to two and the reported saving from 18.8% to 69.1%.
- Cold start recovers sessions eight at a time instead of serially, and no
  longer rewrites and fsyncs a writer lease or an unchanged mount
  acknowledgement per session. Backend readiness on a 2,435-session fixture
  went from about 45.9s to about 4.8s, and a 300-session baseline from about
  6.4s to about 2.5s.
- Enrollment planning loads the storage inventory once per round while still
  reading live free space for every budget decision. The first inventory takes
  about 6.2s and the following 200 decisions in that round total about 0.3ms.
  An idle policy heartbeat reuses the last known managed count instead of
  rescanning every managed state every two seconds.
- A cycle catches up manifests an earlier cycle left unpacked, and
  `retire-loose` repacks and retries rather than deleting an original the pack
  does not yet cover. Pack budgeting charges the actual encoded size of reused
  chunks instead of counting the old pack again.
- An old pack generation is collectible once its reader leases are released and
  the per-object deletion proof passes, rather than retaining a second complete
  compressed library indefinitely. The duplicate whole-store doctor pass before
  reclamation is gone; the full pack and manifest readback and the per-object
  proof are not.
- A managed-state inspection cache could treat a changed store as unchanged.
  It compared modification and change timestamps, which Linux quantises to the
  kernel tick, so a same-size rewrite or a directory addition inside one tick
  was indistinguishable. This cache sits on the path that proves an object is
  unreferenced before it is deleted; a stamp is now only cached once it has
  settled relative to the start of the refresh that read it.
- The native namespace watcher survives a fresh mount. It follows
  `sessions` and `archived_sessions` when activation replaces those
  directories, and re-watches by inode after a file is atomically replaced at
  the same path.
- Managed-state reload runs on a ten-second fallback instead of a full scan
  every second, with the one-second heartbeat still published independently and
  an error if a reload stalls past twenty seconds. The full storage inventory
  refreshes every ten minutes, or immediately after a fold or reclamation.
- The real-fold acceptance script no longer hardcodes the previous flow's cycle
  counts, and no longer mistakes its own command line for a leftover test
  process.

### Changed

- The menu bar distinguishes waiting for free space from data that still needs
  verification.


## [0.4.0-beta.1] - 2026-09-13

### Added

- Automatic batch sizing for periodic enrollment. A cycle rebuilds the whole
  pack whether it folds one session or two hundred, so the batch is derived
  from the rebuild and per-session costs the last cycles measured, keeping that
  fixed toll to about a quarter of the work. The Auto fold pane gains a
  "How many per pass" control for choosing a size directly; `batch_size: 0` in
  `<store>/enrollment/policy.json` is the automatic setting.
- A Darwin-only controlled host-interruption canary for the native append
  journal. It arms only with explicit environment variables, persists a
  journal and partial JSONL tail on an isolated internal-volume fixture, and
  requires a changed boot identity before product startup recovery can pass.

### Fixed

- A staged canonical snapshot that already existed is reused when it is
  byte-identical to its source. Refusing it made a migration that failed after
  staging permanently unretryable, stranding folded sessions next to the
  originals they should have replaced.
- A failed migration no longer skips reclamation. The pack build earlier in the
  same cycle has already written a new generation, so returning early left the
  store larger every cycle for as long as one session stayed stuck. Deleting a
  user's original still waits for a clean cycle.
- Enrollment planning consults the batch limit before pricing a candidate
  against the storage budget. Each price is a full store scan, so pricing every
  candidate turned a sub-second plan into one that timed out, which the Host
  reported as nothing left to fold.
- A cycle repacks once before the storage-health gate blocks it. A pack build
  refused for free space leaves manifests pointing at unpacked objects, and the
  gate then blocked every candidate without anything ever repacking.
- The Host preserves policy fields it does not model. Writing a fixed batch size
  back reset a tuned batch whenever any switch in the pane was flipped.
- A mount-table probe that exceeds its deadline is treated as inconclusive
  rather than as recovery, gated on the backend still answering. Status
  publication no longer waits on reconciliation, the steady-state probe runs
  once every five intervals, and mount-recovery polling backs off.
- A status channel that stops advancing degrades the indicator instead of
  raising an incident, and escalates only once sustained. A component reporting
  failure still alerts at ten seconds.
- Read-ahead extends its horizon only after a read advances into the adjacent
  block, so a lookup no longer pays for a scan it is not performing.

### Validation

- 205 sessions whose native originals had been retired were read back through
  the mount and compared against the SHA-256 recorded at retirement: 666 MB,
  byte-identical, every JSONL record parseable.
- A real `reboot -q` interruption ran at the durable-journal / partial-tail
  checkpoint. On the next boot, automatic recovery restored the exact base
  SHA-256, rejected partial data, cleared the journal, and the independent
  Pack-only FSKit canary returned to 11 healthy doctor components with its
  256 MiB fixture unchanged.

## [0.3.0-beta.2] - 2026-07-24

### Added

- Bounded-memory Pack V3 storage with indexed packfiles, exact object and
  manifest verification, and pack-only session reconstruction.
- Dry-run-first retirement of loose objects and retained native snapshots,
  including durable proofs, interrupted-retirement recovery, and exact native
  rollback after the original snapshot is gone.
- A native FSKit Unix-socket path preflight that rejects service definitions
  macOS cannot bind.

### Changed

- Filesystem and enrollment health checks now verify manifests through the
  authoritative current pack after loose objects are retired. A present but
  unreadable `packs/CURRENT` fails closed instead of being masked by loose
  objects.
- The isolated current-client Canary now covers Pack-only CLI and Desktop
  resume, a real repository test run, official Desktop fork, parent/child
  isolation, service restart, process recovery, and canonical native rollback.

### Validation Boundary

- Current PATH CLI `0.144.3` and Desktop `26.721.31836+5828` completed real
  model turns against an isolated Pack-only parent. The parent and native child
  then continued independently with valid JSONL and passing `go test ./...`.
- The 256 MiB managed FSKit sample passed after loose retirement with cold and
  warm mounted/native ratios of `3.009` and `1.024`; aggregate service RSS was
  `169,088 KiB`, below the `256 MiB` gate.
- Go daemon, supervisor, Host wrapper, and FSKit extension termination each
  recovered automatically with unchanged complete SHA-256 values.
- Full production promotion still requires the incident-free observation
  period and a deliberately controlled in-flight host power-interruption test.

## [0.3.0-beta.1] - 2026-07-23

### Added

- Apple-native macOS FSKit frontend backed by a versioned Unix-domain-socket
  protocol and the Go CodexFold daemon.
- Transparent packed-session reads, append deltas, copy-on-write fallback,
  generation journals, namespace refresh, crash recovery, and compatibility
  quarantine.
- Transactional FSKit App, helper, service-definition, and rollback updates.
- Real isolated Codex CLI and Desktop validation for resume, append, tool use,
  fork, archive/unarchive, daemon restart, and host restart.
- Linux FUSE3 service and mount lifecycle validation, plus Windows WinFsp and
  Windows Service compile coverage.
- Release archives and checksums for macOS, Linux, and Windows CLI builds.

### Changed

- The canonical Go module moved from `github.com/jstar0/codexfold` to
  `github.com/samekind/codexfold`. Existing imports must use the new path.
- The filesystem engine remains opt-in and reports `fs-engine-preview`; the
  default CLI build remains safe for storage analysis and recovery workflows.

### Validation Boundary

- macOS build 102 passed the isolated native mount matrix, exact-byte checks,
  five independently restarted performance rounds, bounded-RSS checks, and
  real current-client acceptance.
- This release does not claim production readiness. Native-source retention,
  actual in-flight power-loss testing, the incident-free observation period,
  and remaining platform-specific client gates are still required.
- The FSKit App is source-distributed in this release. The validated local App
  uses an Apple Development identity and is not a generally distributable,
  notarized binary.

## [0.2.1] - 2026-07-18

- Added proof-first removal of archived sessions that are exact contiguous
  subsets of another session, with transactional Codex state updates and
  retained recovery evidence.

## [0.2.0] - 2026-07-18

- Added guarded session-state maintenance and Windows durability follow-up.

## [0.1.0] - 2026-07-18

- Initial local-first scan, fold, exact restore, and object-store release.

[Unreleased]: https://github.com/samekind/codexfold/compare/v0.4.0-beta.3...HEAD
[0.4.0-beta.3]: https://github.com/samekind/codexfold/compare/v0.4.0-beta.2...v0.4.0-beta.3
[0.4.0-beta.2]: https://github.com/samekind/codexfold/compare/v0.4.0-beta.1...v0.4.0-beta.2
[0.4.0-beta.1]: https://github.com/samekind/codexfold/compare/v0.3.0-beta.2...v0.4.0-beta.1
[0.3.0-beta.2]: https://github.com/samekind/codexfold/compare/v0.3.0-beta.1...v0.3.0-beta.2
[0.3.0-beta.1]: https://github.com/samekind/codexfold/compare/v0.2.1...v0.3.0-beta.1
[0.2.1]: https://github.com/samekind/codexfold/releases/tag/v0.2.1
[0.2.0]: https://github.com/samekind/codexfold/releases/tag/v0.2.0
[0.1.0]: https://github.com/samekind/codexfold/releases/tag/v0.1.0
