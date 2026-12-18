package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/KuaqSon/croniche/apps/croniche/internal/service"
	"github.com/KuaqSon/croniche/apps/croniche/internal/store"
	"golang.org/x/term"
)

// maxPasswordInput bounds what is read from a pipe; the service enforces the real limit.
const maxPasswordInput = 4096

// geteuid is replaced in tests to stand for another user.
var geteuid = os.Geteuid

// checkOwner refuses a data directory that uid does not own: files created by
// another user (root, typically) would stop "serve" from opening the database.
func checkOwner(dir string, uid int) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("data directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("data directory %s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return fmt.Errorf("%s is owned by uid %d; run this command as the user that owns it", dir, st.Uid)
	}
	return nil
}

// setAdmin creates the login account, or resets its name and password, while
// "serve" is stopped.
func setAdmin(ctx context.Context, dataDir, username string, stdin *os.File, stderr io.Writer) error {
	if err := service.ValidateUsername(username); err != nil { // before the prompt, like every check below
		return err
	}
	if err := checkOwner(dataDir, geteuid()); err != nil {
		return err
	}
	syscall.Umask(0o077)
	st, err := store.Open(dataDir) // before the prompt, so a busy directory fails early
	if errors.Is(err, store.ErrLocked) {
		return errors.New(`the data directory is in use; stop "croniche serve" first`)
	}
	if err != nil {
		return err
	}
	defer st.Close()
	password, err := readPassword(ctx, stdin, stderr)
	if err != nil {
		return err
	}
	created, err := service.New(service.Config{Store: st}).SetAdmin(ctx, username, password)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		abs = dataDir
	}
	if created {
		fmt.Fprintf(stderr, "created account %q in %s\n", username, abs)
	} else {
		fmt.Fprintf(stderr, "updated account %q in %s; all sessions were logged out\n", username, abs)
	}
	return nil
}

func readPassword(ctx context.Context, stdin *os.File, stderr io.Writer) (string, error) {
	fd := int(stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := bufio.NewReader(io.LimitReader(stdin, maxPasswordInput+2)).ReadString('\n')
		if err != nil && err != io.EOF {
			return "", err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" {
			return "", errors.New("no password on stdin")
		}
		if len(line) > maxPasswordInput {
			return "", fmt.Errorf("password longer than %d bytes", maxPasswordInput)
		}
		return line, nil
	}
	// The signal handler in main swallows Ctrl-C, so ReadPassword would never
	// return and the terminal would stay silent: restore it ourselves.
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	type result struct {
		pw  string
		err error
	}
	done := make(chan result, 1)
	go func() { // on cancel this stays blocked; the process exits
		ask := func(prompt string) (string, error) {
			fmt.Fprint(stderr, prompt)
			b, err := term.ReadPassword(fd)
			fmt.Fprintln(stderr)
			return string(b), err
		}
		pw, err := ask("Password: ")
		if err == nil {
			var again string
			if again, err = ask("Repeat password: "); err == nil && again != pw {
				err = errors.New("passwords do not match")
			}
		}
		done <- result{pw, err}
	}()
	select {
	case r := <-done:
		return r.pw, r.err
	case <-ctx.Done():
		term.Restore(fd, state)
		return "", errors.New("cancelled")
	}
}
