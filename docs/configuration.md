# Configuration

Edit `services.fetchbay.environment` in [compose.yaml](../compose.yaml), then run `docker compose up -d`. Feature flags default to `false`. Keep one instance per local `./state` directory and use a dedicated `./downloads` folder outside your library.

## Credentials

- `ADAPTER_API_KEY` is required and grants full access, including file deletion and approvals.
- `TWOJLIMIT_USERNAME` and `TWOJLIMIT_PASSWORD` connect TwójLimit for browser search, Arr and downloads. The pinned v0.29.2 release requires this pair and supports Arr only.
- In a [development build](connectors.md), set `XT7_USERNAME` and `XT7_PASSWORD` for manual XT7 search. Supply one complete pair or both. Restart after changing credentials. Keep the original TwójLimit identity with its state directory. An XT7-only instance disables downloads and RSS.
- Use distinct `SEARCH_API_KEY` and `DOWNLOAD_API_KEY` values for clients. The download key can also search and remove jobs. Set `ALLOW_DOWNLOAD_DELETE=true` only if it should delete files. Adapter keys require at least 32 characters.
- For any credential or webhook URL, replace the variable with its `_FILE` form, e.g. `TWOJLIMIT_PASSWORD_FILE: /run/secrets/password`. Mount `./secrets:/run/secrets:ro`. Restrict the directory to mode 0700 and files to 0600 for the adapter user. Keep secrets and state out of other containers.

See [webhook settings](operations.md#webhooks) for approval, failure and low-balance alerts.

## Networking

Set `PUBLIC_URL` to the address reachable from the apps. On a shared private Docker network use `http://fetchbay:8486` and SABnzbd host `fetchbay`. For a LAN, replace `127.0.0.1` in both `ports` and `PUBLIC_URL`. Restrict access to trusted clients.

Container defaults are `LISTEN_ADDR=0.0.0.0:8486`, `STATE_PATH=/state/adapter-go.db` and `DOWNLOAD_DIR=/downloads`. Keep mounts and port mappings consistent.

## Spending limits

`DOWNLOADS_ENABLED=true` allows purchases. Limits are off by default. Use positive GiB amounts, for example `MIN_TRANSFER_REMAINING_GIB: "50"`.

| Setting | Effect |
| --- | --- |
| `MIN_TRANSFER_REMAINING_GIB` | Keep this standard balance plus 0.01 GiB for rounding. Without a daily cap, automation can spend everything above the reserve. |
| `TRANSFER_APPROVAL_THRESHOLD_GIB` | Pause a job for [admin approval](operations.md#approval-queue) when its remaining quoted cost exceeds this amount. Unset by default. |
| `DAILY_TRANSFER_LIMIT_GIB` | Cap quoted charges per Warsaw day. Jobs that fit a full day’s budget retry at midnight. |
| `DAILY_TRANSFER_BYTES` | Alternative daily cap on advertised bytes, resetting at midnight UTC. Requires manual retry when exhausted. |

Choose at most one daily cap. Switching caps mid-day can exclude earlier spending. Failed requests and retries can count separately. Limits only cover this instance. [Check usage and settlement](operations.md#transfer-api).

For example, set `TRANSFER_APPROVAL_THRESHOLD_GIB: "10"` to allow up to and including 10 GiB per job without an extra approval. A pack of three episodes quoted at 4 GiB each pauses before the first purchase. If one is already reusable on TwojLimit, the remaining 8 GiB falls below the threshold. This check uses the provider quote, which can differ from the file size. Missing or invalid prices block purchases.

The threshold works on its own or alongside a daily cap and reserve. Separate jobs can each spend up to the threshold. Features that require a reserve or daily GiB limit still need one. An approval never overrides a spending limit.

## Downloads

| Setting | Effect |
| --- | --- |
| `MAX_FILE_BYTES` | Cap a file, whole pack, multipart total and extracted media. Zero means unlimited. |
| `MAX_QUEUE_SIZE` | Cap active jobs including paused failures. Zero means unlimited. |
| `MAX_CONCURRENT_DOWNLOADS` | One (default) or two local transfers and as many separate server waits. |
| `PREFERRED_HOSTS` | Comma-separated host names or domains in priority order. |
| `HOST_FALLBACK_ENABLED` | Try up to three matching hosts on explicit unavailability. Matching names and sizes cannot guarantee identical content. Retries stay on the selected host. |
| `SERVER_DOWNLOADS_ENABLED` | Allow TwojLimit to prepare files for hosts that require it. Reuse matching copies, including mirrors with fallback enabled. Pausing or deleting a job cannot cancel a provider charge. |
| `ARCHIVE_EXTRACTION_ENABLED` | Extract one media file from ZIP, RAR or 7z, or join numbered parts. Allow space for input and output plus 1 GiB free. Up to 32 parts. Encrypted or incomplete sets can fail after charging. |
| `FFPROBE_PATH` | Mount a trusted static ffprobe read-only and set its container path. Requires procfs and Linux Landlock ABI 4. Leave unset if unsupported. |
| `RETENTION_DAYS` | Keep inactive records for 30 days by default. Zero disables cleanup. Media and unarchived jobs remain. |
| `DETAILED_LOGS` | Include filenames and provider details. Enable temporarily and keep logs private. |

## Sonarr and Radarr

For each connected library, set `SONARR_URL` and `SONARR_API_KEY` or `RADARR_URL` and `RADARR_API_KEY`. Omit `/api/v3`. Library matches must be monitored and missing unless upgrades are enabled.

To enable [import verification](operations.md#import-verification) independently for either app, set `SONARR_IMPORT_CLIENT_NAME` or `RADARR_IMPORT_CLIENT_NAME` to the exact name of the adapter's SABnzbd client under **Settings → Download Clients** in that app. For example, use `SONARR_IMPORT_CLIENT_NAME: "Fetchbay"` if that is the client name. Leave the setting empty to disable checks for that app.

Set `ARR_IMPORT_RETRY_ENABLED=true` to allow an admin to [retry a single blocked import](operations.md#retry-a-blocked-import). It defaults to off and requires import verification.

Each job uses the library URL and client name configured at completion. Changing either pauses verification of older jobs until you restore their original settings. Rotating the API key does not interrupt verification.

| Setting | Effect |
| --- | --- |
| `RSS_ENABLED` | Set `RSS_SINCE` to a fixed cutoff such as `2025-01-01T00:00:00Z`. Enable RSS on the indexer. All connected libraries share the cutoff. |
| `TMDB_ACCESS_TOKEN` | Send show IDs to TMDB for Polish and original titles missing from Sonarr. |
| `SEASON_PACKS_ENABLED` | Offer complete Sonarr seasons of 2–32 aired, monitored, missing episodes. Each episode can incur a charge. |

**Upgrades and recovery require a connected library and either GiB limit.** Automatic searches and RSS can spend transfer on replacements.

- `SONARR_QUALITY_UPGRADES_ENABLED` and `RADARR_QUALITY_UPGRADES_ENABLED` permit higher quality single videos below the profile cutoff. Enable upgrades in the corresponding app.
- `ARR_FAILURE_RECOVERY_ENABLED` lets Arr replace a new single video when all links are unavailable before submission. Use `tv` or `movies` and enable failed download handling and automatic search in Arr.

The following Sonarr options require a GiB limit when downloads are enabled. [Review paused matches](operations.md#approval-queue).

- `SEASON_PACK_VARIANTS_ENABLED` requires `SEASON_PACKS_ENABLED`. Mixed MKV/MP4 packs and packs ending in a `Finał` or `Finale` marker need admin approval.
- `SONARR_EPISODE_TITLE_MATCHING_ENABLED` verifies titles in files such as `Show.1080p.S01E02.Title.mkv`.
- `SONARR_EPISODE_NUMBER_CORRECTION_ENABLED` also requires title matching. Every numbering correction needs admin approval.
- `TVMAZE_SEASON_TITLES_ENABLED` sends show IDs to [TVmaze](https://www.tvmaze.com/) for alternate names. Inferred or uncertain matches require review. The adapter normalizes and combines titles under [CC BY-SA](https://www.tvmaze.com/api#licensing).
