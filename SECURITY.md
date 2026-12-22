# Security

Run TwojLimitarr on a trusted host. Keep `ADAPTER_API_KEY` for administration. Give the Newznab indexer `SEARCH_API_KEY` and the SABnzbd client `DOWNLOAD_API_KEY`. The download key can manage all jobs and spend your transfer allowance when downloads are enabled. File deletion by that key requires explicit opt-in. Categories filter results but provide no authorization boundary.

Anonymous `/health` reports only `ok` or `degraded`. Send the admin key as `X-Api-Key` for details. The adapter limits concurrent API requests to 32, uncached provider searches to 60 per minute and failed authentication to 20 per minute per socket peer. Clients sharing a proxy share its failure allowance. Avoid logging query strings or authentication headers at any proxy.

- Keep port 8486 private. Use HTTPS across untrusted networks and disable URL query logging at proxies. Arr clients can send API keys in query parameters. Result links grant access to one signed reference for one hour. Submitting that reference still requires a download or admin key. Rotate the admin key after upgrading from versions that embedded it in links.
- Prefer the `_FILE` settings with read-only secret mounts. Environment variables are visible to users who can inspect the container. Restrict access to Docker, the state directory and backups.
- Treat webhook URLs and bearer tokens as secrets. Use HTTPS across untrusted networks. Only configure a receiver you trust with job IDs, failure reasons, login alerts and any enabled balance readings. Restrict access to its request logs and stored payloads. Webhooks omit filenames, download links and account credentials, even with detailed logging enabled.
- Treat the state database as private. It contains the instance signing secret, search results, source URLs, spending ledger and download history. Restrict its backups too. Retention does not purge backups, unarchived jobs or media files. Detailed logging can reveal filenames and account-specific upstream messages.
- Use only a trusted, updated build of the optional media probe. It parses downloaded content. Keep its binary read-only. The Linux probe sandbox limits filesystem access and TCP. It is not a virtual machine.

## Reporting a problem

Use **Security → Report a vulnerability** on GitHub if available. If private reporting is unavailable, open an issue asking for a private contact channel without posting details.

Include the version, platform, impact and steps to reproduce with synthetic data. Never attach live configuration, raw logs, result links, a state database or credentials. If you exposed a credential, replace it at its source and update the affected clients.
