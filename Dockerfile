FROM golang:1.27-alpine AS build
WORKDIR /src
# The release tag, so `amera version` inside the image names the build.
ARG VERSION=dev
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /amera ./cmd/amera

FROM alpine:3
RUN apk add --no-cache ca-certificates && adduser -D -u 1000 amera && install -d -o amera -m 700 /data
COPY --from=build /amera /usr/local/bin/amera
USER amera
ENV AMERA_DB=/data/amera.db AMERA_LISTEN=0.0.0.0:8377
HEALTHCHECK CMD wget -qO- http://127.0.0.1:8377/healthz || exit 1
ENTRYPOINT ["amera"]
CMD ["serve"]
