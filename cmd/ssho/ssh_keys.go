package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	"github.com/jay-waves/sshore/internal/termui"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

func runKeygen(args cliArguments) (int, error) {
	target := args.operand(0)
	if target == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return 1, err
		}
		target = filepath.Join(home, ".ssh", "id_ed25519")
	}
	target, err := sys.ExpandHome(target)
	if err != nil {
		return 2, err
	}
	for _, name := range []string{target, target + ".pub"} {
		if _, err := os.Lstat(name); err == nil {
			return 1, fmt.Errorf("key file already exists: %s", cleanText(name))
		} else if !os.IsNotExist(err) {
			return 1, err
		}
	}
	passphrase, err := readKeyPassphrase()
	if err != nil {
		return 1, err
	}
	defer clear(passphrase)
	if args.operand(0) == "" {
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return 1, err
		}
	}
	key, err := createKeyPair(target, passphrase)
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(os.Stdout, "%s  %s.pub\n", ssh.FingerprintSHA256(key), cleanText(target))
	digest := sha256.Sum256(key.Marshal())
	fmt.Fprint(os.Stdout, termui.Randomart(digest[:], "ED25519 256", "SHA256"))
	return 0, nil
}

func readKeyPassphrase() ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, fmt.Errorf("keygen requires a terminal to read a passphrase")
	}
	fmt.Fprint(os.Stderr, "Passphrase (Enter for none): ")
	passphrase, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return nil, err
	}
	if len(passphrase) == 0 {
		return nil, nil
	}
	fmt.Fprint(os.Stderr, "Confirm passphrase: ")
	confirm, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	defer clear(confirm)
	if err != nil || !bytes.Equal(passphrase, confirm) {
		clear(passphrase)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("passphrases do not match")
	}
	return passphrase, nil
}

func writeKeyFile(name string, data []byte) error {
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = sys.EnsurePrivateStatePath(name, false)
	if err == nil {
		err = writeFull(file, data)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(name))
	}
	return nil
}

func createKeyPair(target string, passphrase []byte) (ssh.PublicKey, error) {
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	defer clear(private)
	var block *pem.Block
	if len(passphrase) == 0 {
		block, err = ssh.MarshalPrivateKey(private, "")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", passphrase)
	}
	if err != nil {
		return nil, err
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	privatePEM := pem.EncodeToMemory(block)
	defer clear(privatePEM)
	if err := writeKeyFile(target, privatePEM); err != nil {
		return nil, err
	}
	if err := writeKeyFile(target+".pub", ssh.MarshalAuthorizedKey(key)); err != nil {
		return nil, errors.Join(err, os.Remove(target))
	}
	return key, nil
}
func runCopyID(parsed cliArguments) (int, error) {
	host := parsed.operands[0]
	debugf("copying SSH public key: target=%s", host)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	connection := sshio.Options{Host: host, Args: parsed.ssh, Confirm: confirmSSHHost, Secret: promptSSHSecret}
	connection = withSSHDiagnostics(connection, os.Stderr)
	selectKey := func(paths []string) (int, error) {
		if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
			return -1, fmt.Errorf("multiple IdentityFile keys require an interactive terminal")
		}
		choices := make([]string, len(paths))
		for i, path := range paths {
			choices[i] = cleanText(path)
			fmt.Fprintf(os.Stderr, "%d  %s\n", i+1, choices[i])
		}
		for {
			answer, err := readSSHInput(ctx, func(input *termui.Input) (string, error) {
				return input.ReadChoice("Public key: ", choices)
			})
			if err != nil {
				return -1, err
			}
			if index := slices.Index(choices, answer); index >= 0 {
				return index, nil
			}
			if number, err := strconv.Atoi(strings.TrimSpace(answer)); err == nil && number >= 1 && number <= len(paths) {
				return number - 1, nil
			}
			fmt.Fprintln(os.Stderr, "Choose a listed public key by number or press Tab to complete.")
		}
	}
	if err := sshio.CopyID(ctx, connection, parsed.has("--windows-admins"), selectKey, os.Stderr); err != nil {
		debugf("SSH public key installation failed: target=%s error=%v", host, err)
		return 1, err
	}
	debugf("SSH public key is available: target=%s", host)
	fmt.Fprintf(os.Stdout, "Public key is present on %s.\n", cleanText(host))
	return 0, nil
}
