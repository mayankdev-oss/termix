# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/termix-server ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 termix
USER termix
WORKDIR /app

COPY --from=builder /out/termix-server /app/termix-server

ENV TERMIX_HTTP_ADDR=:8080
EXPOSE 8080

ENTRYPOINT ["/app/termix-server"]
