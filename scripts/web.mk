# The recorder's embedded browser UI and the previous built-in console.
#
# `make web` refreshes internal/web/dist/ from the Raikada client
# repository (see scripts/embed-client.sh). Commit the resulting
# internal/web/dist/ diff.
#
# `make web-legacy` builds the previous console from web/ into
# web/dist/ only. It is no longer embedded in the recorder.

web:
	scripts/embed-client.sh

WEB_RUN = docker run --rm -it \
	--network=host \
	-v $(PWD):/s -w /s/web \
	$(NODE_IMAGE)

web-legacy:
	$(eval export DOCKER_BUILDKIT=1)
	$(WEB_RUN) sh -c 'npm ci --no-audit --no-fund && npm run build'

# Linter+typecheck pass. Runs the same tsc -b that vite build runs
# but stops at the type check, so CI can fail fast on type errors
# without paying the bundle cost.
web-typecheck:
	$(WEB_RUN) sh -c 'npm ci --no-audit --no-fund && npm run typecheck'
