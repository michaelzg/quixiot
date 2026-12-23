# Runtime image for the TCP twin (make compare): the server and fleet
# binaries, cross-built for Linux by the Makefile, plus iproute2 for tc netem.
#
# It starts from nginx:1.27-alpine only because the observability stack
# already has that image, so `make compare` pulls nothing new; nginx itself
# never runs. The build context is the directory holding the two binaries.
FROM nginx:1.27-alpine
RUN apk add --no-cache iproute2
COPY server fleet /usr/local/bin/
ENTRYPOINT []
# nginx's image stops with SIGQUIT, which makes Go dump goroutines; the
# binaries shut down cleanly on SIGTERM.
STOPSIGNAL SIGTERM
