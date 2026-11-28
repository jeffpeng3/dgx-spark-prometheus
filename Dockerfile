# syntax=docker/dockerfile:1

# ---- build stage ----
FROM --platform=$BUILDPLATFORM golang:1.24.5-alpine AS build

WORKDIR /src

# Only the module files first, so `go mod download` stays cached across code edits.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH=arm64

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/dgx-spark-prometheus .

# ---- runtime stage ----
# distroless/base-debian12 carries nothing but glibc (+ca-certs), which is all
# the injected nvidia-smi needs. nvidia-smi requires GLIBC_2.17 at most, so the
# host (Ubuntu 24.04, glibc 2.39) binary runs here unchanged.
FROM gcr.io/distroless/base-debian12

LABEL org.opencontainers.image.title="dgx-spark-prometheus" \
      org.opencontainers.image.description="Prometheus exporter for NVIDIA DGX Spark hardware metrics" \
      org.opencontainers.image.source="https://github.com/jeffpeng3/dgx-spark-prometheus" \
      org.opencontainers.image.licenses="BSD-3-Clause"

# NVIDIA container runtime mounts nvidia-smi and libnvidia-ml when these are set.
ENV NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=utility

COPY --from=build /out/dgx-spark-prometheus /usr/local/bin/dgx-spark-prometheus

EXPOSE 9835

# GPU metrics need nvidia-smi, network metrics need the host netns.
# See compose.yml for the required runtime flags.
ENTRYPOINT ["/usr/local/bin/dgx-spark-prometheus"]
CMD ["-listen", ":9835"]
