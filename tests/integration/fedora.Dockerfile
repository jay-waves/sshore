FROM fedora:45
RUN dnf install -y iproute openssh-server procps-ng fuse3 sudo libcap libbpf libstdc++ shadow-utils && \
    dnf clean all && \
    useradd --create-home --shell /bin/sh sshore-fixture && \
    printf 'sshore-fixture:NP\n' | chpasswd -e
COPY fedora_fixture.sh /usr/local/bin/fedora-fixture
ENTRYPOINT ["/bin/sh", "/usr/local/bin/fedora-fixture"]
