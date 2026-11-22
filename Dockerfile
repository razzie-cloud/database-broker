FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/database-broker ./cmd/database-broker
RUN CGO_ENABLED=0 go build -o /out/broker-token ./cmd/broker-token
RUN CGO_ENABLED=0 go build -o /out/broker-start ./cmd/broker-start

FROM gcr.io/distroless/static-debian13:latest
COPY --from=build /out/database-broker /database-broker
COPY --from=build /out/broker-token /broker-token
COPY --from=build /out/broker-start /broker-start
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=3s --start-period=10s CMD ["/database-broker", "healthcheck"]
ENTRYPOINT ["/database-broker"]
