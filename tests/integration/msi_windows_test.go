//go:build integration && windows && amd64

package tests_test

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsMSIDriver(t *testing.T) {
	phase := os.Getenv("SSHO_TEST_MSI")
	if phase == "" {
		t.Skip("requires the MSI lifecycle runner")
	}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseServiceHandle(scm)

	name, err := windows.UTF16PtrFromString("WinFsp+ssho")
	if err != nil {
		t.Fatal(err)
	}
	service, err := windows.OpenService(scm, name, windows.SERVICE_CHANGE_CONFIG)
	if err == nil {
		defer windows.CloseServiceHandle(service)
		// A driver pending deletion can still answer status queries. SCM
		// rejects configuration requests even when every field is unchanged.
		const keep = windows.SERVICE_NO_CHANGE
		err = windows.ChangeServiceConfig(service, keep, keep, keep, nil, nil, nil, nil, nil, nil, nil)
	}
	switch phase {
	case "installed":
		if err != nil {
			t.Fatalf("installed WinFsp+ssho must be configurable: %v", err)
		}
	case "removed":
		switch err {
		case windows.ERROR_SERVICE_DOES_NOT_EXIST, windows.ERROR_SERVICE_MARKED_FOR_DELETE:
			t.Log(err)
		case nil:
			t.Fatal("WinFsp+ssho still accepts configuration after uninstall")
		default:
			t.Fatalf("checking WinFsp+ssho deletion: %v", err)
		}
	default:
		t.Fatalf("unknown MSI phase %q", phase)
	}
}
