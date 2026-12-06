package main

import (
	"context"
	"testing"
)

func TestDaemonRequestsUseRecordedVersionOnlyForAdmin(t *testing.T) {
	const oldVersion = "0.13.8"
	record := daemonEndpoint{Address: "127.0.0.1:1", Token: "token", Version: oldVersion}
	for _, test := range []struct {
		path string
		want string
	}{
		{path: daemonSnapshotRoute, want: oldVersion},
		{path: daemonShutdownRoute, want: oldVersion},
		{path: "/tasks/inventory", want: version},
	} {
		request, err := daemonRequest(context.Background(), record, test.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := request.Header.Get("Ssho-Version"); got != test.want {
			t.Errorf("%s version = %q, want %q", test.path, got, test.want)
		}
	}
}
