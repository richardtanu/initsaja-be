# One image, three commands: migrate, api, worker.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/initsaja ./cmd/initsaja

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/initsaja /usr/local/bin/initsaja
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/initsaja"]
CMD ["api"]
