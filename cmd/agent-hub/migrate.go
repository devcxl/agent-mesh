package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/notification"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	sqlfs "github.com/devcxl/agent-mesh/sql"
)

func openMigrationProvider(dbURL string) (*goose.Provider, *sql.DB, error) {
	if strings.TrimSpace(dbURL) == "" {
		return nil, nil, errors.New("--db-url or DATABASE_URL is required")
	}
	sub, err := fs.Sub(sqlfs.Migrations, "migrations")
	if err != nil {
		return nil, nil, fmt.Errorf("load embedded migrations: %w", err)
	}
	sqlDB, err := sql.Open("pgx", dbURL)
	if err != nil {
		return nil, nil, fmt.Errorf("open migration database: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, sub)
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("init goose provider: %w", err)
	}
	return provider, sqlDB, nil
}

func applyEmbeddedMigrations(ctx context.Context, dbURL string) (int64, int, error) {
	provider, sqlDB, err := openMigrationProvider(dbURL)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = sqlDB.Close() }()

	results, err := provider.Up(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("apply migrations: %w", err)
	}
	current, _, err := provider.GetVersions(ctx)
	if err != nil {
		return 0, len(results), fmt.Errorf("query schema version: %w", err)
	}
	return current, len(results), nil
}

func runMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	action := "up"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = strings.ToLower(strings.TrimSpace(args[0]))
		args = args[1:]
	}

	fsFlag := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fsFlag.SetOutput(stderr)
	var dbURL string
	var jsonOut bool
	fsFlag.StringVar(&dbURL, "db-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL")
	fsFlag.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := fsFlag.Parse(args); err != nil {
		return err
	}
	if fsFlag.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fsFlag.Args(), " "))
	}

	provider, sqlDB, err := openMigrationProvider(dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = sqlDB.Close() }()

	switch action {
	case "up":
		results, err := provider.Up(ctx)
		if err != nil {
			return fmt.Errorf("apply migrations: %w", err)
		}
		current, target, err := provider.GetVersions(ctx)
		if err != nil {
			return fmt.Errorf("query schema version: %w", err)
		}
		if jsonOut {
			return json.NewEncoder(stdout).Encode(map[string]any{
				"applied": len(results),
				"current": current,
				"target":  target,
			})
		}
		fmt.Fprintf(stdout, "Migrations up to date: applied=%d version=%d/%d\n", len(results), current, target)
		return nil
	case "version":
		current, target, err := provider.GetVersions(ctx)
		if err != nil {
			return fmt.Errorf("query schema version: %w", err)
		}
		if jsonOut {
			return json.NewEncoder(stdout).Encode(map[string]any{
				"current": current,
				"target":  target,
				"pending": current < target,
			})
		}
		fmt.Fprintf(stdout, "Schema version: %d (embedded target: %d)\n", current, target)
		return nil
	case "status":
		statuses, err := provider.Status(ctx)
		if err != nil {
			return fmt.Errorf("migration status: %w", err)
		}
		if jsonOut {
			return json.NewEncoder(stdout).Encode(statuses)
		}
		for _, st := range statuses {
			appliedAt := "pending"
			if !st.AppliedAt.IsZero() {
				appliedAt = st.AppliedAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(stdout, "%05d  %-8s  %s\n", st.Source.Version, st.State, appliedAt)
		}
		return nil
	default:
		return fmt.Errorf("unknown migrate subcommand %q (want up|status|version)", action)
	}
}

type hubDoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
}

func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg := LoadConfigFromEnv()

	fsFlag := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fsFlag.SetOutput(stderr)
	var jsonOut bool
	fsFlag.StringVar(&cfg.DatabaseURL, "db-url", cfg.DatabaseURL, "PostgreSQL connection URL")
	fsFlag.StringVar(&cfg.PublicAddr, "public-addr", cfg.PublicAddr, "Public HTTPS/HTTP listen address")
	fsFlag.StringVar(&cfg.InternalAddr, "internal-addr", cfg.InternalAddr, "Internal WireGuard plane listen address")
	fsFlag.BoolVar(&cfg.AllowInsecurePublicHTTP, "allow-insecure-http", cfg.AllowInsecurePublicHTTP, "Allow plain HTTP on public plane")
	fsFlag.BoolVar(&cfg.WGEnabled, "wg-enabled", cfg.WGEnabled, "Enable kernel WireGuard peer replay and handshake polling")
	fsFlag.BoolVar(&jsonOut, "json", false, "Output JSON")
	if err := fsFlag.Parse(args); err != nil {
		return err
	}

	var checks []hubDoctorCheck
	add := func(name, status, detail string) {
		checks = append(checks, hubDoctorCheck{Name: name, Status: status, Detail: detail})
	}

	if len(cfg.ParseWarnings) > 0 {
		add("env_parse", "warn", strings.Join(cfg.ParseWarnings, "; "))
	} else {
		add("env_parse", "ok", "all configured environment variables parsed cleanly")
	}

	if err := cfg.ValidateServe(); err != nil {
		add("config", "fail", err.Error())
	} else {
		add("config", "ok", "serve configuration valid")
	}

	if _, err := vault.LoadKeyringFromEnv(); err != nil {
		add("vault_kek", "fail", err.Error())
	} else {
		add("vault_kek", "ok", "primary KEK loaded")
	}

	if err := validatePublicListenerConfig(cfg); err != nil {
		add("tls_listener", "fail", err.Error())
	} else if cfg.AllowInsecurePublicHTTP && cfg.PublicTLSCertFile == "" && len(cfg.ACMEDomains) == 0 {
		add("tls_listener", "warn", "plaintext HTTP enabled on public plane (development only)")
	} else {
		add("tls_listener", "ok", "TLS/ACME configured")
	}

	if _, _, err := buildStorageBackend(cfg); err != nil {
		add("storage", "fail", err.Error())
	} else {
		add("storage", "ok", fmt.Sprintf("backend=%s configured", cfg.StorageBackend))
	}

	if cfg.VAPIDPrivateKey != "" {
		if _, err := notification.ParseVAPIDKeyPair(cfg.VAPIDPublicKey, cfg.VAPIDPrivateKey); err != nil {
			add("vapid", "fail", err.Error())
		} else {
			add("vapid", "ok", "VAPID key pair valid")
		}
	} else if cfg.VAPIDAllowEphemeral {
		add("vapid", "warn", "ephemeral VAPID mode enabled; push subscriptions reset on restart")
	} else {
		add("vapid", "ok", "disabled (optional)")
	}

	if cfg.WGEnabled {
		if strings.TrimSpace(cfg.HubWGPublicKey) == "" || strings.TrimSpace(cfg.HubWGEndpoint) == "" {
			add("wireguard_metadata", "fail", "AGENT_MESH_HUB_WG_PUBLIC_KEY and AGENT_MESH_HUB_WG_ENDPOINT are required when WG is enabled")
		} else {
			add("wireguard_metadata", "ok", fmt.Sprintf("endpoint=%s", cfg.HubWGEndpoint))
		}
		for _, bin := range []string{"wg", "nft", "conntrack"} {
			if path, err := exec.LookPath(bin); err != nil {
				add("tool_"+bin, "fail", fmt.Sprintf("%s not found in PATH (required when WireGuard is enabled)", bin))
			} else {
				add("tool_"+bin, "ok", path)
			}
		}
	}

	if cfg.DatabaseURL != "" {
		dbCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		pool, err := db.NewPool(dbCtx, cfg.DatabaseURL)
		if err != nil {
			add("database", "fail", err.Error())
		} else {
			defer pool.Close()
			add("database", "ok", "connected")

			var bypassRLS bool
			if err := pool.QueryRow(dbCtx, "SELECT rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&bypassRLS); err == nil {
				if bypassRLS {
					add("database_role", "warn", "connected role has BYPASSRLS; use NOBYPASSRLS role (agent_mesh_app) for `agent-hub serve`")
				} else {
					add("database_role", "ok", "role enforces RLS (NOBYPASSRLS)")
				}
			}

			for _, ext := range []string{"vector", "pg_trgm"} {
				var exists bool
				if err := pool.QueryRow(dbCtx, "SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = $1)", ext).Scan(&exists); err != nil || !exists {
					add("extension_"+ext, "fail", fmt.Sprintf("PostgreSQL extension %q is not installed", ext))
				} else {
					add("extension_"+ext, "ok", "installed")
				}
			}

			if provider, sqlDB, err := openMigrationProvider(cfg.DatabaseURL); err == nil {
				current, target, verr := provider.GetVersions(dbCtx)
				_ = sqlDB.Close()
				if verr != nil {
					add("schema_version", "fail", verr.Error())
				} else if current < target {
					add("schema_version", "fail", fmt.Sprintf("version %d/%d (run `agent-hub migrate up`)", current, target))
				} else {
					add("schema_version", "ok", fmt.Sprintf("version %d/%d", current, target))
				}
			}
		}
	}

	fails, warns := 0, 0
	for _, c := range checks {
		switch c.Status {
		case "fail":
			fails++
		case "warn":
			warns++
		}
	}

	if jsonOut {
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"ok":     fails == 0,
			"fails":  fails,
			"warns":  warns,
			"checks": checks,
		})
	} else {
		for _, c := range checks {
			fmt.Fprintf(stdout, "[%-4s] %-20s %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		}
		if fails > 0 {
			fmt.Fprintf(stdout, "doctor: %d check(s) failed, %d warning(s)\n", fails, warns)
		} else if warns > 0 {
			fmt.Fprintf(stdout, "doctor: passed with %d warning(s)\n", warns)
		} else {
			fmt.Fprintln(stdout, "doctor: all checks passed")
		}
	}
	if fails > 0 {
		return fmt.Errorf("%d doctor check(s) failed", fails)
	}
	return nil
}
