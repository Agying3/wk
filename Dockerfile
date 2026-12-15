# Package the output of scripts/build-release.sh on the tdog host.
# Docker only packages precompiled artifacts.
FROM alpine:3.20
LABEL org.opencontainers.image.licenses="AGPL-3.0-only" \
      org.opencontainers.image.source="https://github.com/gao-gao-zai/wk"
RUN apk add --no-cache wget ca-certificates tzdata pass gnupg && adduser -D -u 10001 app && mkdir -p /app/auths /app/data && chown -R app:app /app
ENV WB2A_LISTEN=:7863
WORKDIR /app
COPY --chmod=0755 wb2api login /app/
COPY frontend /app/frontend
COPY --chmod=0644 source.tar.gz LICENSE NOTICE /app/
COPY LICENSES /app/LICENSES
RUN find /app/frontend /app/LICENSES -type d -exec chmod 755 {} + && find /app/frontend /app/LICENSES -type f -exec chmod 644 {} +
USER app
EXPOSE 7863
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["/app/wb2api", "-healthcheck"]
ENTRYPOINT ["/app/wb2api", "-config", "/app/config.json"]
