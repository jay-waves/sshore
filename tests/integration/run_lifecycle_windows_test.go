//go:build integration

package tests_test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

func TestMain(m *testing.M) {
	if args := os.Getenv("SSHO_TEST_FRONTEND"); args != "" {
		runFrontend(args)
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--job-child" {
		time.Sleep(time.Minute)
		return
	}
	if os.Getenv("SSHO_BREAKAWAY_FIXTURE") == "1" {
		fmt.Println("BREAKAWAY_OK")
		return
	}
	if os.Getenv("SSHO_TEST_GO_SHELL") == "1" {
		runFixtureShell()
		return
	}
	os.Exit(m.Run())
}

func TestWindowsBreakaway(t *testing.T) {
	t.Setenv("SSHO_BREAKAWAY_FIXTURE", "1")
	_, command := windowsClient(t)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := command("sh", "--breakaway", "--", program).Output()
	if err != nil || string(out) != "BREAKAWAY_OK\r\n" && string(out) != "BREAKAWAY_OK\n" {
		t.Fatalf("breakaway command: %v, stdout %q", err, out)
	}
}

// Re-exec the test binary inside ConPTY. The frontend and daemon are real.
// Keep state in this process so a replacement shell cannot pass a resume test.
func runFixtureShell() {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		command, arg, _ := strings.Cut(in.Text(), " ")
		switch command {
		case "exit":
			return
		case "check-env":
			key, want, _ := strings.Cut(arg, "=")
			if got := os.Getenv(key); strings.EqualFold(got, want) {
				fmt.Println("ENV_OK")
			} else {
				fmt.Printf("unexpected %s=%q\n", key, got)
				return
			}
		case "watch-size":
			fmt.Println("SIZE_READY")
			for {
				cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
				if err != nil {
					fmt.Println(err)
					return
				}
				if fmt.Sprintf("%dx%d", cols, rows) == arg {
					fmt.Println("SIZE_MATCH")
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		case "job-child":
			child := exec.Command(os.Args[0], "--job-child")
			flags := uint32(windows.CREATE_NO_WINDOW)
			if arg == "independent" {
				flags |= windows.CREATE_BREAKAWAY_FROM_JOB
			}
			child.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
			if err := child.Start(); err != nil {
				fmt.Printf("JOB_PID 0 %v!\n", err)
				continue
			}
			fmt.Printf("JOB_PID %d!\n", child.Process.Pid)
			child.Process.Release()
		case "ping":
			fmt.Printf("pong %d\n", os.Getpid())
		case "filter":
			child := exec.Command("findstr.exe", "/x", "private-marker")
			input, err := child.StdinPipe()
			if err != nil || child.Start() != nil {
				fmt.Println("filter failed")
				return
			}
			fmt.Println("FILTER_READY")
			in.Scan()
			input.Close()
			child.Wait()
			fmt.Println("FILTER_DONE")
		case "remember":
			if err := os.Chdir(arg); err != nil {
				fmt.Println(err)
				return
			}
			os.Setenv("SSHO_RESUME", "retained")
			fmt.Println("WIN_READY=" + os.Getenv("SSHO_RESUME"))
		case "recall":
			dir, err := os.Getwd()
			if err != nil {
				fmt.Println(err)
				return
			}
			fmt.Printf("WIN_RESUMED=%s:%s\n", os.Getenv("SSHO_RESUME"), dir)
		default:
			fmt.Println("unknown fixture input")
		}
	}
}

func testShellJob(t *testing.T) {
	ctx, command := windowsClient(t)
	var managed, independent windows.Handle
	out, err := runWindowsTerminal(t, ctx, command("sh"), func(send func(string), wait terminalWait) {
		connectedID(t, wait)
		start := func(mode string) windows.Handle {
			send("job-child " + mode + "\r")
			wait("JOB_PID ", true)
			value := wait("!", true)
			var pid uint32
			if _, err := fmt.Sscan(value, &pid); err != nil || pid == 0 {
				t.Fatalf("start %s: %q", mode, value)
			}
			h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { windows.TerminateProcess(h, 1); windows.CloseHandle(h) })
			return h
		}
		managed = start("managed")
		independent = start("independent")
		send("exit\r")
		leaveIdle(send, wait)
	})
	if err != nil {
		t.Fatalf("shell exit: %v\n%s", err, out)
	}
	if status, err := windows.WaitForSingleObject(managed, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("managed child survived: %d %v", status, err)
	}
	if status, err := windows.WaitForSingleObject(independent, 0); err != nil || status != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("independent child exited: %d %v", status, err)
	}
}
