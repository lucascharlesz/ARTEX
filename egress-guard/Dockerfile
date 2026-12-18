# egress-guard: DNS-driven egress allowlist for the ARTEX network.
# Runs in the host network namespace (network_mode: host) with NET_ADMIN to manage
# an ipset + iptables rules in the DOCKER-USER chain. See README.md.
# Alpine 3.25 is a supported branch (end of life 2028-11-01) and is pinned by digest.
# Packages are pinned exactly. Alpine keeps only the newest revision of a package, so a
# security update makes this build fail until the pins are bumped on purpose.
FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache \
    dnsmasq=2.93-r0 \
    iptables=1.8.13-r0 \
    ipset=7.24-r0 \
    bash=5.3.9-r2 \
    tini=0.19.0-r3
COPY entrypoint.sh /usr/local/bin/egress-guard
RUN chmod +x /usr/local/bin/egress-guard
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/egress-guard"]
