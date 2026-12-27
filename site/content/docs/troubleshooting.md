---
title: Troubleshooting
weight: 9
---

## Can't log in / session expires immediately

**Symptoms:** Login redirects back to the login page, or session cookies aren't set.

**Cause:** Running `ENV=production` without HTTPS. Production mode sets `Secure` on session cookies — browsers won't send them over plain HTTP.

**Fix:** Serve Trove over HTTPS, normally through a [reverse proxy]({{< ref "install" >}}). For local testing, use `ENV=development` instead.

## "Too many requests" when logging in

**Cause:** Each client can make 5 attempts per 15 minutes. If other people are blocked too, Trove sees all requests as coming from your reverse proxy.

**Fix:** Set `TRUSTED_PROXY_CIDRS` to your proxy's Docker network subnet, and make sure the proxy sets `X-Forwarded-For`:

```bash
TRUSTED_PROXY_CIDRS=172.18.0.0/16
```

Find the subnet with:

```bash
docker network inspect <network_name> | grep Subnet
```

## "Forbidden" when submitting forms

**Symptoms:** Forms fail with a 403 error; settings changes don't go through.

**Cause:** CSRF protection compares the browser's `Origin` with the `Host` that Trove receives, and your reverse proxy changes the host.

**Fix:** Pass the original host on, e.g. `proxy_set_header Host $host;` in Nginx or `ProxyPreserveHost On` in Apache.

## Files won't upload

**Cause:** Usually one of:

- `MAX_UPLOAD_SIZE` is smaller than the file
- Your reverse proxy has a body size limit
- The `/tmp` volume isn't mounted (scratch-based Docker image has no `/tmp` by default)

**Fix:**

```bash
# Increase the limit in .env
MAX_UPLOAD_SIZE=10G
```

For Nginx, also set:
```nginx
client_max_body_size 0;
proxy_request_buffering off;
```

For Docker, ensure `/tmp` is mounted:
```yaml
volumes:
  - ./data:/app/data
  - /tmp
```

## Permission denied on data directory

```bash
chmod 755 ./data
```

## Database connection failed

Check that `DB_HOST`, `DB_NAME`, `DB_USER`, and `DB_PASSWORD` in `.env` match your database configuration. For Docker Compose, `DB_HOST` should be the service name (e.g. `postgres`), not `localhost`.

## Port already in use

Change `TROVE_PORT` in `.env` to a free port and restart.

## Share links return 404

The share has likely been revoked, expired, or hit its download limit. Check **Settings → Shares** to confirm.
