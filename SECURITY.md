# Security

Run TwojLimitarr on a trusted host. Anyone with the adapter key can search and manage the queue. With downloads enabled, they can spend your transfer allowance. The health endpoint is unauthenticated.

- Keep port 8486 private. Use HTTPS across untrusted networks and disable URL query logging at proxies. Newznab result URLs include the adapter key.
- Prefer the `_FILE` settings with read-only secret mounts. Environment variables are visible to users who can inspect the container. Restrict access to Docker, the state directory and backups.
- Treat the state database as private. It contains search results, source URLs and download history. Logs can contain filenames and account-specific upstream messages.
- Use only a trusted, updated build of the optional media probe. It parses downloaded content.

## Reporting a problem

Use **Security → Report a vulnerability** on GitHub if available. If private reporting is unavailable, open an issue asking for a private contact channel without posting details.

Include the version, platform, impact and steps to reproduce with synthetic data. Never attach live configuration, raw logs, result links, a state database or credentials. If you exposed a credential, replace it at its source and update the affected clients.
