# Security

Keep port 8486 private. Use HTTPS across untrusted networks and disable proxy logging of query strings and authentication headers. Arr clients can put API keys in URLs.

- Open the [browser workspace](docs/connectors.md) only on loopback or over HTTPS. Anyone with the admin key can approve spending. Lock the tab before leaving the device.
- Give clients [separate keys](docs/configuration.md#credentials). The download key can manage all jobs and spend transfer. Categories only filter results. Signed links allow one reference for one hour. Submitting it still requires a download or admin key.
- Restrict access to Docker, state, logs and backups. Container inspection can reveal environment variables. State includes the signing key, source URLs, spending ledger and download history. Retention leaves backups untouched.
- Trust the webhook receiver with job IDs, failure reasons, login alerts and any enabled balance readings. Protect webhook URLs and tokens.
- Keep ffprobe updated and mounted read-only. Its Linux sandbox limits filesystem access and TCP.

The adapter allows 32 concurrent API requests, 60 uncached account searches and connection tests combined per minute and 20 failed authentications per minute per peer. Clients behind a proxy share its allowance.

## Reporting a problem

Use **Security → Report a vulnerability** on GitHub. If unavailable, open an issue requesting a private contact channel without posting details.

Privately include the version, platform, impact and steps to reproduce with synthetic data. Never attach live configuration, raw logs, result links, state or credentials. Rotate exposed credentials and update affected clients.
