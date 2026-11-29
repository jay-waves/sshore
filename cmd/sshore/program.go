package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/jay-waves/sshore/internal/shell"
	sshio "github.com/jay-waves/sshore/internal/ssh"
)

func runProgram(o options) (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if o.local {
		cmd, err := programCommand(ctx, o.startupDirectory, o.argv)
		if err != nil {
			return programResult(err)
		}
		cmd.Stdin = os.Stdin
		return programResult(cmd.Run())
	}
	connection := remoteService(sshConnectionOptions(o), remoteServiceRequest{
		Operation: "program", Directory: o.startupDirectory, Argv: o.argv,
	})
	p, err := sshio.Start(ctx, withSSHDiagnostics(connection, os.Stderr, nil), os.Stderr)
	if err != nil {
		return 1, err
	}
	defer p.CloseAndWait()

	go func() {
		if err := sendProgramInput(p, os.Stdin); err != nil {
			_ = p.CloseWrite()
		}
	}()
	if _, err := io.Copy(os.Stdout, p); err != nil {
		return 1, err
	}
	err = p.Wait()
	if exit, ok := errors.AsType[exitStatusError](err); ok {
		return exit.ExitStatus(), nil
	}
	return programResult(err)
}

func programCommand(ctx context.Context, directory string, argv []string) (*exec.Cmd, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, usage("expected an executable")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cwd, err = shell.ResolveStartupDirectory(cwd, directory)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd, nil
}

func programResult(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if code := exit.ExitCode(); code >= 0 {
			return code, nil
		}
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
	}
	return 1, err
}

const programInputChunk = 32 * 1024

// A zero-length frame closes only the child's stdin. The SSH channel stays
// open so the service can tell normal input EOF from loss of the client.
func sendProgramInput(out io.Writer, input io.Reader) error {
	frame := make([]byte, 2+programInputChunk)
	for {
		n, err := input.Read(frame[2:])
		if n != 0 {
			binary.BigEndian.PutUint16(frame, uint16(n))
			if writeErr := writeFull(out, frame[:2+n]); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			return writeFull(out, []byte{0, 0})
		}
		if err != nil {
			return err
		}
	}
}

func serveProgram(req remoteServiceRequest) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd, err := programCommand(ctx, req.Directory, req.Argv)
	if err != nil {
		return err
	}
	input, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer writer.Close()
	cmd.Stdin = input
	err = cmd.Start()
	_ = input.Close()
	if err != nil {
		return err
	}
	go func() {
		defer cancel()
		frame := make([]byte, programInputChunk)
		var header [2]byte
		for {
			if _, err := io.ReadFull(os.Stdin, header[:]); err != nil {
				return
			}
			size := int(binary.BigEndian.Uint16(header[:]))
			if size == 0 {
				_ = writer.Close()
				_, _ = os.Stdin.Read(header[:])
				return
			}
			if size > len(frame) {
				return
			}
			if _, err := io.ReadFull(os.Stdin, frame[:size]); err != nil {
				return
			}
			// Programs may close stdin while continuing to produce output.
			_ = writeFull(writer, frame[:size])
		}
	}()
	return cmd.Wait()
}
