# TwojLimitarr

TwojLimitarr connects a [TwojLimit](https://www.twojlimit.pl) account to Prowlarr, Sonarr and Radarr. It appears to them as a Newznab indexer (search) and a SABnzbd download client (download), so they can search TwojLimit and fetch files the way they do with Usenet.

> **Unofficial integration.** TwojLimit has not endorsed this project or confirmed support for this API usage. The API can change without notice. Use your own account, only for files you have permission to access. Follow [TwojLimit’s terms](https://www.twojlimit.pl/terms). Do not share accounts or direct links, or use those links for remote uploads to other hosting services.
>
> Downloads are off by default. Adding a file can consume your transfer allowance before the download finishes. Review your balance before retrying.

It has no web interface. Use Prowlarr alone to search and download, or connect Sonarr and Radarr for library imports. Prowlarr is optional when connecting those apps directly.

## Supported architectures

| Architecture | Available |
| --- | --- |
| x86-64 (`linux/amd64`) | ✅ |
| arm64 (`linux/arm64`) | ✅ |

## Usage

### Docker Compose (recommended)

Copy [compose.yaml](compose.yaml) into an empty directory. The example assumes that the Arr apps run directly on the same host. For other setups, see [Networking](#networking).

```yaml
services:
  twojlimitarr:
    image: ghcr.io/cojoj/twojlimitarr:0.1.1
    user: "1000:1000"
    environment:
      TWOJLIMIT_USERNAME:
      TWOJLIMIT_PASSWORD:
      ADAPTER_API_KEY:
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
2. Supply `TWOJLIMIT_USERNAME`, `TWOJLIMIT_PASSWORD` and `ADAPTER_API_KEY` through your shell environment or secret manager whenever you run Compose. The blank entries pass those variables through. Generate a unique API key once and keep it for the Arr apps. Keep credentials out of the YAML and shell history.
3. Choose an image. For a published release, use its attached Compose file. If you have no registry access or the version is unreleased, [build locally](CONTRIBUTING.md#development) and change `image` to `twojlimitarr:dev`.

```sh
mkdir state downloads
docker compose up -d --wait
curl -fsS http://127.0.0.1:8486/health
```

Expect `status` to be `ok` and `downloads_enabled` to be `false`. This checks the adapter. A manual search tests the provider login.

### Networking

- **Same host** — Keep the defaults for native apps.
- **Shared Docker network** — Join the same network as the Arr containers, set `PUBLIC_URL` to `http://twojlimitarr:8486` and use `twojlimitarr` as the SABnzbd host. You can remove `ports` if you do not need access from the host.
- **Private LAN** — Replace `127.0.0.1` in both `ports` and `PUBLIC_URL` with the server’s LAN address. Restrict access to trusted clients. Never expose this port to the internet.

### Docker CLI

Use the same environment variables and network settings as above. Substitute your locally built image if needed.

```sh
mkdir state downloads
docker run -d \
  --name twojlimitarr \
  --user "$(id -u):$(id -g)" \
  -e TWOJLIMIT_USERNAME \
  -e TWOJLIMIT_PASSWORD \
  -e ADAPTER_API_KEY \
  -e PUBLIC_URL=http://127.0.0.1:8486 \
  -e DOWNLOADS_ENABLED=false \
  -v "$PWD/state:/state" \
  -v "$PWD/downloads:/downloads" \
  -p 127.0.0.1:8486:8486 \
  --restart unless-stopped \
  ghcr.io/cojoj/twojlimitarr:0.1.1
```

## Parameters

| Parameter | Function |
| --- | --- |
| `user: "1000:1000"` | User and group that own the downloaded files. Use the output of `id -u` and `id -g`. The two folders must belong to that user. |
| `TWOJLIMIT_USERNAME` | Your TwojLimit login. |
| `TWOJLIMIT_PASSWORD` | Your TwojLimit password. |
| `ADAPTER_API_KEY` | A key you choose, at least 32 characters. You paste the same key into Prowlarr, Sonarr and Radarr. `openssl rand -hex 32` makes one. |
| `PUBLIC_URL` | The address your Arr apps use to reach TwojLimitarr: `http://<this server's IP>:8486`. If they share a Docker network with it, `http://twojlimitarr:8486` also works. |
| `DOWNLOADS_ENABLED` | `false` allows searching only. Set it to `true` once searches return what you expect. |
| `./state:/state` | Queue and settings database. Keep it on a local disk, not a network share. One container per state folder. |
| `./downloads:/downloads` | Finished downloads, saved as `<category>/<job-id>/<filename>`. Use a dedicated folder, not your library. |
| `8486:8486` | Port for the Arr apps. Nothing else needs to reach it. |

## Application setup

| App | Supported features |
| --- | --- |
| Prowlarr | Search and download across all eight categories without Sonarr or Radarr. |
| Sonarr | TV searches by title, season and episode; optional TVDB lookup, library checks and missing-episode RSS. |
| Radarr | Movie searches by title and year. No IMDb/TMDB lookup or Radarr library-based RSS. |

### Prowlarr

1. **Prowlarr → Indexers → Add → Generic Newznab.** URL `<PUBLIC_URL>/newznab`, API path `/api`, API key as above. Test it; it should report eight categories.
2. **Prowlarr → Settings → Download Clients → Add → SABnzbd.** Host and port of TwojLimitarr, the same API key, category `*`.
3. Search in Prowlarr with this indexer. Downloads go to the mounted downloads folder; Prowlarr does not import them into a media library.

### Sonarr and Radarr

Sync the indexer from Prowlarr, or add a Newznab indexer directly in each app with URL `<PUBLIC_URL>/newznab` and `ADAPTER_API_KEY`. The API endpoint is `<PUBLIC_URL>/newznab/api`. Then, in each app:

- Add a SABnzbd download client pointing to TwojLimitarr's host and port, with `ADAPTER_API_KEY`, category `tv` in Sonarr or `movies` in Radarr, and tie the indexer to it.
- Enable Completed Download Handling.
- Mount the same downloads folder at `/downloads`, or add a Remote Path Mapping from `/downloads/` to where the app sees it.
- Run the app as the same user as TwojLimitarr. Downloaded files are readable by their owner only.

For either setup, start with a manual search. When the results look right, set `DOWNLOADS_ENABLED` to `"true"` and run `docker compose up -d` again. In Sonarr and Radarr, keep Automatic Search off until one manual download and import have worked.

Two rules keep this working:

- Use this download client only with this indexer, and this indexer only with this download client. The result TwojLimitarr hands out is a signed reference, not a Usenet NZB: an ordinary SABnzbd cannot use it, and TwojLimitarr cannot use ordinary NZB files.
- A failed download shows as **paused**, not failed, so the Arr app does not grab a replacement and spend more of your transfer. See [Troubleshooting](#troubleshooting).

## Optional settings

| Setting | Function |
| --- | --- |
| `DAILY_TRANSFER_LIMIT_GIB` | Limit the total transfer requested by this adapter per Warsaw calendar day. |
| `MIN_TRANSFER_REMAINING_GIB` | Keep a reserve in the standard TwojLimit balance. |
| `SONARR_URL`, `SONARR_API_KEY` | Let TwojLimitarr read your Sonarr library. Use Sonarr's address, such as `http://sonarr:8989`, and its API key. |
| `RSS_ENABLED`, `RSS_SINCE` | With Sonarr access, offer a feed of missing episodes. |
| `FFPROBE_PATH` | Check downloaded media for the expected stream type and a positive duration. |
| `TWOJLIMIT_USERNAME_FILE`, `TWOJLIMIT_PASSWORD_FILE`, `ADAPTER_API_KEY_FILE`, `SONARR_API_KEY_FILE` | Read a credential from a file inside the container, such as a Docker secret, instead of the variable. Set the variable or its `_FILE` form, not both. |
| `LISTEN_ADDR` | Listen address inside the container; defaults to `0.0.0.0:8486`. Keep the port mapping and `PUBLIC_URL` consistent with it. |
| `STATE_PATH` | Database file inside the container; defaults to `/state/adapter-go.db`. Keep its directory mounted persistently. |
| `DOWNLOAD_DIR` | Download directory inside the container; defaults to `/downloads`. Keep its mount and the Arr apps' paths consistent. |

### Transfer limits

Both limits are off by default. To enable either one, add its line under the service's `environment` in Compose. Use positive GiB amounts with up to nine decimal places. Remove the setting to disable it.

```yaml
    environment:
      DAILY_TRANSFER_LIMIT_GIB: "10"
      MIN_TRANSFER_REMAINING_GIB: "50"
```

With these settings, TwojLimitarr can request up to 10 GiB each day while keeping at least 50 GiB in reserve. It checks disk space and TwojLimit's quoted cost before asking for a download. For a nonzero charge, the reserve check reads the current standard balance, assumes the full cost comes from it and leaves an extra 0.01 GiB for rounding. This can pause a download even when Premium or bonus transfer is available. Another client spending at the same time can reduce the balance below the reserve.

- If a file fits the daily limit but exceeds today's remaining budget, it waits until midnight in Europe/Warsaw. Smaller jobs can still run. Manually pausing the waiting job cancels its automatic retry.
- If a file exceeds the entire daily limit, would use the reserve, or cannot be priced reliably, it stays paused. Check the queue message or logs, fix the cause and [retry manually](#troubleshooting).
- With either limit enabled, the adapter records each quote in the state database before requesting a download. The daily total survives restarts and job deletion. Spending outside this adapter or while both limits were off is excluded.
- An interrupted or unsuccessful request may already have consumed transfer. Its quote still counts. Check your TwojLimit account before retrying. A new download request gets a fresh quote. Retrying the same direct link uses the original reservation.

### Sonarr library and RSS

Sonarr can search and download without `SONARR_URL` or `SONARR_API_KEY`. Setting both lets TwojLimitarr read that Sonarr library, match TV searches by title or TVDB ID, and check matched episodes before downloading. It rejects those episodes if the series or episode is unmonitored or the episode already has a file, including requests for quality upgrades.

These checks apply only to results matched through the Sonarr library. Generic searches and title searches for shows outside that library do not get them. An unknown TVDB ID needs a title query to fall back to a plain search.

For a feed of newly aired missing episodes, also set `RSS_ENABLED` to `"true"` and `RSS_SINCE` to a fixed start date such as `2025-01-01T00:00:00Z`, then enable RSS for the indexer. Only monitored, missing episodes aired since that date enter the feed, so do not keep moving the date. `http://<server>:8486/health` shows whether the feed is working.

### Media check with `ffprobe`

Every download must match the size from the search result, and a response that is an HTML page is rejected. That does not prove a video plays. Sonarr and Radarr inspect files when they import them; with Prowlarr alone nothing else does.

To add a check, mount a static `ffprobe` binary for your architecture and point `FFPROBE_PATH` at it. The image does not include one. The check requires a video stream for video files, an audio stream for audio files, and a finite positive duration. It does not decode the entire file or guarantee complete playback.

```yaml
    environment:
      FFPROBE_PATH: /usr/local/bin/ffprobe
    volumes:
      - ./ffprobe:/usr/local/bin/ffprobe:ro
```

The first log line shows `media-validation=ffprobe` when the check is active.

## Troubleshooting

Start with `docker compose logs twojlimitarr` (or `docker logs twojlimitarr` for the CLI). It names each download, each failed request and the reason. Request logs omit query strings. Messages from TwojLimit are logged with links, your login and your password removed on a best-effort basis, so read a log before you share it.

| Problem | Check |
| --- | --- |
| Container does not start | The log names the missing setting or the folder it cannot write. Both folders must belong to the user in `user:`. |
| Arr app cannot connect | `PUBLIC_URL` must be reachable from the app, and the API key must match. The log records requests with a wrong key. |
| Search fails | The log shows the reason TwojLimit gave. After a rejected login, TwojLimitarr waits 15 minutes before trying again. |
| Grab is rejected | Check that `DOWNLOADS_ENABLED` is `true` and the file still exists (search again). For results matched through Sonarr, the series and episode must be monitored and the episode must have no file. |
| Download shows as paused | Check the log for the job ID and reason. A [daily budget wait](#transfer-limits) clears at midnight in Warsaw. For other pauses, fix the cause and retry with the command below. |
| Import fails | Same downloads folder in both containers, same user, or a Remote Path Mapping. |

To retry a failed download:

```sh
curl -H "X-Api-Key: $ADAPTER_API_KEY" 'http://127.0.0.1:8486/api?mode=queue&name=resume&value=<job-id>'
```

Removing the item from the Arr app's queue deletes it instead.

## Updating and backups

The transfer limits update upgrades the state database to version 3 on startup, even when both limits are off. Back up the state folder before upgrading. Older versions require the pre-upgrade backup. Restoring a backup also rolls back the recorded spending, so check the balance before resuming downloads.

Version tags such as `0.1.1` identify a specific release. Change the version in `image:`, then:

```sh
docker compose pull
docker compose up -d --wait
```

`latest` follows tested releases. The `main` tag only updates during private development. To follow releases automatically, use `:latest` and configure your container manager to pull and recreate the container when the image changes.

Before an update, let downloads finish, stop the container and copy the whole `state` folder. To roll back, stop the container, put that copy back and start the previous version. Downloads queued after the copy are lost. If you change the API key, update it in the Arr apps and search again; older search results stop working.

## Capabilities and limits

- Categories: Console, Movies, Audio, PC, TV, XXX, Books and Other, inferred from filenames. Uncertain matches go to Other.
- Up to 100 results per search, cached for 60 seconds.
- One download at a time. The queue survives restarts, and downloads can be paused, resumed and retried. Partial downloads resume when the server supports byte ranges and the stored file validator; otherwise they may restart from the beginning.
- Audio and Books categories support generic searches; dedicated music/book search APIs and Lidarr/Readarr compatibility are not provided.
- Archive extraction and multipart files are not supported.
- Meant for private networks. Use HTTPS across untrusted networks. Result links contain the API key, so a reverse proxy must not log query strings.
- `/health` reports that the service is running, not that your TwojLimit login works.

## Development and license

Read [SECURITY.md](SECURITY.md) before sharing diagnostics. See [CONTRIBUTING.md](CONTRIBUTING.md) for building, testing and releases. The code is [MIT](LICENSE). Dependencies keep their [own notices](THIRD_PARTY_NOTICES.md).

This is an independent project, not affiliated with TwojLimit, Prowlarr, Sonarr, Radarr or SABnzbd. Use your own account and files you are authorized to access.
