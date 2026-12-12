# Running the Cloudflare Tunnel as a system service

The compose `cloudflared` service runs under rootless Docker, which lives in
your login's `user.slice`. On a shared or provider-throttled host, another
tenant can exhaust that slice's memory; reclaim then stalls the tunnel's QUIC
keepalives, Cloudflare loses its connector, and viewers get `502` — even
though MMP is fine. A systemd *system* service runs in `system.slice`, which
is not part of that budget, so the tunnel keeps its connection.

This requires root on the host. On a host without root — a shared seedbox with
rootless Docker, say — use the user-space unit in
[`deploy/user/`](../user/README.md) instead; it cannot leave `user.slice`, but
it does drop Docker's overhead from it.

These files run the tunnel as a system service instead of a container:

- `cloudflared.service` — the unit
- `tunnel.env.example` — the token file template

## 1. Install the cloudflared binary

Install it to `/usr/local/bin/cloudflared` (the unit's `ExecStart`). Either
use Cloudflare's package for your distro, or download the static binary from
<https://github.com/cloudflare/cloudflared/releases> and:

```
install -m 0755 cloudflared-linux-amd64 /usr/local/bin/cloudflared
```

## 2. Create a service user and the token file

```
useradd --system --no-create-home --shell /usr/sbin/nologin cloudflared
install -d -m 0755 /etc/cloudflared
install -m 0600 -o root -g root tunnel.env.example /etc/cloudflared/tunnel.env
```

Edit `/etc/cloudflared/tunnel.env` and set the token from the Cloudflare
dashboard (Zero Trust → Networks → Tunnels → your tunnel). Leave it `0600`,
owned by root; systemd reads it as root before dropping to `cloudflared`.

## 3. Install and start the unit

```
install -m 0644 cloudflared.service /etc/systemd/system/cloudflared.service
systemctl daemon-reload
systemctl enable --now cloudflared
systemctl status cloudflared        # should show "Registered tunnel connection"
journalctl -u cloudflared -f
```

## 4. Point the tunnel and MMP at each other

A host process cannot resolve the compose DNS names (`mmp`, `gluetun`), so it
reaches MMP through the port the stack already publishes on the host.

1. **Cloudflare dashboard → Public Hostname:** set the service URL to
   `http://127.0.0.1:8080`. (The compose service's `http://mmp:8080` /
   `http://gluetun:8080` only resolves inside the Docker network.)
2. **`.env`:** set `MMP_HTTP_TRUSTED_PROXIES` to the backend network's
   gateway, which is the address MMP now sees the tunnel connect from:
   - `MMP_HTTP_TRUSTED_PROXIES=172.28.0.1` with `docker-compose.yml`
   - `MMP_HTTP_TRUSTED_PROXIES=172.29.0.1` with `docker-compose.vpn.yml`

   Recreate the stack so MMP picks it up (`docker compose up -d mmp`, or
   `--force-recreate mmp` with the VPN file). `X-Forwarded-For` still carries
   the real client address, so the dashboard keeps showing real viewers.

## 5. Stop the container tunnel

Run one connector stack, not two. If the tunnel was started with the
`tunnel` profile, remove its container:

```
docker compose --profile tunnel rm -sf cloudflared
```

(add `-f docker-compose.vpn.yml` if that is the file you run). Then clear
`COMPOSE_PROFILES=tunnel` and `CLOUDFLARE_TUNNEL_TOKEN` from `.env` so a
later `docker compose up -d` does not start it again; the service is
profile-gated and stays down without them.

## Notes

- `MMP_HTTP_BIND=127.0.0.1` (behind any proxy) or blank (published on every
  interface) both expose `127.0.0.1:8080` locally, so the unit works with
  either. If you changed `MMP_HTTP_PORT`, use that port in step 4.1.
- To confirm the isolation on a live host, compare the two slices:
  `systemctl status system.slice --no-pager` (where cloudflared now runs)
  versus `systemctl status user.slice --no-pager` (the shared tenant budget).
