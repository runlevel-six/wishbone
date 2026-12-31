# Extraction sidecar: a thin HTTP shim over get-product-name (MIT), recorded in
# the repository NOTICE file.
FROM node:22-alpine AS build

# Node bundles Google's brotli decoder, and 22.x before 22.23.4 has the
# out-of-bounds write from CVE-2026-111497. fetch() decodes brotli on its own,
# and this sidecar fetches pages we don't control. The floating tag picks up
# fixes on rebuild; this check stops a stale cached base from shipping the bug.
RUN node -e 'const [a,b,c]=process.versions.node.split(".").map(Number); \
      if (a===22 && (b<23 || (b===23 && c<4))) { \
        console.error("node " + process.versions.node + " predates the CVE-2026-111497 fix (22.23.4)"); \
        process.exit(1); }'

WORKDIR /app

COPY package.json ./
RUN npm install --omit=dev --no-audit --no-fund

# package.json overrides two transitive dependencies past what their parents
# declare (see ../README.md), and with no lockfile a rebuild can resolve new
# versions. The server starts even when the library is broken, so the build has
# to be what notices.
COPY server.js server.test.js ./
RUN npm test

FROM node:22-alpine

# Take Alpine's current fixes rather than the ones the base image was built
# with, and fail if that still leaves busybox older than 1.38.0-r12
# (CVE-2026-124747, CVE-2026-38753).
RUN apk upgrade --no-cache \
      && apk add --no-cache 'busybox>=1.38.0-r12'

# Nothing here installs packages at run time, and npm bundles its own copy of
# cross-spawn. The check fails the build if a base image update moves it.
RUN rm -rf /usr/local/lib/node_modules /opt/yarn-* \
      /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack \
      /usr/local/bin/yarn /usr/local/bin/yarnpkg \
      && test -z "$(find / -xdev -type d -name cross-spawn)"

WORKDIR /app

COPY --from=build /app/node_modules ./node_modules
COPY package.json server.js ./

ENV HOST=127.0.0.1
ENV PORT=8081
EXPOSE 8081
USER node

CMD ["node", "server.js"]
