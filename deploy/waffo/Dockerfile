FROM node:24-alpine
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts --no-audit --no-fund && mkdir -p /run/waffo && chown node:node /run/waffo
COPY merchant.mjs server.mjs ./
USER node
CMD ["node", "server.mjs"]
