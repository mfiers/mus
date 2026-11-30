# `mus attic` — design (fetch / check / apply)

Status: **design, awaiting approval.** No code until Mark approves this document.
Date: 2026-11-26. Author: Claude (Opus 4.8) with Mark Fiers.

## Intent & why

The "cleaning the attic" effort harvests legacy data-machine folders, a human
reviews each on `attic.fie.rs` and marks the project *Ready*, and the site emits
one **final manifest** per project describing, per file: keep-and-back-up
(`upload`), already-on-ManGO (`rm`), or junk (`delete`). `mus attic` is the
executor: it fetches that manifest, verifies it against the folder on disk, backs
the kept files up to ManGO (iRODS) as one tar per ELN experiment, writes an ELN
backup report, and — only after a hard triple check and the operator's explicit
OK — removes the local copies. This is how a legacy folder goes from "sitting on
a lab machine" to "safely on ManGO, folder emptied".

Removal is **not** a new mus capability: `mus rm` already deletes local data once
it is sure the remote backup is good. `mus attic apply --remove` is that same
"only delete when very sure" rule, driven by the manifest and gated harder.

## Goals

- Faithfully execute a *final* attic manifest: upload kept files, report to ELN,
  remove local copies after verification.
- Never delete a local file unless its backup is provably intact (triple check).
- Dry-run by default; real writes and removal are explicit and confirmed.
- Reuse existing mus machinery (`iron.Client`, `folder.TarGzip`, `sidecar`,
  `elnmap`, the ELN client) rather than reinventing it.

## Non-goals

- mus does **not** build manifests — attic owns the format and emits them.
- mus does **not** harvest, index, or talk to the attic review UI beyond the one
  read-only manifest endpoint (and an optional apply-log POST, later).
- No partial/per-unit removal for a single-tar folder (all-or-nothing per tar).

## Anti-goals (would make this a failure even if it "works")

- Deleting a local file whose bytes changed since harvest. **Never.**
- Deleting on an lstat-only check with no independent sha cross-check.
- Overwriting an existing `README.md`.
- Treating a draft / `final=false` manifest as runnable for real.
- Following the symlink in the folder during pack or removal.

## The manifest (format version 2, confirmed from the real 1908 bundle)

A zip of a directory containing:

- `manifest.json` — control file. Load-bearing fields:
  `manifest_format_version` (==2), `draft` (must be false), `final` (must be
  true), `archive`, `host`, `root`, `folder`, `reviewers[].ready.is_ready`,
  `units{upload,rm,delete,skip}`, `warnings[]`, `retrieval_key_sha256`,
  `frontpage{readme_target, already_present, never_overwrite}`,
  `eln{...}` (one experiment for the whole folder),
  `archive_files_sha256{}` (shas of harvest-archive files — NOT in this bundle),
  `files_sha256{}` (shas of every file **in this bundle**, for bundle integrity),
  `contract`.
- `actions.tsv` — one row per unit:
  `unit_id, action, path, kind, file_count, bytes, data_project,
  eln_experiment_id, eln_experiment_name, message, reason`.
  `action ∈ {upload, rm, delete, skip}`, `kind ∈ {file, dir}`.
- `files.tsv` — `unit_id, path, size, mtime, inode` **+ `sha256` (REQUIRED —
  attic to add; see Blocker)**.
- `eln.tsv` — effective ELN per folder after site edits.
- `frontpage.md` — the README text (origin site).
- `notes/<unit>.md` + `notes/<unit>.json` — per-unit review note.

1908 pilot facts: `final=true`, 55 `upload` units (each a single file),
2 `delete` units (a LibreOffice lock file + a `sema2.py~`), 0 `rm`/`skip`,
1.45 GB, README already present, one symlink.

## BLOCKER — RESOLVED (moamcleanup, 2026-11-26, attic main f0d3e71)

Original problem: the apply bundle's `files.tsv` had no `sha256` column, and the
harvest had NOT hashed every file (`content.tsv` covered ~100 files, some as
heads) — so there was nothing to carry through.

Fix shipped: `attic_field.py` 0.9.0 added `harvest --checksums` (full sha256 of
every non-sensitive regular file) and `checksums ROOT --archive A` for existing
archives (hashes only files whose lstat still equals the harvest; writes
`<archive>.checksums.tsv.gz` beside the archive, outside ROOT). Ran on 1908:
10,645 files hashed, 0 changed, 0 stat diffs.

Now in the bundle:
- `files.tsv` columns are exactly `unit_id, path, size, mtime, inode, sha256`.
  **`sha256` is empty ONLY for the symlink** → lstat-only check for it (matches
  the "never follow the symlink" rule).
- `manifest.json` has **`checksums: true`**.

**mus rule (confirmed correct by attic): `apply --remove` REFUSES when
`manifest.checksums` is false** — no full-hash guarantee, no removal. Dry-run and
upload still allowed. A per-file empty `sha256` is allowed only for a symlink
(leg (a) is lstat-only for it).

New draft bundle: `gbw-d-l0067:/data/Mark/cleanup/attic-apply/1908/1908-draft.zip`
(sha256 `481f7a1c…826f`); the old `c0cc9237` zip is superseded.

Remaining gate (NOT on mus): the bundle is still `final=false` only because the
site ELN id is truncated (`001000000002` vs mus.cfg `2020081`). **Mark to fix on
the site.** `check`/`apply` already refuse `final=false` for real runs, so the
pilot's real steps wait on that fix; dry-run against the draft works now.

## Commands

All under a new `mus attic` parent command. New package `internal/attic`
(manifest parsing, verification, tar packing orchestration, apply engine); thin
cobra wiring in `internal/cli/attic.go`.

### `mus attic fetch [DIR]`

1. Resolve `realpath(DIR)` (default `.`).
2. Find the key file in `~/.config/attic/keys/*.json` whose `root` is at or above
   `realpath(DIR)` (longest match wins). Each key file: `{root, key, created,
   archives[]}`, mode 600.
3. `GET https://attic.fie.rs/api/v1/manifest?archive=<A>&folder=<F>` with header
   `X-Attic-Key: <key>`.
   - 200 → zip body. Verify `sha256(key hex text) == manifest.retrieval_key_sha256`
     before trusting anything. Extract to a local manifest dir; print its path.
   - 401 → "wrong key" error.
   - 409 → parse `{detail:{message, missing[]}}`, print the missing list, exit
     non-zero ("project not ready: …").
   - 429 → "rate limited, retry later".
4. `(A, F)` come from the key file's `archives[]` / the folder; exact wiring
   confirmed against the live endpoint during the pilot.

### `mus attic check (--manifest-dir <dir> | DIR)`

Read-only verification. Refuses to pass unless **all** hold:

- `manifest_format_version == 2`, `draft == false`, `final == true`, every
  reviewer `ready.is_ready == 1`. (For `--remove` additionally: `checksums == true`.)
- Bundle integrity: every file in the bundle matches `files_sha256{}`.
- Every file on disk under `root` is in **exactly one** unit; no un-manifested
  files; no manifested file missing on disk.
- Per file: `lstat` size+mtime+inode == `files.tsv`, **and** (once the column
  exists) fresh sha256 == `files.tsv.sha256`. Any mismatch → "changed since
  harvest" fail, named per file.
- Every `upload` unit has non-empty `data_project` + `eln_experiment_id`
  (+ name). (1908: `Hou2019` / `2020081` / "Data backup".)
- `rm` units (none in 1908) have a verified sidecar pointing at a live ManGO
  object.
- The symlink is handled as a link (its own lstat), never followed.

Prints a clean pass/fail report. Exit non-zero on any failure.

### `mus attic apply (--manifest-dir <dir> | DIR) [--remove]`

**Dry-run by default.** Runs `check` first; refuses if check fails.

Dry run prints the plan and writes nothing:
- the one tar.gz it would build (member count, bytes, >100 GB warning),
- the ELN section it would post (front page + backup table + per-unit contents),
- the signpost files it would leave,
- the `delete` units it would remove,
- and, with `--remove`, the exact removal list — but still does nothing.

Real apply (no `--remove`): upload + ELN, **no deletion**:
1. Build **one** `tar.gz` for the whole folder via `folder.TarGzip` (55 upload
   units → members). Members streamed, **never extracted inside `root`**. Emit a
   **member index TSV**: `unit_id, path(rel-to-root), size, sha256` (mus computes
   sha). The index goes inside the tar, beside it on iRODS, and locally as a
   signpost.
   - Tar only when it beats file-by-file (reuse mus's pack-density mechanism).
     1908 is one tar per Mark's decision.
2. `iron.Client.Upload` the tar to the ManGO path for `data_project=Hou2019`
   (`<irods_home>/projects/2019/Hou2019/…`). Verify: `iron.Client.Checksum` of the
   remote == the tar's sha256 from `TarGzip`. Stamp group ACL (existing behaviour).
3. Set AVUs on the tar object: `mus_attic_review`, `mus_attic_archive`,
   `mus_attic_reviewers`, `mus_attic_reviewed_at`.
4. Write the `<tar>.mus` sidecar (sha256+size+mtime+irods_path) via `sidecar.Write`.
5. ELN: one readable section in experiment **2020081** — front page, a backup
   table (tar path, sha, member count, bytes), per-unit contents, the review
   notes, and a "local copy" line left blank until removal. One ELN **sample**
   for the tar (existing post-upload sample shape, at tar granularity).
6. README: `frontpage.already_present == true` for 1908 → **write nothing**. Only
   when `already_present == false` AND the `readme_target` is absent do we write
   `frontpage.md` there.

`--remove` (after the above, separate, interactive): the **triple check** per the
brief, then removal:
- (a) **local unchanged** — `lstat` size+mtime+inode == `files.tsv`, fresh sha256
  == `files.tsv.sha256` (requires the column).
- (b) **remote intact** — fresh `iron.Client.Checksum` == `<tar>.mus` sidecar sha
  == the tar sha recorded at upload.
- (c) **tar content** — **one** streamed `iron.Client.Download` of the tar; hash
  the whole stream (== sidecar sha) AND every member while untarring in the same
  pass (each == member index sha). Never extract to disk inside `root`. Confirm
  the ELN section + sample exist.
- **All-or-nothing per tar**: any changed/new local file or any failed leg →
  remove **nothing**, exit non-zero, report. (Per-unit only matters later for
  multi-tar folders.)
- Show the dry-run removal summary and require interactive **y** (Mark's OK).
- Then remove the local `upload` files, the `rm` files (after their own backup
  check), and the `delete` units (junk; leg (a) only, b/c N/A — no backup).
  The symlink is removed as a file (lstat), never followed.
- Fill the ELN "local copy" line (removed + when).
- Write `apply-log.tsv`: `unit_id, action, path, result, sha256, irods_path, ts`.
- **Report back to the site (REQUIRED, Mark 2026-11-26):** after a successful
  run, mus pings the attic site so it can show the updated status. This runs
  after the backup half succeeds (upload + ELN) and again after removal, so the
  site reflects "backed up" and then "removed". Mechanism:
  `POST https://attic.fie.rs/api/v1/apply-log?archive=<A>&folder=<F>` with header
  `X-Attic-Key: <key>` and the `apply-log.tsv` body (same key as fetch). A
  non-2xx or network failure is a **soft warning**, never a rollback — the backup
  already succeeded and the local apply-log is the source of truth; the site
  ping is a status convenience. mus retries a couple of times, then warns and
  moves on. When `fetch` was NOT used (operator passed `--manifest-dir` with no
  key resolvable), the ping is skipped with a one-line notice. Endpoint/field
  shape to confirm with wiskeattic (the site side already planned a
  `POST /api/v1/apply-log`).

**Signpost left in `root` after removal (exactly):** `README.md`, `mus.cfg`
(already has `eln_experiment_id=2020081`, `data_project=Hou2019` — **do not
rewrite**), `<tar>.mus` sidecar, member index TSV.

## What's left to the builder (my calls unless you object)

- Exact `internal/attic` type layout and function names.
- Reuse `folder.TarGzip` as-is vs. a streaming variant that emits the member
  index in one pass (I lean on a thin wrapper that tees sha per member).
- `apply-log.tsv` column order (above is my proposal).
- Flag names: `--manifest-dir`, `--remove`, `--yes` (skip interactive confirm,
  for scripted reruns — **off by default**, and I'd make `--remove` still require
  a TTY unless `--yes`).
- ManGO destination path: follow the standard `projects/<YEAR>/<dp>/` layout
  (YEAR from `Hou2019` → 2019). Tar basename: `<archive>.tar.gz`.

## Testing

- Unit tests on this Mac against the extracted 1908 manifest fixture (no real
  data): manifest parse, `check` pass/fail cases (draft refused, changed file
  refused, missing sha column refused for `--remove`, un-manifested file
  refused), key-file resolution, member-index build, dry-run plan output.
- Live pilot: **Mark** runs the built binary on `gbw-d-l0067` against
  `/data/project/sem/1908.proteomics` (dry-run first, then — after attic re-exports
  `files.tsv` with sha — `--remove`). I do not touch real 1908 data or iron.

## Build order

1. `internal/attic`: manifest types + parse + `check` (+ tests).
2. `mus attic check --manifest-dir` wiring (+ fixture tests).
3. tar + member index + upload + ELN report = `apply` (no remove) (+ dry-run tests).
4. `--remove` triple check (+ tests; refuses without sha column).
5. `mus attic fetch` against the live endpoint (wired last; pilot can use
   `--manifest-dir` before this).
