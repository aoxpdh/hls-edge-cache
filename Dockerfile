FROM golang:1.26-alpine AS edge-build
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/edge .

FROM node:22-alpine AS hls-js
WORKDIR /build
RUN npm install --ignore-scripts --no-audit --no-fund --no-package-lock hls.js@1.6.16

FROM scratch
WORKDIR /app
COPY --from=edge-build /out/edge /app/edge
COPY web/ /app/web/
COPY --from=hls-js /build/node_modules/hls.js/dist/hls.min.js /app/web/assets/hls.min.js
COPY --from=hls-js /build/node_modules/hls.js/LICENSE /app/web/assets/hls-js-LICENSE
USER 65532:65532
ENTRYPOINT ["/app/edge"]
