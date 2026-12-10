# Changelog

## [1.6.1] - 2026-12-10

### Changed

- **Removed the unused `ProcessFiles` ingest path**: it duplicated `files find`
  with stale SQL and mixed friendly names with canonical hostnames.
- Removed dead helpers and improved `files find` error reporting.

## [1.6.0] - 2026-12-10

### Fixed

- **Duplicate moves no longer overwrite archives**: moving a duplicate into an
  archive or duplicate directory picks a free name (`file.1.ext`,
  `file.2.ext`, ...) instead of replacing an older file. Applies to
  `list-dupes`, `move-dupes`, `dedupe-group` and `import`.
- **Stale hashes can no longer delete a changed file**: `last_hashed_at` now
  records the moment hashing starts, so `dedupe-group` re-reads any file that
  changed during hashing. Ingest also clears the stored hash when the file size
  changes.
- **`prune` keeps rows it cannot check**: only a missing file (ENOENT) deletes a
  row. Permission, I/O and unmounted-path errors keep the row and log a warning.
- **Friendly names and hostnames are no longer mixed**: dedupe, prune, hash,
  move and import resolve each row through its own `root_folder`, and file rows
  are matched by the canonical `hosts.hostname`.
- **`files hash --count` now stops after N files** (it was ignored).
- **`deduplicator update` no longer panics** (missing flag set). `deduplicator
  hash` is available as a top-level alias.
- **Path settings updates are atomic**: `path-add`, `path-edit` and
  `path-delete` lock the host row, so two runs cannot lose a setting.
  `path-delete` removes the setting and the file rows in one transaction.
- **`problematic` works**: it now lists files by the canonical hostname and uses
  the correct `path` column.
- **`createdb` no longer drifts**: it applies the embedded migrations, and
  `--force` resets the database.
- **Delete fails closed**: in server mode, delete is enabled only when
  `DEDUPLICATOR_API_TOKEN` is set (`Authorization: Bearer` or `X-Api-Token`).
  Without a token the server is read-only and reports why at start-up.
- **Delete cannot lose a file**: the database row is deleted first and restored
  if the local file cannot be removed.
- **Lock files are atomic**: they are written to a temporary file and linked
  into place, so an empty lock file is never treated as held.
- **One host at a time for destructive file commands**: `prune`, `import`,
  `mirror`, `mirror-group`, `dedupe-group` and `move-dupes` take a PostgreSQL
  advisory lock.
- **Import counters are accurate**: transferred size counts only successful
  copies, and removed-source counts only when the source is gone.
- **`move-dupes` checks the keeper**: a group is skipped when the local keeper
  file is missing, so its copies are not all archived.
- **`files find` reports an unknown server** instead of panicking.
- **The legacy `list-dupes --run` move takes the database lock** too.
- **Migrations run from any directory**: migration SQL is embedded in the
  binary.

### Changed

- `move-dupes` keeps its default: it moves files unless `--dry-run` is given.

## [1.4.0] - 2026-01-02

### Added
- **Path Grouping Feature**: Group paths across multiple hosts for load-balanced deduplication
  - New database tables: `path_groups` and `path_group_members`
  - Management commands: `group-add`, `group-list`, `group-delete`, `group-add-path`, `group-remove-path`, `group-show`
  - New deduplication command: `files dedupe-group` for cross-host duplicate management
  - Priority-based file retention strategy (lower priority = higher preference to keep)
  - Respects min/max copy limits per group
  - Supports dry-run mode for safe testing
  - Migration: `000005_add_path_groups.up.sql`
  - Updated help text to include path group commands

### Fixed
- Fixed Jenkins deployment failure on ARM64 hosts (rpi4)
  - Changed scp destination path from `/tmp/deduplicator` to `/tmp/deduplicator-binary`
  - Updated install command to reference correct binary path
  - Issue: scp was creating a directory instead of copying a file, causing `install: omitting directory` error
  - Affected: `scripts/deploy.sh` lines 37 and 55
