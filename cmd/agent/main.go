// Command signal-agent runs checks assigned by a Signal server.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/niklucky/signal/internal/agent"
)

var version = "dev"

const usage = `signal-agent — runs Signal checks and reports results

Environment:
  SIGNAL_SERVER_URL             server URL, e.g. https://signal.example.com (required)
  SIGNAL_AGENT_TOKEN            agent token from the UI or "signal-server agent add" (required)
  SIGNAL_ALLOW_PRIVATE_TARGETS  allow checks against private/loopback addresses (default false;
                                keep false on shared agents)
  SIGNAL_CONCURRENCY            max checks running at once (default 32)
  SIGNAL_LOG_LEVEL              debug, info, warn, error (default info)
`

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			fmt.Println(version)
			return
		default:
			fmt.Print(usage)
			return
		}
	}
	level := slog.LevelInfo
	if v := os.Getenv("SIGNAL_LOG_LEVEL"); v != "" {
		level.UnmarshalText([]byte(v))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	allowPrivate, _ := strconv.ParseBool(os.Getenv("SIGNAL_ALLOW_PRIVATE_TARGETS"))
	concurrency, _ := strconv.Atoi(os.Getenv("SIGNAL_CONCURRENCY"))
	hostname, _ := os.Hostname()

	a, err := agent.New(agent.Config{
		ServerURL:    os.Getenv("SIGNAL_SERVER_URL"),
		Token:        os.Getenv("SIGNAL_AGENT_TOKEN"),
		AllowPrivate: allowPrivate,
		Version:      version,
		Hostname:     hostname,
		Concurrency:  concurrency,
	})
	if err != nil {
		slog.Error(err.Error())
		fmt.Fprint(os.Stderr, "\n"+usage)
		os.Exit(1)
	}
	// Don't keep the token in the environment of anything we might spawn.
	os.Unsetenv("SIGNAL_AGENT_TOKEN")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Run(ctx); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}
