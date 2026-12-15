package mnt

// WinFsp tries available drives from Z down to D while assigning the volume.
func DefaultMountpoint(_, _ string, _ bool, _ func(string) error) (string, func(), error) {
	return "*:", func() {}, nil
}
