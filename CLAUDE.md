# CLAUDE.md

Read [`AGENTS.md`](AGENTS.md) first — its rules apply to every change here.
This file adds only what AGENTS.md does not cover: how the recorder is
deployed to the home NAS.

## Deploying to the NAS

Target: Synology NAS "Flower_Cloud", `192.168.1.220` (DSM 7.4, x86_64,
DSM UI on :5000). The recorder runs there as Docker container
`raikada-nvr` (Container Manager), UI/API on `https://192.168.1.220:9997`.

Deployment is **pull-based**: no source is copied to the NAS. A `v*` tag
makes CI publish `ghcr.io/raikada/nvr:<tag>` and `:latest`; the NAS pulls
`:latest`.

### Procedure

1. Commit to `main` and push. To ship a new version of the UI, first
   commit it in `~/projects/raikada-client`, run `make web` here, and
   commit the `internal/web/dist/` diff (see AGENTS.md §6).
2. Tag and push: `git tag vX.Y.Z && git push origin vX.Y.Z`.
3. Wait for the `consumer-image` GitHub Actions workflow to finish
   (`gh run watch`, or the Actions tab).
4. `scripts/deploy-nas.sh vX.Y.Z` — pulls, restarts onto the new image,
   prunes old images, and checks `/v1/system/info` reports that version.

Check what is running at any time:
`curl -sk https://192.168.1.220:9997/v1/system/info`

### Layout on the NAS

| Path | What |
|---|---|
| `/usr/local/bin/raikada-update` | root-owned update command (pull → `up -d` → prune) |
| `/usr/local/etc/raikada/docker-compose.nas.yml` | root-owned compose file that is actually deployed |
| `/etc/sudoers.d/raikada-deploy` | lets the NAS user run only that command without a password |
| `/volume1/docker/raikada/data` | `/data`: identity, SQLite DB, TLS — back this up |
| `/volume1/surveillance` | `/recordings`: footage |
| `~/raikada/` | staging copies of `docker-compose.nas.yml`, `update.sh`, the installer |

`~/raikada/update.sh` (from `docker/update.sh`) does the same update but
prompts for the sudo password; it is the manual fallback.

### Setting up a new computer

1. Create a key if `~/.ssh/id_ed25519` is missing, then run
   `ssh-copy-id -i ~/.ssh/id_ed25519.pub <nas-user>@192.168.1.220`
   yourself in a terminal (it asks for the NAS password).
2. Remove the previous computer's line from `~/.ssh/authorized_keys` on
   the NAS.
3. `scripts/deploy-nas.sh` should now work; nothing else is per-computer.

### Gotchas

- `scp` to the NAS fails (DSM's SFTP service is off). Copy files with
  `ssh <nas> 'cat > path' < file`.
- `docker` on the NAS needs root. Only `raikada-update` is passwordless;
  anything else (`docker ps`, `docker logs`) needs
  `ssh -t <nas> 'sudo ...'` run by a human.
- If `docker/docker-compose.nas.yml` changes, the root-owned copy must be
  refreshed by re-running `docker/install-nas-sudo-update.sh` on the NAS
  with sudo; `scripts/deploy-nas.sh` detects the drift and prints the
  commands. Re-run it too if a DSM upgrade ever drops the sudo rule.
- Never put NAS passwords, GHCR tokens, or private keys in this repo.
