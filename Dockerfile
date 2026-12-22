FROM golang:1.26-alpine AS edge-build
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/edge .

FROM scratch
WORKDIR /app
COPY --from=edge-build /out/edge /app/edge
COPY web/ /app/web/
USER 65532:65532
ENTRYPOINT ["/app/edge"]
