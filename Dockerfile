FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum *.go index.html ./
COPY workbuddy-gateway ./workbuddy-gateway
RUN CGO_ENABLED=0 go build -trimpath -o /quectollm .
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /quectollm /
USER 65532
ENTRYPOINT ["/quectollm","-listen",":8787"]
