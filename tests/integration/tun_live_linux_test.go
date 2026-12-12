//go:build integration && linux

package tests_test

import "testing"

func TestLiveLinuxReverseEBPFRedirect(t *testing.T) {
	checkVirtualAddress(t, true)
}
