FROM nginx:1.28-alpine
# tc (iproute2) shapes the origin's outgoing traffic with netem.
RUN apk add --no-cache iproute2
