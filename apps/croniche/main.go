// Command croniche is a self-hosted cron manager: "serve" owns the data and the
// schedule, "runner" executes jobs under another user.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
)

const usage = `usage:
  croniche serve  -data <dir> -runner-socket <path> [-key <path>] [-port <n>] [-telegram-api <url>]
  croniche runner [-socket <path>]
  croniche admin  -data <dir> -username <name>   (the password is read from the terminal or stdin)
  croniche version
`

// errUsage marks a command line mistake: the usage text is printed and the exit code is 2.
var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin *os.File, stdout, stderr io.Writer) int {
	err := dispatch(ctx, args, stdin, stdout, stderr)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintln(stderr, "croniche:", strings.TrimPrefix(err.Error(), "usage: "))
		fmt.Fprint(stderr, usage)
		return 2
	default:
		fmt.Fprintln(stderr, "croniche:", err)
		return 1
	}
}

func dispatch(ctx context.Context, args []string, stdin *os.File, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: missing command", errUsage)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are reported once, by run
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	slog.SetDefault(logger)
	switch args[0] {
	case "serve":
		data := fs.String("data", "", "data directory")
		sock := fs.String("runner-socket", "", "runner socket path")
		key := fs.String("key", "", "secret key file (default <data>/secret.key)")
		port := fs.Int("port", 8080, "HTTP port on 127.0.0.1 (0 lets the system choose)")
		tgAPI := fs.String("telegram-api", "", "Telegram Bot API root (default: the official API)")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		if *data == "" || *sock == "" {
			return fmt.Errorf("%w: -data and -runner-socket are required", errUsage)
		}
		if *port < 0 || *port > 65535 {
			return fmt.Errorf("%w: -port must be between 0 and 65535", errUsage)
		}
		if *key == "" {
			*key = filepath.Join(*data, "secret.key")
		}
		return serve(ctx, serveConfig{dataDir: *data, runnerSocket: *sock, keyPath: *key, port: *port, telegramAPI: *tgAPI})
	case "runner":
		sock := fs.String("socket", "", "socket path (default: socket from systemd)")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		return runRunner(ctx, *sock)
	case "admin":
		data := fs.String("data", "", "data directory")
		user := fs.String("username", "", "login name")
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		if *data == "" || *user == "" {
			return fmt.Errorf("%w: -data and -username are required", errUsage)
		}
		return setAdmin(ctx, *data, *user, stdin, stderr)
	case "version":
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		fmt.Fprintln(stdout, version())
		return nil
	default:
		return fmt.Errorf("%w: unknown command %q", errUsage, args[0])
	}
}

// version names the build: the module version, then the commit it was built from.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "croniche (devel)"
	}
	v := "croniche " + info.Main.Version
	var rev, dirty string
	for _, s := range info.Settings {
		switch {
		case s.Key == "vcs.revision":
			rev = s.Value[:min(7, len(s.Value))]
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "-dirty"
		}
	}
	if rev != "" {
		v += " " + rev + dirty
	}
	return v
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, fs.Arg(0))
	}
	return nil
}
