# One image with every Go binary (cmd/*); docker-compose picks the command.
FROM golang:1.22-bookworm AS build
WORKDIR /src
ENV CGO_ENABLED=1 GOFLAGS=-mod=mod
COPY go.mod go.sum* ./
RUN go mod download || true
COPY . .
# go mod tidy resolves/records go.sum when the repo was committed without it
RUN go mod tidy && go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates wget \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /usr/local/bin/
COPY scenarios /app/scenarios
WORKDIR /app
