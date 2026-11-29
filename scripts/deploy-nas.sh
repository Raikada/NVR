#!/bin/sh
# Deploy the newest published image to the NAS and verify the version.
#
#   scripts/deploy-nas.sh [expected-version]     e.g. scripts/deploy-nas.sh v1.8.4
#
# The image must already be on GHCR: push a v* tag and wait for the
# consumer-image workflow first. Needs key-based ssh to the NAS and the
# one-time docker/install-nas-sudo-update.sh setup (see CLAUDE.md).
# Override the target with RAIKADA_NAS=user@host.
set -eu
cd "$(dirname "$0")/.."

NAS="${RAIKADA_NAS:-ethan@192.168.1.220}"
EXPECTED="${1:-$(git describe --tags --exact-match 2>/dev/null || true)}"
SSH="ssh -o BatchMode=yes -o ConnectTimeout=10 $NAS"

# The NAS deploys its root-owned copy of the compose file. If the repo's
# copy has moved on, that copy must be refreshed first (needs the NAS
# password, so it is a manual step).
if ! $SSH 'cat /usr/local/etc/raikada/docker-compose.nas.yml' | cmp -s - docker/docker-compose.nas.yml; then
  echo "docker/docker-compose.nas.yml differs from the copy on the NAS. Refresh it:" >&2
  echo "  ssh $NAS 'cat > ~/raikada/docker-compose.nas.yml' < docker/docker-compose.nas.yml" >&2
  echo "  ssh $NAS 'cat > ~/raikada/install-nas-sudo-update.sh' < docker/install-nas-sudo-update.sh" >&2
  echo "  ssh -t $NAS 'sudo sh ~/raikada/install-nas-sudo-update.sh ${NAS%%@*}'" >&2
  exit 1
fi

$SSH 'sudo -n /usr/local/bin/raikada-update'

echo "==> running version:"
sleep 5
INFO="$($SSH 'curl -sk --retry 5 --retry-delay 3 --retry-connrefused https://localhost:9997/v1/system/info')"
echo "$INFO"
if [ -n "$EXPECTED" ]; then
  case "$INFO" in
    *"\"version\":\"$EXPECTED\""*) echo "==> OK: NAS is on $EXPECTED" ;;
    *) echo "==> MISMATCH: expected $EXPECTED (has the consumer-image workflow finished?)" >&2; exit 1 ;;
  esac
fi
