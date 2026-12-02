package sshfx

// PacketTypeDirectoryChange is private to the negotiated directory-watch extension.
// Its request-ID field is zero and cannot acknowledge an outstanding request.
const PacketTypeDirectoryChange PacketType = 210
