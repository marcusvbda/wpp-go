# syntax=docker/dockerfile:1

# A compilação roda na arquitetura de quem constrói e gera o binário para a de
# destino (TARGETOS e TARGETARCH, preenchidos pelo BuildKit).
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY cmd ./cmd
COPY internal ./internal

ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/wpp-go ./cmd/server
RUN mkdir /out/data

# Sem shell; já traz os certificados e o usuário sem privilégios 65532.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/wpp-go /app/wpp-go
COPY configs /app/configs
# Um volume novo montado aqui herda este dono e nasce gravável.
COPY --from=build --chown=65532:65532 /out/data /data

ENV HTTP_ADDR=0.0.0.0:8080 \
    DATA_DIR=/data
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD ["/app/wpp-go", "-healthcheck"]
ENTRYPOINT ["/app/wpp-go"]
