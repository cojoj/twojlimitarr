# Operations

Start with `docker compose logs fetchbay`. Public `/health` reports service status. Send the admin key in `X-Api-Key` for version, download settings and RSS errors. After a rejected login, wait 15 minutes.

## Paused jobs

**Check TwojLimit for charges before retrying.** Failed downloads normally appear paused. A full-size `.part` file without a recorded clean transfer, including one from an older version, can require another paid download.

Server preparation can show zero speed for up to two hours. Error 1001 requires [server downloads](configuration.md#downloads).

List jobs and use one `nzo_id` in place of `<job-id>`. These commands assume the [default installation](../README.md#usage) and an exported admin key.

```sh
fetchbay_api() {
  printf 'X-Api-Key: %s\n' "$ADAPTER_API_KEY" | curl -fsS -H @- "$@"
}
fetchbay_api 'http://127.0.0.1:8486/api?mode=queue&output=json'
```

For an ordinary pause, fix the cause before resuming. Resume can continue polling a submitted server job or validate files already saved and synced. If another charge is possible, use the [approval queue](#approval-queue). Completed jobs can block another grab until removed. Verify import first.

```sh
fetchbay_api 'http://127.0.0.1:8486/api?mode=queue&name=resume&value=<job-id>'
```

## Import verification

After [enabling verification](configuration.md#sonarr-and-radarr), use the [admin helper](#paused-jobs) to list new completions or recheck one job. The refresh reads Arr and updates the local report. It never requests an import, starts a transfer or changes an approval.

```sh
imports=http://127.0.0.1:8486/api/v1/imports
fetchbay_api "$imports?limit=50&offset=0"
fetchbay_api "$imports?job_id=<job-id>"
fetchbay_api -X POST "$imports/<job-id>/refresh"
fetchbay_api -X POST "$imports/<job-id>/preview"
```

Use the admin key in `X-Api-Key`. The list returns the newest completions first, up to 100 per page. Advance `offset` by `limit` while `has_more` is true. Both POST requests take an empty body. HTTP 429 means a check is running. The API returns 404 when both checks are disabled.

| Status | What to check |
| --- | --- |
| `pending` or `delayed` | Arr may still be processing the file. After ten minutes, check Completed Download Handling and the client category. A delay alone cannot establish failure. |
| `blocked` or `failed` | Follow `action` and inspect Activity → Queue or History. Check shared paths, permissions and media before retrying anything. |
| `ignored` | Arr ignored this download. Inspect Activity and the files before deciding whether to import manually. |
| `partial` | Compare `confirmed` with `expected` and review `missing_episode_ids` in Sonarr. These are Sonarr episode IDs. Verify the files before a manual import. |
| `unverified` | Check the client name, library targets and conflicting history. For `configuration_changed`, the counts belong to the previous configuration. Restore the original URL and client name to resume checks. |
| `imported` | Arr recorded an import for every expected target. Later upgrades or deletions can change the files currently in the library. |

For a blocked import, `preview` refreshes the report and asks Arr for Manual Import matches by download ID. If `recovery` is `manual_review`, check only the listed `candidate_target_ids` in Activity → Queue → Manual Import, then refresh. These are missing episode or movie IDs. Preview never submits an import or starts a download.

Candidates require a tracked job, matching library IDs, an exact shared path and file size, and no rejection or existing library file. Upgrades and remapped paths are excluded. If `preview_unavailable` appears, retry the preview later. For other results without candidates, follow the report’s `action`.

The adapter still reports SAB completion immediately. Verification tracks new completions with known library IDs, including one target per extracted release and one per season episode. It checks the exact download ID, client, library targets and imported file IDs. An empty queue or an existing library file alone cannot prove an import. Check `checked_at` and `check_error` before acting on old results. Raw Arr messages and paths stay out of the report.

Use `confirmed` for the count of undisputed imports. The `imports` array can retain previously observed file IDs for disputed targets. These targets appear in `disputed_target_ids` and count as neither confirmed nor missing. If the conflict cannot be tied to one episode, the whole pack stays disputed until a single check sees a consistent queue and matching history for every expected episode.

The arrays `failed_target_ids` and `ignored_target_ids` identify affected Sonarr episodes or Radarr movies, including in partial imports. A current import block takes precedence over an earlier ignore for the same item.

If one Arr endpoint is unavailable, the other can still update the report. Check `issue` and `action` even when `check_error` is present. An outage or inconsistent queue pages cannot clear a known queue conflict. If `queue_unavailable` appears while the queue is changing, refresh once it settles.

Polling starts within about 30 seconds, backs off for older jobs and ends on confirmation or after seven days. Manual refresh remains available while the job is retained. Removing a completed job from SAB history preserves the report until the archived job expires under `RETENTION_DAYS`. Verification cannot authorize spending or release a reservation.

### Retry a blocked import

With `ARR_IMPORT_RETRY_ENABLED=true`, repair the file or permissions and run the preview. Choose one movie or episode ID from `candidate_target_ids`. Send an empty admin request with the [helper](#paused-jobs).

```sh
fetchbay_api -X POST "$imports/<job-id>/retry/<target-id>"
```

The adapter rechecks the tracked job and requires Arr to match the same file independently. It requests a single scan in copy mode. No new download or transfer is requested. HTTP 202 returns the Arr command ID. Refresh to confirm the import in history.

Each job allows one request per target. The report lists `retry_requested_target_ids` even if delivery was uncertain. For HTTP 409 or 502, inspect Arr Activity and refresh before considering Manual Import. Arr can lose tracking after submission, so check the library too if history stays incomplete.

## Approval queue

Jobs above the optional [transfer threshold](configuration.md#spending-limits), possible repeat purchases, price increases, TVmaze reviews, numbering corrections and season variants require admin approval. Resume and retry cannot approve them. Use the helper above to list pending reviews.

The list reports the current `approval_threshold_bytes` (zero when disabled). A worker pauses an expensive job with `reason` set to `transfer_threshold`. Check `max_transfer_bytes` for the total left to buy, including every remaining archive part or season episode. Already submitted transfers and reusable copies need no new purchase. If another review already covers the same files, its approval also covers the quoted costs.

Use `preview` to refresh prices and copy availability. With the threshold, host fallback and server downloads enabled, the worker checks for free copies across mirrors before the first purchase, even below the threshold. It keeps checking during server capacity waits and checks again after a budget wait, failed quote or price reapproval. The quoted host stays selected for paid requests. These rules also apply when a TVmaze title or episode correction review covers the purchase.

If a pending review requires a disabled mirror setting, `can_preview` and `can_approve` are false. Restore the setting named in `message` to continue, or reject the job if `can_reject` is true.

If a pending copy disappears, changes ID or moves to another host during a wait, the worker stops. Check the listing in TwojLimit before retrying.

Even if the price drops or the threshold is disabled, an existing hold still requires an explicit decision. A new review is required if any approved file becomes more expensive, including when a free copy disappears. An incomplete preview can still record a free copy. If you delete an approved job before purchase, a later grab still needs approval to pay for that file.

A job that cannot fit a full day's cap fails before a threshold review. A season must fit as a whole. Archive volumes can span days if each fits individually. If a changed cap or a refreshed quote makes a pending job too expensive, `can_approve` becomes false. Check the message and refresh the quote before deciding.

```sh
base=http://127.0.0.1:8486/api/v1/approvals
fetchbay_api "$base?offset=0&limit=50"
```

Compare each `filename`, `import_filename` and episode ID with Sonarr. Check the maximum remaining cost (`max_transfer_bytes`). A missing quote (`null`) for a remaining purchase blocks approval. A completed part can have an unknown historical price without affecting the remaining total. If `prior_charge_possible` is true, verify charges in TwojLimit before risking a second payment.

Each file in an admin listing or preview includes the three newest [transfer attempts](#per-file-transfer-history) under `history.attempts`. Compare the previous host, quote and outcome with the proposed price. A file can have attempts from several jobs. Follow `history.next_before` for older entries. An empty history or `history.unavailable` cannot rule out a previous charge.

The `prior_attempt` field refers to the purchase behind the retry warning. It survives a price change or a blocked retry. A newer free copy can appear first in the history. If the purchase record expired or several mirrors point to different purchases, treat the charge as uncertain.

After pausing a submission, wait for the worker to stop before deciding. A late acknowledgement or expiry of a linked purchase record changes the review revision. Refresh the queue and check the new evidence before approving another purchase.

For a retry, check `retry_reason`, `retry_part` and `completed_parts`. Compare each file’s `previous_transfer_bytes` with its `max_transfer_bytes`. A higher price requires a preview, even if a different part became cheaper. A zero ceiling prevents a paid fallback if a free copy disappears. A failed or cancelled preview that finds a lower price invalidates the old revision. Check `can_approve` before deciding.

Check the ordered Sonarr episode IDs for season packs. A changed mapping blocks further purchases and publication. Restore the original mapping to finish staged files.

Use the same entry's `job_id` and numeric `review_revision`. Choose one action.

```sh
fetchbay_api --json '{"review_revision":<revision>}' "$base/<job-id>/approve"
```

- `approve` queues this revision within its per-file price limits. A new interruption can require another decision. The worker rechecks prices and budget before spending.
- Replace `approve` with `preview` to refresh quotes without purchasing. Review the new revision before deciding. On HTTP 409, read the queue again.
- Use `reject` for untouched jobs. After prior activity, check charges and staged files before removing a pending review by admin POST to `/api?mode=queue&name=delete&value=<job-id>&review_revision=<revision>`. Omit `del_files` to keep files.

A conflicting server listing requires a unique finished match to resume that job. Deleting or rejecting a job preserves unresolved charges, free-copy ceilings and conflicts across history cleanup. A new grab may reuse a finished match. A paid fallback requires review. Wait for any in-flight lookup to finish before grabbing again.

The adapter compares filename, byte size and source URL, including known grouped mirrors. Scheme and host case and default ports are ignored. Paths, escaping and query strings must match exactly. A changed link outside the group may go unrecognized.

## Transfer API

Use the `fetchbay_api` helper above. Both endpoints require the admin header.

```sh
fetchbay_api 'http://127.0.0.1:8486/api/v1/transfers?days=7'
fetchbay_api 'http://127.0.0.1:8486/api/v1/balance'
```

- The transfers endpoint reports local reservations, completed downloads, failures and the current budget. Choose 1–90 Warsaw calendar days. Only TwojLimit can confirm billing.
- The balance endpoint reports standard transfer in bytes, excluding Premium and bonuses. Readings are cached for 60 seconds. A refill can take multiple checks at least 30 seconds apart to become spendable.

### Per-file transfer history

Use the admin header with `GET /api/v1/transfers/attempts`. This reads local state without contacting TwojLimit. Replace the placeholders with a job ID and the one-based file position in the approval, using 1 for a single file.

```sh
history_url=http://127.0.0.1:8486/api/v1/transfers/attempts
fetchbay_api "$history_url?limit=20"
fetchbay_api "$history_url?job_id=<job-id>&part=1"
fetchbay_api "$history_url?file_job_id=<job-id>&part=1&before=<next_before>"
```

- Omit filters for all jobs. Use `job_id` for one job, optionally narrowed to a `part`. Use `file_job_id` with `part` to include re-grabs and known grouped mirrors of that file. Matching uses the same URL, filename and byte-size rules as retry protection. The referenced job must still exist for this lookup.
- A missing reference job or part returns HTTP 404. Incomplete stored file details return HTTP 503 for that file. Use `job_id` to inspect the job's recorded attempts. Preview and approval require complete file details.
- Results are newest first by local ID. Set `limit` to 1–100 (default 50). Repeat the same filters with `before` set to the returned `next_before` until it disappears.
- `recorded_at` is the UTC reservation time. `quoted_bytes` is the provider quote when available. `null` means unknown. `reserved_bytes` counts against the GiB spending limits and can be zero when those limits are disabled. The optional local byte cap counts file sizes separately.

| Outcome | Meaning |
| --- | --- |
| `uncertain` | A direct or server request was reserved. It may still be in flight, or its acknowledgement may be missing or contradictory. Check the account before approving another purchase. |
| `accepted` | The provider acknowledged a direct or server request. Download completion and final billing are separate. |
| `reused` | The adapter selected an existing server copy without a purchase request. A quote observed for the same host and file can still appear after a pause or restart. |

History starts with v0.24.0. Deleting a job keeps its attempts until age-based cleanup under `RETENTION_DAYS`. Attempts for unarchived jobs remain. Removing old history never clears spending holds or authorizes a retry. The admin response contains filenames and hostnames. Keep it private.

## Reconciling the balance

If `settlement_review_required` is true, stop all account activity. **Verify every previous charge has settled in TwojLimit. If unsure, leave the hold in place.** With the reserve enabled, replace `91` with the full standard balance in GiB.

```sh
docker compose stop fetchbay
docker compose run --rm --no-deps fetchbay --reconcile-balance 91 &&
  docker compose up -d --wait fetchbay
```

The command checks the amount against TwojLimit and resets the local estimate. Retry affected jobs manually.

## Webhooks

Set `WEBHOOK_URL_FILE` or `WEBHOOK_URL` to a trusted JSON POST receiver. Optionally supply `WEBHOOK_TOKEN_FILE` or `WEBHOOK_TOKEN` without the Bearer prefix. Set `WEBHOOK_LOW_BALANCE_GIB` for low-balance alerts. Delivery is best effort. Route on `event` values `approval.required`, `download.failed`, `authentication.rejected`, `authentication.rate_limited`, `authentication.unconfirmed` or `balance.low`.

## Upgrades and rollback

After [backing up](../README.md#updating-and-backups), change the image tag in Compose and run `docker compose pull && docker compose up -d --wait`. Migrations run at startup.

Starting with v0.29.2, Fetchbay accepts only signed NZB tickets with a single `fetchbay` metadata entry. If a client submits a ticket from before the rename, repeat the search to get a fresh ticket. Existing queue entries are unaffected.

Version 0.25.0 keeps schema 12 and adds optional import evidence to completed job records. Previously completed jobs have no import snapshot. Older releases can discard this evidence when rewriting a job.

Version 0.24.0 upgrades the database to schema 12. Earlier reservations and approvals stay in place. Older records lack the information needed to reconstruct a per-file history. When upgrading from before v0.23.0, check the [approval queue](#approval-queue) for unfinished purchases. Even a job waiting for a daily reset may require review. Preview and approve title reviews again if the upgrade discovers earlier attempts.

After upgrading to schema 10 (0.22.0), preview and approve older unfinished title reviews and corrections. Read-only containers need writable `/tmp` as shown in [compose.yaml](../compose.yaml). When upgrading from 0.1.1, rotate the admin key and update clients.

To roll back, stop the adapter, restore the matching pre-upgrade state and restart the previous image. Restoring rewinds the spending ledger and discards newer jobs. Check outstanding charges before resuming.
