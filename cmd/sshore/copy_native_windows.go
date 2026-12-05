package main

import (
	"context"
	json "encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jay-waves/sshore/internal/shell"
	"github.com/pkg/sftp/v2/localfs"
)

// Pass the paths as data. File.Copy with overwrite disabled is used because
// Copy-Item can replace files in an existing directory when recursing.
const windowsCopyScript = `
$ErrorActionPreference = 'Stop'
$reader = [IO.StreamReader]::new([Console]::OpenStandardInput(), [Text.UTF8Encoding]::new($false), $true)
$copy = ConvertFrom-Json -InputObject $reader.ReadToEnd()
$reader.Dispose()
$target = $copy.Target
$targetIsDirectory = [IO.Directory]::Exists($target)
if ($copy.Sources.Count -gt 1 -and -not $targetIsDirectory) {
    throw 'Multiple sources require a destination directory.'
}

function Add-CopyEntry($item, [string]$destination) {
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw "Cannot copy a reparse point: $($item.FullName)"
    }
    $entries.Add(@{ Source = $item; Target = $destination })
    if ($item.PSIsContainer) {
        foreach ($child in (Get-ChildItem -LiteralPath $item.FullName -Force)) {
            Add-CopyEntry $child ([IO.Path]::Combine($destination, $child.Name))
        }
    }
}

foreach ($operand in $copy.Sources) {
    $item = Get-Item -LiteralPath $operand.Path -Force
    if ($item.PSIsContainer -and -not $copy.Recursive) {
        throw "Copying a directory requires -r: $($item.FullName)"
    }
    if ($operand.Contents -and -not $item.PSIsContainer) {
        throw "Source must be a directory: $($item.FullName)"
    }
    $destination = $target
    if ($targetIsDirectory -and -not $operand.Contents) {
        $destination = [IO.Path]::Combine($target, $item.Name)
    }
    if ($item.PSIsContainer) {
        $root = $item.FullName.TrimEnd('\')
        if ($destination -eq $root -or $destination.StartsWith($root + '\', [StringComparison]::OrdinalIgnoreCase)) {
            throw "Cannot copy a directory into itself: $destination"
        }
    }
    $entries = New-Object 'System.Collections.Generic.List[object]'
    Add-CopyEntry $item $destination
    foreach ($entry in $entries) {
        if ($entry.Source.PSIsContainer) {
            [void][IO.Directory]::CreateDirectory($entry.Target)
        } elseif (-not [IO.File]::Exists($entry.Target)) {
            [IO.File]::Copy($entry.Source.FullName, $entry.Target)
        }
    }
}
`

func systemCopyCommand(ctx context.Context, paths []string, recursive bool) (*exec.Cmd, error) {
	type source struct {
		Path     string
		Contents bool
	}
	copy := struct {
		Sources   []source
		Target    string
		Recursive bool
	}{Recursive: recursive}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	workDir, err := localfs.EncodePath(cwd)
	if err != nil {
		return nil, err
	}
	fs := localfs.ServerHandler{WorkDir: workDir}
	for i, name := range paths {
		native, err := fs.LocalPath(name)
		if err != nil {
			return nil, err
		}
		if i == len(paths)-1 {
			copy.Target = native
		} else {
			copy.Sources = append(copy.Sources, source{native, directoryContents(filepath.ToSlash(name))})
		}
	}
	payload, err := json.Marshal(copy)
	if err != nil {
		return nil, err
	}
	args := strings.Fields(shell.PowerShellCommand(windowsCopyScript))
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = os.Environ()
	cmd.Stdin = strings.NewReader(string(payload))
	return cmd, nil
}
