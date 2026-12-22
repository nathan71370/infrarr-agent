# The Supervisor passes the add-on's version as BUILD_VERSION.
ARG BUILD_VERSION
FROM ghcr.io/nathan71370/infrarr-agent:${BUILD_VERSION}-alpine

RUN apk add --no-cache jq

COPY run.sh /run.sh
RUN chmod 0755 /run.sh

ENTRYPOINT ["/run.sh"]
