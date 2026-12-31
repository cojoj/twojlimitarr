# Operations

Start with `docker compose logs twojlimitarr`. Public `/health` reports service status. Send the admin key in `X-Api-Key` for version, download settings and RSS errors. After a rejected login, wait 15 minutes.

## Paused jobs

**Check TwojLimit for charges before retrying.** Failed downloads normally appear paused. A full-size `.part` file without a recorded clean transfer, including one from an older version, can require another paid download.

Server preparation can show zero speed for up to two hours. Error 1001 requires [server downloads](configuration.md#downloads).

List jobs and use one `nzo_id` in place of `<job-id>`. These commands assume the [default installation](../README.md#usage) and an exported admin key.

```sh
twojlimitarr_api() {
  printf 'X-Api-Key: %s\n' "$ADAPTER_API_KEY" | curl -fsS -H @- "$@"
}
twojlimitarr_api 'http://127.0.0.1:8486/api?mode=queue&output=json'
```

For an ordinary pause, fix the cause before resuming. Resume can continue polling a submitted server job or validate files already saved and synced. If another charge is possible, use the [approval queue](#approval-queue). Completed jobs can block another grab until removed. Verify import first.

```sh
twojlimitarr_api 'http://127.0.0.1:8486/api?mode=queue&name=resume&value=<job-id>'
```

## Approval queue

Possible repeat purchases, price increases, TVmaze reviews, numbering corrections and season variants require admin approval. Resume and retry cannot approve them. Use the helper above to list pending reviews.

```sh
base=http://127.0.0.1:8486/api/v1/approvals
twojlimitarr_api "$base?offset=0&limit=50"
```

Compare each `filename`, `import_filename` and episode ID with Sonarr. Check the maximum remaining cost (`max_transfer_bytes`). A missing quote (`null`) blocks approval. If `prior_charge_possible` is true, verify charges in TwojLimit before risking a second payment.

For a retry, check `retry_reason`, `retry_part` and `completed_parts`. Compare each file’s `previous_transfer_bytes` with its `max_transfer_bytes`. A higher price requires a preview, even if a different part became cheaper. A zero ceiling prevents a paid fallback if a free copy disappears. A failed or cancelled preview that finds a lower price invalidates the old revision. Check `can_approve` before deciding.

Check the ordered Sonarr episode IDs for season packs. A changed mapping blocks further purchases and publication. Restore the original mapping to finish staged files.

Use the same entry's `job_id` and numeric `review_revision`. Choose one action.

```sh
twojlimitarr_api --json '{"review_revision":<revision>}' "$base/<job-id>/approve"
```

- `approve` queues this revision within its per-file price limits. A new interruption can require another decision. The worker rechecks prices and budget before spending.
- Replace `approve` with `preview` to refresh quotes without purchasing. Review the new revision before deciding. On HTTP 409, read the queue again.
- Use `reject` for untouched jobs. After prior activity, check charges and staged files before removing a pending review by admin POST to `/api?mode=queue&name=delete&value=<job-id>&review_revision=<revision>`. Omit `del_files` to keep files.

A conflicting server listing requires a unique finished match to resume that job. Deleting or rejecting a job preserves unresolved charges, free-copy ceilings and conflicts across history cleanup. A new grab may reuse a finished match. A paid fallback requires review. Wait for any in-flight lookup to finish before grabbing again.

The adapter compares filename, byte size and source URL, including known grouped mirrors. Scheme and host case and default ports are ignored. Paths, escaping and query strings must match exactly. A changed link outside the group may go unrecognized.

## Transfer API

Use the `twojlimitarr_api` helper above. Both endpoints require the admin header.

```sh
twojlimitarr_api 'http://127.0.0.1:8486/api/v1/transfers?days=7'
twojlimitarr_api 'http://127.0.0.1:8486/api/v1/balance'
```

- The transfers endpoint reports local reservations, completed downloads, failures and the current budget. Choose 1–90 Warsaw calendar days. Only TwojLimit can confirm billing.
- The balance endpoint reports standard transfer in bytes, excluding Premium and bonuses. Readings are cached for 60 seconds. A refill can take multiple checks at least 30 seconds apart to become spendable.

## Reconciling the balance

If `settlement_review_required` is true, stop all account activity. **Verify every previous charge has settled in TwojLimit. If unsure, leave the hold in place.** With the reserve enabled, replace `91` with the full standard balance in GiB.

```sh
docker compose stop twojlimitarr
docker compose run --rm --no-deps twojlimitarr --reconcile-balance 91 &&
  docker compose up -d --wait twojlimitarr
```

The command checks the amount against TwojLimit and resets the local estimate. Retry affected jobs manually.

## Webhooks

Set `WEBHOOK_URL_FILE` or `WEBHOOK_URL` to a trusted JSON POST receiver. Optionally supply `WEBHOOK_TOKEN_FILE` or `WEBHOOK_TOKEN` without the Bearer prefix. Set `WEBHOOK_LOW_BALANCE_GIB` for low-balance alerts. Delivery is best effort. Route on `event` values `approval.required`, `download.failed`, `authentication.rejected`, `authentication.rate_limited`, `authentication.unconfirmed` or `balance.low`.

## Upgrades and rollback

After [backing up](../README.md#updating-and-backups), change the image tag in Compose and run `docker compose pull && docker compose up -d --wait`. Migrations run at startup.

Version 0.23.0 upgrades the database to schema 11. Check the [approval queue](#approval-queue) for unfinished purchases. Older records lack part numbers, so even a job waiting for a daily reset may require review. Preview and approve title reviews again if the upgrade discovers earlier attempts. Previously purged history cannot be reconstructed.

After upgrading to schema 10 (0.22.0), preview and approve older unfinished title reviews and corrections. Read-only containers need writable `/tmp` as shown in [compose.yaml](../compose.yaml). When upgrading from 0.1.1, rotate the admin key and update clients.

To roll back, stop the adapter, restore the matching pre-upgrade state and restart the previous image. Restoring rewinds the spending ledger and discards newer jobs. Check outstanding charges before resuming.
