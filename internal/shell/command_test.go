package shell

import (
	"context"
	"slices"
	"testing"
)

func TestBuildSharedProcess(t *testing.T) {
	env := []string{"PATH=/bin", "SHELL=sh", "KEEP=value"}
	argv := []string{"printf", "%s", "a b"}
	process, err := Build(env, "", "/work", argv, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if process.Program != "sh" || len(process.Args) != 2 || process.Args[0] != "-c" || process.Dir != "/work" || !slices.Equal(process.Env, env) {
		t.Fatalf("Build() = %#v; want a shell command with env %q and dir %q", process, env, "/work")
	}
	cmd := process.ExecCommand(context.Background())
	if len(cmd.Args) != len(process.Args)+1 || cmd.Args[0] != process.Program || !slices.Equal(cmd.Args[1:], process.Args) || cmd.Dir != process.Dir || !slices.Equal(cmd.Env, process.Env) {
		t.Fatalf("ExecCommand() = %#v; does not preserve launch description", cmd)
	}
}

func TestParseCommand(t *testing.T) {
	tests := []struct {
		name, value string
		want        []string
		invalid     bool
	}{
		{name: "empty"},
		{name: "blank", value: "  "},
		{name: "program with options", value: "code --wait", want: []string{"code", "--wait"}},
		{name: "quoted executable", value: `"C:\\Program Files\\Editor\\editor.exe" --wait`, want: []string{`C:\Program Files\Editor\editor.exe`, "--wait"}},
		{name: "literal path", value: `'C:\Program Files\Editor\editor.exe' --wait`, want: []string{`C:\Program Files\Editor\editor.exe`, "--wait"}},
		{name: "literal arguments", value: `vim "" '$HOME' *.txt`, want: []string{"vim", "", "$HOME", "*.txt"}},
		{name: "unclosed quote", value: `vim "file name`, invalid: true},
		{name: "empty executable", value: `"" --wait`, invalid: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			argv, err := ParseCommand(test.value)
			if (err != nil) != test.invalid || !slices.Equal(argv, test.want) {
				t.Fatalf("ParseCommand(%q) = %q, %v; want %q, invalid=%t", test.value, argv, err, test.want, test.invalid)
			}
		})
	}
}
