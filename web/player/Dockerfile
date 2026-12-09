# Standalone hardened rootless OCI image for the Goby Consumer Player SPA.
# Build with context `web/` so `shared/` is included cleanly:
#   docker build -f web/player/Dockerfile web/
ARG NODE_IMAGE=node:22-alpine
ARG NGINX_IMAGE=nginxinc/nginx-unprivileged:1.29-alpine

FROM ${NODE_IMAGE} AS build
WORKDIR /app
COPY shared ./shared
COPY player/package.json player/package-lock.json ./player/
WORKDIR /app/player
RUN npm ci --no-audit --no-fund
COPY player ./
RUN GOMAXPROCS=2 npm run build

FROM ${NGINX_IMAGE} AS runtime
LABEL org.opencontainers.image.title="Goby Player"
ENV GOBY_API_UPSTREAM=http://goby:8096 \
    NGINX_ENVSUBST_FILTER="^GOBY_API_UPSTREAM$" \
    NGINX_ENVSUBST_OUTPUT_DIR=/tmp
COPY player/nginx.conf /etc/nginx/templates/nginx.conf.template
COPY --from=build /app/player/dist /usr/share/nginx/html
COPY --from=build /app/player/THIRD-PARTY.md /usr/share/doc/goby-player/THIRD-PARTY.md
USER 101:101
EXPOSE 8080
STOPSIGNAL SIGQUIT
CMD ["nginx", "-c", "/tmp/nginx.conf", "-g", "daemon off;"]
