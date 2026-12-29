FROM --platform=$BUILDPLATFORM alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce AS geodata

# meta-rules-dat republishes the assets of its rolling `latest` release, so the
# release-asset IDs and digests are not stable. Fetch the files by their release
# paths and verify each one against the checksum asset from the same release.
RUN set -eux; \
    mkdir /aster-config; \
    cd /aster-config; \
    for file in geoip.metadb geosite.dat geoip.dat; do \
      wget -qO "$file" "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/$file"; \
      wget -qO "/tmp/$file.sha256sum" "https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/$file.sha256sum"; \
      sha256sum -c "/tmp/$file.sha256sum"; \
    done

FROM alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce AS builder
ARG TARGETPLATFORM

COPY docker/file-name.sh /aster/file-name.sh
WORKDIR /aster
COPY bin/ bin/
RUN set -eux; \
    sed -i 's/\r$//' file-name.sh bin/version.txt; \
    FILE_NAME="$(sh file-name.sh)"; \
    test -f "bin/${FILE_NAME}.gz"; \
    mv "bin/${FILE_NAME}.gz" aster-core.gz; \
    gzip -d aster-core.gz; \
    chmod 0755 aster-core

FROM alpine:3.22@sha256:14358309a308569c32bdc37e2e0e9694be33a9d99e68afb0f5ff33cc1f695dce
LABEL org.opencontainers.image.source="https://github.com/Miku0139oao/aster-core"

RUN apk add --no-cache ca-certificates tzdata iptables

VOLUME ["/root/.config/mihomo"]

COPY --from=geodata /aster-config/ /root/.config/mihomo/
COPY --from=builder /aster/aster-core /aster-core
ENTRYPOINT ["/aster-core"]
