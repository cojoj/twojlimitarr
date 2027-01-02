# Search, Accounts and Queue

This guide covers the development build. The pinned v0.29.2 image predates the browser workspace and XT7.

## Run locally

1. Build with `docker build --build-arg VERSION=dev -t fetchbay:dev .` in the checkout. Copy [compose.yaml](../compose.yaml) into a clean directory, set its image to `fetchbay:dev` and set the service user to the owner of the state and download directories.
2. Follow [Usage](../README.md#usage) for directories and [credentials](configuration.md#credentials). Supply the admin key and either or both account pairs at runtime. Start with `docker compose up --pull never -d --wait`. Leave downloads disabled until you have checked spending limits.
3. Open [Fetchbay](http://127.0.0.1:8486/) locally. Use HTTPS for remote access. Unlock with the admin API key. The app keeps the key in memory for this tab and clears it on lock or reload. No browser session is created.

| Account | Search | Delivery |
| --- | --- | --- |
| TwójLimit (`twojlimit-default`) | Browser and Newznab, including existing Arr matching | Single-file preview in the browser, SAB submissions, existing approval and transfer limits |
| XT7 (`xt7-default`) | Manual browser or API search through the signed-in website | Search only. No queue, NZB, RSS, balance polling or purchase |

**Accounts** shows configured services. Test a login without submitting a file. TwójLimit checks its balance. XT7 checks access to its search form. Include or exclude accounts for this tab. The server reads one login per connector at startup. Restart to replace credentials and clear sessions and caches.

**Search** compares offers by filename. Equal names do not prove identical content. Each row keeps its own host, account and size. An approximate size (≈) comes from rounded website text. Search returns up to 100 rows per service before filtering. A query such as `Ranczo S01E01` requires the same normalized show title, season and episode. Use `Ranczo E01` to include unseasoned episode labels and matches in any season. For a plain keyword search, every space-separated term must appear in the filename after folding accents, case and punctuation. This filters loose suggestions, but can hide aliases. Search again with fewer terms or a different title.

Searches run independently. A failed service shows its own error. Identical requests can reuse an account’s result for one minute. An expired login, interactive check or throttle pauses XT7 requests for 15 minutes. A changed page is reported as an error. Verify access on the provider website before retrying.

**Queue** starts with **Preview cost** on a single-file offer. The maximum transfer charge can differ from file size. An unavailable cost blocks submission. **Add to queue** accepts the displayed ceiling for that file. A higher price requires review. The same file submitted through SAB shares the job. Use **Refresh** for progress and [review pending charges](operations.md#approval-queue) before approving. Packs and multipart workflows remain available through Arr.

Only the original TwójLimit account owns transfers. Without it, existing jobs remain in the database, workers stop and new tickets cannot be issued. The database does not distinguish different TwójLimit logins. Use a separate state directory for a different account.

## JSON API

Send the admin key in the `X-Api-Key` header. The workspace rejects query-string authentication and scoped Arr keys. Send JSON bodies for POST requests.

| Request | Input or result |
| --- | --- |
| `GET /api/v1/accounts` | Account IDs, capabilities and latest status |
| `POST /api/v1/accounts/test` | `{"account":"xt7-default"}` returns the tested account and status |
| `POST /api/v1/search` | `{"query":"Example","accounts":["xt7-default"]}` returns batches with account, offers and any error. Omit the list to search all searchable accounts. |
| `POST /api/v1/preview` | `{"account":"twojlimit-default","id":"<offer id>"}` returns a signed preview valid for two minutes. Search-only offers have no ID. |
| `POST /api/v1/queue` | Submit the entire preview unchanged after confirmation. Returns `job_id`. |
| `GET /api/v1/queue` | Unarchived jobs, progress and history. Use the existing [approval API](operations.md#approval-queue) for review. |

## Adding a connector

Implement a [definition and client](../internal/connector/connector.go) in `internal/connectors/<id>`. Declare the required fields, create a fresh client per account and implement Test. Add Searcher for discovery. Use [XT7](../internal/connectors/xt7/xt7.go) as a read-only example. Keep provider URLs, tokens and cookies private. Return typed errors for login, throttling or changed markup.

Register the definition in [loadAccounts](../internal/adapter/connectors.go). The resolver maps each field to an uppercase provider-prefixed environment variable or its `_FILE` form. Expose the variable names in Compose and document them. Add synthetic fixtures covering successful and empty searches, malformed responses, cancellation and expired sessions. Run the [development checks](../CONTRIBUTING.md#development).

The [registry](../internal/connector/registry.go) owns search budgets, in-flight requests, account status and the one-minute result cache. Identical filename searches can share raw hits between the workspace and Arr. Managed searches add their library scope. Callers build independent sources, matches and tickets from those hits. An account test clears its cached results.

Provider packages depend on the connector contracts and shared infrastructure. Keep Fetchbay jobs, SQLite, HTTP routes, approval rules and Arr types out of them. The [TwójLimit client](../internal/connectors/twojlimit/twojlimit.go) handles authentication, API requests, prices and delivery. The [adapter](../internal/adapter/connectors.go) maps stored sources to that protocol. See [the registration tests](../internal/adapter/connectors_test.go) for a third service with one credential and a custom download host policy.

The registry discovers optional capabilities through Go interfaces. Adding a downloader alone cannot enable payment. The TwójLimit bridge shares its existing client with the worker. A second paying account will need explicit ownership of stored sources, jobs and spending records first.
