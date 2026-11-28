# Security

Please report vulnerabilities privately via GitHub's "Report a vulnerability" (Security tab) rather than in public issues.

Design notes:
- Agents block private, loopback, link-local and reserved addresses unless explicitly allowed, which prevents SSRF from shared agents. The check runs on the resolved IP at connect time, so it also covers DNS rebinding and redirects.
- Secret header values are encrypted at rest with AES-256-GCM (`SIGNAL_SECRET_KEY`) and never rendered back to the browser. Agents receive plaintext over TLS, so only run checks with secrets on agents you trust.
- Agent and session tokens are stored as SHA-256 hashes. Passwords use bcrypt.
- Browser requests are protected against CSRF (`Sec-Fetch-Site`/`Origin` checks) and a strict CSP.
