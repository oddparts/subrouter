# Docker

The image runs as UID 65532 by default on a read-only root filesystem. The Compose launcher uses the invoking non-root UID so private host secret and state files stay readable without broader permissions. Compose binds the proxy to loopback, caps it at 256 MiB and 256 processes, limits the Go heap to 192 MiB for native and WebSocket buffers, drops Linux capabilities, and mounts control credentials as files under `/run/secrets`.

The standalone image listens on the container interface and requires proxy, admin, and account-import secrets at `/run/secrets`. It exits before listening when any secret is absent, so a published port cannot expose an unauthenticated control plane. Compose mounts the required secrets and publishes only to host loopback by default.

Create control credentials and start the container:

```bash
./deploy/docker/init-secrets.sh
./deploy/docker/compose.sh local up --build -d
```

Import Codex or Claude credentials through the authenticated `GET` and `POST /_subrouter/account-import` flow. The container never needs SSH access or a host credential directory mount.

Use `compose.sh` so the container UID matches the owner of the `0600` secret files and `0700` state directories. To bind another private interface, set `SUBROUTER_BIND_IP` for the launcher. Do not bind a public address without a network firewall.
