FROM debian:bookworm-slim AS css-builder

ARG TARGETARCH

# When updating, also change the checksums below and build-tailwind.sh
ARG TAILWIND_VERSION=v4.3.5

RUN apt-get update && apt-get install -y curl && rm -rf /var/lib/apt/lists/*

WORKDIR /css

# Download the correct Tailwind CLI binary for the target architecture
RUN case ${TARGETARCH} in \
    "amd64")  TWARCH=x64; TWSUM=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc  ;; \
    "arm64")  TWARCH=arm64; TWSUM=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad  ;; \
    *)        echo "Unsupported architecture: ${TARGETARCH}" && exit 1  ;; \
    esac && \
    curl -fsSLO https://github.com/tailwindlabs/tailwindcss/releases/download/${TAILWIND_VERSION}/tailwindcss-linux-${TWARCH} && \
    echo "${TWSUM}  tailwindcss-linux-${TWARCH}" | sha256sum -c - && \
    mv tailwindcss-linux-${TWARCH} tailwindcss && \
    chmod +x tailwindcss

COPY web/static/css/input.css ./web/static/css/input.css
COPY web/templates ./web/templates
COPY tailwind.config.js ./

RUN ./tailwindcss \
    -i ./web/static/css/input.css \
    -o ./web/static/css/style.css \
    --minify

# Stage 2: Build Go binary
FROM golang:1.27-alpine AS builder

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

RUN apk add --no-cache git ca-certificates tzdata

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${BUILD_DATE}" \
    -o trove \
    ./cmd/server

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo

WORKDIR /app

COPY --from=builder /build/trove /app/trove
COPY --from=builder /build/web /app/web

COPY --from=css-builder /css/web/static/css/style.css /app/web/static/css/style.css

EXPOSE 8080

ENTRYPOINT ["/app/trove"]
