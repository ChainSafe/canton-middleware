# Canton open-source daemon for the local devstack and the e2e suite.
# Pinned by digest (amd64 and arm64): the tag moves, and the compose healthcheck
# depends on the jq version this base ships.
FROM azul/zulu-openjdk-debian:17@sha256:ff262bbacac82271eaaf494ab0006a89694f39d6c3ad1a694d5121908ed61fd6

ARG CANTON_VERSION=3.4.8
ARG CANTON_SHA256=70fe9d28089955b4d2bec1bfdc068493263db13c21de4dde0096cc8a7b3d0915
ARG GRPCURL_VERSION=1.8.7

# curl, jq and grpcurl are used by the compose healthcheck.
RUN export DEBIAN_FRONTEND=noninteractive \
  && apt-get update \
  && apt-get install --no-install-recommends -y ca-certificates curl jq \
  && rm -rf /var/lib/apt/lists/* \
  && case "$(dpkg --print-architecture)" in \
       amd64) arch=x86_64 ;; \
       arm64) arch=arm64 ;; \
       *) echo "unsupported architecture" >&2; exit 1 ;; \
     esac \
  && cd /tmp \
  && base="https://github.com/fullstorydev/grpcurl/releases/download/v${GRPCURL_VERSION}" \
  && curl -fsSLO "${base}/grpcurl_${GRPCURL_VERSION}_linux_${arch}.tar.gz" \
  && curl -fsSLO "${base}/grpcurl_${GRPCURL_VERSION}_checksums.txt" \
  && sha256sum --check --ignore-missing "grpcurl_${GRPCURL_VERSION}_checksums.txt" \
  && tar -xzf "grpcurl_${GRPCURL_VERSION}_linux_${arch}.tar.gz" -C /usr/local/bin grpcurl \
  && rm grpcurl_*

WORKDIR /canton

# Only the launcher, the fat jar and the example topology are needed.
RUN curl -fsSL -o /tmp/canton.tar.gz \
    "https://github.com/digital-asset/canton/releases/download/v${CANTON_VERSION}/canton-open-source-${CANTON_VERSION}.tar.gz" \
  && echo "${CANTON_SHA256}  /tmp/canton.tar.gz" | sha256sum --check - \
  && tar -xzf /tmp/canton.tar.gz --strip-components=1 \
       "canton-open-source-${CANTON_VERSION}/bin/canton" \
       "canton-open-source-${CANTON_VERSION}/lib/canton-open-source-${CANTON_VERSION}.jar" \
       "canton-open-source-${CANTON_VERSION}/examples/01-simple-topology/simple-topology.conf" \
  && mv examples/01-simple-topology/simple-topology.conf . \
  && rm -rf examples /tmp/canton.tar.gz

# Start the example topology once so the console's Scala is compiled at build time.
RUN bin/canton --config simple-topology.conf --no-tty < /dev/null && rm -rf log

ENTRYPOINT ["bin/canton"]
