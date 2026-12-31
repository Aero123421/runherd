# The server in a container, made from the files that `make release` built. Agents
# need the hardware of their machine and do not belong in a container.
#
#   docker run -d --name runherd -p 7443:7443 -v runherd:/var/lib/runherd \
#     -v ./server.yaml:/etc/runherd/server.yaml:ro ghcr.io/aero123421/runherd
FROM --platform=$BUILDPLATFORM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS files
RUN mkdir -p /var/lib/runherd/server && chown 65532:65532 /var/lib/runherd/server

FROM scratch
ARG TARGETARCH
# The volume is one level above the data: it belongs to root in Kubernetes, and the
# server closes the directory of its data for others, which only the owner may do.
# SQLite needs a place for temporary files, and there is no other.
ENV STATE_DIRECTORY=/var/lib/runherd/server TMPDIR=/var/lib/runherd/server
COPY --from=files /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=files --chown=65532:65532 /var/lib/runherd /var/lib/runherd
COPY dist/build/linux-${TARGETARCH}/runherd /usr/bin/runherd
COPY dist/release/THIRD-PARTY-NOTICES.txt dist/release/LICENSE.txt /usr/share/doc/runherd/
USER 65532:65532
VOLUME /var/lib/runherd
EXPOSE 7443 7480
ENTRYPOINT ["/usr/bin/runherd"]
CMD ["server", "--config", "/etc/runherd/server.yaml"]
