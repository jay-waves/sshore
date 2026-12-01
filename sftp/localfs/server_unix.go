//go:build !windows && !plan9
// +build !windows,!plan9

package localfs

// DecodePath translates an SFTP path into a native filesystem path.
func DecodePath(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	return p, nil
}
