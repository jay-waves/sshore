package account

import (
	"crypto/rand"
	"encoding/binary"
)

const ShellKind = 1

// Task numbers reserve the low nibble for the task kind.
func TaskNumber(kind uint8) uint32 {
	var random [4]byte
	rand.Read(random[:])
	return binary.BigEndian.Uint32(random[:])&^0xf | uint32(kind)
}
