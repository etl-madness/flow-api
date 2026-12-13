# syntax=docker/dockerfile:1

# Stage 1: Build go-flowAPI binary
FROM golang:1.26-alpine AS builder

ENV GOTOOLCHAIN=auto
RUN apk add --no-cache git ca-certificates

WORKDIR /src/go-flowAPI
COPY go.mod go.sum ./
RUN go mod download

# Copy go-flowAPI source and compile static binary
COPY . .
ARG FLOW_EXTRA_LDFLAGS=""
RUN EXTRA_LDFLAGS="${FLOW_EXTRA_LDFLAGS}" \
    && case "$EXTRA_LDFLAGS" in \
         \'*\') EXTRA_LDFLAGS="${EXTRA_LDFLAGS#\'}"; EXTRA_LDFLAGS="${EXTRA_LDFLAGS%\'}" ;; \
         \"*\") EXTRA_LDFLAGS="${EXTRA_LDFLAGS#\"}"; EXTRA_LDFLAGS="${EXTRA_LDFLAGS%\"}" ;; \
       esac \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w ${EXTRA_LDFLAGS}" -o /out/go-flowAPI .

# Stage 2: Runtime image with .NET SDK and PowerShell
FROM mcr.microsoft.com/dotnet/sdk:10.0-alpine3.24

RUN apk add --no-cache ca-certificates tzdata sqlite wget krb5 krb5-libs \
    && mkdir -p /app /data /krb5cache /opt/dotnet-tools /var/lib/go-flow-api/jobs \
    && chmod 1777 /data /var/lib/go-flow-api /var/lib/go-flow-api/jobs

RUN DOTNET_SKIP_FIRST_TIME_EXPERIENCE=1 \
    DOTNET_NOLOGO=1 \
    DOTNET_CLI_TELEMETRY_OPTOUT=1 \
    dotnet tool install --tool-path /opt/dotnet-tools dotnet-script \
    && chmod -R a+rX /opt/dotnet-tools
ENV PATH="$PATH:/opt/dotnet-tools" \
    FLOW_API_DATA_DIR="/var/lib/go-flow-api/jobs" \
    DOTNET_SKIP_FIRST_TIME_EXPERIENCE="1" \
    DOTNET_NOLOGO="1" \
    DOTNET_CLI_TELEMETRY_OPTOUT="1"

WORKDIR /app

COPY --from=builder /out/go-flowAPI /app/go-flowAPI
COPY xsd/ /app/xsd/
COPY docker/init/ /app/docker/init/
COPY docker/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh

# Normalize line endings in case of Windows CRLF checkout and make executable
RUN sed -i 's/\r$//' /usr/local/bin/docker-entrypoint.sh \
    && chmod +x /usr/local/bin/docker-entrypoint.sh /app/go-flowAPI

ENV PORT=5180 \
    FLOW_API_ADDR=:5180

EXPOSE 5180
VOLUME ["/data"]

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
