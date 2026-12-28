package ssh

import (
	"reflect"
	"testing"

	"github.com/jay-waves/sshore/internal/workerargs"
)

func TestNativeWorkerArgs(t *testing.T) {
	got, err := workerargs.Encode(nativeWorkerArgs{
		Host: "server", Port: "22", User: "ssho", Auth: "publickey", SecretStdin: true,
		HostKeySHA256: []string{"first", "second"}, HostKeyAlgorithms: "ssh-ed25519",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--ssh-host", "server", "--ssh-port", "22", "--user", "ssho", "--auth", "publickey",
		"--secret-stdin", "--host-key-sha256", "first", "--host-key-sha256", "second",
		"--host-key-algorithms", "ssh-ed25519",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("worker args = %#v, want %#v", got, want)
	}
}
