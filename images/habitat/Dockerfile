# The Habitat container image. Build from the repository root: make image
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
ARG COMMIT=unknown
ENV CGO_ENABLED=0
RUN go build -trimpath \
      -ldflags "-s -w -X github.com/cfsghost/habitat/internal/version.Version=${VERSION} -X github.com/cfsghost/habitat/internal/version.Commit=${COMMIT}" \
      -o /out/ ./cmd/habitatd ./cmd/helper

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/habitatd /usr/local/bin/habitatd
# The helper is copied into the data volume for Environments from here (milestone 1a.4).
COPY --from=build /out/helper /usr/local/lib/habitat/helper
VOLUME /data
ENTRYPOINT ["habitatd"]
CMD ["serve"]
