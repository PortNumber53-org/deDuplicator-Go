# Deduplicator

## Goal

Deduplicator is a self-hosted tool for indexing files across several machines, finding duplicates by
content hash, and cleaning them up safely. It gives a home lab or small team a shared inventory of where
files live across servers, then lets operators keep a chosen number of copies, move or mirror files, and
import backups. It matters because duplicate media and backups waste storage, and manual cleanup across
hosts is slow and risky.

## Existing Features

- Go CLI with commands for database migrations (`migrate up/down/reset/status`), path ingest from stdin
  (`update`), server and path management (`manage`), and file operations under `files`.
- File commands: `find`, `hash`, `hash-upgrade`, `prune`, `import`, `list-dupes`, `move-dupes`, `mirror`,
  `mirror-group`, and `dedupe-group`.
- PostgreSQL inventory that stores hosts, friendly path mappings, files, sizes, hashes, path groups, and
  migration state; exclusive file locks prevent concurrent writes during critical operations.
- Multi-stage hashing: quick size-based candidate filter, partial then full-file hashing, rehashing of old
  hashes (`--renew`), retry of timed-out files, priority paths, large-first ordering, and full-hash mode.
- Duplicate listing across all hosts with group counts, size totals, minimum-size filters, and legacy move
  options with dry-run and prefix stripping.
- Path groups that keep a minimum and maximum number of copies across hosts with priority rules; commands
  balance duplicates across the group and mirror missing copies to every group path.
- File import from a local source directory to a registered host path, with dry-run, count limit, age
  filter, optional source removal, and duplicate handling.
- Local web UI (`deduplicator server`) to search by partial filepath across the current host or all hosts,
  view path, root folder, size, and hash, and delete a local file after confirmation; remote-host views
  are read-only and deletion is disabled for files not on the current host.
- Operations: colored progress output, RabbitMQ version-update notifications (`listen` and `queue
  version`), systemd timer-based hashing service, Jenkins deployment, and Git hooks that run unit tests
  and BDD scenario tests.

## Next Steps

1. **Web UI for duplicates and groups** — Add pages that show duplicate groups, space savings, path
groups, and one-click dry-run/preview actions from the browser. This makes the tool usable without
memorizing CLI flags.
2. **Safe quarantine and undo** — Move duplicates to a quarantine folder with a manifest and a restore
command instead of deleting permanently. This reduces the risk of cleanup mistakes and builds trust.
3. **Scheduled scans and reports** — Add scheduled ingest, hash, and dedupe runs that produce a summary
of new duplicates and saved space. This keeps the inventory fresh without manual cron jobs.
4. **Web UI authentication and audit log** — Add login or reverse-proxy token support plus an audit
trail for delete actions. This makes shared or network-exposed deployments safer.
5. **Richer file details** — Show image thumbnails, file-type filters, first and last seen dates, and
side-by-side candidate comparison before action. This speeds up decisions and reduces accidental
removals.
6. **Transfer progress and resume** — Make mirror and import jobs report progress, support resume and
retry, and verify checksums after copy. This makes large backup transfers reliable.
7. **Simpler installation and packaging** — Provide Docker Compose files, prebuilt release binaries, and
an interactive config wizard. This lowers setup effort for new users.
8. **API, metrics, and notifications** — Add a JSON API, Prometheus metrics, and email/webhook/Slack
alerts for new duplicates and failed jobs. This helps teams monitor storage health and integrate the
tool with existing ops.
