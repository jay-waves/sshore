package termui

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/zipfs"
	"github.com/jay-waves/sshore/internal/shell"
	"github.com/jay-waves/sshore/internal/sys"
)

func openLFFile(ctx context.Context, key rune, name string) error {
	if key == 'o' {
		return sys.OpenPath(ctx, name)
	}
	variable := "PAGER"
	if key == 'e' {
		variable = "EDITOR"
	}
	if err := checkLFText(name); err != nil {
		if errors.Is(err, errLFNonText) {
			return fmt.Errorf("%w; use o to open with the system", err)
		}
		return err
	}
	value := strings.TrimSpace(os.Getenv(variable))
	if value == "" {
		return fmt.Errorf("%s is not set", variable)
	}
	argv, err := shell.ParseCommand(value)
	if err != nil || len(argv) == 0 || argv[0] == "" {
		return fmt.Errorf("invalid %s command", variable)
	}
	cmd := exec.CommandContext(ctx, argv[0], append(argv[1:], name)...)
	if cmd.Err != nil {
		return fmt.Errorf("%s: %w", variable, cmd.Err)
	}
	cmd.Dir = filepath.Dir(name)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

var errLFNonText = errors.New("File does not look like text")

func checkLFText(name string) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errLFNonText
	}
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	var sample [4096]byte
	n, err := io.ReadFull(file, sample[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	data := sample[:n]
	var order binary.ByteOrder
	if len(data) >= 2 {
		switch binary.BigEndian.Uint16(data) {
		case 0xfeff:
			order = binary.BigEndian
		case 0xfffe:
			order = binary.LittleEndian
		}
	}
	if order != nil {
		for data = data[2:]; len(data) >= 2; data = data[2:] {
			if lfBinaryControl(order.Uint16(data)) {
				return errLFNonText
			}
		}
		return nil
	}
	for _, b := range data {
		if lfBinaryControl(uint16(b)) {
			return errLFNonText
		}
	}
	return nil
}

func lfBinaryControl(value uint16) bool {
	switch value {
	case '\t', '\n', '\f', '\r':
		return false
	default:
		return value < 0x20 || value == 0x7f
	}
}

type lfArchive struct {
	name       string
	ready      chan struct{}
	index      *zipfs.Archive
	err        error
	previewDir string
	close      func()
}

func openLFArchive(ctx context.Context, outer LFOptions, name string) (*LFOptions, error) {
	src, size, err := outer.OpenArchive(name)
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(ctx)
	a := &lfArchive{name: name, ready: make(chan struct{})}
	go func() {
		defer close(a.ready)
		a.index, a.err = zipfs.Index(life, filepath.Base(name), src, size)
	}()
	a.close = func() {
		cancel()
		_ = src.Close()
		<-a.ready
		if a.previewDir != "" {
			_ = os.RemoveAll(a.previewDir)
		}
	}
	return &LFOptions{
		Dir: ".", archive: a, Host: outer.Host, Title: outer.Title, LocalFiles: outer.LocalFiles,
		Join: func(d, n string) string { return path.Join(d, n) }, Parent: path.Dir,
		ReadDir: a.readDir,
	}, nil
}

func (a *lfArchive) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-a.ready:
		return a.err
	}
}

func (a *lfArchive) readDir(ctx context.Context, dir string) ([]files.DirEntry, error) {
	if err := a.wait(ctx); err != nil {
		return nil, err
	}
	return a.index.ReadDir(dir)
}

func (a *lfArchive) preview(ctx context.Context, member string, key rune) error {
	if err := a.wait(ctx); err != nil {
		return err
	}
	m, err := a.index.Member(member)
	if err != nil {
		return err
	}
	base := path.Base(member)
	if err := files.ValidateName(base); err != nil {
		return err
	}
	if a.previewDir == "" {
		a.previewDir, err = os.MkdirTemp("", "sshore-lf-*")
		if err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp(a.previewDir, "open-*")
	if err != nil {
		return err
	}
	name := filepath.Join(dir, base)
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		_, err = m.Preview(file)
		err = errors.Join(err, file.Close())
	}
	if err == nil {
		err = openLFFile(ctx, key, name)
	}
	if err != nil || key == 'i' {
		_ = os.RemoveAll(dir)
	}
	if errors.Is(err, zipfs.ErrPreviewLimit) && key == 'o' && strings.HasSuffix(strings.ToLower(a.name), ".zip") {
		fmt.Fprintln(os.Stderr, "File exceeds 128 MiB; opening the original ZIP.")
		return sys.OpenPath(ctx, a.name)
	}
	return err
}

func archiveMemberPath(archive, dir string) string {
	if dir == "." {
		dir = ""
	}
	return archive + "!/" + dir
}
