package sshfx

// A true end marker adds one trailing byte to a DATA or NAME reply.
func endMarkerSize(end bool) int {
	if end {
		return 1
	}
	return 0
}

func (b *Buffer) consumeEndMarker() bool {
	return b.Err == nil && b.Len() == 1 && b.ConsumeBool()
}
