FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum *.go ./
COPY vendor ./vendor
COPY web ./web
# The modules are in vendor/, so the build needs no network.
RUN CGO_ENABLED=0 go build -mod=vendor -trimpath -ldflags="-s -w" -o /hako .

FROM scratch
COPY --from=build /hako /hako
ENV HAKO_ROOT=/data HAKO_STATE=/config HAKO_BACKUP_DIR=/backups HAKO_ADDR=:8080
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/hako"]
