FROM golang:1.25-alpine AS build

RUN apk add --no-cache ca-certificates git
RUN git clone --depth 1 https://github.com/opencontainers/distribution-spec.git /src

WORKDIR /src/conformance
RUN CGO_ENABLED=0 go build -o /conformance .

FROM alpine:3.25

RUN apk add --no-cache ca-certificates
COPY --from=build /conformance /conformance
WORKDIR /work
ENTRYPOINT ["/conformance"]
