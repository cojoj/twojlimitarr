# Changelog

## 0.30.0

### Search TwójLimit and XT7 together

Open Fetchbay in a browser with your admin API key. Test each account, search one or both services and check the queue. For single TwójLimit files, preview the maximum transfer charge before submitting. Browser and SABnzbd submissions share the same queue, approvals and spending limits.

XT7 supports manual search only. TwójLimit continues to handle Arr searches, RSS and downloads. Existing TwójLimit installations need no new settings. To add XT7, set both `XT7_USERNAME` and `XT7_PASSWORD` or their `_FILE` equivalents and recreate the container.

Finish active transfers, stop Fetchbay and back up the state directory before updating to `ghcr.io/cojoj/fetchbay:0.30.0`. Schema 12 is unchanged. To roll back, stop Fetchbay and run `ghcr.io/cojoj/fetchbay:0.29.2` with the current state and original TwójLimit account. The older version requires TwójLimit and has no browser workspace.

## 0.29.2

### Fetchbay tickets only

Fetchbay now accepts signed NZB tickets with exactly one `fetchbay` metadata entry. Tickets from before the rename are rejected even if they have time left. Repeat the search to get a new ticket. Existing queued jobs and download history are unaffected.

Back up state and update to `ghcr.io/cojoj/fetchbay:0.29.2`. No settings or schema changes are required. To roll back, stop the worker and run `ghcr.io/cojoj/fetchbay:0.29.1` with the same state.

## 0.29.1

### Consistent client identity

Fetchbay now identifies itself by the same name in provider requests, the documentation and the container. Signed tickets from earlier versions remain valid until their original expiry.

For an existing Fetchbay installation, back up state and update the image to `ghcr.io/cojoj/fetchbay:0.29.1`. No settings or schema changes are required. To roll back, stop the worker and restore the previous image with the same state.

## 0.29.0

### Fetchbay

The repository, container image, executable and default Compose service are now named Fetchbay. The old image stays at its last release. Existing TwójLimit credentials, port, API keys, download paths and schema 12 are unchanged. Previously issued signed tickets still work until their original expiry.

For an existing installation, finish active downloads, stop the service and back up the entire state directory. In your existing Compose file change only the image to `ghcr.io/cojoj/fetchbay:0.29.0` and update any explicit binary path to `/usr/local/bin/fetchbay`. Keep your service name, mounts, public URL and Arr client labels. Run `docker compose up -d --wait` and check the indexer and download client. Run only one instance against the database.

To adopt the new service name too, remove the stopped old container without deleting volumes. Update the service name, network addresses and monitoring together or keep the old DNS alias. For rollback, stop Fetchbay and restore the previous image and command paths. Allow new signed tickets to expire or repeat the search after rollback. Preserve current state if any transfer has been submitted.

## 0.28.0

### Targeted import retries

Set `ARR_IMPORT_RETRY_ENABLED=true` with import verification to request one copy-mode scan per blocked movie or episode from the admin API. The adapter checks both the tracked download and the file alone. It records each request before submission to prevent duplicate retries.

Back up state and update the image. Schema 12 is unchanged. For rollback, let active scans finish, remove the setting and restore the previous image. Check Arr history before re-enabling retries because older versions may discard retry records.

## 0.27.0

### Preview blocked imports

With import verification enabled, use `POST /api/v1/imports/<job-id>/preview` to identify missing episodes or movies for manual review in Sonarr or Radarr. This admin action reads Arr without starting an import or spending transfer.

Back up state and update the image. No settings or schema changes are required. To roll back, restore the previous image.

## 0.26.0

### Optional approval for expensive downloads

Set `TRANSFER_APPROVAL_THRESHOLD_GIB` to pause jobs above a per-job transfer quote in the existing approval queue. The worker checks single files, whole season packs and multipart downloads before spending. Reusable server copies count as zero. Existing reviews, daily limits and the balance reserve still apply.

Back up state before upgrading. Schema 12 is unchanged. Leave the setting unset to keep the previous behavior. To roll back, resolve or remove active threshold reviews and finish approved jobs before restoring the previous image. Remove the setting from Compose. Preserve newer state and check transfer history before restoring a backup.

## 0.25.0

### Sonarr and Radarr import verification

Set `SONARR_IMPORT_CLIENT_NAME` or `RADARR_IMPORT_CLIENT_NAME` to the exact SABnzbd client name in each connected library. Both checks default to off. Use the admin endpoint `GET /api/v1/imports` to see confirmed imports, missing episodes and suggested actions. After fixing an issue, use `POST /api/v1/imports/<job-id>/refresh` to recheck Arr. Verification leaves SAB completion, download retries, approvals and spending limits unchanged.

Back up state before upgrading. Schema 12 is unchanged. Verification begins with newly completed jobs that have known library targets. To roll back, preserve newer state, check outstanding charges and restore the previous image with its matching backup.

## 0.24.0

### Per-file transfer history

Review the last three attempts for each file directly in the admin approval queue. Use `GET /api/v1/transfers/attempts` for older entries, one job, or a file across re-grabs and grouped mirrors. Each entry shows the selected host, part, quote, reserved bytes and whether the adapter received an acknowledgement or reused a server copy.

An acknowledgement cannot confirm final billing. A late acknowledgement after a pause or expiry of a linked purchase record invalidates the old approval revision. Conflicting file statuses block new purchases. Contradictory replies after submission keep the reservation uncertain. Existing limits and retry protections remain in force. No new setting is required.

Back up the full state directory before upgrading to schema 12. History starts at upgrade and follows the existing retention setting. Keep the database private because the history includes filenames. To roll back, preserve any newer state, check outstanding charges and restore the previous image with its matching backup.

## 0.23.0

### Safer retries across all downloads

The approval queue now covers possible repeat purchases and higher transfer costs for individual downloads, upgrades, season packs, archives and split files. Preview a price increase before approving it. The adapter remembers each file’s ceiling through waits and restarts, including zero for server reuse. A routine resume cannot authorize another charge. Existing spending limits still apply.

Verified files and completed parts can be reused locally. A full-sized partial needs a clean end of transfer and disk sync before publication. Submitted server jobs continue polling. Conflicting copies require a unique finished match.

Standard season retries now verify the ordered Sonarr episode IDs before spending and publication. A reservation cancelled at midnight before submission no longer counts toward spending or settlement.

Back up state before upgrading to schema 11. Unresolved purchases, free-copy ceilings and copy conflicts survive job deletion and re-grabs of the same files. Higher prices require a fresh preview. The upgrade holds ambiguous multipart purchases and invalidates title approvals when it discovers earlier attempts. Review unfinished legacy attempts in `GET /api/v1/approvals`. Restore the matching database backup with the previous image to roll back.

## 0.22.1

### Safer retries for single-file downloads

After a restart, Fetchbay reuses a full-size `.part` file only if it recorded a clean end of transfer and synced the file to disk. If media validation failed after that point, retrying checks the file locally. **Check TwojLimit for charges before retrying.** An unverified file, including one from an older version, can require another paid download.

Queue and history requests load fewer jobs from the database. The README now focuses on setup, with separate configuration and operations guides.

**Upgrade from 0.22.0** — Finish active downloads, stop the adapter and back up `state`. Set the Compose image tag to `0.22.1` and run `docker compose pull && docker compose up -d --wait`. No schema or settings changes are required.

**Rollback** — Stop the adapter, switch back to `0.22.0` and restart. Check any interrupted downloads before retrying on the older version.

## 0.22.0

### Review downloads and transfer costs in one queue

Use the admin-only `GET /api/v1/approvals` to compare original and import filenames, episode mappings, remaining transfer costs and projected balance. Preview, approve or reject one revision at a time. Configured webhooks now receive `approval.required` with the job ID.

A failed or interrupted direct purchase needs a fresh decision before another paid attempt. Per-file ceilings cover TVmaze reviews, episode corrections and season variants. A regular resume can no longer approve a TVmaze match. SAB approvals and removal of pending reviews require an admin POST, the key header and the current `review_revision`.

Reviewed packs retain the Sonarr episode IDs shown at approval. An identical grab returns the existing job without another price check. Conflicting server copies block a new purchase for the affected file. Reviewed files must pass a final library check before publication. The queue remembers pending mirror copies and can reuse a finished copy even if another host failed.

Startup upgrades the database to schema 10. Existing variant approvals carry over. Interrupted direct requests keep their failure counts and recovery alerts. Preview and approve older unfinished title reviews and corrections before continuing. Back up state before upgrading and restore that backup with the previous image to roll back.

## 0.21.0

### Review mixed MKV/MP4 season packs and finale markers

Enable `SEASON_PACK_VARIANTS_ENABLED=true` alongside `SEASON_PACKS_ENABLED=true` to find a single release split across MKV and MP4 files or marked `Finał` or `Finale` on its last episode. Sonarr must recognize the complete season and each file individually. With this option on, the adapter checks for conflicting episode numbers across both containers before offering even a standard pack. It excludes split files, samples, trailers and subtitle markers from grouping.

Each variant starts paused. Inspect the original filenames and maximum transfer in the queue, then approve one job with its current `review_revision` in an admin POST. Downloads require a minimum reserve or daily GiB limit. Per-episode price ceilings survive restarts and failed attempts. Failures and interrupted direct purchases require fresh approval. Sonarr checks every filename again before the adapter publishes the completed season.

Off by default. No database migration from 0.20.0. Finish or remove pending variants and discard their tickets before rolling back, as older versions cannot enforce approval.

## 0.20.0

### Review episodes released under a different number

Enable `SONARR_EPISODE_NUMBER_CORRECTION_ENABLED=true` alongside `SONARR_EPISODE_TITLE_MATCHING_ENABLED=true` to find missing episodes when the release numbering differs from Sonarr. The full title must identify a unique episode in the same season. Sonarr must parse the corrected name as that episode with unchanged quality.

Each corrected grab starts paused. Compare both filenames in the queue and approve one job with an admin POST. The adapter keeps the original name for TwojLimit and uses the corrected name for Sonarr and the downloaded file. Downloads require a minimum reserve or daily GiB limit. RSS, upgrades, archives, season packs and automatic failure recovery exclude corrections.

Off by default. No database migration is needed from 0.19.0. Finish or remove pending corrections before rolling back.

## 0.19.0

### Find individual episodes with a resolution before the episode number

Enable `SONARR_EPISODE_TITLE_MATCHING_ENABLED=true` to find missing episodes under filenames such as `Example.Show.1080p.S02E02.Back.to.Work.mkv`. The complete episode title must identify the same episode number in Sonarr. Conflicting numbering and ambiguous titles are skipped. The adapter keeps the original filename and rechecks the match before spending.

This option is off by default. Downloads require a minimum balance reserve or a daily GiB limit. RSS, season packs, archives and quality upgrades keep their existing title matching rules.

Episode revisions such as `S01E02v2` now appear in TV searches even when the filename includes a year. Old movie tickets for these episodes are rejected. The queue checks Sonarr episode IDs across numbering changes and blocks generic grabs when an ambiguous alias could duplicate an existing episode or pack.

No database migration is needed from 0.18.0. Finish or remove pending matches before rolling back.

## 0.18.0

### Discover season titles with TVmaze

Enable `TVMAZE_SEASON_TITLES_ENABLED=true` to find missing episodes and optional season packs released under a different season title. Sonarr searches can use an original series name when a TVmaze alternate name matches the library. Renamed seasons, inferred Polish titles and matches without a declared episode count wait for an administrator to review and resume the job. A conflicting episode count or air date blocks the match. RSS and quality upgrades keep their existing title sources.

The adapter sends the show's TVmaze ID to [TVmaze](https://www.tvmaze.com/api) and checks the IDs, title and full season calendar against Sonarr. Downloads require `MIN_TRANSFER_REMAINING_GIB` or `DAILY_TRANSFER_LIMIT_GIB`. The match is checked again before each purchase.

Sonarr receives the TVDB ID with each managed result. Known alternate titles and conflicts survive restarts so generic grabs cannot skip approval or overlap existing season packs.

TVmaze is off by default and requires no API key. An unrelated slow lookup no longer blocks cached shows.

### Prevent duplicate episode purchases

Single episodes use TVDB IDs across Sonarr library rebuilds. The queue checks generic downloads against verified names even when the file host changes. These checks cover completed jobs awaiting import. Startup automatically upgrades the database to schema 9. Back up state before upgrading and restore the matching backup if you roll back.

## 0.17.0

### Reuse finished copies across file hosts

With `HOST_FALLBACK_ENABLED=true` and `SERVER_DOWNLOADS_ENABLED=true`, a new grouped grab can reuse a finished TwojLimit copy on another host, even when the preferred host is available. The adapter checks only the URLs in the original group and requires the same filename and byte count.

The first matching ready copy in host order wins. Retries and restarts preserve verified pending and finished copy IDs, even if selection was interrupted. Ambiguous matches and conflicting account responses stop the job for review. The adapter checks the server list again before reporting a grouped release unavailable to Sonarr or Radarr. Reused files count toward the local byte cap without a new transfer reservation.

No new settings or database migration are required from 0.16.0.

## 0.16.0

### Download ready files while TwojLimit prepares others

With `SERVER_DOWNLOADS_ENABLED=true`, pending server copies free their local transfer slots. Direct downloads and finished copies can start while you wait. A server copy that finishes preparation gets priority for the next free slot.

`MAX_CONCURRENT_DOWNLOADS` now limits local transfers and server waits separately. The default allows one of each. Set it to `2` for up to two of each. Paid requests can start sooner, so review your transfer limits before upgrading. Requests are still submitted one at a time.

Capacity waits preserve the chosen host, identified server copies and disk space for partially downloaded sets. A restart keeps recorded charges and episode price ceilings. If a season gets more expensive, check your account before manually retrying the failed pack with new quotes.

No new settings or database migration are required from 0.15.0.

## 0.15.0

### Balance reserve for upgrades and recovery

Sonarr and Radarr quality upgrades and automatic failure recovery can now use a minimum balance reserve on its own. To keep 50 GiB in reserve without a daily cap, set `MIN_TRANSFER_REMAINING_GIB=50`, remove any `DAILY_TRANSFER_LIMIT_GIB` and `DAILY_TRANSFER_BYTES` entries, and recreate the adapter. Automatic downloads can spend all transfer above the reserve in one day.

Startup adds a settlement check to SQLite. With a reserve enabled, retained paid or unpriced reservations from older versions block new paid requests until you verify settlement and run `--reconcile-balance` with the current standard balance in GiB. The same command can recover a top-up obscured by a debit. See [Reconciling the balance](https://github.com/cojoj/fetchbay#reconciling-the-balance).

Conflicting account responses now block paid requests that require a balance check. A single old reading can no longer make a refill spendable twice. Consecutive increases are confirmed in stages. Removing a daily cap rechecks jobs waiting for its reset.

Before rolling back to 0.14.0 with upgrades or recovery enabled, restore a positive `DAILY_TRANSFER_LIMIT_GIB`.

## 0.14.0

### Opt-in automatic failure recovery

Set `ARR_FAILURE_RECOVERY_ENABLED=true` with Sonarr or Radarr and a positive `DAILY_TRANSFER_LIMIT_GIB` to let Arr choose another release when every checked host explicitly rejects a single video before submission. The adapter reports the failed grab in SABnzbd history and suppresses rejected links for one hour.

Replacements share the existing transfer limits. Only new grabs with the explicit matching `tv` or `movies` category qualify. Possible charges, partial downloads and ambiguous failures stay paused for review. Disabling recovery retires outstanding handoffs, including across restarts. Recovery defaults to off. No database migration is required.

## 0.13.0

### Opt-in Sonarr and Radarr quality upgrades

Enable `SONARR_QUALITY_UPGRADES_ENABLED` or `RADARR_QUALITY_UPGRADES_ENABLED` with the corresponding library and `DAILY_TRANSFER_LIMIT_GIB` configured. Both switches default to off. Automatic searches and RSS can spend the shared daily budget on upgrades once enabled.

The adapter checks the monitored item, original file, quality profile, cutoff and parsed release before spending. Only a higher allowed quality tier qualifies. Single video files are supported. Season packs remain restricted to fully missing seasons. No database migration is required.

## 0.12.0

### Opt-in Sonarr season packs

Set `SEASON_PACKS_ENABLED=true` with Sonarr configured to offer complete, fully aired seasons of 2–32 missing episodes. Season searches can group individual video files from the same release and host. Sonarr can import all episodes from one completed download folder. Multi-episode archives remain unsupported.

The adapter blocks overlapping episode grabs and checks the combined cost before spending. Each episode has its own transfer request and may incur a charge. A retry preserves completed episodes. Check your balance before retrying a failed pack.

Back up the entire state directory before upgrading. Startup moves the database to schema 8 even with packs disabled. Restore the matching state backup to roll back.

## 0.11.0

### Transfer statistics and balance API

- `GET /api/v1/transfers?days=7` reports daily activity, totals, the current spending budget and the local reserve estimate. It works offline and records activity even with transfer limits disabled. Provider quotes can differ from actual charges.
- `GET /api/v1/balance` returns the standard TwojLimit balance in bytes and the time it was checked. Readings are cached for one minute. Download checks still use fresh balances.

Both endpoints require the admin key in the `X-Api-Key` header. No new settings are required. Back up state before upgrading. Startup adds a daily statistics table compatible with schema 7. Existing budgets carry over. Statistics cover only activity recorded while running v0.11.0 or later and follow `RETENTION_DAYS`.

## 0.10.0

### Archive extraction and multipart downloads

Set `ARCHIVE_EXTRACTION_ENABLED=true` to extract a single media file from ZIP, RAR and 7z archives, or join numbered media files. The default stays off.

- Multipart results appear as one job with combined progress. Each volume has its own transfer checks and potential charge. Completed volumes survive a pause or restart.
- Sets must have consecutive parts on one host and a shorter final part. The provider does not supply a manifest. Missing parts, encryption or unsupported contents can still cause failure after a charge.
- Extraction runs in a separate process. Only the selected media file reaches the completed job folder. Keep space for the volumes and output together.

#### Before upgrading

Let downloads finish, check for pending charges, stop the adapter and back up the entire `state` directory. Startup upgrades SQLite to schema 7 even with extraction disabled. Older versions cannot resume multipart jobs. Restore the matching state backup to roll back.

## 0.9.0

### Concurrent downloads

Set `MAX_CONCURRENT_DOWNLOADS=2` to run two jobs at once. The default stays at one. A second job can download while TwojLimit prepares a server copy for the first.

- **Queue progress** shows combined speed and an independent time estimate for each transfer. Pausing or removing one job leaves the other running.
- **Disk space and transfer limits** are shared across both jobs. If a download depends on a higher balance, the adapter waits at least 30 seconds and checks again before spending.

#### Before upgrading

Let downloads finish, check for pending charges, stop the adapter and back up the entire `state` directory. Startup migrates SQLite to schema 6 to preserve balance estimates across restarts, even if you keep one download slot. Restore that backup to roll back.

## 0.8.0

### Live download speed and queue estimates

The SABnzbd queue now shows live download speed and estimated time remaining for each job and the entire queue. No configuration changes are needed.

- **Speed** reflects bytes written locally over roughly the last ten seconds. Each download attempt starts with a fresh measurement.
- **Time remaining** includes jobs ahead of yours, even those on other pages or in other categories. Failed and manually paused jobs are excluded.

If you see `0:00:00` while TwojLimit prepares a file or a transfer stalls, the estimate is temporarily unavailable. The job stays in the queue.

## 0.7.0

### Webhook alerts for downloads and account issues

Fetchbay can now send a JSON notification to a service such as n8n when a download needs attention or TwojLimit login fails.

- **Download alerts** include the queue job ID so you can find the affected file. On restart, Fetchbay also reports interrupted direct requests that may have consumed transfer.
- **Low balance alerts** let you choose when to get a warning. Set `WEBHOOK_LOW_BALANCE_GIB` to your preferred threshold.

Notifications are off by default. Set `WEBHOOK_URL_FILE` or `WEBHOOK_URL` to enable them. Delivery is best effort, and downloads continue if the receiver is offline.

## 0.6.0

### Preferred file hosts and automatic fallback

- **Choose which hosts appear first** with `PREFERRED_HOSTS`. Other hosts stay in the results.
- **Try another mirror** with `HOST_FALLBACK_ENABLED=true`. If a host explicitly reports a file as unavailable, Fetchbay can check up to two alternatives before spending transfer. Once a host is selected, retries stay on that host.
- **Keep RSS dates stable** when mirrors change. A new mirror for an existing result keeps the original discovery date.

Both host settings are optional. Mirrors are matched by filename, size, category and library IDs. Their contents can still differ.

#### Before upgrading

Let downloads finish, stop the adapter and back up the entire `state` directory. Startup migrates the database to schema 5 even with RSS disabled. You’ll need that backup to roll back. If an earlier direct download is paused after the upgrade, check your TwojLimit balance before retrying.

## 0.5.0

### Find releases by Polish and original titles

Sonarr and Radarr library searches and RSS now try several versions of a title. For example, a search for **Żółty Dom** can find `Zolty.Dom.2026.mkv`.

- **Movies** use Radarr’s Polish and original titles automatically.
- **Series** use Sonarr’s titles and season-specific aliases. An optional `TMDB_ACCESS_TOKEN_FILE` can fill in missing translations.

Fetchbay combines up to four queries and removes duplicate files before showing results. Plain text searches outside your library still use exactly what you type.

## 0.4.0

### Radarr library search and server downloads

- **Search by IMDb or TMDB ID** when Radarr is connected. Fetchbay checks that a matched movie is still monitored and missing before spending transfer.
- **Discover missing movies through RSS** alongside Sonarr episodes. If RSS is already on, connecting Radarr starts movie discovery using your existing `RSS_SINCE` date.
- **Download from hosts that require a server copy** with `SERVER_DOWNLOADS_ENABLED=true`. Fetchbay checks your account for a matching copy first. After a restart it picks up where it left off without submitting a second request.

Radarr access and server downloads are optional. Existing title and year searches still work without a Radarr connection.

## 0.3.1

### SQLite upgrades in read-only containers

Fixed a startup failure (`disk I/O error (6410)`) when SQLite needs temporary files to migrate a populated database. The Compose and Docker CLI examples now mount a writable 64 MiB `/tmp` while keeping the root filesystem read-only.

**Existing installations** need the writable mount too. Pulling the new image alone leaves the old mounts in place. See the [0.3.1 upgrade steps](https://github.com/cojoj/fetchbay/releases/tag/v0.3.1) before recreating the container.

## 0.3.0

### Daily transfer limits and balance protection

- Set `DAILY_TRANSFER_LIMIT_GIB` to cap quoted transfer costs per Warsaw calendar day. Jobs that fit a full day’s budget can wait until midnight while smaller downloads continue.
- Set `MIN_TRANSFER_REMAINING_GIB` to keep a reserve in your standard transfer balance. Both settings are off by default.

**Before upgrading**, back up the entire `state` directory. Startup migrates SQLite to schema 4 even with limits disabled. Review the [0.3.0 upgrade notes](https://github.com/cojoj/fetchbay/releases/tag/v0.3.0) if you use `DAILY_TRANSFER_BYTES` or a read-only container.

## 0.2.0

### Separate API keys and short-lived links

- Give indexers and download clients separate keys to limit what each can do. Result links and tickets now expire after one hour.
- Check free space before downloading and set optional file size, queue and daily transfer limits.
- Keep filenames out of default logs and expose only status to anonymous health checks.

**Upgrading from 0.1.1** requires a backup before the schema 3 migration. Rotate `ADAPTER_API_KEY`, update connected clients and repeat pending searches. Review the [0.2.0 upgrade notes](https://github.com/cojoj/fetchbay/releases/tag/v0.2.0) for changes to media probing and permissions.

## 0.1.1

### Search and download from TwojLimit

Connect Prowlarr, Sonarr or Radarr to your TwojLimit account. Add Fetchbay as a Newznab indexer for search and a SABnzbd client for downloads.

- Search for TV episodes by season and episode number, or for movies by title and year.
- Connect your Sonarr library to look up TVDB IDs and discover missing episodes through RSS.
- Pause, resume or retry downloads from your client. The queue survives restarts.

Downloads are off by default. Enabling them can consume transfer before a file finishes downloading.
