# ACC-221 spike: an RDP server that requires network-level authentication (FreeRDP's shadow server on a virtual X display).
FROM docker.io/library/alpine:3.20
RUN apk add --no-cache freerdp xvfb
