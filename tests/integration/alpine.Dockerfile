FROM alpine:3.24
RUN apk add --no-cache iproute2 openssh-server procps fuse3 sudo libcap-utils gcompat libbpf libstdc++ && \
    adduser -D -s /bin/sh sshore-fixture && \
    printf 'sshore-fixture:NP\n' | chpasswd -e
COPY alpine_fixture.sh /usr/local/bin/alpine-fixture
ENTRYPOINT ["/bin/sh", "/usr/local/bin/alpine-fixture"]
