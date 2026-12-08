FROM nginx:1.28-alpine
# tc shapes the origin's outgoing traffic, ss reads the TCP state of the sender, tcpdump captures it.
RUN apk add --no-cache iproute2 tcpdump
