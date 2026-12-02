FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/starbridge ./cmd/starbridge

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=build /out/starbridge /usr/local/bin/starbridge
EXPOSE 7827
ENTRYPOINT ["starbridge"]
CMD ["-config", "/app/config.yaml"]
