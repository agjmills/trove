#!/bin/bash
set -e

echo "Building Tailwind CSS..."

# Download and use the standalone Tailwind CLI
docker run --rm \
  -v "$(pwd):/work" \
  -w /work \
  debian:bookworm-slim \
  sh -c "apt-get update && apt-get install -y curl && \
         curl -fsSLO https://github.com/tailwindlabs/tailwindcss/releases/download/v4.3.5/tailwindcss-linux-x64 && \
         echo 'e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc  tailwindcss-linux-x64' | sha256sum -c - && \
         chmod +x tailwindcss-linux-x64 && \
         ./tailwindcss-linux-x64 -i ./web/static/css/input.css -o ./web/static/css/style.css --minify && \
         rm tailwindcss-linux-x64"

echo "✓ Tailwind CSS built successfully to web/static/css/style.css"
