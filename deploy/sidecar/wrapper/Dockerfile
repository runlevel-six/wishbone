# Extraction sidecar: a thin HTTP shim over get-product-name (MIT), recorded in
# the repository NOTICE file.
FROM node:22-alpine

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

COPY server.js ./

ENV HOST=127.0.0.1
ENV PORT=8081
EXPOSE 8081
USER node

CMD ["node", "server.js"]
