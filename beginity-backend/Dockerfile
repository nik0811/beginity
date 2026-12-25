# syntax=docker/dockerfile:1.7
FROM golang:1.27.5 AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -buildid=" \
    -o /out/beginity-api \
    ./cmd/api
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -buildid=" \
    -o /out/beginity-migrate \
    ./cmd/migrate

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build --chown=nonroot:nonroot /out/beginity-api /beginity-api
COPY --from=build --chown=nonroot:nonroot /out/beginity-migrate /beginity-migrate
USER nonroot:nonroot
ENV APP_ENV=production HTTP_ADDR=0.0.0.0:8080
EXPOSE 8080
ENTRYPOINT ["/beginity-api"]
