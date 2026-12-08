ARG BASE_IMAGE=python@sha256:e48f59cdba69a3cbd9ed2cf0f348d90d45a8d350d98134cf1070bc106ee9ed90
FROM ${BASE_IMAGE}
RUN apt-get update && apt-get install -y --no-install-recommends iproute2 nftables ca-certificates zstd curl procps && rm -rf /var/lib/apt/lists/*
WORKDIR /opt/agentbox
COPY .cache/gvisor.tar.zstd /tmp/gvisor.tar.zstd
RUN mkdir -p /opt/gvisor && tar --zstd -xf /tmp/gvisor.tar.zstd -C /opt/gvisor && rm /tmp/gvisor.tar.zstd
CMD ["sleep", "infinity"]
