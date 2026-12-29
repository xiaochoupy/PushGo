ARG GO_IMAGE=golang:1.26-alpine
ARG BASE_IMAGE=alpine:3.23
FROM ${BASE_IMAGE} AS tools
RUN apk add --no-cache ca-certificates git openssh-client-default docker-cli docker-cli-compose docker-cli-buildx

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY deploy/config.example.yaml ./deploy/
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /pushgo .

FROM scratch AS binary
COPY --from=build /pushgo /pushgo

FROM scratch AS gateway
COPY --from=build /pushgo /pushgo
USER 65532:65532
ENTRYPOINT ["/pushgo"]
CMD ["serve"]

FROM tools AS worker
COPY --from=build /pushgo /usr/local/bin/pushgo
ENTRYPOINT ["pushgo"]
CMD ["worker"]
