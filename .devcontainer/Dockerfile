FROM ghcr.io/lesomnus/dev-golang:1.27@sha256:9a97e0c547bcd8a805d4c92384cb8681dc69d238651d41486ac0e1d730d95ee1

# Only what talks to an engine; the engine itself is the `docker` service of
# docker-compose.yaml.
COPY --from=docker:29-cli@sha256:cc8dfc3346c62e18fef4a763004e6a4a09edbe23c2796b5a531bc416fea27439 /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker:29-cli@sha256:cc8dfc3346c62e18fef4a763004e6a4a09edbe23c2796b5a531bc416fea27439 /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
