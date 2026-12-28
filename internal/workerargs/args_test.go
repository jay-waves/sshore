package workerargs

import (
	"reflect"
	"testing"
)

func TestEncode(t *testing.T) {
	type args struct {
		Root        string   `arg:"--root,NOT NULL"`
		Managed     bool     `arg:"--managed"`
		ReadOnly    bool     `arg:"--read-only"`
		CommandArgs []string `arg:"--,APPEND"`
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
		Root string `arg:"--root,NOT NULL"`
	}
	if _, err := Encode(args{}); err == nil {
		t.Fatal("Encode() accepted an empty required value")
	}
}
