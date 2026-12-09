package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sshconfig"
	"github.com/jay-waves/sshore/internal/termui"
	"github.com/jay-waves/sshore/internal/wsl"
	"golang.org/x/term"
)

type destinationRow struct {
	name, target, source string
}

func runList(_ cliArguments) (int, error) {
	width := 0
	if term.IsTerminal(int(os.Stdout.Fd())) {
		width, _, _ = term.GetSize(int(os.Stdout.Fd()))
	}
	return commandResult(writeDestinations(os.Stdout, width, termui.ColorEnabled(os.Stdout)))
}

func writeDestinations(out io.Writer, width int, color bool) error {
	rows := make(map[string]destinationRow)
	add := func(name, source string) {
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if row, ok := rows[key]; ok {
			if !strings.Contains(row.source, source) {
				row.source += ", " + source
				rows[key] = row
			}
			return
		}
		rows[key] = destinationRow{name: name, source: source}
	}

	if runtime.GOOS == "windows" {
		distros, err := wsl.Distributions()
		if err != nil {
			return fmt.Errorf("list WSL distributions: %w", err)
		}
		for _, distro := range distros {
			add(distro, "WSL")
		}
	}

	home, _ := os.UserHomeDir()
	userConfig := filepath.Join(home, ".ssh", "config")
	files := []string{userConfig}
	if runtime.GOOS == "windows" {
		files = append(files, filepath.Join(os.Getenv("ProgramData"), "ssh", "ssh_config"))
	} else {
		files = append(files, "/etc/ssh/ssh_config")
	}
	for _, file := range files {
		if err := collectSSHConfigHosts(file, make(map[string]bool), add); err != nil {
			return fmt.Errorf("read SSH config hosts: %w", err)
		}
	}

	history, err := accountHistoryRows(connectionBucket, validateShellHistoryConnection)
	if err != nil {
		return fmt.Errorf("read connection history: %w", err)
	}
	for _, connection := range history {
		add(connection.Host, "history")
	}
	recent := make(map[string]recentConnection, len(history))
	for _, connection := range history {
		recent[strings.ToLower(connection.Host)] = connection
	}

	ordered := make([]destinationRow, 0, len(rows))
	for _, row := range rows {
		options := sshio.Options{Host: row.name}
		if connection, ok := recent[strings.ToLower(row.name)]; ok {
			options.Args, options.Directory = connection.SSH, connection.Directory
		}
		if strings.Contains(row.source, "WSL") {
			row.target = wslDisplayAddress(context.Background(), row.name)
		} else if target, err := sshio.ResolveDestination(context.Background(), options); err == nil && target.Host != "" {
			row.target = target.User + "@" + sshio.FormatEndpoint(target.Host, target.Port)
		}
		ordered = append(ordered, row)
	}
	slices.SortFunc(ordered, func(a, b destinationRow) int {
		priority := func(row destinationRow) int {
			if strings.Contains(row.source, "SSH config") || strings.Contains(row.source, "WSL") {
				return 0
			}
			return 1
		}
		if x, y := priority(a), priority(b); x != y {
			return x - y
		}
		return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
	})
	if len(ordered) == 0 {
		fmt.Fprintln(out, "No WSL distributions, SSH config hosts or connection history.")
		return nil
	}
	table := [][]termui.TableCell{{{Text: "DESTINATION"}, {Text: "TARGET"}, {Text: "SOURCE"}}}
	for _, row := range ordered {
		table = append(table, []termui.TableCell{{Text: row.name}, {Text: row.target}, {Text: row.source}})
	}
	termui.WriteTable(out, table, width, -1, color)
	return nil
}

func collectSSHConfigHosts(file string, visited map[string]bool, add func(string, string)) error {
	absolute, err := filepath.Abs(file)
	if err != nil || visited[absolute] {
		return err
	}
	visited[absolute] = true
	f, err := os.Open(absolute)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		option, err := sshconfig.ParseOption(scanner.Text())
		if err != nil {
			return fmt.Errorf("%s: %w", absolute, err)
		}
		switch option.Key {
		case "host":
			for _, name := range option.Values {
				if name != "all" && !strings.HasPrefix(name, "!") && !strings.ContainsAny(name, "*?") {
					add(name, "SSH config")
				}
			}
		case "include":
			for _, pattern := range option.Values {
				if strings.HasPrefix(pattern, "~/") {
					home, _ := os.UserHomeDir()
					pattern = filepath.Join(home, pattern[2:])
				}
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(filepath.Dir(absolute), pattern)
				}
				matches, err := filepath.Glob(pattern)
				if err != nil {
					return err
				}
				for _, match := range matches {
					if err := collectSSHConfigHosts(match, visited, add); err != nil {
						return err
					}
				}
			}
		}
	}
	return scanner.Err()
}
