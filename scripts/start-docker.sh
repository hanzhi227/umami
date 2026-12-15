#!/bin/sh
# Run database migrations just once per container, never on an idle wake.
# PATH is extended so check-db.js's `prisma migrate deploy` resolves the prisma
# CLI from node_modules/.bin the way `npm run` would have injected it.
set -e
export PATH="$PWD/node_modules/.bin:$PATH"

node scripts/check-db.js
node scripts/update-tracker.js

# Keep the existing direct startup for non-Railway and custom tracker deployments.
if [ -n "$RAILWAY_ENVIRONMENT_ID" ] && [ -z "${BASE_PATH:-}${TRACKER_SCRIPT_URL:-}${TRACKER_SCRIPT_NAME:-}${COLLECT_API_ENDPOINT:-}" ] && [ "${UMAMI_ALWAYS_ON:-0}" != "1" ]; then
  exec ./serve
fi

# Next's standalone server binds to $HOSTNAME. Some runtimes (e.g. Podman pods)
# overwrite it with the container hostname, which binds only to the pod IP and
# breaks localhost healthchecks, so force all interfaces here.
export HOSTNAME=0.0.0.0
exec node --optimize-for-size server.js
