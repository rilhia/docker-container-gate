FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/docker-container-gate .

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/docker-container-gate /docker-container-gate
# Runs as root so it can read the Docker socket regardless of the host's docker group id.
VOLUME /var/lib/tsnet
ENTRYPOINT ["/docker-container-gate"]
