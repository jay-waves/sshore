package main

import (
	json "encoding/json/v2"
	"testing"
)

func TestRemoteResetAcceptsOlderAndCurrentTaskIdentities(t *testing.T) {
	for _, task := range []string{
		`{"ID":"task:0123456789abcdef0123456789abcdef","Name":"shell","Kind":"shell"}`,
		`{"ID":12345678,"Name":"shell","Kind":"shell"}`,
	} {
		var reply remoteResetReply
		data := []byte(`{"Snapshot":{"Version":"0.13.6","Instance":"daemon","Tasks":[` + task + `]}}`)
		if err := json.Unmarshal(data, &reply); err != nil || len(reply.Snapshot.Tasks) != 1 {
			t.Fatalf("read remote task identity %s: %v", task, err)
		}
	}
}
