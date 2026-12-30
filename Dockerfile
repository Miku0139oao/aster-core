# Packages a prebuilt binary from bin/; it does not compile anything.
# docker/Dockerfile.release builds the same image from a published release.

FROM --platform=$BUILDPLATFORM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS geodata
# All optional, see docker/fetch-geodata.sh.
ARG GEODATA_BASE
ARG GEODATA_SHA256_GEOIP_METADB
ARG GEODATA_SHA256_GEOSITE_DAT
ARG GEODATA_SHA256_GEOIP_DAT

COPY docker/fetch-geodata.sh /aster/fetch-geodata.sh
RUN set -eux; \
    sed -i 's/\r$//' /aster/fetch-geodata.sh; \
    sh /aster/fetch-geodata.sh /geodata

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS builder
ARG TARGETPLATFORM

WORKDIR /aster
COPY docker/file-name.sh docker/entrypoint.sh ./
COPY bin/ bin/
RUN set -eux; \
    sed -i 's/\r$//' file-name.sh entrypoint.sh bin/version.txt; \
    FILE_NAME="$(sh file-name.sh)"; \
    test -f "bin/${FILE_NAME}.gz"; \
    mv "bin/${FILE_NAME}.gz" aster-core.gz; \
    gzip -d aster-core.gz; \
    chmod 0755 aster-core entrypoint.sh

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
LABEL org.opencontainers.image.source="https://github.com/Miku0139oao/aster-core"

RUN apk add --no-cache ca-certificates tzdata iptables

VOLUME ["/root/.config/mihomo"]

# The entrypoint copies these into the volume when they are missing there.
COPY --from=geodata /geodata/ /usr/share/aster-core/geodata/
COPY --from=builder /aster/entrypoint.sh /entrypoint.sh
COPY --from=builder /aster/aster-core /aster-core
ENTRYPOINT ["/entrypoint.sh"]
