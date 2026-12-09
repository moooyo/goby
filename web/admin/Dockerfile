# Standalone hardened rootless OCI image for the Goby Admin SPA.
# Build with context `web/` so `shared/` is included cleanly:
#   docker build -f web/admin/Dockerfile web/
ARG NODE_IMAGE=node:22-alpine
ARG NGINX_IMAGE=nginxinc/nginx-unprivileged:1.29-alpine

FROM ${NODE_IMAGE} AS build
WORKDIR /app
COPY shared ./shared
COPY admin/package.json admin/package-lock.json ./admin/
WORKDIR /app/admin
RUN npm ci --no-audit --no-fund
COPY admin ./
RUN GOMAXPROCS=2 npm run build

FROM ${NGINX_IMAGE} AS runtime
LABEL org.opencontainers.image.title="Goby Admin"
ENV GOBY_API_UPSTREAM=http://goby:8096 \
    NGINX_ENVSUBST_FILTER="^GOBY_API_UPSTREAM$" \
    NGINX_ENVSUBST_OUTPUT_DIR=/tmp
COPY admin/nginx.conf /etc/nginx/templates/nginx.conf.template
COPY --from=build /app/admin/dist /usr/share/nginx/html
USER 101:101
EXPOSE 8080
STOPSIGNAL SIGQUIT
CMD ["nginx", "-c", "/tmp/nginx.conf", "-g", "daemon off;"]
