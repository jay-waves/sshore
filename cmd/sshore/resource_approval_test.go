package main

import (
	"testing"

	"github.com/jay-waves/sshore/internal/tmux"
)

func TestApprovalResumeRequiresAUsedResourceExceptForReverseExport(t *testing.T) {
	for _, test := range []struct {
		name, kind string
		used       bool
		code       int
		want       bool
	}{
		{name: "routed mount waits for resource use", kind: "mount"},
		{name: "routed mount succeeds after resource use", kind: "mount", used: true, want: true},
		{name: "reverse export succeeds after startup", kind: "mount-reverse", want: true},
		{name: "rejected review does not succeed", kind: "mount-reverse", code: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := &tmux.Attachment{CanApprove: true}
			grant := &resourceApproval{
				id: "approval", treeKey: "tree", used: test.used,
				operation: operation{Kind: test.kind},
			}
			m := message{ApprovalID: grant.id, TreeKey: grant.treeKey, Code: test.code}
			if got := approvalResumeSucceeded(p, grant, m); got != test.want {
				t.Fatalf("approvalResumeSucceeded() = %t, want %t", got, test.want)
			}
		})
	}
}
