// Command signal-agent runs checks assigned by a Signal server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/niklucky/signal/internal/agent"
	"github.com/niklucky/signal/internal/browser"
)

var version = "dev"

const usage = `signal-agent — runs Signal checks and reports results

Usage:
  signal-agent [run]       run the agent (default)
  signal-agent enroll      register with a server using an enrollment token
  signal-agent version

Run configuration (environment, falling back to the credentials file):
  SIGNAL_SERVER_URL             server URL, e.g. https://signal.example.com
  SIGNAL_AGENT_TOKEN            agent token
  SIGNAL_CREDENTIALS_FILE       credentials file (default /etc/signal-agent/agent.env,
                                written by "signal-agent enroll")
  SIGNAL_ALLOW_PRIVATE_TARGETS  allow checks against private/loopback addresses
                                (default false; keep false on shared agents)
  SIGNAL_CONCURRENCY            max checks running at once (default 32)
  SIGNAL_BROWSER                run browser checks: "auto" finds Chromium/Chrome,
                                or a path to the binary (default off)
  SIGNAL_BROWSER_CONCURRENCY    max browser checks running at once (default 2)
  SIGNAL_BROWSER_NO_SANDBOX     disable Chromium's sandbox (needed as root or in
                                some containers; avoid on shared agents)
  SIGNAL_LOG_LEVEL              debug, info, warn, error (default info)

Enroll:
  signal-agent enroll -server URL [-name NAME] [-out FILE] [-force] [-insecure-http]
  The enrollment token is read from SIGNAL_ENROLL_TOKEN (preferred: it does
  not show up in the process list) or -token.
`

func main() {
	level := slog.LevelInfo
	if v := os.Getenv("SIGNAL_LOG_LEVEL"); v != "" {
		level.UnmarshalText([]byte(v))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "run":
		err = run()
	case "enroll":
		err = enroll(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Print(usage)
		if cmd != "help" && cmd != "-h" && cmd != "--help" {
			os.Exit(2)
		}
	}
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

// config returns a setting from the environment, falling back to the
// credentials file.
func config(file map[string]string, key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return file[key]
}

func run() error {
	var file map[string]string
	path := os.Getenv("SIGNAL_CREDENTIALS_FILE")
	if path == "" && os.Getenv("SIGNAL_AGENT_TOKEN") == "" {
		path = agent.DefaultCredentialsFile
	}
	if path != "" {
		var err error
		file, err = agent.ReadCredentials(path)
		if err != nil && !(errors.Is(err, os.ErrNotExist) && os.Getenv("SIGNAL_CREDENTIALS_FILE") == "") {
			return fmt.Errorf("reading credentials: %w", err)
		}
	}

	allowPrivate, _ := strconv.ParseBool(config(file, "SIGNAL_ALLOW_PRIVATE_TARGETS"))
	concurrency, _ := strconv.Atoi(config(file, "SIGNAL_CONCURRENCY"))
	browserConcurrency, _ := strconv.Atoi(config(file, "SIGNAL_BROWSER_CONCURRENCY"))
	hostname, _ := os.Hostname()
	cfg := agent.Config{
		ServerURL:          config(file, "SIGNAL_SERVER_URL"),
		Token:              config(file, "SIGNAL_AGENT_TOKEN"),
		AllowPrivate:       allowPrivate,
		Version:            version,
		Hostname:           hostname,
		Concurrency:        concurrency,
		BrowserConcurrency: browserConcurrency,
	}
	// Don't keep the token in the environment of anything we might spawn
	// (including the browser).
	os.Unsetenv("SIGNAL_AGENT_TOKEN")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Check the configuration before spending time on the browser.
	if _, err := agent.New(cfg); err != nil {
		fmt.Fprint(os.Stderr, usage)
		return err
	}
	noSandbox, _ := strconv.ParseBool(config(file, "SIGNAL_BROWSER_NO_SANDBOX"))
	cfg.Browser = setupBrowser(ctx, config(file, "SIGNAL_BROWSER"), noSandbox, allowPrivate)
	a, err := agent.New(cfg)
	if err != nil {
		return err
	}
	return a.Run(ctx)
}

// setupBrowser returns a browser runner if browser checks are enabled and
// the browser starts. On failure the agent runs without browser checks, so
// the server does not assign it any.
func setupBrowser(ctx context.Context, setting string, noSandbox, allowPrivate bool) *browser.Runner {
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case "", "off", "false", "0", "no":
		return nil
	case "auto", "on", "true", "1", "yes":
		setting = ""
	}
	path, err := browser.Find(setting)
	if err != nil {
		slog.Error("browser checks disabled: no usable browser (install chromium or set SIGNAL_BROWSER to its path)", "err", err)
		return nil
	}
	r := browser.New(browser.Options{ExecPath: path, NoSandbox: noSandbox, AllowPrivate: allowPrivate})
	tctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := r.SelfTest(tctx); err != nil {
		hint := ""
		if !noSandbox && os.Geteuid() == 0 {
			hint = "; Chromium refuses to run as root with its sandbox: run the agent as a regular user, or set SIGNAL_BROWSER_NO_SANDBOX=1"
		}
		slog.Error("browser checks disabled: the browser failed to start"+hint, "browser", path, "err", err)
		return nil
	}
	if noSandbox {
		slog.Warn("browser sandbox disabled (SIGNAL_BROWSER_NO_SANDBOX); a compromised page renderer runs with the agent's privileges")
	}
	slog.Info("browser checks enabled", "browser", path)
	return r
}

func enroll(args []string) error {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	server := fs.String("server", os.Getenv("SIGNAL_SERVER_URL"), "server URL (https://)")
	token := fs.String("token", "", "enrollment token (prefer SIGNAL_ENROLL_TOKEN)")
	name := fs.String("name", "", "agent name (default: hostname)")
	out := fs.String("out", agent.DefaultCredentialsFile, "credentials file to write")
	force := fs.Bool("force", false, "replace an existing credentials file")
	insecureHTTP := fs.Bool("insecure-http", false, "allow an http:// server URL (development only)")
	fs.Parse(args)
	if *token == "" {
		*token = os.Getenv("SIGNAL_ENROLL_TOKEN")
	}
	if *server == "" || *token == "" {
		return errors.New("enroll needs -server and an enrollment token (SIGNAL_ENROLL_TOKEN or -token)")
	}
	// Stage the credentials file first: a missing or unwritable destination
	// must fail before the server spends the token.
	w, err := agent.StageCredentials(*out, *force)
	if err != nil {
		return err
	}
	hostname, _ := os.Hostname()
	e, err := agent.Enroll(context.Background(), *server, *token, *name, hostname, version, *insecureHTTP)
	if err != nil {
		w.Abort()
		return err
	}
	if err := w.Commit(*server, e.AgentToken); err != nil {
		return fmt.Errorf("enrolled as agent %d but could not save credentials: %w", e.AgentID, err)
	}
	region := e.Region
	if region == "" {
		region = "none"
	}
	fmt.Printf("enrolled as %q (agent %d, region %s); credentials saved to %s\n", e.Name, e.AgentID, region, *out)
	return nil
}
