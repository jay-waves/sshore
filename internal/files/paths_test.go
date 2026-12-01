package files

import "testing"

func TestValidateNameWindowsDevices(t *testing.T) {
	for _, name := range []string{"CONIN$", "conout$", "NUL .txt", "LPT1 .log"} {
		if ValidateName(name) == nil {
			t.Errorf("accepted device name %q", name)
		}
	}
	for _, name := range []string{"console.txt", "report 1.txt", "LPT10.log"} {
		if err := ValidateName(name); err != nil {
			t.Errorf("rejected ordinary filename %q: %v", name, err)
		}
	}
}
