# The server in a container, made from the files that `make release` built. Agents
# need the hardware of their machine and do not belong in a container.
#
#   docker run -d --name runherd -p 7443:7443 -v runherd:/var/lib/runherd/server \
#     -v ./server.yaml:/etc/runherd/server.yaml:ro ghcr.io/runherd/runherd
FROM alpine:3.24 AS files
RUN apk add --no-cache ca-certificates && mkdir -p /var/lib/runherd/server && chown 65532:65532 /var/lib/runherd/server

FROM scratch
ARG TARGETARCH
ENV STATE_DIRECTORY=/var/lib/runherd/server
COPY --from=files /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=files --chown=65532:65532 /var/lib/runherd /var/lib/runherd
COPY dist/build/linux-${TARGETARCH}/runherd /usr/bin/runherd
COPY dist/release/THIRD-PARTY-NOTICES.txt dist/release/LICENSE.txt /usr/share/doc/runherd/
USER 65532:65532
VOLUME /var/lib/runherd/server
EXPOSE 7443 7480
ENTRYPOINT ["/usr/bin/runherd"]
CMD ["server", "--config", "/etc/runherd/server.yaml"]
