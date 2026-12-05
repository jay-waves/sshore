package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var getConsoleProcessList = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

func sameShellTerminal(pid int) bool {
	if pid <= 0 {
		return false
	}
	processes := make([]uint32, 16)
	for {
		count, _, _ := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&processes[0])), uintptr(len(processes)))
		if count == 0 {
			return false
		}
		if count > uintptr(len(processes)) {
			processes = make([]uint32, count)
			continue
		}
		for _, process := range processes[:count] {
			if process == uint32(pid) {
				return true
			}
		}
		return false
	}
}
