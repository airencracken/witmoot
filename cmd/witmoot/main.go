package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	netmail "net/mail"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/airencracken/comfylib/clientip"
	"github.com/airencracken/comfylib/connect"
	"github.com/airencracken/comfylib/keyfile"
	"github.com/airencracken/comfylib/privdrop"
	"github.com/airencracken/comfylib/smtp"

	"witmoot/internal/forum"
	"witmoot/internal/instance"
)

// version is set at build time with -ldflags "-X main.version=...", which the
// Makefile and the release configuration both do.
var version = ""

// buildVersion reports what this binary is: the stamped version, else the
// module version `go install` records, else "devel".
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "devel"
}

func main() {
	if handled, status, err := privdrop.Reexec(provisioningRequest(os.Args[1:], servicePaths())); handled {
		if err != nil {
			slog.Error("witmoot stopped", "error", err)
		}
		os.Exit(status)
	}
	if err := run(); err != nil {
		slog.Error("witmoot stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	return runCommand(os.Args[1:], os.Stdin, os.Stdout)
}

func runServer() error {
	dataDir := env("WITMOOT_DATA_DIR", "./data")
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return err
	}
	dbPath := filepath.Join(dataDir, "witmoot.db")
	// Taken before the database opens: its backup and upgrade can take minutes,
	// and as process 1 in a container a signal nobody handles is ignored.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	migration, err := instance.Acquire(dbPath, true)
	if err != nil {
		return err
	}
	store, err := openInstance(ctx, dbPath, false)
	if closeErr := migration.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	defer closeStore(store)
	serverLock, err := instance.AcquireServer(dbPath)
	if err != nil {
		return err
	}
	defer serverLock.Close()
	secure := env("WITMOOT_SECURE_COOKIES", "false")
	if secure != "true" && secure != "false" {
		return errors.New("WITMOOT_SECURE_COOKIES must be true or false")
	}
	config := forum.Config{Version: buildVersion(), Name: env("WITMOOT_NAME", "Witmoot"), SourceURL: env("WITMOOT_SOURCE_URL", "https://github.com/airencracken/witmoot"), BaseURL: os.Getenv("WITMOOT_BASE_URL"), SecureCookies: secure == "true", ImvaultURL: os.Getenv("WITMOOT_IMVAULT_URL")}
	config.TrustedProxies, err = clientip.ParseTrusted(os.Getenv("WITMOOT_TRUSTED_PROXIES"), "WITMOOT_TRUSTED_PROXIES")
	if err != nil {
		return err
	}
	config.PlainHTTP, err = connect.ParsePlainHTTP("witmoot", os.Getenv("WITMOOT_HOME_HTTP"))
	if err != nil {
		return err
	}
	config.Mail, err = mailConfig(os.Getenv)
	if err != nil {
		return err
	}
	if config.ImvaultURL != "" {
		config.ImageKey, err = loadImageKey(dataDir)
		if err != nil {
			return err
		}
	}
	backups, err := automaticBackups(store, dataDir)
	if err != nil {
		return err
	}
	config.Backups = backups
	app, err := forum.New(store, config)
	if err != nil {
		return err
	}
	wizard, err := firstSetup(store, dataDir, config.BaseURL, env("WITMOOT_ADDR", defaultAddr))
	if err != nil {
		return err
	}
	server := newHTTPServer(env("WITMOOT_ADDR", defaultAddr), wizard.Wrap(app))
	backupCtx, cancelBackups := context.WithCancel(ctx)
	backupsDone := make(chan struct{})
	go func() {
		defer close(backupsDone)
		if wizard.Wait(backupCtx) == nil {
			backups.Run(backupCtx)
		}
	}()
	defer func() { cancelBackups(); <-backupsDone }()
	backgroundDone := make(chan struct{})
	go func() {
		defer close(backgroundDone)
		if wizard.Wait(backupCtx) == nil {
			app.RunBackground(backupCtx)
		}
	}()
	defer func() { cancelBackups(); <-backgroundDone }()
	warnUntrustedProxy(server.Addr, config.TrustedProxies)
	done := make(chan error, 2)
	if addr := os.Getenv("WITMOOT_SSH_ADDR"); addr != "" {
		hostKey := env("WITMOOT_SSH_HOST_KEY", filepath.Join(dataDir, "ssh-host-ed25519"))
		terminal, err := app.SSHServer(os.Getenv("WITMOOT_SSH_KEYS_FILE"), hostKey)
		if err != nil {
			return fmt.Errorf("configure Witmoot SSH: %w", err)
		}
		sshListener, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen for Witmoot SSH: %w", err)
		}
		defer sshListener.Close()
		defer terminal.Close()
		go func() { done <- terminal.Serve(sshListener) }()
		slog.Info("Witmoot SSH is ready", "address", sshListener.Addr().String())
	}
	go func() {
		slog.Info("Witmoot is ready", "version", buildVersion(), "address", server.Addr)
		done <- server.ListenAndServe()
	}()
	// Request counts are held in memory between flushes; write the rest on
	// the way out.
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := app.Flush(flush); err != nil {
			slog.Warn("save site health counts", "error", err)
		}
	}()
	var serveErr error
	select {
	case serveErr = <-done:
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(serveErr, server.Shutdown(shutdown))
}

// loadImageKey returns the key that encrypts members' Imvault tokens, creating
// it on first use. The file holds exactly 32 raw bytes, as it always has, so
// existing keys load unchanged; losing it disconnects every member's images.
func loadImageKey(dataDir string) ([]byte, error) {
	path := filepath.Join(dataDir, "imvault.key")
	key, err := keyfile.LoadOrCreate(path, 32, keyfile.Raw)
	if errors.Is(err, keyfile.ErrInvalid) {
		return nil, fmt.Errorf("%s: %w; restore it from backup", path, err)
	}
	return key, err
}

// newHTTPServer leaves body read and response write deadlines to the
// application, which sets them per request: uploads may take as long as the
// reverse proxies allow, while ordinary forms stay tightly bounded.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 16}
}

// defaultAddr matches the packaged services and proxy examples, and leaves
// 8080 free for an Imvault server on the same machine.
const defaultAddr = "127.0.0.1:8082"

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// mailConfig reads the optional SMTP relay through lookup, which returns one
// WITMOOT_* setting or "". An empty WITMOOT_SMTP_HOST leaves mail disabled;
// everything else is only validated when a relay is configured.
func mailConfig(lookup func(string) string) (smtp.Config, error) {
	host := lookup("WITMOOT_SMTP_HOST")
	if host == "" {
		return smtp.Config{}, nil
	}
	port, err := strconv.Atoi(cmp.Or(lookup("WITMOOT_SMTP_PORT"), "587"))
	if err != nil || port < 1 || port > 65535 {
		return smtp.Config{}, errors.New("WITMOOT_SMTP_PORT must be a whole number from 1 to 65535")
	}
	mode, err := smtp.ParseTLSMode(lookup("WITMOOT_SMTP_TLS"))
	if err != nil {
		return smtp.Config{}, fmt.Errorf("WITMOOT_SMTP_TLS: %w", err)
	}
	from, err := mailSender(lookup)
	if err != nil {
		return smtp.Config{}, err
	}
	return smtp.Config{
		Host:     host,
		Port:     port,
		Username: lookup("WITMOOT_SMTP_USERNAME"),
		Password: lookup("WITMOOT_SMTP_PASSWORD"),
		From:     from,
		Mode:     mode,
	}, nil
}

// mailSender returns the From address. WITMOOT_SMTP_FROM wins; otherwise the
// board sends as no-reply at the domain in WITMOOT_BASE_URL, so relays see a
// real domain rather than localhost. With neither, mail cannot be enabled.
func mailSender(lookup func(string) string) (string, error) {
	if from := lookup("WITMOOT_SMTP_FROM"); from != "" {
		canonical, err := smtp.ParseFrom(from)
		if err != nil {
			return "", fmt.Errorf("WITMOOT_SMTP_FROM: %w", err)
		}
		return canonical, nil
	}
	host := ""
	if base, err := url.Parse(lookup("WITMOOT_BASE_URL")); err == nil {
		host = base.Hostname()
	}
	if host == "" || net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return "", errors.New("set WITMOOT_SMTP_FROM, or a WITMOOT_BASE_URL with a domain name, when WITMOOT_SMTP_HOST is set")
	}
	return (&netmail.Address{Name: cmp.Or(lookup("WITMOOT_NAME"), "Witmoot"), Address: "no-reply@" + host}).String(), nil
}
