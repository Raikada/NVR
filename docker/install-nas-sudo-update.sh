#!/bin/sh
# One-time setup on the Synology NAS: lets one user run the NVR update
# (pull -> up -d -> prune) with `sudo -n`, i.e. without a password, so a
# deploy can be driven end to end over key-based ssh.
#
# What it installs (all root-owned, none writable by the deploy user —
# that is the point: a user-writable script or compose file behind a
# NOPASSWD rule would be a root shell for anyone holding the ssh key):
#   /usr/local/etc/raikada/docker-compose.nas.yml   copy of the file next to this script
#   /usr/local/bin/raikada-update                   the only command the rule allows
#   /etc/sudoers.d/raikada-deploy                   <user> NOPASSWD: that command, no arguments
#
# Run on the NAS, from the directory holding docker-compose.nas.yml:
#   sudo sh install-nas-sudo-update.sh <nas-user>
# Re-run it whenever docker-compose.nas.yml changes (the root-owned copy
# is what gets deployed). Undo with:
#   sudo rm /etc/sudoers.d/raikada-deploy /usr/local/bin/raikada-update
#   sudo rm -r /usr/local/etc/raikada
set -eu

[ "$(id -u)" = 0 ] || { echo "run with sudo" >&2; exit 1; }
DEPLOY_USER="${1:-${SUDO_USER:-}}"
[ -n "$DEPLOY_USER" ] && [ "$DEPLOY_USER" != root ] || { echo "usage: sudo sh $0 <nas-user>" >&2; exit 1; }
id "$DEPLOY_USER" >/dev/null

PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
SRC="$(cd "$(dirname "$0")" && pwd)/docker-compose.nas.yml"
[ -f "$SRC" ] || { echo "missing $SRC" >&2; exit 1; }

CONF_DIR=/usr/local/etc/raikada
CMD=/usr/local/bin/raikada-update
RULE=/etc/sudoers.d/raikada-deploy

# Keep the compose project the running container already belongs to, so
# `up -d` updates it in place instead of colliding on container_name.
PROJECT="$(docker inspect raikada-nvr \
  --format '{{index .Config.Labels "com.docker.compose.project"}}' 2>/dev/null || true)"
[ -n "$PROJECT" ] || PROJECT=raikada
echo "==> compose project: $PROJECT"
echo "==> container currently started from: $(docker inspect raikada-nvr \
  --format '{{index .Config.Labels "com.docker.compose.project.config_files"}}' 2>/dev/null || echo unknown)"

mkdir -p "$CONF_DIR"
cp "$SRC" "$CONF_DIR/docker-compose.nas.yml"
chown -R root:root "$CONF_DIR"
chmod 755 "$CONF_DIR"
chmod 644 "$CONF_DIR/docker-compose.nas.yml"

cat > "$CMD" <<EOF
#!/bin/sh
# Installed by install-nas-sudo-update.sh — root-owned on purpose.
set -eu
PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin
COMPOSE="docker compose -p $PROJECT -f $CONF_DIR/docker-compose.nas.yml"
echo "==> pulling newest image"
\$COMPOSE pull
echo "==> restarting onto it"
\$COMPOSE up -d
echo "==> pruning superseded images"
docker image prune -f >/dev/null
EOF
chown root:root "$CMD"
chmod 755 "$CMD"

# The trailing "" means: this exact command, no arguments.
umask 227
printf '%s ALL=(root) NOPASSWD: %s ""\n' "$DEPLOY_USER" "$CMD" > "$RULE"
chown root:root "$RULE"
chmod 440 "$RULE"

# DSM ships no visudo; a broken drop-in can lock sudo. Check that sudo
# still parses and that the rule is visible, else roll the rule back.
if ! sudo -n -l -U "$DEPLOY_USER" 2>&1 | grep -q "NOPASSWD: $CMD"; then
  rm -f "$RULE"
  echo "sudo did not accept the rule; removed $RULE (nothing else to undo: $CMD, $CONF_DIR)" >&2
  exit 1
fi
echo "==> installed. $DEPLOY_USER can now run: sudo -n $CMD"
