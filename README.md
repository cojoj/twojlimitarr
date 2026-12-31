# TwojLimitarr

TwojLimitarr connects a [TwojLimit](https://www.twojlimit.pl) account to Prowlarr, Sonarr and Radarr. It appears to them as a Newznab indexer (search) and a SABnzbd download client (download), so they can search TwojLimit and fetch files the way they do with Usenet.

> **Unofficial integration.** TwojLimit has not endorsed this project or confirmed support for this API usage. The API can change without notice. Use your own account, only for files you have permission to access. Follow [TwojLimit’s terms](https://www.twojlimit.pl/terms). Do not share accounts or direct links, or use those links for remote uploads to other hosting services.
>
> Downloads are off by default. Adding a file can consume your transfer allowance before the download finishes. Review your balance before retrying.

It has no web interface. Use Prowlarr alone to search and download, or connect Sonarr and Radarr for library imports. Prowlarr is optional when connecting those apps directly. Check usage and remaining transfer with the [transfer API](#transfer-api).

See the [changelog](CHANGELOG.md) for highlights and upgrade notes by version.

## Supported architectures

| Architecture | Available |
| --- | --- |
| x86-64 (`linux/amd64`) | ✅ |
| arm64 (`linux/arm64`) | ✅ |

## Usage

### Docker Compose (recommended)

**Upgrading an existing installation?** Back up the state directory and add the `tmpfs` mount below if your container has a read-only root filesystem. See [Updating and backups](#updating-and-backups) for migration and key rotation instructions.

Copy [compose.yaml](compose.yaml) into an empty directory. The example assumes that the Arr apps run directly on the same host. For other setups, see [Networking](#networking).

```yaml
services:
  twojlimitarr:
    image: ghcr.io/cojoj/twojlimitarr:0.23.0
    user: "1000:1000"
    read_only: true
    tmpfs:
      - /tmp:size=64m,mode=1777
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    pids_limit: 128
    environment:
      TWOJLIMIT_USERNAME:
      TWOJLIMIT_PASSWORD:
      ADAPTER_API_KEY:
      SEARCH_API_KEY:
      DOWNLOAD_API_KEY:
      PUBLIC_URL: http://127.0.0.1:8486
      DOWNLOADS_ENABLED: "false"
    volumes:
      - ./state:/state
      - ./downloads:/downloads
    ports:
      - 127.0.0.1:8486:8486
    restart: unless-stopped
```

1. Set `user` to the output of `id -u` and `id -g`, separated by a colon.
2. Prefer [file-based secrets and separate client keys](#credentials-and-permissions). The blank entries also accept shell variables. For a minimal installation supply `TWOJLIMIT_USERNAME`, `TWOJLIMIT_PASSWORD` and `ADAPTER_API_KEY` whenever you run Compose. Keep credentials out of YAML and shell history.
3. Choose an image. For a published release, use its attached Compose file. If you have no registry access or the version is unreleased, [build locally](CONTRIBUTING.md#development) and change `image` to `twojlimitarr:dev`.

```sh
mkdir -m 700 state downloads
docker compose up -d --wait
curl -fsS http://127.0.0.1:8486/health
```

Expect only `{"status":"ok"}`. Use the admin key in the `X-Api-Key` header on `/health` to see download settings and RSS diagnostics. This checks the adapter. A manual search tests the provider login.

### Credentials and permissions

Use different random keys of at least 32 characters for the adapter. Generate each separately with `openssl rand -hex 32`. Keep the admin key private when using scoped keys. Give Sonarr and Radarr distinct API keys and never reuse them as adapter keys.

| Credential | Where to configure it | Permissions |
| --- | --- | --- |
| `SEARCH_API_KEY` | Newznab indexer | Search, RSS and reference retrieval |
| `DOWNLOAD_API_KEY` | SABnzbd download client | Indexer access, queue and history, including job removal. File deletion requires `ALLOW_DOWNLOAD_DELETE=true` |
| `ADAPTER_API_KEY` | Administrator | All operations, including detailed health, transfer statistics, balance and file deletion. Also works in both client fields for single-key installations |

When downloads are disabled, no role can change jobs or remove files. A search key still allows viewing RSS results derived from your configured library.

For file-based credentials replace the `environment` and `volumes` blocks in the Compose example with the following.

```yaml
    environment:
      TWOJLIMIT_USERNAME_FILE: /run/secrets/username
      TWOJLIMIT_PASSWORD_FILE: /run/secrets/password
      ADAPTER_API_KEY_FILE: /run/secrets/admin
      SEARCH_API_KEY_FILE: /run/secrets/search
      DOWNLOAD_API_KEY_FILE: /run/secrets/download
      PUBLIC_URL: http://127.0.0.1:8486
      DOWNLOADS_ENABLED: "false"
    volumes:
      - ./secrets:/run/secrets:ro
      - ./state:/state
      - ./downloads:/downloads
```

Make the directory accessible only to the dedicated adapter user (mode 0700) and each file readable only by its owner (0600). Put one value in each file. Omit unused optional keys. Never mount this directory or state into the Arr containers.

### Networking

- **Same host** — Keep the defaults for native apps.
- **Shared Docker network** — Use a dedicated network shared only by the adapter and trusted Arr containers, set `PUBLIC_URL` to `http://twojlimitarr:8486` and use `twojlimitarr` as the SABnzbd host. You can remove `ports` if you do not need access from the host.
- **Private LAN** — Replace `127.0.0.1` in both `ports` and `PUBLIC_URL` with the server’s LAN address. Restrict access to trusted clients. Never expose this port to the internet.

### Docker CLI

Use the same environment variables and network settings as above. Substitute your locally built image if needed.

```sh
mkdir -m 700 state downloads
docker run -d \
  --name twojlimitarr \
  --read-only --cap-drop ALL --security-opt no-new-privileges:true --pids-limit 128 \
  --tmpfs /tmp:size=64m,mode=1777 \
  --user "$(id -u):$(id -g)" \
  -e TWOJLIMIT_USERNAME \
  -e TWOJLIMIT_PASSWORD \
  -e ADAPTER_API_KEY -e SEARCH_API_KEY -e DOWNLOAD_API_KEY \
  -e PUBLIC_URL=http://127.0.0.1:8486 \
  -e DOWNLOADS_ENABLED=false \
  -v "$PWD/state:/state" \
  -v "$PWD/downloads:/downloads" \
  -p 127.0.0.1:8486:8486 \
  --restart unless-stopped \
  ghcr.io/cojoj/twojlimitarr:0.23.0
```

## Parameters

| Parameter | Function |
| --- | --- |
| `user: "1000:1000"` | User and group that own the downloaded files. Use the output of `id -u` and `id -g`. The two folders must belong to that user. |
| `TWOJLIMIT_USERNAME` | Your TwojLimit login. |
| `TWOJLIMIT_PASSWORD` | Your TwojLimit password. |
| `ADAPTER_API_KEY` | Required administrator key. Use separate indexer and download keys where possible. |
| `PUBLIC_URL` | The address your Arr apps use to reach TwojLimitarr: `http://<this server's IP>:8486`. If they share a Docker network with it, `http://twojlimitarr:8486` also works. |
| `DOWNLOADS_ENABLED` | `false` allows searching only. Set it to `true` once searches return what you expect. |
| `./state:/state` | Queue and settings database. Keep it on a local disk, not a network share. One container per state folder. |
| `./downloads:/downloads` | Finished downloads, saved as `<category>/<job-id>/<filename>`. Use a dedicated folder, not your library. |
| `8486:8486` | Port for the Arr apps. Nothing else needs to reach it. |

## Application setup

| App | Supported features |
| --- | --- |
| Prowlarr | Search and download across all eight categories without Sonarr or Radarr. |
| Sonarr | TV searches by title, season and episode; optional TVDB lookup, library checks, RSS and quality upgrades. |
| Radarr | Movie searches by title and year, with optional IMDb/TMDB lookup, duplicate checks, RSS and quality upgrades. |

### Prowlarr

1. **Prowlarr → Indexers → Add → Generic Newznab.** URL `<PUBLIC_URL>/newznab`, API path `/api`, search key. Test it; it should report eight categories.
2. **Prowlarr → Settings → Download Clients → Add → SABnzbd.** Host and port of TwojLimitarr, download key, category `*`.
3. Search in Prowlarr with this indexer. Downloads go to the mounted downloads folder; Prowlarr does not import them into a media library.

### Sonarr and Radarr

Sync the indexer from Prowlarr, or add a Newznab indexer directly in each app with URL `<PUBLIC_URL>/newznab` and the search key. The API endpoint is `<PUBLIC_URL>/newznab/api`. Then, in each app:

- Add a SABnzbd download client pointing to TwojLimitarr's host and port, with the download key, category `tv` in Sonarr or `movies` in Radarr, and tie the indexer to it.
- Enable Completed Download Handling.
- Mount the same downloads folder at `/downloads`, or add a Remote Path Mapping from `/downloads/` to where the app sees it.
- Run the app as the same user as TwojLimitarr. Downloaded files are readable by their owner only.

For either setup, start with a manual search. When the results look right, set `DOWNLOADS_ENABLED` to `"true"` and run `docker compose up -d` again. In Sonarr and Radarr, keep Automatic Search off until one manual download and import have worked.

Two rules keep this working:

- Use this download client only with this indexer, and this indexer only with this download client. The result TwojLimitarr hands out is a signed reference, not a Usenet NZB: an ordinary SABnzbd cannot use it, and TwojLimitarr cannot use ordinary NZB files.
- By default, failures show as **paused** to prevent automatic spending on replacements. [Automatic failure recovery](#automatic-failure-recovery) lets Arr try another release when the selected links are unavailable before submission.

### Concurrent downloads

By default the adapter transfers one file at a time. Set `MAX_CONCURRENT_DOWNLOADS: "2"` in the Compose environment and recreate the container to transfer two files at full speed. Each local slot covers transfer, retries and validation. Pausing or deleting a job frees its slot once the work stops.

With [server downloads](#server-downloads) enabled, the same number of jobs can wait separately for TwojLimit to prepare files. For example, with two slots, two files can transfer while two more are in preparation. Direct downloads and finished copies can pass jobs waiting for preparation capacity. Once a pending copy is ready it gets priority for the next local slot. Running transfers continue uninterrupted.

The adapter reserves disk space for all active jobs, including those waiting on TwojLimit, and keeps 1 GiB free. Paid requests can start sooner. They still run one at a time and share [transfer limits](#transfer-limits) across all jobs. The minimum balance check tracks quoted charges across idle periods and restarts. Provider and file host limits still apply.

### Download speed and time remaining

The SABnzbd queue reports the local download rate and estimated time remaining automatically. The adapter measures bytes written over roughly the last ten seconds. Each download attempt starts a fresh speed measurement. If the server provided no usable ETag or Last-Modified header, the estimate counts the full file because the download must restart. If the server ignores a resume request, progress also restarts at zero.

Queue speed is the sum of measured rates. Each active job uses its own rate for its estimate. Each queued job is assigned to the slot expected to finish first, with a one-second wait between jobs. An idle slot uses the other slot's rate. The queue estimate includes the last job to finish across all categories and pages. Failed jobs and manual pauses are excluded. Jobs due for automatic retry count toward later estimates, even while their status still shows paused. Estimates assume the current speed holds and exclude time spent waiting for TwojLimit to prepare files, validating media or importing into a library.

During the first second of a transfer, server-side preparation, retry delays or ten seconds without a write, that job contributes zero speed. Its estimate and the estimates for queued jobs and the whole queue show `0:00:00` until every active job has a measured rate. A stalled job stays in the queue. The existing network timeout and retry rules still apply.

For API clients, `/api?mode=queue&output=json` returns a display string in `queue.speed`, KiB per second in `queue.kbpersec`, and durations in `queue.timeleft` and each slot's `timeleft`. Durations use `H:MM:SS` or `D:HH:MM:SS` for a day or more.

## Optional settings

| Setting | Function |
| --- | --- |
| `PREFERRED_HOSTS` | Comma-separated [file hosts](#preferred-file-hosts-and-fallback), in order of preference. Empty by default. |
| `HOST_FALLBACK_ENABLED` | Group matching results from up to three hosts. Try alternatives for unavailable files and reuse finished copies when server downloads are enabled. Off by default. |
| `ARR_FAILURE_RECOVERY_ENABLED` | Allow [automatic failure recovery](#automatic-failure-recovery) for unavailable episodes and movies. Requires a connected library and a balance reserve or daily GiB limit. Off by default. |
| `SONARR_QUALITY_UPGRADES_ENABLED` | Allow [quality upgrades](#quality-upgrades) for individual episodes. Requires Sonarr and a balance reserve or daily GiB limit. Off by default. |
| `RADARR_QUALITY_UPGRADES_ENABLED` | Allow [quality upgrades](#quality-upgrades) for movies. Requires Radarr and a balance reserve or daily GiB limit. Off by default. |
| `SONARR_EPISODE_TITLE_MATCHING_ENABLED` | Check [episode titles](#sonarr-episode-title-matching) for filenames with a resolution before the episode number. Off by default. |
| `SONARR_EPISODE_NUMBER_CORRECTION_ENABLED` | Offer [numbering corrections](#sonarr-episode-numbering-correction) for manual approval. Requires episode title matching. Off by default. |
| `TVMAZE_SEASON_TITLES_ENABLED` | Look up [original series names and season titles on TVmaze](#tvmaze-season-titles) for Sonarr searches. Off by default. |
| `SEASON_PACKS_ENABLED` | Offer [Sonarr season packs](#sonarr-season-packs) for fully missing seasons. Requires Sonarr. Off by default. |
| `SEASON_PACK_VARIANTS_ENABLED` | Offer [mixed MKV/MP4 packs and finale markers](#reviewed-season-packs) for manual approval. Requires season packs and a reserve or daily GiB limit for downloads. Off by default. |
| `ARCHIVE_EXTRACTION_ENABLED` | [Extract archives and group multipart downloads](#archive-extraction-and-multipart-downloads). Off by default. |
| `SERVER_DOWNLOADS_ENABLED` | Allow TwojLimit to store a temporary copy for files flagged for [server download](#server-downloads). Off by default. |
| `DAILY_TRANSFER_LIMIT_GIB` | Limit the total transfer requested by this adapter per Warsaw calendar day. |
| `MIN_TRANSFER_REMAINING_GIB` | Keep a reserve in the standard TwojLimit balance. |
| `WEBHOOK_URL` or `WEBHOOK_URL_FILE` | Send [webhook notifications](#webhook-notifications) to one trusted HTTP or HTTPS endpoint. Off by default. |
| `WEBHOOK_TOKEN` or `WEBHOOK_TOKEN_FILE` | Optional dedicated bearer token for the webhook receiver. |
| `WEBHOOK_LOW_BALANCE_GIB` | Also notify when the standard balance falls to or below this positive GiB amount. |
| `SONARR_URL`, `SONARR_API_KEY` | Let TwojLimitarr read your Sonarr library. Use Sonarr's address, such as `http://sonarr:8989`, and its API key. |
| `TMDB_ACCESS_TOKEN` or `TMDB_ACCESS_TOKEN_FILE` | Optional TMDB API Read Access Token for Polish and original TV titles missing from Sonarr. |
| `RADARR_URL`, `RADARR_API_KEY` | Let TwojLimitarr read your Radarr library. Use Radarr's address, such as `http://radarr:7878`, and its API key. |
| `RSS_ENABLED`, `RSS_SINCE` | Discover missing titles and any enabled quality upgrades from Sonarr or Radarr. |
| `FFPROBE_PATH` | Check downloaded media for the expected stream type and a positive duration. |
| `TWOJLIMIT_USERNAME_FILE`, `TWOJLIMIT_PASSWORD_FILE`, `ADAPTER_API_KEY_FILE`, `SEARCH_API_KEY_FILE`, `DOWNLOAD_API_KEY_FILE`, `SONARR_API_KEY_FILE`, `RADARR_API_KEY_FILE` | Read a credential from a file inside the container, such as a Docker secret, instead of the variable. Set the variable or its `_FILE` form, not both. |
| `LISTEN_ADDR` | Listen address inside the container; defaults to `0.0.0.0:8486`. Keep the port mapping and `PUBLIC_URL` consistent with it. |
| `STATE_PATH` | Database file inside the container; defaults to `/state/adapter-go.db`. Keep its directory mounted persistently. |
| `DOWNLOAD_DIR` | Download directory inside the container; defaults to `/downloads`. Keep its mount and the Arr apps' paths consistent. |

### Preferred file hosts and fallback

Set either option independently. Replace the example hosts with TwojLimit hosting names or domains, then recreate the container and run a fresh search.

```yaml
    environment:
      PREFERRED_HOSTS: "first.example,second.example"
      HOST_FALLBACK_ENABLED: "true"
```

- **Ranking** puts preferred hosts first before pagination. Names are case-insensitive. Subdomains of a configured domain share one fallback slot unless you list them separately. The most specific domain wins. Unlisted hosts remain eligible. RSS uses the latest set of mirrors and keeps the original discovery date. Arr clients can apply their own sorting.
- **Fallback** groups results from one search with the same exact filename, byte count, category and library identifiers. It keeps one result with up to two alternative hosts. These are metadata matches. The files could still differ, so enable fallback only if you accept that risk.
- **Reuse across hosts** requires both `HOST_FALLBACK_ENABLED` and `SERVER_DOWNLOADS_ENABLED`. On the first attempt for a grouped file, the adapter checks your server list even when the preferred host offers a direct download. It chooses the first finished copy in host order with an exact source URL, filename and byte count. For example, a finished copy on the second host takes priority over a new purchase on the first. An unreadable listing, ambiguous match or unsafe link stops the job for review. The local byte cap still applies.
- **Before selection**, a restart or pause preserves an unfinished mirror check. If the preferred host is offline, the adapter checks the group again after checking the other hosts, even if all of them are offline. A failed server copy can give way to a finished copy on another host, but cannot trigger a new purchase.
- **On retry**, the adapter remembers verified pending and finished copies even if selection was interrupted or another entry caused the check to fail. If a known copy disappears, changes ID or moves to another URL, the job stops for review. Once the adapter has seen a finished copy or an ambiguous match, a retry can reuse a verified finished copy but cannot make a new purchase. If you remove the job and grab it again, the adapter can reuse a finished match. A new purchase requires a fresh [preview and approval](#approval-queue).
- **New purchases** follow the original host order when no ready copy matches. The adapter tries the next host for a new purchase only after an explicit unavailability message in `files/check`, such as `file not found`. Code 3 qualifies only with the Polish host connection error that recommends another link. Unknown errors and bare numeric codes stop the job. If the check reports a byte count, it must match the search result. The chosen host's transfer quote and download mode apply. Configure [transfer limits](#transfer-limits) to cap spending.
- **After selection**, a timeout, failed download or uncertain charge stops the job without switching hosts. Retries, restarts and partial downloads stay on the selected host. Search again to pick up new mirrors.

### Automatic failure recovery

Connect [Sonarr](#sonarr-library) or [Radarr](#radarr-library) and configure the [download client](#sonarr-and-radarr) with category `tv` or `movies` respectively. Enable failed download handling and automatic search in the app if you want it to find a replacement. For interactive grabs, also check the app's separate setting for redownloading failures from interactive searches. Add these settings to the adapter and recreate the container.

```yaml
    environment:
      ARR_FAILURE_RECOVERY_ENABLED: "true"
      MIN_TRANSFER_REMAINING_GIB: "50"
```

Recovery applies to new, library-matched single videos grabbed with an explicit matching Arr category. Prowlarr's `*`, omitted categories and older jobs keep manual retry. Repeating the same grab returns the same job ID. A different release or owner cannot reuse a recovery job's ID while it holds the title.

On the first attempt, TwojLimit must explicitly report the selected link unavailable in `files/check`. A conflicting message stops recovery and host fallback. With [host fallback](#preferred-file-hosts-and-fallback) enabled, every attached mirror must also be unavailable. When both mirror fallback and server downloads are enabled for a grouped grab, a final server check must also rule out an existing copy. The adapter rechecks library eligibility and confirms that the job has no transfer reservation or partial data. It then moves the job to SABnzbd history as **Failed**, freeing the queue slot and title for a different grab.

Sonarr or Radarr chooses the replacement. Its search settings, blocklist and available releases determine whether it finds one. A replacement through TwojLimitarr uses the same [transfer limits](#transfer-limits) as any other grab, including upgrades. Other download clients are outside these limits.

For one hour, searches and RSS hide rejected links and the queue rejects old tickets containing them. This survives restarts and history removal. Hostname capitalization and default ports make no difference. Paths and signed queries remain distinct. Reported jobs cannot be resumed. Arr can remove a reported failure from history with the download key. This only removes the history entry and requires no file deletion permission.

Starting with recovery or downloads disabled, or with the corresponding library disconnected, permanently retires outstanding recovery requests for affected jobs. Turning the setting back on only enables recovery for new grabs. Disabling recovery also stops link filtering. Arr may already have acted on a failure it received earlier.

Automatic replacement stops after a submission or an ambiguous response. Check the [approval queue](#approval-queue) before retrying a possible purchase.

### Server downloads

Some hosts require TwojLimit to fetch the file to your account first. To allow this, add the following settings under the service in Compose and recreate the container. This works with Prowlarr, Sonarr and Radarr.

```yaml
    environment:
      DOWNLOADS_ENABLED: "true"
      SERVER_DOWNLOADS_ENABLED: "true"
```

When TwojLimit marks a file for server download (`sdownload=1`), the adapter checks your account for an existing copy with the same source URL, filename and byte size. It reuses a unique match. If an entry could be the same file but lacks a usable source URL, the job stops before spending transfer. Check the file list in your account before retrying.

If there is no match, the adapter applies the configured transfer limits before submitting a single server request. Other files use direct downloads unless [host fallback](#preferred-file-hosts-and-fallback) finds a finished copy. The adapter never automatically switches modes after a failed request.

- During preparation the queue shows **Downloading** with zero local speed. The adapter checks every ten seconds for up to two hours. If all local slots are busy when the file is ready, the adapter waits for a slot and refreshes the link. It checks the library again before transferring a matched item.
- When preparation slots are full, jobs that need another slot stay **Queued**. The adapter checks their quotes and watches the regular server listings for their files. Ambiguous matches stop the job for review even if the next listing changes. Once the adapter identifies a copy, it remembers the server ID across restarts. A missing or mismatched copy stops the job and releases its disk reservation.
- Pausing or removing a job stops local work. TwojLimit can still finish the request and charge your account. The adapter leaves the server copy in your account until you remove it or it expires.
- Resuming, retrying or restarting a submitted server job only checks the existing request and resumes the local download. If the file expired or the server job failed, inspect your account before removing the job and grabbing it again. A new grab can cost transfer.

### Quality upgrades

By default, the adapter only accepts missing items from connected libraries. To replace an existing file, connect [Sonarr](#sonarr-library) or [Radarr](#radarr-library), enable upgrades in its quality profile and set the profile cutoff. Enable only the libraries you want under the adapter's Compose `environment`. This example shares a 50 GiB balance reserve across both apps and all other adapter downloads.

```yaml
    environment:
      SONARR_QUALITY_UPGRADES_ENABLED: "true"
      RADARR_QUALITY_UPGRADES_ENABLED: "true"
      MIN_TRANSFER_REMAINING_GIB: "50"
```

Recreate the adapter and try an interactive search on a monitored item below cutoff. **Automatic searches and existing RSS feeds can also spend transfer on upgrades.** An upgrade can use transfer that would otherwise be available for missing titles. The [transfer limits](#transfer-limits) and optional file size cap apply to every grab.

Sonarr and Radarr choose releases using their own rules. At grab time and again before a paid request, the adapter asks the library to parse the release title and checks its current quality profile. The release must identify the same movie or single episode and rank above the existing file in an allowed quality tier. Qualities grouped together count as equal. The adapter excludes score-only changes, repacks within one tier, archives, season packs and episodes that share a video file. Search results can include releases that fail these checks.

Each upgrade is tied to the file, quality and profile present during the search. If those change, search again. Disabling the switch blocks pending upgrades before another purchase. Changing settings cannot reverse an existing charge. If an earlier download still claims the title, verify its import and remove the old job from the download client before grabbing another release.

### Sonarr episode title matching

Set `SONARR_EPISODE_TITLE_MATCHING_ENABLED: "true"` with [Sonarr](#sonarr-library) configured and recreate the adapter. Start with a season or episode search in Sonarr. Search-only mode works without a transfer limit. Downloads require `MIN_TRANSFER_REMAINING_GIB` or `DAILY_TRANSFER_LIMIT_GIB`.

For example, `Example.Show.1080p.S02E02.Back.to.Work.WEB-DL.mkv` can match *Example Show* when Sonarr lists *Back to Work* exactly once in season 2, at episode 2. By default the adapter skips a file if its title belongs to a different episode.

- The extra check applies to individual videos with `480p`, `720p`, `1080p` or `2160p` immediately before the episode number. It recognizes `S01E02`, `S01.E02`, `1x02` and revisions such as `S01E02v2`. An existing series name including the resolution takes precedence. The shorter name must identify one series in Sonarr.
- The adapter reads the season from Sonarr and compares the full episode title, ignoring case, spacing, punctuation and recognized release tags. It skips incomplete listings, ambiguous titles and episodes that are unaired, unmonitored or already in the library. It makes no additional TwojLimit queries for these matches.
- Use the Sonarr result for a grab. A generic search result cannot authorize this match. The original filename is preserved. The adapter checks the series, episode ID, title and availability again at grab time and before spending. Disabling the setting blocks pending matches before another purchase.
- If Sonarr corrects an episode title, number or ID, search again. A new search can reuse cached filenames. For individual episodes, the adapter records the Sonarr episode ID when available, including for ordinary grabs. A job in the queue or history with that ID blocks another grab of the same episode in the same series after renumbering. Older jobs without an ID still protect their original episode number. Verify the import and remove the old job before grabbing the corrected result.
- RSS, archives, season packs and quality upgrades keep their existing matching rules. TVmaze is optional.

### Sonarr episode numbering correction

Some releases count a special as a regular episode. If Sonarr lists *Strike* as S02E01, a search can offer `Example.Show.1080p.S02E02.Strike.WEB-DL.mkv` as `Example.Show.1080p.S02E01.Strike.WEB-DL.mkv`. The adapter changes only the episode digits and keeps the original filename for TwojLimit. A title match cannot verify the contents of the video.

Enable [episode title matching](#sonarr-episode-title-matching) and set `SONARR_EPISODE_NUMBER_CORRECTION_ENABLED: "true"`. Downloads require a [minimum reserve or daily GiB limit](#transfer-limits). Recreate the adapter and run an episode or season search. For a missing episode, the adapter can use one of the four query slots to search the season under the series name. Only corrections from that extra search are offered. The adapter caches these provider results for one minute.

- Corrections require a single video with a resolution immediately before a plain `S02E02` marker. Both numbers must be regular episodes in the same complete season. The full title must identify exactly one aired, monitored, missing episode. Each file is checked independently.
- Sonarr must parse the corrected filename and queue name as that exact episode with unchanged quality and revision. The adapter repeats these checks at grab time and before spending. A parser outage hides corrections while ordinary results remain available.
- Corrections are excluded from RSS, packs, archives, upgrades and automatic failure recovery. Disabling correction stops pending corrections before another purchase.

**Every correction starts paused.** Compare both filenames and the episode in the [approval queue](#approval-queue) before approving or rejecting the job.

### TVmaze season titles

Set `TVMAZE_SEASON_TITLES_ENABLED: "true"` with [Sonarr](#sonarr-library) configured and recreate the adapter. Try a season or episode search by TVDB ID or a title Sonarr knows. No TVmaze key is needed. This also works in search-only mode. With downloads enabled, set `MIN_TRANSFER_REMAINING_GIB` or `DAILY_TRANSFER_LIMIT_GIB` for [spending protection](#transfer-limits).

- The adapter sends the selected show's TVmaze ID to [TVmaze](https://www.tvmaze.com/api) and caches public metadata in memory for up to an hour. It searches TwojLimit for additional names within the existing four-query limit. Generic searches, RSS and upgrade-only searches skip the lookup. When a season has both missing episodes and upgrade candidates, alternate names for missing episodes can take a query slot that would otherwise go to another Sonarr title.
- The adapter checks both the TVmaze and TVDB IDs. If Sonarr uses a translated name, a TVmaze alternate name must identify that series unambiguously before the adapter searches for the original name. A conflict or lookup failure leaves the normal searches available.
- Sonarr receives the verified TVDB ID for each managed episode and pack. Once the adapter learns an alternate title, use a Sonarr search by TVDB ID to grab it. Generic grabs for that title and season stay blocked after a restart, including filenames with a resolution before the episode number. If two shows claim the same alternate title for that season, neither can use it. The queue checks alternate names against existing episodes and packs, including completed jobs awaiting import.
- The monitored season must have 2–32 episodes. The episode list must match Sonarr in length, numbering and every air date. A conflicting episode count blocks the match. If TVmaze omits its expected count, a complete matching list can still qualify for manual review.
- Verified original names and full season names starting with the show name can be grabbed automatically. Only missing episodes and enabled [season packs](#sonarr-season-packs) qualify. The adapter checks the match at grab time and again before each purchase. If the title can no longer be verified, the grab stops.
- Later seasons can change names while keeping a shared final word or acronym, as in `Emigracja XD` and `Edukacja XD`. For a Polish show listed as `Series. First subtitle`, the adapter may also combine the series name with a later subtitle. A shared word or bare subtitle alone never matches a file. The filename must identify the full candidate title and the requested season.

**Renamed seasons, inferred names and matches without a declared episode count start paused.** Review the filename, series and episode numbering in the queue. The adapter requires a positive Sonarr ID for each reviewed episode. Preview older jobs with missing IDs to bind the current mapping before approval. Use the [approval queue](#approval-queue) to decide on one job at a time. Give automated clients a separate download key. Approval leaves all [transfer limits](#transfer-limits) in force.

Season data comes from [TVmaze](https://www.tvmaze.com/) under [CC BY-SA](https://www.tvmaze.com/api#licensing). The adapter normalizes names and may combine titles as described above.

### Sonarr season packs

Set `SEASON_PACKS_ENABLED: "true"` alongside `SONARR_URL` and `SONARR_API_KEY`, recreate the adapter and run a season search in Sonarr. For automatic import, enable downloads in TwojLimitarr, enable Completed Download Handling in Sonarr and make sure both apps see the [same download path](#usage).

A season search can return a single `S01.COMPLETE` result alongside individual episodes. Sonarr chooses the release according to its quality rules. Single-episode searches and RSS continue to return individual episodes.

- The series, season and every episode must be monitored. Sonarr must report 2–32 consecutive episodes starting at 1, all aired and missing. Specials are excluded.
- Standard packs require one video per episode with matching filenames apart from the `S01E01` token, on one host and domain. Different releases, ambiguous duplicates, episode ranges and archives cannot be combined. A search can miss episodes beyond the provider’s 100-row window.
- One pack transfers one episode at a time and blocks overlapping episode grabs until removed. The adapter checks every remaining file, the combined quote, free space and configured limits before spending. `MAX_FILE_BYTES` applies to the whole pack. Server-only episodes require `SERVER_DOWNLOADS_ENABLED`. Each new request can consume transfer separately.
- The adapter rechecks the library, price and budget before each purchase. A price increase, a changed library or an unavailable file can stop a pack after some charges. Waiting for server capacity and restarting preserve each remaining episode’s price ceiling. A potential repeat purchase or higher price goes to the [approval queue](#approval-queue), including for standard packs. Completed episodes stay staged. Removing a job with data deletes its staged episodes.

With `FFPROBE_PATH` configured, the adapter checks each episode before requesting another one. If the probe fails, retrying checks the staged file again without a new purchase. Fix a temporary probe problem before retrying. For a corrupt file, review the charges and remove the failed job before selecting a different release.

The overlap check covers names such as `S01E01E02`, `1x01x02` and `S01E01v2`. It also checks generic downloads such as `Example.Show.720p.S01E02.zip` against individual episodes and packs, even when episode title matching is off. A pack keeps the aliases known when it was queued and learns new ones before each purchase. Disabling season packs stops new packs. Existing jobs still block duplicate grabs until you remove them.

When Sonarr adds an alias that makes two queued jobs overlap, remove the redundant job before retrying the other. Only an identical pack for the same Sonarr series reuses an existing job ID. A changed set of files, host or quality conflicts with the original job until you remove it.

If you remove and re-add a series in Sonarr, the adapter uses its TVDB ID to keep blocking duplicate grabs. Review any staged episodes and charges before removing the old job and starting a new one. Older tickets without a TVDB ID rely on matching titles and aliases.

If the staging folder contains unexpected files, the adapter stops before requesting another download on retry. Inspect the hidden `.<job ID>.season` folder in the download category and move unrelated files elsewhere before retrying. Reviewed variants use `.pack-<letters>.season` so Sonarr cannot mistake digits in the folder name for an episode number. Leave staged episodes and the current `.part` file in place.

After validation, the adapter publishes the complete directory in one rename. Sonarr imports the individual filenames through its usual download client. Archive extraction is independent of season packs.

### Reviewed season packs

Set `SEASON_PACK_VARIANTS_ENABLED: "true"` alongside `SEASON_PACKS_ENABLED: "true"` and recreate the adapter. Downloads require `MIN_TRANSFER_REMAINING_GIB` or `DAILY_TRANSFER_LIMIT_GIB`. The usual season eligibility checks still apply. Leaving the option off preserves standard pack behavior.

A season search can now group MKV and MP4 files from the same release, or accept `Finał` or `Finale` immediately after the last episode number. Both variations can occur together. The original filenames stay intact. For example, `Example.S01E01.PL.720p.WEB-DL-GRP.mkv` and `Example.S01E02.Finał.PL.720p.WEB-DL-GRP.mp4` can form a two-episode pack.

- With the option on, an out-of-range episode or a premature finale marker disqualifies the same release on that host and domain across MKV and MP4, including standard packs. The adapter excludes files with split, sample, trailer or subtitle markers such as `CD1`, `DISC2`, `MultiSubs.PL` and `PL.HardSubs` after the episode number. Individual search results remain available.
- A valid standard pack takes precedence and keeps its usual approval rules. For a variant, if both containers exist for one episode, the smaller file wins, with MKV preferred on a tie. Multiple candidates in the same container disqualify that variant.
- Sonarr must recognize the whole season and each individual episode, with the same release group, allowed quality, revision and explicit Polish or English language tags. Each result must meet the profile's minimum custom format score. Filenames cannot verify actual audio. TVmaze titles, numbering corrections, upgrades and RSS are excluded from this option.
- **Every variant starts paused.** Inspect the ordered files and remaining transfer in the [approval queue](#approval-queue).

Approval covers the selected files and their individual price ceilings. The adapter rechecks remaining files before starting, checks the current episode and season before each purchase, and verifies all filenames again before publication. If a restart interrupts recording completion after the directory rename, the adapter repeats that verification before reporting completion to Sonarr. A changed mapping leaves the files in place. Restore the mapping and approve the new review to finish without buying them again.

The queue's `max_transfer_bytes` estimates the most a new approval can spend. It excludes completed episodes, downloaded files awaiting validation and server jobs that only need polling. The individual ceilings stay visible in `season_files`. An interrupted direct download still counts toward the estimate because it can require another purchase.

After a failure or a pause during an unfinished direct purchase, check TwojLimit for charges and read the queue again. Approving the new revision may pay for the interrupted episode a second time. A submitted server job resumes polling without a new purchase. To change a ceiling, preview the remaining files and approve a fresh revision. Disabling the option blocks further purchases for pending variants.

### Archive extraction and multipart downloads

Set `ARCHIVE_EXTRACTION_ENABLED: "true"` and recreate the adapter. The default is off. With it off, individual archive volumes stay separate. Search again after changing the setting. If a volume already has a job, check its history and any charges before removing it to grab the full set.

- **Single archives** can be ZIP, RAR or 7z. Choose releases containing one video or audio file. The adapter ignores non-media sidecars. It rejects ambiguous media selections, unsafe paths and links. The 7z reader reports both missing and zero checksums as zero, so the adapter requires a nonzero CRC32 for the selected 7z media file. This check happens after download. Password-protected archives, nested extraction and multi-episode archives are unsupported.
- **Multipart releases** can use `.part01.rar`, `.part02.rar` or the older `.rar`, `.r00` convention. Byte-split ZIP, 7z and media files can use numbered suffixes such as `.zip.001`, `.7z.001` or `.mkv.001`. Multi-disk ZIP sets are unsupported. A matching `.z01` or later disk in the same results hides the final `.zip` on that host.
- **Completeness is inferred.** TwojLimit does not provide a part count in search results. The adapter groups up to 32 volumes from the same host and search response. The base name must match exactly, numbering must be consecutive, and the last volume must be smaller than the preceding equal-size volumes. This can hide valid sets. A standalone `.rar` can still turn out to be the first part of an incomplete set. Numbered raw media has no archive checksum.

One result represents one job. The queue reports combined transfer size and progress. Parts download in order, without switching hosts. Before the first transfer the adapter checks later parts for availability, reusable server copies and costs that would exceed the entire daily limit. Each part still needs its own TwojLimit check and may incur a separate charge. A later failure does not refund earlier charges. Daily limits can pause the set between parts. A retry reuses verified volumes. A failed transfer can leave a full-length partial file. Retrying that volume requires a fresh response. A possible repeat charge or price increase requires approval.

The adapter checks episode numbers in member filenames and archive folders, including forms like `S01.E02`. For movies, it checks the inner filename against the release or library when it includes a year. A conflict stops publication. A neutral name such as `video.mkv` inherits the outer release name. These checks cannot identify the contents of a mislabeled video.

The adapter keeps volumes in the job's `.archive` directory until extraction and any configured [media check](#media-check-with-ffprobe) succeed. It publishes only the media file under the release name with its actual extension, then removes staging files. Failed jobs retain their volumes for retry. Check the queue error before deleting data or starting a replacement.

Allow disk space for the parts and output together. For numbered raw media, the adapter reserves space for both copies before spending transfer. For compressed archives the output size is only known after download. The adapter keeps 1 GiB free and applies `MAX_FILE_BYTES` to both the combined download and the extracted file. The decoder runs separately with a 30-minute timeout, a 256-entry limit and a 64 GiB limit on total declared output. Linux also limits decoder address space to 2 GiB. Unsupported or corrupt archives can fail after consuming transfer.

### Transfer limits

Both GiB settings are off by default. Quality upgrades and automatic failure recovery require `MIN_TRANSFER_REMAINING_GIB`, `DAILY_TRANSFER_LIMIT_GIB` or both. A file-size limit alone cannot protect against quoted charges. Use positive amounts with up to nine decimal places.

To keep 50 GiB in reserve without a daily cap, remove `DAILY_TRANSFER_LIMIT_GIB` and `DAILY_TRANSFER_BYTES` from the service's Compose environment, add the following setting and recreate the adapter. Jobs waiting for the removed daily reset are rechecked under the new limits. Manual pauses and balance confirmation waits stay in place.

```yaml
    environment:
      MIN_TRANSFER_REMAINING_GIB: "50"
```

**Without a daily cap, automatic downloads can spend all transfer above the reserve in one day.** TwojLimitarr checks disk space and TwojLimit's quoted cost before asking for a download. For a nonzero charge, the reserve check reads the current standard balance, assumes the full cost comes from it and leaves an extra 0.01 GiB for rounding. This can pause a download even when Premium or bonus transfer is available. Another client spending at the same time can reduce the balance below the reserve.

With `MIN_TRANSFER_REMAINING_GIB` enabled, the adapter subtracts each quote from its SQLite estimate before submission. A lower provider reading can reduce the estimate immediately. While charges are outstanding, the adapter keeps the previous confirmed balance as the reference for detecting top-ups. It lowers that reference only after two download checks at least 30 seconds apart reflect the full debit, with no new paid request between them. This prevents a single old reading from making the same refill spendable twice.

When a reported increase could cover a job, the adapter retries automatically after at least 30 seconds with a fresh quote and balance. It credits only the increase supported by both readings. If the balance rises again, the same job can wait for another check to confirm the rest. Jobs covered by the existing estimate can continue. Repeated stale readings can still look like a top-up.

Daily limits are optional. `DAILY_TRANSFER_LIMIT_GIB` uses quoted charges and Warsaw time. `DAILY_TRANSFER_BYTES` uses advertised file sizes and UTC. Enabling both prevents startup. They keep separate totals, so switching mid-day can leave earlier spending uncounted. The minimum balance setting works with either.

- With `DAILY_TRANSFER_LIMIT_GIB`, a file that fits the daily limit but exceeds today's remaining budget waits until midnight in Europe/Warsaw. Smaller jobs can still run. Manually pausing the waiting job cancels its automatic retry. Exhausting `DAILY_TRANSFER_BYTES` still requires a manual retry.
- If a file exceeds the entire daily limit, would use the reserve, or cannot be priced reliably, it stays paused. Check the queue message or logs, fix the cause and [retry manually](#troubleshooting).
- With either GiB setting enabled, the adapter records each quote in the state database before requesting a download. The daily total survives restarts and job deletion. Spending outside this adapter or while both GiB settings were off is excluded.
- An interrupted or unsuccessful request may already have consumed transfer. Its quote still counts. Check your TwojLimit account before retrying. A new download request gets a fresh quote. Retrying the same direct link uses the original reservation.
- Restart recovery works even with limits off. The adapter records each direct request just before sending it. An interruption before that point returns the job to the queue. If another request could cost transfer, the job stays paused for [approval](#approval-queue). A server job can resume polling without requesting another charge.
- With a daily limit, the adapter waits out the final 30 seconds before the reset so the download request has time to connect. Waiting jobs retry automatically after midnight with a fresh quote.

#### Reconciling the balance

On the first upgrade to v0.15.0, retained paid or unpriced reservations require a one-time settlement check before the reserve allows new paid requests. This applies even if you previously used a reserve. The old records cannot prove which charges have settled. Spending with the reserve disabled can trigger the same check when you enable it again. Free requests and reused server copies do not create a hold.

You may also see `--reconcile-balance` in a queue error if you refill before the adapter confirms a debit, if TwojLimit never bills an uncertain request or if it uses bonus transfer. For example, a 49 GiB charge and a 40 GiB refill between readings can take a reported balance from 100 to 91 GiB. The adapter keeps its 51 GiB estimate because a delayed charge could look the same.

Stop the adapter and other account activity. **Verify in TwojLimit that every previous charge has settled.** If unsure, leave the hold in place. With the reserve enabled, replace `91` below with the current **standard balance in GiB**, excluding bonus and Premium transfer. The argument is the full balance, independent of your reserve setting.

```sh
docker compose stop twojlimitarr
docker compose run --rm --no-deps twojlimitarr --reconcile-balance 91 &&
  docker compose up -d --wait twojlimitarr
```

The command requires exclusive access to the existing state database and a matching fresh reading from TwojLimit. A match confirms only the amount. It cannot prove settlement. Success resets the estimate and clears pending confirmations without erasing spending history. Only normal service startup recovers interrupted downloads. [Retry affected jobs manually](#troubleshooting) after startup.

### Safer retries

First grabs follow the usual download and title review settings. All download types keep per-file prices across pauses, budget waits and restarts. A lower price or a free copy still counts if a later part fails its check. A failed or cancelled preview that finds a lower price invalidates the previous approval revision. Preview again before deciding. A higher price, including a change from free server reuse to a paid transfer, requires a fresh preview and approval. A cheaper episode cannot offset a more expensive one.

- **Resume** after a preflight failure, to poll a submitted server job, or to validate or extract files already saved and synced. Network retries within one transfer share the same direct link. A restart loses that link.
- **Check the approval queue** when a direct request might have been charged, even at the same price and even with spending limits off. Check the provider account first. Approval covers one further submission for the affected file within the reviewed ceilings. A new interruption can require another decision. The reserve and daily limits still apply.
- **Deleting a job** preserves unresolved purchases, free-copy ceilings and conflicts between server copies. If a lookup is still finishing, wait for it to release the file before grabbing again. On a new grab the adapter compares the filename, byte size and source URL, including known grouped mirrors. It ignores case in the scheme and hostname and treats default ports as equivalent. Paths, escaping and query strings must match exactly. A different release or a changed link outside that group may be unrecognizable. Records use file fingerprints and costs, without signed download links. They survive history cleanup and clear when the owning job completes.

### Approval queue

Use the admin key in the `X-Api-Key` header. The queue lists [transfer retries](#safer-retries), TVmaze episodes and standard packs that need review, episode numbering corrections and season variants. Ordinary pauses, budget waits and account settlement stay separate.

```sh
base=http://127.0.0.1:8486/api/v1/approvals
curl -fsS -H "X-Api-Key: $ADAPTER_API_KEY" "$base?offset=0&limit=50"
```

`GET` reads local state only. The response includes `approvals`, `total`, `offset` and the snapshot time `as_of`. The default limit is 50 and the maximum is 100. Inspect one entry before acting.

- Compare each original `filename` with `import_filename`, episode number and Sonarr episode ID when known. Check the TVmaze title or corrected number against Sonarr. Standard season packs and variants retain the ordered Sonarr IDs across previews and restarts. For variants, the season listing and filename parser must agree. A changed mapping blocks further purchases and publication. Restore the original mapping to finish staged files.
- For a transfer retry, `reason` is `transfer_retry` or the original title review type. Inspect `retry_reason`, the one-based `retry_part` and `completed_parts`. Compare each file’s `previous_transfer_bytes` when known with its previewed `max_transfer_bytes`. A previous request marked `accepted` or `uncertain` in `prior_attempt` does not prove a deduction.
- `max_transfer_bytes` is the maximum remaining cost. Title reviews get prices at grab time. Other jobs record prices before submission. For `price_changed`, the displayed ceiling is the old limit until a successful preview. Check `can_approve` before deciding. Repeating an identical grab returns the existing job without refreshing its price. Use `preview` to request new quotes. A zero ceiling prevents a paid fallback if a reusable copy disappears. A missing quote appears as `null` and blocks approval.
- `projected_balance_bytes` and `projected_headroom_bytes` show the local balance and room above the reserve and rounding margin after this job alone, floored at zero. Both are null without a usable reserve estimate. See the [transfer API](#transfer-api) for reporting and settlement. Approval does not reserve funds. The worker checks current prices, library eligibility and limits before spending.
- When `prior_charge_possible` is true, check TwojLimit before authorizing another attempt. A failed or interrupted direct request can cost transfer twice. A bound server job resumes polling. A file saved after a clean end of transfer and disk sync can be validated again locally. An unverified `.part` file at full size requires a fresh download. If an older installation already renamed a file without recording verification, inspect it manually before removing the job.

Use the same entry's `job_id` and `review_revision`. Replace the placeholders with the values you reviewed and choose **one** action.

```sh
curl -fsS -H "X-Api-Key: $ADAPTER_API_KEY" --json '{"review_revision":<revision>}' "$base/<job-id>/approve"
```

| POST action | Effect |
| --- | --- |
| `preview` | Refresh remaining quotes and recheck the match without purchasing. Inspect the updated `approval` and its new revision before deciding. |
| `approve` | Queue this revision once, subject to all per-file ceilings. Higher prices stop the job. Use preview to consider a changed price. |
| `reject` | Archive an untouched job and release its claim. After a copy conflict, a new grab may reuse a unique finished copy. Paying requires a new preview and approval. Prior attempts or staged files block rejection. |

HTTP 409 means the decision is stale or unavailable. Read the queue again. Conflicting server copies invalidate the quote. An empty listing after a restart cannot authorize a new purchase for an affected file. Check the account and preview again once a unique finished copy is available for each affected file. A normal resume, retry or download key cannot approve a job. The SAB queue still accepts an admin POST with `mode=queue&name=approve&value=<job-id>&review_revision=<revision>`. To abandon a pending review with prior activity, verify the charges and staged files first. An explicit admin POST with `name=delete` and the same revision fields removes the job. Omit `del_files` to keep files.

### Transfer API

Both endpoints return JSON and require the admin key in the `X-Api-Key` header. They accept GET only. Scoped client keys and query-string credentials do not grant access. The examples read the key from the existing environment and pass the header to curl on standard input.

```sh
printf 'X-Api-Key: %s\n' "$ADAPTER_API_KEY" | curl -fsS -H @- 'http://127.0.0.1:8486/api/v1/transfers?days=7'
printf 'X-Api-Key: %s\n' "$ADAPTER_API_KEY" | curl -fsS -H @- http://127.0.0.1:8486/api/v1/balance
```

**`GET /api/v1/transfers`** reads SQLite without contacting TwojLimit. `days` defaults to 7 and accepts 1–90 calendar days including today in Europe/Warsaw. The response includes `from`, `through`, `timezone`, a `daily` list of recorded dates in ascending order and `totals` for the selected window. An empty list means no recorded activity. Invalid ranges return HTTP 400. Unavailable state returns HTTP 503.

| Daily and total fields | Meaning |
| --- | --- |
| `direct_reservations`, `server_reservations` | Reservations for new provider requests, including retries and separate archive parts. A reservation can survive an interrupted or unsuccessful request. |
| `quoted_bytes`, `unpriced_reservations` | Sum of known transfer quotes and count of missing prices. A known zero quote is free. Only TwojLimit can confirm billing. |
| `server_copies_reused` | Existing server copies selected without a new provider charge. |
| `completed_jobs`, `completed_bytes` | Jobs completed that day and their combined source sizes. A multipart job counts once at its compressed or split size. Network retries and extracted sizes do not increase this total. |
| `failed_attempts` | Each transition from downloading to failed, including failed checks and interrupted direct jobs recovered as failed. Budget waits and manual pauses are excluded. |
| `bytes_at_limit` | Appears as `true` when either byte counter reaches its maximum of 9,223,372,036,854,775,807. Treat that counter as a lower bound. The reporting cap does not change spending limits. |

`daily_budget` is null when no daily cap is configured. Otherwise it reports `limit_bytes`, `used_bytes`, `remaining_bytes`, `basis` and `resets_at` for the **current** budget day. The basis is `quoted_bytes` for the Warsaw limit or `file_bytes` for the UTC limit.

With a minimum reserve, `estimated_balance_bytes` is the last local spending estimate before subtracting `minimum_balance_bytes` and the rounding margin. It is null when disabled, uninitialized or awaiting settlement review. `settlement_review_required` is true when prior reservations block all new paid requests under the reserve until you [reconcile the balance](#reconciling-the-balance).

Statistics start with v0.11.0, even with limits off. They survive job removal and follow `RETENTION_DAYS`. Older activity cannot be reconstructed. The current budget still includes earlier reservations in its ledger.

If a reservation cannot be recorded, the adapter stops before requesting a download. If a counter fails when a job finishes or recovers, the adapter logs a warning and saves the job separately. That outcome may be missing from the totals.

**`GET /api/v1/balance`** returns the standard transfer balance from TwojLimit, excluding bonus and Premium allowances. For example, 1.25 GiB returns `{"balance_bytes":1342177280,"checked_at":"2026-01-01T12:00:00Z"}`. The adapter shares successful readings for 60 seconds. An upstream failure returns HTTP 502 and starts a 10-second retry delay. A client disconnect does not start that delay. Balance polling has 32 separate request slots. Excess polls receive HTTP 429. Polling never initiates a download, changes the spending estimate or supplies cached values to download checks.

### Webhook notifications

Set `WEBHOOK_URL_FILE` to the path of a read-only secret containing the full receiver URL. Use a receiver that accepts JSON POSTs, such as n8n. Use the final URL directly because redirects are blocked. To authenticate requests, supply a separate token without the `Bearer ` prefix. TwojLimitarr sends it as `Authorization: Bearer <token>`.

For example, with both secrets mounted inside the container, add these environment settings and recreate the container. Omit the token if the URL already authenticates requests. Omit the threshold to disable balance checks for notifications.

```yaml
    environment:
      WEBHOOK_URL_FILE: /run/secrets/webhook_url
      WEBHOOK_TOKEN_FILE: /run/secrets/webhook_token
      WEBHOOK_LOW_BALANCE_GIB: "10"
```

Every event includes a UTC timestamp and a short message. Route on `event`. The message can change between versions.

| Event | When it fires | Additional fields |
| --- | --- | --- |
| `approval.required` | A new job needs approval or an interruption or failure returns a job to review. | `job_id` identifies the entry. |
| `download.failed` | A download fails, including a failure reported to Arr for recovery. An interrupted direct request that may have consumed transfer is reported on restart. Successful fallback, manual pauses and automatic budget waits stay quiet. | `job_id` matches the queue or history and logs. |
| `authentication.rejected` | TwojLimit explicitly refuses login. Check credentials and account access. | None |
| `authentication.rate_limited` | TwojLimit returns HTTP 429 on login. Wait before retrying. | None |
| `authentication.unconfirmed` | TwojLimit replies without a clear login result or a usable session token. | None |
| `balance.low` | The first valid reading at or below your threshold, including zero. A reading above the threshold or an adapter restart resets the alert. | `balance_bytes` and `threshold_bytes` |

```json
{
  "event": "balance.low",
  "timestamp": "2026-12-22T12:00:00Z",
  "message": "TwojLimit standard transfer balance is low.",
  "balance_bytes": 5368709120,
  "threshold_bytes": 10737418240
}
```

Each login alert starts a 15-minute cooldown. Calls during that cooldown stay quiet. Network outages and HTTP 5xx responses do not trigger login alerts.

With a threshold set, the adapter checks the standard TwojLimit balance at startup, every 30 minutes and after submitting a download request, even if its outcome is uncertain. These account checks can trigger a login. The adapter also uses valid readings from [reserve checks](#transfer-limits), including checks that block a download. The threshold leaves spending limits unchanged.

Delivery is best effort. The receiver has five seconds to return HTTP 2xx. The adapter logs failures and drops new events if its 32-slot queue fills. Queued events are lost on shutdown. On startup the adapter reports newly interrupted direct downloads once and sends `approval.required` when a decision is needed. Earlier failures are not replayed. A failed manual retry generates a new event. A failed low-balance notification can be sent again on the next low reading.

### Transfer and privacy settings

Add optional settings to the service environment. File size, queue size and daily byte limits default to zero (unlimited).

| Setting | Behavior |
| --- | --- |
| `MAX_FILE_BYTES` | Reject larger advertised files, multipart totals and extracted media. |
| `MAX_CONCURRENT_DOWNLOADS` | One local transfer (default) or two. Also sets the separate limit for jobs waiting on TwojLimit. Other values prevent startup. |
| `MAX_QUEUE_SIZE` | Limit active jobs, including failures waiting for manual retry. Jobs in history do not count. Duplicate grabs reuse the existing job. |
| `DAILY_TRANSFER_BYTES` | Reserve the full advertised size after the file check and login, just before requesting the download link. The ledger survives restarts and resets at midnight UTC. |
| `RETENTION_DAYS` | Defaults to 30. Hourly cleanup removes stale, unreferenced sources, archived jobs, expired discovery records and stale TVmaze title matches. Unarchived jobs keep their title matches. Set to 0 to disable cleanup. |
| `DETAILED_LOGS` | Defaults to false. Enable temporarily to include filenames and redacted provider messages. |
| `ALLOW_DOWNLOAD_DELETE` | Defaults to false. Allows the download key to remove job files when requested. Admins already have this permission. |

Free space is checked before requesting a download link. The daily budget is a conservative local estimate for this database. Failed resolutions, resumes and manual retries may each consume a full reservation. Transport retries sharing one URL use one reservation. Restoring an old backup can rewind the ledger. Other clients and provider pricing can affect your real balance.

### Polish and original titles

For library searches and RSS, TwojLimitarr searches the library title, Polish title and original title when available. It also tries Polish spellings without accents when space permits. A search for `Żółty Dom` can find `Zolty.Dom.2026.mkv`. Generic searches still use the text you enter.

Each library search uses up to four distinct queries. Each uncached query counts toward the shared limit of 60 TwojLimit searches per minute. Results are combined and duplicate files removed before pagination. If TwojLimit returns an error, the search stops and keeps any matches already found.

- **Movies** use Radarr's Polish translation and original title automatically. No TMDB credential is needed. A translation lookup failure leaves the main and original titles available. Generic movie grabs stop if the adapter cannot check the full library, including translations.
- **TV** uses titles supplied by Sonarr, including season-appropriate aliases. Some Sonarr versions omit translations. To fill gaps, supply a separate [TMDB API Read Access Token](https://developer.themoviedb.org/docs/authentication-application) through `TMDB_ACCESS_TOKEN_FILE` or `TMDB_ACCESS_TOKEN` and recreate the container. Search by TVDB ID or a title Sonarr knows.

Direct TMDB requests are off by default. When enabled, the adapter sends the selected show's TMDB ID to TMDB, checks the returned TVDB ID against Sonarr and caches verified names in memory for 24 hours. If the lookup fails or the IDs disagree, the adapter uses Sonarr's titles alone and waits a minute before trying that mapping again.

### Radarr library

Title and year searches work without Radarr access. To enable movie ID searches, add `RADARR_URL` and `RADARR_API_KEY` (or `RADARR_API_KEY_FILE`) to the container environment. Use the base URL including any reverse proxy prefix, without `/api/v3`. Recreate the container, then test the Newznab indexer again with the Movies category (2000).

TwojLimitarr looks up IMDb and TMDB IDs in your Radarr library. Unknown, conflicting or ambiguous IDs return no results. For a matched movie, it searches TwojLimit by title and year. A video filename must match a Radarr title (including the original and alternate titles) and the primary or secondary year. Titles outside the library can still use plain text search.

If the full title fails to match, TwojLimitarr also checks for the release group prefix `classicalhd-` (case-insensitive). When the remaining title and year match Radarr, the adapter moves the group to the end for movie results, queue entries and completed files. For example, `classicalhd-sintel.2010.en-720p.mkv` becomes `sintel.2010.en-720p-classicalhd.mkv`. Provider checks still use the original filename. Other prefixes stay in place.

Monitored movies qualify when missing or eligible for an enabled [quality upgrade](#quality-upgrades). Matched releases share one queue entry per TMDB ID until archived. Before spending transfer, the adapter verifies that the movie is still eligible, monitored and matches the filename.

With Radarr configured, the adapter also checks generic movie grabs when queued and again before spending transfer. If a movie has since entered the library, the same rules apply. If another job already holds its TMDB ID, Radarr is unreachable or the two library listings disagree on movie IDs, the generic job stops. Retry after Radarr finishes updating. Movies that still have no library match use the usual file-level duplicate check.

### Sonarr library

Sonarr can search and download without `SONARR_URL` or `SONARR_API_KEY`. Setting both lets TwojLimitarr read that Sonarr library, match TV searches by title or TVDB ID, and check matched episodes before downloading. It rejects unmonitored series and episodes. Episodes with files require an enabled [quality upgrade](#quality-upgrades).

For managed episodes, the filename must identify one series for that season, even in a TVDB search. The adapter checks Sonarr titles and verified translations in its cache. A known alias used for the wrong season returns no results. RSS refreshes, queue admission and the final check before spending transfer all revalidate the filename against the library.

Generic searches cannot authorize a quality upgrade. With Sonarr upgrades enabled, the adapter checks recognized episodes from plain searches, including names such as `1x02` and `S01E02v2`. A queued match stays tied to that episode even after a restart or if you turn upgrades off. The adapter rejects conflicting movie and episode matches and ambiguous multi-episode grabs for known series.

Sonarr must confirm that an episode is missing before a missing-item download can proceed. If the series listing leaves file ownership unclear, the adapter blocks upgrades for that series. Shows outside the library remain unmanaged. An unknown TVDB ID can fall back to plain search only with a title outside the library.

### RSS discovery

Configure either or both libraries. Set `RSS_ENABLED` to `"true"` and `RSS_SINCE` to a fixed start date such as `2025-01-01T00:00:00Z`, then enable RSS for the indexer. The feed skips queued items and includes monitored missing titles plus eligible [quality upgrades](#quality-upgrades) for libraries where you enabled them.

- Sonarr episodes must have aired since the cutoff.
- Radarr movies must be available in Radarr and added or released since the cutoff. Adding an older movie today makes it eligible. **If RSS is already enabled, connecting Radarr starts movie discovery with the existing cutoff.**

Discovery checks up to ten titles across both libraries every 15 minutes, with at least an hour between checks for the same title. If quality profiles are unavailable, discovery still offers confirmed missing items and reports the error in `/health`. If a library is unreachable, its results disappear until recovery. The other library can continue serving results. Send an admin-authenticated request to `/health` for episode and movie counts and the latest error.

### Media check with `ffprobe`

Every download must match the size from the search result, and a response that is an HTML page is rejected. That does not prove a video plays. Sonarr and Radarr inspect files when they import them; with Prowlarr alone nothing else does.

This optional check requires Linux Landlock ABI 4 (Linux 6.7 or newer with Landlock enabled), procfs and a container policy that permits Landlock. Startup fails if the sandbox or probe cannot start. Leave `FFPROBE_PATH` unset on unsupported hosts. The probe receives a read-only input descriptor, an empty environment and restrictions on file access and TCP.

To add a check, mount a static `ffprobe` binary for your architecture and point `FFPROBE_PATH` at it. The image does not include one. The check requires a video stream for video files, an audio stream for audio files, and a finite positive duration. It does not decode the entire file or guarantee complete playback.

```yaml
    environment:
      FFPROBE_PATH: /usr/local/bin/ffprobe
    volumes:
      - ./ffprobe:/usr/local/bin/ffprobe:ro
```

The first log line shows `media-validation=ffprobe` when the check is active.

## Troubleshooting

Start with `docker compose logs twojlimitarr` (or `docker logs twojlimitarr` for the CLI). Logs use job IDs and fixed errors by default. Detailed logging can reveal private information even after redaction. Avoid sharing raw logs.

| Problem | Check |
| --- | --- |
| Container does not start | The log names the missing setting or the folder it cannot write. Both folders must belong to the user in `user:`. |
| Arr app cannot connect | `PUBLIC_URL` must be reachable from the app, and the API key must match. The log records requests with a wrong key. |
| Search fails | Check the error category and temporarily enable detailed logging if needed. After a rejected login, TwojLimitarr waits 15 minutes before trying again. |
| Grab is rejected | Check that `DOWNLOADS_ENABLED` is `true` and search again. For library matches, verify that Sonarr or Radarr is reachable, the item is monitored and it is missing or eligible for a [quality upgrade](#quality-upgrades). |
| TwojLimit requires a server download (error 1001) | Review [server downloads](#server-downloads), enable `SERVER_DOWNLOADS_ENABLED` and recreate the container. Check the original attempt in your account before retrying. |
| Download shows as paused | Check the log for the job ID and reason. A [daily budget wait](#transfer-limits) retries at midnight in Warsaw. A pending balance increase is checked again after 30 seconds. Check the [approval queue](#approval-queue) for pending decisions. For other pauses, fix the cause and retry with the command below. |
| Import fails | Same downloads folder in both containers, same user, or a Remote Path Mapping. |

For a failed download without a pending [approval](#approval-queue), request a retry with the following command.

```sh
curl -H "X-Api-Key: $ADAPTER_API_KEY" 'http://127.0.0.1:8486/api?mode=queue&name=resume&value=<job-id>'
```

Removing an ordinary item from the Arr queue deletes it instead. Pending reviews require an admin decision.

## Updating and backups

Let downloads finish, stop the adapter and copy the whole `state` directory before upgrading. Keep the matching image version for rollback.

SQLite may need temporary files during a migration. If you use an older Compose file with `read_only: true`, copy the `tmpfs` block from the [Compose example](#docker-compose-recommended) into your service. Pulling a new image alone leaves the old mount configuration in place.

If startup fails with `disk I/O error (6410)`, check that `/tmp` is writable. The example allows up to 64 MiB. Increase it if your database needs more space.

Set `image:` to the desired version, such as `ghcr.io/cojoj/twojlimitarr:0.23.0`, then run:

```sh
docker compose pull
docker compose up -d --wait
```

`latest` follows tested releases. The `main` tag only updates during private development. To follow releases automatically, use `:latest` and configure your container manager to pull and recreate the container when the image changes.

Version 0.23.0 upgrades state to schema 11. Back up the database before startup. Check [approvals](#approval-queue) for unfinished purchases after the upgrade. A legacy retry without a known price or ordered Sonarr episode IDs needs a preview. Schema 10 recorded attempts per job. Earlier parts may have used free server copies, so even a job waiting for the daily reset can require review before a paid retry. Existing title approvals with newly discovered charge history require a fresh preview and decision. Previously purged history cannot be reconstructed. Restore the matching state backup and image to roll back.

Version 0.22.0 upgrades state to schema 10 at startup. Existing variant reviews keep their revisions and ceilings. Unfinished TVmaze jobs requiring review and episode corrections from earlier versions pause for preview and approval. Replace TVmaze resume and unversioned correction commands with [revisioned approvals](#approval-queue). Restore the matching state backup to roll back.

Version 0.21.0 adds [reviewed season packs](#reviewed-season-packs). There is no database migration from 0.20.0. Finish or remove pending variants and discard old variant tickets before rolling back. Older versions do not enforce variant approval.

Version 0.20.0 adds optional [Sonarr episode numbering correction](#sonarr-episode-numbering-correction). There is no database migration from 0.19.0. Finish or remove pending corrections before rolling back.

Version 0.19.0 adds optional [Sonarr episode title matching](#sonarr-episode-title-matching). There is no database migration from 0.18.0. Finish or remove pending matches before rolling back.

Version 0.18.0 adds optional [TVmaze season titles](#tvmaze-season-titles). Startup automatically upgrades state to schema 9 even with TVmaze disabled. The queue uses TVDB IDs to prevent duplicate episode purchases across Sonarr library rebuilds and checks existing jobs under their original keys. The adapter stores normalized TVmaze titles, season numbers, TVDB IDs and last-seen times. To roll back, restore the matching pre-upgrade state backup.

Version 0.17.0 automatically checks for finished copies across grouped hosts when both host fallback and server downloads are enabled. This adds a server listing request for grouped direct downloads. Existing selections stay pinned. There is no database migration from 0.16.0.

Version 0.16.0 automatically separates server preparation from local transfers when `SERVER_DOWNLOADS_ENABLED=true`. Review your [transfer limits](#transfer-limits) before upgrading because more jobs can be active at once. There is no database migration from 0.15.0.

Version 0.15.0 adds a settlement check to schema 8. If you use a reserve, check `settlement_review_required` in the [transfer API](#transfer-api) after upgrading. When true, [reconcile the balance](#reconciling-the-balance) before retrying paid jobs. Version 0.14.0 ignores this check. Verify outstanding charges before rolling back and restore `DAILY_TRANSFER_LIMIT_GIB` if upgrades or automatic recovery are enabled.

Version 0.12.0 upgrades the database to schema 8 at startup, even with season packs disabled. Older adapters cannot safely resume a season job. To roll back, restore the matching pre-upgrade state backup.

Version 0.10.0 upgrades the database to schema 7 even when archive extraction is off. Older versions cannot safely resume multipart jobs. Keep the pre-upgrade backup and restore it with the matching image if you roll back.

Version 0.9.0 upgrades the database to schema 6 to persist the minimum balance estimate. This migration runs even when limits are disabled. The first reserve check starts with the reported balance. Check for pending charges before upgrading and keep the pre-upgrade backup for rollback to 0.8.0 or earlier.

Version 0.6.0 upgrades the database to schema 5 to track the latest RSS results separately from their original discovery dates. This migration runs even with RSS disabled. Versions 0.3.0 through 0.5.0 use schema 4 and require the pre-upgrade backup for rollback.

Earlier versions could submit a direct request without recording a transfer attempt. During upgrade, TwojLimitarr pauses previously started direct jobs if it cannot tell whether TwojLimit charged them. Check your TwojLimit account before [retrying](#troubleshooting). Jobs that never started remain queued, and submitted server jobs resume polling.

Enabling Radarr also applies the pre-download library check to movies already in the queue. Versions before 0.4.0 cannot enforce Radarr checks.

When upgrading from 0.1.1, rotate the admin key to invalidate old result URLs that contained it, update your clients and repeat pending searches. Old tickets no longer work. New result links and tickets expire after one hour. Already queued jobs do not depend on these tickets.

To roll back, stop the container, restore the pre-upgrade copy of `state` and start the previous version. Older versions do not recognize server requests and could request a download again. Restoring a backup rewinds recorded spending and removes jobs queued after the backup.

## Capabilities and limits

- Categories: Console, Movies, Audio, PC, TV, XXX, Books and Other, inferred from filenames. Uncertain matches go to Other.
- Up to 100 results per search, cached for 60 seconds.
- One local transfer by default, optionally two at a time. The queue survives restarts, and downloads can be paused, resumed and retried. Partial downloads resume when the server supports byte ranges and the stored file validator; otherwise they may restart from the beginning.
- Audio and Books categories support generic searches; dedicated music/book search APIs and Lidarr/Readarr compatibility are not provided.
- Optional [archive extraction and multipart downloads](#archive-extraction-and-multipart-downloads) support single-media releases.
- Meant for private networks. Use HTTPS across untrusted networks. Disable proxy query logging. Client requests can include API keys, and result links carry short-lived credentials.
- `/health` reports that the service is running, not that your TwojLimit login works.

## Development and license

Read [SECURITY.md](SECURITY.md) before sharing diagnostics. See [CONTRIBUTING.md](CONTRIBUTING.md) for building, testing and releases. The code is [MIT](LICENSE). Dependencies keep their [own notices](THIRD_PARTY_NOTICES.md).

This is an independent project, not affiliated with TwojLimit, Prowlarr, Sonarr, Radarr or SABnzbd. Use your own account and files you are authorized to access.

[<img src="https://www.themoviedb.org/assets/v4/logos/v2/blue_short-8e7b30f73a4020692ccca9c88bafe5dcb6f8a62a4c6bc55cd9ba82bb2cd95f6c.svg" alt="TMDB" width="100">](https://www.themoviedb.org/)

This product uses the TMDB API but is not endorsed or certified by TMDB.
