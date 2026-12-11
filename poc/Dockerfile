# Throwaway image for Phase 0 experiments. Not the Habitat base image.
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git tmux python3 procps && rm -rf /var/lib/apt/lists/*
RUN useradd -m -u 1000 -s /bin/bash dev
