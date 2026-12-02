FROM golang:1.27 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /bench ./cmd/bench

FROM debian:stable-slim
COPY --from=build /bench /bench
ENTRYPOINT ["/bench", "-dir", "/data"]
