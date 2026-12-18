FROM caddy:2.11.9-builder AS builder
# Plugin versions pinned for reproducibility
# Update these periodically to get security fixes and new features
# Versions last checked: December 18, 2026
COPY caddy-dns-autons /src/caddy-dns-autons
RUN xcaddy build \
    --with github.com/caddy-dns/cloudns@v1.1.0 \
    --with github.com/caddy-dns/powerdns@v1.0.2 \
    --with github.com/kumpeapps/caddy-dns-autons=/src/caddy-dns-autons \
    --with github.com/mholt/caddy-ratelimit@v0.1.0 \
    --with github.com/stardothosting/caddy-altcha@e4f123b \
    --with pkg.jsn.cam/caddy-defender=github.com/JasonLovesDoggo/caddy-defender@v0.10.0 \
    --with github.com/toowoxx/caddy2-html-injection-plugin@v0.8.0

FROM caddy:2.11.9
COPY --from=builder /usr/bin/caddy /usr/bin/caddy

# Install bash for management scripts (validate-config.sh, safe-reload.sh)
# Alpine base image only includes /bin/sh by default
RUN apk add --no-cache bash

RUN mkdir -p /sites /sites-backup /usr/local/share/caddy /usr/local/share/caddy/sites/global-assets
COPY Caddyfile /etc/caddy/Caddyfile
COPY sites/caddy.example /usr/local/share/caddy/caddy.example
COPY sites/redirect.example /usr/local/share/caddy/redirect.example
COPY sites/bot-protection.example /usr/local/share/caddy/bot-protection.example
COPY sites/altcha.example /usr/local/share/caddy/altcha.example
COPY sites/defender.example /usr/local/share/caddy/defender.example
COPY sites/_snippets.inc /usr/local/share/caddy/_snippets.inc
COPY sites/_matchers.inc /usr/local/share/caddy/_matchers.inc
COPY sites/example-with-snippets.caddy.example /usr/local/share/caddy/example-with-snippets.caddy.example
COPY sites/global-assets /usr/local/share/caddy/sites/global-assets
COPY error-pages /usr/local/share/caddy/error-pages
COPY docker-entrypoint.sh /usr/bin/docker-entrypoint.sh
COPY safe-reload.sh /usr/bin/safe-reload.sh
COPY validate-config.sh /usr/bin/validate-config.sh
RUN chmod +x /usr/bin/docker-entrypoint.sh /usr/bin/safe-reload.sh /usr/bin/validate-config.sh

ENTRYPOINT ["/usr/bin/docker-entrypoint.sh"]
CMD ["caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"]
