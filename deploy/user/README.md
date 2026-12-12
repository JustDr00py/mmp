# Running the Cloudflare Tunnel as a user service

Use this on hosts where you have no root — for example a shared seedbox that
gives you rootless Docker but no `sudo`. Unlike [`deploy/systemd/`](../systemd/README.md),
which installs a *system* service, this unit runs under your own systemd user
manager.

Scope and limits:

- It still runs inside your `user.slice`, so it does **not** escape a shared
  host's per-slice memory budget. It only removes Docker's overhead
  (`dockerd`/`containerd` shims and the container) from that slice.
- It survives logout only if lingering is enabled for your account
  (`loginctl enable-linger "$USER"`). Hosts that already keep rootless Docker
  running across logins have this on. Some shared providers deny the command;
  if it fails, the unit starts at login rather than at boot.

## 1. Install the binary

```
mkdir -p ~/bin
curl -fsSL -o ~/bin/cloudflared \
  https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64
chmod 0755 ~/bin/cloudflared
~/bin/cloudflared --version
```

## 2. Create the token file

```
install -d -m 0700 ~/.config/cloudflared
install -m 0600 tunnel.env.example ~/.config/cloudflared/tunnel.env
```

Edit `~/.config/cloudflared/tunnel.env` and set `TUNNEL_TOKEN` from the
Cloudflare dashboard (Zero Trust → Networks → Tunnels → your tunnel). Keep the
file `0600`.

## 3. Install and enable the unit

```
install -d -m 0755 ~/.config/systemd/user
install -m 0644 cloudflared.service ~/.config/systemd/user/cloudflared.service
systemctl --user daemon-reload
systemctl --user enable cloudflared
```

`enable` alone does not start it; start it at cutover (step 5) so you don't
briefly run two connectors against a backend one of them can't reach.

## 4. (If needed) enable lingering

```
loginctl enable-linger "$USER"
```

On a host that already keeps rootless Docker running after you log out, this
is usually already enabled for you.

## 5. Cut over

1. **Cloudflare dashboard → Public Hostname:** set the service URL to
   `http://127.0.0.1:8080`. A host-side process can't resolve the compose
   names (`mmp`, `gluetun`), and the stack already publishes MMP on
   `127.0.0.1:8080`.
2. Start the unit and confirm it registers:
   ```
   systemctl --user start cloudflared
   journalctl --user -u cloudflared -f     # look for "Registered tunnel connection"
   ```
3. **`.env`:** set `MMP_HTTP_TRUSTED_PROXIES` to the address MMP sees tunnel
   traffic come from. With rootless Docker this is normally the backend
   gateway — `172.28.0.1` for `docker-compose.yml`, `172.29.0.1` for
   `docker-compose.vpn.yml` — but confirm from MMP's request log, since
   rootless port-forwarding can vary. Recreate MMP so it reads the value.
4. Stop the container tunnel — run one connector, not two:
   ```
   docker compose --profile tunnel rm -sf cloudflared
   ```
   (add `-f docker-compose.vpn.yml` if that is the file you run), then clear
   `COMPOSE_PROFILES=tunnel` and `CLOUDFLARE_TUNNEL_TOKEN` from `.env`.

## Notes

- If `MMP_HTTP_PORT` isn't 8080, use that port in step 5.1.
- `systemctl --user status cloudflared` and `journalctl --user -u cloudflared`
  are your troubleshooting entry points; the token never needs to go on the
  command line. Some shared hosts don't capture the per-user journal and show
  `No entries` — use `systemctl --user status cloudflared` to confirm the
  connector is running instead.
- `MMP_HTTP_BIND=127.0.0.1` (behind a proxy) or blank (published on every
  interface) both expose `127.0.0.1:8080`, so the unit works with either.
