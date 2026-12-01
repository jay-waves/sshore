package sftp

const sftpProtocolVersion = 3 // https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-02

// Both peers must opt in before an optional true boolean may follow DATA or READDIR NAME.
const endMarkersExtension = "end-markers@jay-waves.github.io"
