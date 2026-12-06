# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/notifica ./cmd/notifica

# distroless: sem shell nem gerenciador de pacotes; roda como usuário não-root
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/notifica /notifica
USER nonroot:nonroot
EXPOSE 8090
HEALTHCHECK --interval=5s --timeout=3s --start-period=5s --retries=20 CMD ["/notifica", "healthcheck"]
ENTRYPOINT ["/notifica"]
CMD ["serve"]
