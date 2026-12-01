package shell

import (
	"encoding/base64"
	"encoding/binary"
	"unicode/utf16"
)

// PowerShellCommand carries script text through either cmd.exe or PowerShell.
func PowerShellCommand(script string) string {
	units := utf16.Encode([]rune(script))
	buf := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(buf[2*i:], unit)
	}
	return "powershell.exe -NoProfile -NonInteractive -OutputFormat Text -EncodedCommand " + base64.StdEncoding.EncodeToString(buf)
}
