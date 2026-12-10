FROM golang:1.27.5-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/gateway ./cmd/gateway \
    && install -d -o 65532 -g 65532 /data \
    && install -o 65532 -g 65532 /dev/null /data/.keep

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/gateway /gateway
COPY --from=build --chown=65532:65532 /data/ /data/
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/gateway"]
