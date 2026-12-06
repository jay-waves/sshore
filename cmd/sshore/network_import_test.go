package main

import "testing"

func TestNetworkResourceName(t *testing.T) {
	tests := []struct {
		host string
		want string
	}{
		{host: "inventory-host", want: "inventory-host"},
		{host: "127.0.0.1"},
		{host: "user@build.example.com:2222"},
		{host: "very-long-host-alias-name-that-exceeds-the-task-name-limit.example.com"},
	}
	for _, test := range tests {
		t.Run(test.host, func(t *testing.T) {
			got := networkResourceName(test.host)
			if test.want != "" && got != test.want {
				t.Fatalf("networkResourceName(%q) = %q, want %q", test.host, got, test.want)
			}
			if err := validSession(got); err != nil {
				t.Fatalf("networkResourceName(%q) = invalid task name %q: %v", test.host, got, err)
			}
		})
	}
}
