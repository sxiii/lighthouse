# ---- build ----
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOOS=linux
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/svcmap ./cmd/svcmap

# ---- runtime: scratch, non-root, <25 MB ----
FROM scratch
COPY --from=build /out/svcmap /app/svcmap
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
WORKDIR /app
USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["/app/svcmap"]