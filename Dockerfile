FROM golang:1.26-alpine AS builder

# Version info shown by "auditlog --version"; set by "make docker-build" / "make compose-up".
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${BUILD_DATE}" \
    -o /auditlog .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata
RUN adduser -D -u 1000 appuser

COPY --from=builder /auditlog /usr/local/bin/auditlog
COPY LICENSE NOTICE /usr/share/licenses/auditlog/

USER appuser
WORKDIR /home/appuser
EXPOSE 8080

ENTRYPOINT ["auditlog"]
# Inside the container the server must listen on all interfaces so the published
# port reaches it; publish it on 127.0.0.1 on the host (see docker-compose.yml).
CMD ["serve", "--host", "0.0.0.0"]
