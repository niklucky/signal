// Command signal-server runs the Signal control plane (web UI + agent API) and
// provides admin subcommands.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/niklucky/signal/internal/secret"
	"github.com/niklucky/signal/internal/server"
	"github.com/niklucky/signal/internal/store"
)

var version = "dev"

const usage = `signal-server — Signal control plane

Usage:
  signal-server [serve]                     run the server (default)
  signal-server migrate                     apply database migrations and exit
  signal-server useradd -email E [-org N]   create a user and org (password from stdin)
  signal-server passwd -email E             set a user's password (from stdin)
  signal-server invite -org ID [-role member|owner] [-note TEXT]
                                            print a one-time invite link to an org
                                            (valid 7 days; uses SIGNAL_BASE_URL)
  signal-server agent add -name N [-region R] [-org ID]
                                            create an agent and print its token;
                                            without -org it joins the shared pool
  signal-server agent enroll-token [-region R] [-uses N] [-ttl 24h] [-org ID]
                                            create an enrollment token for the install
                                            script; without -org agents join the shared pool
  signal-server agent enroll-tokens         list usable enrollment tokens (all orgs and shared)
  signal-server agent revoke-token -id ID   revoke an enrollment token
  signal-server agent list                  list all agents
  signal-server agent rm -id ID             delete an agent
  signal-server version

Environment:
  SIGNAL_DATABASE_URL    Postgres URL (required)
  SIGNAL_SECRET_KEY      base64 32-byte key for secrets at rest (required for serve)
  SIGNAL_LISTEN          listen address (default :8080)
  SIGNAL_BASE_URL        public URL (default http://localhost:8080)
  SIGNAL_COOKIE_SECURE   Secure session cookies (default true)
  SIGNAL_TRUST_PROXY     use X-Forwarded-For for client IP (default false)
  SIGNAL_ALLOW_HTTP_INSTALL  show the agent install command on a plain-http
                         SIGNAL_BASE_URL (development only; default false)
  SIGNAL_RETENTION_DAYS  days of raw results to keep (default 30)
  SIGNAL_ROLLUP_RETENTION_DAYS  days of hourly rollups to keep (default 400)
  SIGNAL_ALLOW_PRIVATE_WEBHOOKS  let webhooks reach private/loopback addresses
                         (default false; webhooks are sent from the server)
  SIGNAL_LOG_LEVEL       debug, info, warn, error (default info)
`

func main() {
	setupLogging()
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "serve":
		err = serve(ctx)
	case "migrate":
		err = withStore(ctx, func(*store.Store) error { return nil })
	case "useradd":
		err = useradd(ctx, args)
	case "passwd":
		err = passwd(ctx, args)
	case "invite":
		err = inviteCmd(ctx, args)
	case "agent":
		err = agentCmd(ctx, args)
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func setupLogging() {
	level := slog.LevelInfo
	if v := os.Getenv("SIGNAL_LOG_LEVEL"); v != "" {
		level.UnmarshalText([]byte(v))
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, err := strconv.ParseBool(os.Getenv(key))
	if err != nil {
		return def
	}
	return v
}

// withStore opens the database, applies migrations and runs fn.
func withStore(ctx context.Context, fn func(*store.Store) error) error {
	dbURL := os.Getenv("SIGNAL_DATABASE_URL")
	if dbURL == "" {
		return errors.New("SIGNAL_DATABASE_URL is required")
	}
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}
	return fn(st)
}

func serve(ctx context.Context) error {
	box, err := secret.NewBox(os.Getenv("SIGNAL_SECRET_KEY"))
	if err != nil {
		return fmt.Errorf("SIGNAL_SECRET_KEY: %w", err)
	}
	retention, err := strconv.Atoi(env("SIGNAL_RETENTION_DAYS", "30"))
	if err != nil {
		return fmt.Errorf("SIGNAL_RETENTION_DAYS: %w", err)
	}
	rollupRetention, err := strconv.Atoi(env("SIGNAL_ROLLUP_RETENTION_DAYS", "400"))
	if err != nil {
		return fmt.Errorf("SIGNAL_ROLLUP_RETENTION_DAYS: %w", err)
	}
	cfg := server.Config{
		BaseURL:              strings.TrimRight(env("SIGNAL_BASE_URL", "http://localhost:8080"), "/"),
		CookieSecure:         envBool("SIGNAL_COOKIE_SECURE", true),
		TrustProxy:           envBool("SIGNAL_TRUST_PROXY", false),
		AllowHTTPInstall:     envBool("SIGNAL_ALLOW_HTTP_INSTALL", false),
		RetentionDays:        retention,
		RollupRetentionDays:  rollupRetention,
		Version:              version,
		AllowPrivateWebhooks: envBool("SIGNAL_ALLOW_PRIVATE_WEBHOOKS", false),
	}
	return withStore(ctx, func(st *store.Store) error {
		srv, err := server.New(cfg, st, box)
		if err != nil {
			return err
		}
		go srv.RunJobs(ctx)
		go srv.RunAlerts(ctx)

		httpSrv := &http.Server{
			Addr:              env("SIGNAL_LISTEN", ":8080"),
			Handler:           srv.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       60 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    64 << 10,
		}
		errc := make(chan error, 1)
		go func() { errc <- httpSrv.ListenAndServe() }()
		slog.Info("signal server listening", "addr", httpSrv.Addr, "version", version, "base_url", cfg.BaseURL)

		select {
		case err := <-errc:
			return err
		case <-ctx.Done():
		}
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	})
}

// readPassword reads a password from the terminal (no echo) or a line from stdin.
func readPassword(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, prompt)
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no password on stdin")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func inviteCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("invite", flag.ExitOnError)
	orgID := fs.Int64("org", 0, "org ID")
	role := fs.String("role", store.RoleMember, "member or owner")
	note := fs.String("note", "", "who the invite is for (a label)")
	fs.Parse(args)
	if *orgID <= 0 {
		return errors.New("-org is required")
	}
	if *role != store.RoleMember && *role != store.RoleOwner {
		return errors.New("-role must be member or owner")
	}
	base := strings.TrimRight(env("SIGNAL_BASE_URL", "http://localhost:8080"), "/")
	return withStore(ctx, func(st *store.Store) error {
		token := secret.NewToken(server.InviteTokenPrefix)
		inv, err := st.CreateInvite(ctx, *orgID, 0, *note, *role, secret.HashToken(token), time.Now().Add(7*24*time.Hour))
		if err != nil {
			return err
		}
		fmt.Printf("invite %d (%s) to org %d, valid until %s:\n%s/invite/%s\n", inv.ID, inv.Role, *orgID, inv.ExpiresAt.UTC().Format(time.RFC3339), base, token)
		return nil
	})
}

func useradd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("useradd", flag.ExitOnError)
	email := fs.String("email", "", "user email")
	org := fs.String("org", "", "organization name (default: email)")
	fs.Parse(args)
	if *email == "" || !strings.Contains(*email, "@") {
		return errors.New("-email is required")
	}
	if *org == "" {
		*org = *email
	}
	pw, err := readPassword("Password: ")
	if err != nil {
		return err
	}
	hash, err := server.HashPassword(pw)
	if err != nil {
		return err
	}
	return withStore(ctx, func(st *store.Store) error {
		u, o, err := st.CreateUserWithOrg(ctx, *email, hash, *org)
		if err != nil {
			return err
		}
		fmt.Printf("created user %s (id %d) in org %q (id %d)\n", u.Email, u.ID, o.Name, o.ID)
		return nil
	})
}

func passwd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	email := fs.String("email", "", "user email")
	fs.Parse(args)
	if *email == "" {
		return errors.New("-email is required")
	}
	pw, err := readPassword("New password: ")
	if err != nil {
		return err
	}
	hash, err := server.HashPassword(pw)
	if err != nil {
		return err
	}
	return withStore(ctx, func(st *store.Store) error {
		u, err := st.UserByEmail(ctx, *email)
		if err != nil {
			return fmt.Errorf("user %s: %w", *email, err)
		}
		if err := st.SetPassword(ctx, u.ID, hash); err != nil {
			return err
		}
		fmt.Println("password updated; existing sessions signed out")
		return nil
	})
}

func agentCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: signal-server agent add|list|rm")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("agent add", flag.ExitOnError)
		name := fs.String("name", "", "agent name")
		region := fs.String("region", "", "region label, e.g. eu-central")
		org := fs.Int64("org", 0, "org ID for a private agent (default: shared pool)")
		fs.Parse(args[1:])
		if *name == "" {
			return errors.New("-name is required")
		}
		reg, err := store.NormalizeRegion(*region)
		if err != nil {
			return err
		}
		*region = reg
		if *org < 0 {
			return errors.New("-org must be a positive org ID (omit it for the shared pool)")
		}
		var orgID *int64
		if *org > 0 {
			orgID = org
		}
		token := secret.NewToken(server.AgentTokenPrefix)
		return withStore(ctx, func(st *store.Store) error {
			a, err := st.CreateAgent(ctx, orgID, *name, *region, secret.HashToken(token))
			if err != nil {
				return err
			}
			scope := "shared"
			if orgID != nil {
				scope = fmt.Sprintf("org %d", *orgID)
			}
			fmt.Fprintf(os.Stderr, "created agent %q (id %d, %s). Token (shown once):\n", a.Name, a.ID, scope)
			fmt.Println(token)
			return nil
		})
	case "enroll-token":
		fs := flag.NewFlagSet("agent enroll-token", flag.ExitOnError)
		region := fs.String("region", "", "region for enrolled agents, e.g. eu-central")
		uses := fs.Int("uses", 1, "how many agents may enroll with this token (1-100)")
		ttl := fs.Duration("ttl", 24*time.Hour, "validity, e.g. 1h, 24h (max 168h)")
		org := fs.Int64("org", 0, "org ID for private agents (default: shared pool)")
		fs.Parse(args[1:])
		reg, err := store.NormalizeRegion(*region)
		if err != nil {
			return err
		}
		if *uses < 1 || *uses > 100 {
			return errors.New("-uses must be between 1 and 100")
		}
		if *ttl <= 0 || *ttl > 7*24*time.Hour {
			return errors.New("-ttl must be between 1s and 168h")
		}
		if *org < 0 {
			return errors.New("-org must be a positive org ID (omit it for the shared pool)")
		}
		var orgID *int64
		if *org > 0 {
			orgID = org
		}
		token := secret.NewToken(server.EnrollTokenPrefix)
		return withStore(ctx, func(st *store.Store) error {
			t, err := st.CreateEnrollmentToken(ctx, orgID, secret.HashToken(token), reg, *uses, time.Now().Add(*ttl))
			if err != nil {
				return err
			}
			scope := "shared pool"
			if orgID != nil {
				scope = fmt.Sprintf("org %d", *orgID)
			}
			base := strings.TrimRight(env("SIGNAL_BASE_URL", "https://signal.example.com"), "/")
			fmt.Fprintf(os.Stderr, "enrollment token %d for %s, %d use(s), expires %s (revoke: signal-server agent revoke-token -id %d)\n\n",
				t.ID, scope, t.UsesLeft, t.ExpiresAt.Format(time.RFC3339), t.ID)
			switch {
			case strings.HasPrefix(base, "https://"):
				fmt.Fprintf(os.Stderr, "Install (paste the token when prompted):\n  curl -fsSL --proto '=https' --tlsv1.2 %s/install-agent.sh | sudo sh -s -- --server %s\n\n", base, base)
			case envBool("SIGNAL_ALLOW_HTTP_INSTALL", false):
				fmt.Fprintf(os.Stderr, "Development install over plain HTTP (trusted networks only):\n  curl -fsSL %s/install-agent.sh | sudo sh -s -- --server %s --insecure-http\n\n", base, base)
			default:
				fmt.Fprintf(os.Stderr, "No install command: SIGNAL_BASE_URL is not https:// (the installer runs as root).\n\n")
			}
			fmt.Fprint(os.Stderr, "Token:\n")
			fmt.Println(token)
			return nil
		})
	case "enroll-tokens":
		return withStore(ctx, func(st *store.Store) error {
			tokens, err := st.ListAllEnrollmentTokens(ctx)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tSCOPE\tREGION\tUSES LEFT\tEXPIRES")
			for _, t := range tokens {
				scope := "shared"
				if t.OrgID != nil {
					scope = fmt.Sprintf("org %d", *t.OrgID)
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%d\t%s\n", t.ID, scope, t.Region, t.UsesLeft, t.ExpiresAt.Format(time.RFC3339))
			}
			return tw.Flush()
		})
	case "revoke-token":
		fs := flag.NewFlagSet("agent revoke-token", flag.ExitOnError)
		id := fs.Int64("id", 0, "enrollment token ID (from enroll-tokens)")
		fs.Parse(args[1:])
		if *id <= 0 {
			return errors.New("-id is required")
		}
		return withStore(ctx, func(st *store.Store) error { return st.DeleteEnrollmentTokenByID(ctx, *id) })
	case "list":
		return withStore(ctx, func(st *store.Store) error {
			agents, err := st.ListAllAgents(ctx)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tREGION\tSCOPE\tVERSION\tLAST SEEN")
			for _, a := range agents {
				scope := "shared"
				if a.OrgID != nil {
					scope = fmt.Sprintf("org %d", *a.OrgID)
				}
				seen := "never"
				if a.LastSeenAt != nil {
					seen = a.LastSeenAt.Format(time.RFC3339)
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", a.ID, a.Name, a.Region, scope, a.Version, seen)
			}
			return tw.Flush()
		})
	case "rm":
		fs := flag.NewFlagSet("agent rm", flag.ExitOnError)
		id := fs.Int64("id", 0, "agent ID")
		fs.Parse(args[1:])
		if *id <= 0 {
			return errors.New("-id is required")
		}
		return withStore(ctx, func(st *store.Store) error { return st.DeleteAgentByID(ctx, *id) })
	}
	return fmt.Errorf("unknown agent subcommand %q", args[0])
}
