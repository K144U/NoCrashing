# One image for every RegBench component: regb <subcommand>.
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN if [ -d vendor ]; then flags=-mod=vendor; else go mod download; fi; \
    CGO_ENABLED=0 go build $flags -trimpath -ldflags="-s -w" -o /out/regb ./cmd/regb

FROM alpine:3.20
COPY --from=build /out/regb /usr/local/bin/regb
ENTRYPOINT ["regb"]
