# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder
WORKDIR /src

COPY go.work go.work.sum go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/agent-hub ./cmd/agent-hub \
 && CGO_ENABLED=0 go build -trimpath -o /out/agent-node ./cmd/agent-node \
 && CGO_ENABLED=0 go build -trimpath -o /out/agent-cli ./cmd/agent-cli

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates \
      conntrack \
      nftables \
      wireguard-tools \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/agent-hub /usr/local/bin/agent-hub
COPY --from=builder /out/agent-node /usr/local/bin/agent-node
COPY --from=builder /out/agent-cli /usr/local/bin/agent-cli

RUN mkdir -p /var/lib/agent-hub
WORKDIR /var/lib/agent-hub

EXPOSE 8443 7443 443/tcp 443/udp
ENTRYPOINT ["/usr/local/bin/agent-hub"]
CMD ["serve"]
