# Fetchbay

Fetchbay is a self-hosted search and download manager for multihosting accounts. It connects to Prowlarr, Sonarr and Radarr via Newznab and SABnzbd. Linux AMD64 and ARM64.

[Search, Accounts and Queue](docs/connectors.md) let you search TwójLimit and XT7 together in a browser. TwójLimit handles downloads and Arr requests. XT7 supports manual search only.

**Unofficial integration.** Use your own accounts for authorized files and follow each service’s terms, including [TwójLimit’s terms](https://www.twojlimit.pl/terms). Never share accounts or direct links or use them for remote uploads. Downloads can consume transfer before they finish.

## Usage

1. Save [compose.yaml](compose.yaml) in an empty directory. Use the release image or [build locally](CONTRIBUTING.md#development). Set `user` to your UID and GID (`id -u` and `id -g`).
2. Export `ADAPTER_API_KEY` and at least one account pair (`TWOJLIMIT_USERNAME` and `TWOJLIMIT_PASSWORD`, `XT7_USERNAME` and `XT7_PASSWORD`, or both pairs) or use [secret files](docs/configuration.md#credentials). Run `openssl rand -hex 32` once per key, including optional `SEARCH_API_KEY` and `DOWNLOAD_API_KEY`.
3. Keep port 8486 private. The defaults suit native apps on this host. For containers, [configure networking](docs/configuration.md#networking).

```sh
mkdir -m 700 state downloads
docker compose up -d --wait
curl -fsS http://127.0.0.1:8486/health
```

Open [Fetchbay](http://127.0.0.1:8486/) with your admin key. Test your logins under **Accounts**, then try **Search**.

For Arr with TwójLimit, pair these two clients. Only Fetchbay can download its signed results. If using one key, enter `ADAPTER_API_KEY` for both.

| Add | Settings |
| --- | --- |
| Generic Newznab indexer | URL `<PUBLIC_URL>/newznab`, API path `/api`, search key |
| SABnzbd download client | Fetchbay host, port `8486`, download key. Category `*` in Prowlarr, `tv` in Sonarr or `movies` in Radarr |

For imports, run Sonarr or Radarr as the same user, enable Completed Download Handling and share `/downloads` or configure a Remote Path Mapping. Optional [import verification](docs/operations.md#import-verification) shows which movies and episodes Arr imported and which need attention.

Downloads start disabled. Test a search and review [spending limits](docs/configuration.md#spending-limits). Set `DOWNLOADS_ENABLED: "true"` and run `docker compose up -d`. Test a download before enabling automation.

[Configuration](docs/configuration.md) · [Paused jobs](docs/operations.md#paused-jobs) · [Approvals](docs/operations.md#approval-queue) · [Transfer API](docs/operations.md#transfer-api) · [Security](SECURITY.md)

## Updating and backups

[Upgrade an existing installation](CHANGELOG.md#0290) without resetting the queue or changing your Arr configuration. Finish downloads, stop the adapter and back up the entire `state` directory. Read the [changelog](CHANGELOG.md) and [upgrade instructions](docs/operations.md#upgrades-and-rollback) before switching images.

### Reconciling the balance

If paid jobs require settlement review, [verify charges and reconcile](docs/operations.md#reconciling-the-balance) before retrying.

---

[Development](CONTRIBUTING.md) · [MIT license](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES.md)

[<img src="https://www.themoviedb.org/assets/v4/logos/v2/blue_short-8e7b30f73a4020692ccca9c88bafe5dcb6f8a62a4c6bc55cd9ba82bb2cd95f6c.svg" alt="TMDB" width="100">](https://www.themoviedb.org/)

This product uses the TMDB API but is not endorsed or certified by TMDB.
