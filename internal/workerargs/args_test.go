package workerargs

import (
	"reflect"
	"testing"
)

func TestEncode(t *testing.T) {
	type args struct {
		Root        string   `arg:"--root,required"`
		Managed     bool     `arg:"--managed"`
		ReadOnly    bool     `arg:"--read-only"`
		CommandArgs []string `arg:"--"`
	}
	got, err := Encode(args{Root: "C:/data", Managed: true, CommandArgs: []string{"echo", "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--root", "C:/data", "--managed", "--", "echo", "hi"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Encode() = %#v, want %#v", got, want)
	}
}

func TestEncodeRequired(t *testing.T) {
	type args struct {
		Root string `arg:"--root,required"`
	}
	if _, err := Encode(args{}); err == nil {
		t.Fatal("Encode() accepted an empty required value")
	}
}

func TestAppendGroups(t *testing.T) {
	ssh := struct {
		Keys []string `arg:"--key"`
	}{[]string{"a", "b"}}
	worker := struct {
		Command []string `arg:"--"`
	}{[]string{"echo", "", "hello world", "--flag"}}
	got, err := Append([]string{"--host", "server"}, ssh, worker)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--host", "server", "--key", "a", "--key", "b", "--", "echo", "", "hello world", "--flag"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Append() = %#v, want %#v", got, want)
	}
}
