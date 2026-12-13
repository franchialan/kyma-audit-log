FROM golang:1.26-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /auditlog .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata
RUN adduser -D -u 1000 appuser

COPY --from=builder /auditlog /usr/local/bin/auditlog

USER appuser
WORKDIR /home/appuser
EXPOSE 8080

ENTRYPOINT ["auditlog"]
CMD ["serve"]
