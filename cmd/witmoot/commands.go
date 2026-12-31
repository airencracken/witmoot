package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/airencracken/comfylib/password"
	"io"
	"os"
	"path/filepath"

	"github.com/airencracken/comfylib/proxyconfig"
	"github.com/airencracken/comfylib/svcconfig"

	"witmoot/contrib"
	"witmoot/internal/forum"
	"witmoot/internal/instance"
)

const commandHelp = `witmoot - a little bulletin board for your people

Usage: witmoot [COMMAND] [OPTIONS]

Commands:
  serve          Start the HTTP server (the default with no command).
  sandbox        Start the server inside Bubblewrap (Linux).
  setup          Show the private key for setting up the first owner in a browser.
  create-owner   Create a new owner.
  set-password   Replace an account's password and sign it out everywhere.
  reset-link     Print a single-use password reset link.
  list-users     List accounts with their roles and email addresses.
  admin          Manage accounts interactively (needs a terminal).
  migrate        Back up and migrate the database with the server stopped.
                 --without-backup skips the backup, for a full disk.
  rehearse-restore Check a backup and migrate a disposable copy.
  proxy-config   Print a Caddy, nginx, or Apache HTTPS site configuration.
  version        Print the build version (also --version).
  help [COMMAND] Show help for a command (COMMAND --help works too).

Server configuration uses environment variables:
  WITMOOT_ADDR            Listen address (default: 127.0.0.1:8082).
  WITMOOT_SSH_ADDR        Optional SSH listen address.
  WITMOOT_SSH_KEYS_FILE   Account-to-public-key associations.
  WITMOOT_SSH_HOST_KEY    Optional persistent SSH host key path.
  WITMOOT_DATA_DIR        Database directory (default: ./data).
  WITMOOT_NAME            Board name (default: Witmoot).
  WITMOOT_SOURCE_URL      Footer source link (default: upstream repository).
  WITMOOT_BASE_URL        Public origin, for example https://board.example.org.
  WITMOOT_SECURE_COOKIES  HTTPS base URLs enable automatically.
  WITMOOT_TRUSTED_PROXIES Comma-separated proxy IPs/CIDRs; empty trusts none.
  WITMOOT_HOME_HTTP       true lets Overlook connect without encryption at home; or list names.
  WITMOOT_IMVAULT_URL     Optional HTTPS origin of your Imvault image host.
  WITMOOT_SMTP_HOST       Optional SMTP relay; empty leaves mail disabled.
  WITMOOT_SMTP_PORT       Relay port (default: 587).
  WITMOOT_SMTP_USERNAME   Relay username, if it needs one.
  WITMOOT_SMTP_PASSWORD   Relay password, if it needs one.
  WITMOOT_SMTP_FROM       From address (default: no-reply@ the WITMOOT_BASE_URL domain).
  WITMOOT_SMTP_TLS        starttls (default), implicit, or none.
  WITMOOT_BACKUP_INTERVAL Time between automatic backups (default: 24h; 0 turns them off).
  WITMOOT_BACKUP_KEEP     Automatic backups to keep (default: 7).
  WITMOOT_BACKUP_MAX_BYTES      Total size cap for kept backups (default: 10 GiB).
  WITMOOT_BACKUP_COPY_MAX_BYTES Size cap for one uncompressed copy (default: 5 GiB).
  SSL_CERT_FILE           Optional PEM bundle of trusted CAs, also used in the sandbox.

Service settings live in /etc/conf.d/witmoot (OpenRC) or /etc/witmoot/witmoot.env
(systemd). Account commands read WITMOOT_DATA_DIR and site settings from there
when they are not set, and act as the service user when run as root.

Examples:
  WITMOOT_DATA_DIR=/var/lib/witmoot witmoot serve
  witmoot create-owner --username alex --password-prompt
  witmoot create-owner --username alex --password-stdin < password-file
  witmoot set-password --username freya --password-prompt
  witmoot reset-link --username freya --expires 48h
  witmoot proxy-config caddy --domain board.example.org > witmoot.Caddyfile

Logs go to stdout and stderr: journald under systemd, /var/log/witmoot.log under
OpenRC, rotated by /etc/logrotate.d/witmoot. Deployment guides: docs/deployment.md and docs/reverse-proxies.md.`

func runCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return runServer()
	}
	switch args[0] {
	case "sandbox":
		return runSandbox(args[1:], stdout)
	case "version":
		return printVersion(args[1:], stdout)
	case "--version":
		if len(args) != 1 {
			return errors.New("usage: witmoot --version")
		}
		return printVersion(nil, stdout)
	case "serve":
		return serve(args[1:], stdout)
	case "setup":
		return setupCommand(args[1:], stdout, servicePaths())
	case "create-owner":
		return createOwner(args[1:], stdin, stdout)
	case "set-password":
		return setPassword(args[1:], stdin, stdout)
	case "reset-link":
		return resetLink(args[1:], stdout)
	case "rehearse-restore":
		return rehearseRestore(args[1:], stdout)
	case "migrate":
		return migrateDatabase(args[1:], stdout)
	case "list-users":
		return listUsers(args[1:], stdout)
	case "admin":
		return runAdmin(args[1:], stdout)
	case "proxy-config":
		return proxyconfig.Run(contrib.ProxySpec(), args[1:], stdout)
	case "help":
		if len(args) == 2 && (commandSummary[args[1]] != "" || args[1] == "proxy-config") {
			return runCommand([]string{args[1], "--help"}, stdin, stdout)
		}
		if len(args) != 1 {
			return errors.New("usage: witmoot help [COMMAND]; use witmoot --help for commands")
		}
		fallthrough
	case "--help", "-h":
		if len(args) != 1 {
			return errors.New("use witmoot help COMMAND for command-specific help")
		}
		_, err := fmt.Fprintln(stdout, commandHelp)
		return err
	default:
		return fmt.Errorf("unknown command %q; use witmoot --help", args[0])
	}
}

func serve(args []string, out io.Writer) error {
	flags := commandFlags("serve", out)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected server arguments; use witmoot serve --help")
	}
	return runServer()
}

func commandFlags(command string, out io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("witmoot "+command, flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		// A flag set's Usage cannot report a failed write; PrintDefaults
		// below drops write errors in the same way.
		_, _ = fmt.Fprintf(out, "Usage: witmoot %s [OPTIONS]\n\n%s\n\n", command, commandSummary[command])
		flags.PrintDefaults()
	}
	return flags
}

func createOwner(args []string, stdin io.Reader, stdout io.Writer) error {
	return createOwnerWithConfigPaths(args, stdin, stdout, servicePaths())
}

func createOwnerWithConfigPaths(args []string, stdin io.Reader, stdout io.Writer, paths svcconfig.Paths) error {
	flags := commandFlags("create-owner", stdout)
	data := flags.String("data-dir", "", "private data directory (defaults to the installed service)")
	username := flags.String("username", "", "owner username (required)")
	source := password.Flags(flags)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *username == "" {
		return errors.New("usage: witmoot create-owner --username NAME [--password-prompt | --password-stdin | --password-file PATH] [--data-dir DIRECTORY]")
	}
	value, err := source.Read(stdin, stdout)
	if err != nil {
		return err
	}
	if message := forum.ValidateCredentials(*username, value); message != "" {
		return errors.New(message)
	}
	hash, err := forum.HashPassword(value)
	if err != nil {
		return err
	}
	dataDir, err := accountDataDirectory(paths, *data)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return err
	}
	dbPath := filepath.Join(dataDir, "witmoot.db")
	open := forum.OpenCurrentStore
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		open = forum.OpenStore
	}
	lock, err := instance.Acquire(dbPath, false)
	if err != nil {
		return err
	}
	defer lock.Close()
	store, err := open(dbPath)
	if err != nil {
		return err
	}
	defer closeStore(store)
	if err := store.CreateOwner(context.Background(), *username, hash); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Owner created. Start Witmoot, sign in, and invite your people.")
	return err
}
