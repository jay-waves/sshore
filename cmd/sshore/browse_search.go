package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/pkg/sftp/v2/localfs"
)

const searchFiles = "lf-search"

type contentSearchReply struct {
	Type            string               `json:"type"`
	SoftwareVersion string               `json:"software_version"`
	Error           string               `json:"error,omitempty"`
	Results         files.ContentResults `json:"results,omitzero"`
}

func remoteContentSearch(browser *sshio.Process, connection sshio.Options, windows bool) func(context.Context, string, string) (files.ContentResults, error) {
	return func(ctx context.Context, dir, query string) (files.ContentResults, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		o := remoteService(connection, remoteServiceRequest{Operation: searchFiles, Directory: dir, Query: query})
		process, err := browser.StartSibling(ctx, o, io.Discard)
		if err != nil {
			return files.ContentResults{}, err
		}
		stop := context.AfterFunc(ctx, func() { _ = process.Close() })
		defer stop()
		defer process.CloseAndWait()
		var reply contentSearchReply
		if err := readControlJSON(process, &reply); err != nil {
			if ctx.Err() != nil {
				return files.ContentResults{}, ctx.Err()
			}
			return files.ContentResults{}, fmt.Errorf("read search results: %w", err)
		}
		if err := checkPeerVersion(reply.SoftwareVersion, "search service"); err != nil {
			return files.ContentResults{}, err
		}
		if reply.Error != "" {
			return files.ContentResults{}, errors.New(reply.Error)
		}
		if reply.Type != "search_results" || len(reply.Results.Matches) > files.MaxContentMatches {
			return files.ContentResults{}, errors.New("invalid search results")
		}
		for _, hit := range reply.Results.Matches {
			if !fs.ValidPath(hit.Path) || hit.Path == "." || strings.ContainsRune(hit.Path, 0) ||
				windows && strings.ContainsAny(hit.Path, `\:`) || hit.Line <= 0 {
				return files.ContentResults{}, errors.New("invalid search result path or line")
			}
		}
		return reply.Results, nil
	}
}

func serveContentSearch(dir, query string) error {
	reply := contentSearchReply{Type: "search_results", SoftwareVersion: version}
	native, err := nativeSearchDirectory(dir)
	if err == nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// On Escape or disconnect the client closes only this SSH channel.
		go func() {
			var b [1]byte
			_, _ = os.Stdin.Read(b[:])
			cancel()
		}()
		reply.Results, err = copyfs.SearchContent(ctx, native, query)
	}
	if err != nil {
		// The picker already shows the directory. Keep path errors bounded even
		// when an extended Windows path cannot be opened.
		if pathErr, ok := errors.AsType[*os.PathError](err); ok {
			err = pathErr.Err
		}
		reply.Error = err.Error()
	}
	return writeControlJSON(os.Stdout, reply)
}

func nativeSearchDirectory(dir string) (string, error) {
	if !path.IsAbs(dir) || len(dir) > 32<<10 || strings.ContainsRune(dir, 0) {
		return "", errors.New("search requires an absolute directory")
	}
	if runtime.GOOS == "windows" && dir == "/" {
		return "", errors.New("choose a directory on a Windows drive or share")
	}
	native, err := localfs.DecodePath(dir)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(native) {
		return "", errors.New("search requires an absolute directory")
	}
	return native, nil
}
