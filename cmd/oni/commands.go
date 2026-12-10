package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"text/template"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/onipixel/oniworks/framework/config"
	"github.com/onipixel/oniworks/framework/secrets"
	"github.com/onipixel/oniworks/stubs"
	"github.com/spf13/cobra"
)

// ─────────────────────────── oni new ──────────────────────────────

var newCmd = &cobra.Command{
	Use:   "new <name>",
	Short: "Create a new OniWorks application",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		frontend, _ := cmd.Flags().GetBool("frontend")
		force, _ := cmd.Flags().GetBool("force")
		return scaffoldNew(args[0], frontend, force)
	},
}

func init() {
	newCmd.Flags().Bool("frontend", false, "include Vite + TypeScript + Tailwind CSS frontend")
	newCmd.Flags().Bool("force", false, "overwrite the target directory if it already exists")
}

// ─────────────────────────── oni serve ────────────────────────────

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the development server (hot-reload via Air if available)",
	RunE: func(cmd *cobra.Command, args []string) error {
		// The app reads APP_PORT in Application.Serve. Set it only when --port
		// was given, so a plain `oni serve` keeps server.port from the config.
		env := os.Environ()
		if port, _ := cmd.Flags().GetString("port"); port != "" {
			fmt.Printf("Starting OniWorks dev server on :%s\n", port)
			env = append(env, "APP_PORT="+port)
		} else {
			fmt.Println("Starting OniWorks dev server")
		}
		if airPath, err := exec.LookPath("air"); err == nil {
			c := exec.Command(airPath)
			c.Stdout, c.Stderr = os.Stdout, os.Stderr
			c.Env = env
			return c.Run()
		}
		c := exec.Command("go", "run", ".")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		c.Env = env
		return c.Run()
	},
}

func init() {
	serveCmd.Flags().StringP("port", "p", "", "port to listen on (default: server.port from the config, 8080)")
}

// ─────────────────────────── oni build ────────────────────────────

var buildCmd = &cobra.Command{
	Use:   "build",
	Short: "Compile the production binary",
	RunE: func(cmd *cobra.Command, args []string) error {
		out, _ := cmd.Flags().GetString("output")
		if out == "" {
			wd, _ := os.Getwd()
			out = filepath.Base(wd)
			if runtime.GOOS == "windows" {
				out += ".exe"
			}
		}
		fmt.Printf("Building → %s\n", out)
		c := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, ".")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		return c.Run()
	},
}

func init() { buildCmd.Flags().StringP("output", "o", "", "output binary path") }

// ─────────────────────────── oni deploy ───────────────────────────

var deployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy with Caddy + automatic Let's Encrypt TLS",
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Println("Starting Oni Deploy (Caddy + Let's Encrypt)...")
		return runAppCommand("deploy")
	},
}

// ─────────────────────────── migrations ───────────────────────────

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Run all pending migrations",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("migrate") },
}

var migrateRollbackCmd = &cobra.Command{
	Use:   "migrate:rollback",
	Short: "Roll back the last migration batch",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("migrate:rollback") },
}

var migrateFreshCmd = &cobra.Command{
	Use:   "migrate:fresh",
	Short: "Drop all tables and re-run all migrations",
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Print("WARNING: This will drop ALL tables. Type 'yes' to continue: ")
		var answer string
		fmt.Scan(&answer)
		if strings.TrimSpace(answer) != "yes" {
			fmt.Println("Aborted.")
			return nil
		}
		return runAppCommand("migrate:fresh")
	},
}

var migrateStatusCmd = &cobra.Command{
	Use:   "migrate:status",
	Short: "Show the status of each migration",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("migrate:status") },
}

// ─────────────────────────── db:seed ──────────────────────────────

var dbSeedCmd = &cobra.Command{
	Use:   "db:seed",
	Short: "Run database seeders",
	RunE: func(cmd *cobra.Command, args []string) error {
		class, _ := cmd.Flags().GetString("class")
		sub := "db:seed"
		if class != "" {
			sub += ":" + class
		}
		return runAppCommand(sub)
	},
}

func init() { dbSeedCmd.Flags().String("class", "", "run a specific seeder class") }

// ─────────────────────────── route:list ───────────────────────────

var routeListCmd = &cobra.Command{
	Use:   "route:list",
	Short: "List all registered routes",
	RunE: func(cmd *cobra.Command, args []string) error {
		asJSON, _ := cmd.Flags().GetBool("json")
		sub := "route:list"
		if asJSON {
			sub += " json"
		}
		return runAppCommand(sub)
	},
}

func init() { routeListCmd.Flags().Bool("json", false, "output routes as JSON") }

// ─────────────────────────── key:generate ─────────────────────────

var keyGenerateCmd = &cobra.Command{
	Use:   "key:generate",
	Short: "Generate and set a new APP_KEY",
	RunE: func(cmd *cobra.Command, args []string) error {
		key, err := secrets.GenerateKey()
		if err != nil {
			return err
		}
		force, _ := cmd.Flags().GetBool("force")
		if err := updateEnvKey(".env", "APP_KEY", key, force); err != nil {
			return err
		}
		fmt.Printf("APP_KEY=%s\n", key)
		fmt.Println("APP_KEY updated in .env")
		return nil
	},
}

func init() {
	keyGenerateCmd.Flags().Bool("force", false, "replace an existing APP_KEY (data encrypted with the old key becomes unreadable)")
}

// ─────────────────────────── admin:install ────────────────────────

var adminInstallCmd = &cobra.Command{
	Use:   "admin:install",
	Short: "Install the Oni Admin panel",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("admin:install") },
}

// ─────────────────────────── queue:* ──────────────────────────────

var queueWorkCmd = &cobra.Command{
	Use:   "queue:work",
	Short: "Start processing queue jobs",
	RunE: func(cmd *cobra.Command, args []string) error {
		q, _ := cmd.Flags().GetString("queue")
		tries, _ := cmd.Flags().GetInt("tries")
		return runAppCommand(fmt.Sprintf("queue:work queue=%s tries=%d", q, tries))
	},
}

func init() {
	queueWorkCmd.Flags().String("queue", "default", "queue name")
	queueWorkCmd.Flags().Int("tries", 3, "max attempts per job")
}

var queueRestartCmd = &cobra.Command{
	Use:   "queue:restart",
	Short: "Gracefully restart all queue workers",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("queue:restart") },
}

// ─────────────────────────── schedule:run ─────────────────────────

var scheduleRunCmd = &cobra.Command{
	Use:   "schedule:run",
	Short: "Run all due scheduled tasks",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("schedule:run") },
}

// ─────────────────────────── backup / restore ─────────────────────

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Backup the database to storage",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("backup") },
}

var restoreCmd = &cobra.Command{
	Use:   "restore <file>",
	Short: "Restore the database from a backup file",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("restore:" + args[0]) },
}

// ─────────────────────────── health ───────────────────────────────

var healthCmd = &cobra.Command{
	Use:   "health",
	Short: "Run application health checks",
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("health") },
}

// ─────────────────────────── docs:serve ───────────────────────────

var docsServeCmd = &cobra.Command{
	Use:   "docs:serve",
	Short: "Serve OniWorks documentation locally",
	RunE: func(cmd *cobra.Command, args []string) error {
		port, _ := cmd.Flags().GetString("port")
		fmt.Printf("Docs available at http://localhost:%s\n", port)
		return runAppCommand("docs:serve port=" + port)
	},
}

func init() { docsServeCmd.Flags().String("port", "4000", "port for docs server") }

// ─────────────────────────── secrets:* ────────────────────────────

var secretsSetCmd = &cobra.Command{
	Use:   "secrets:set <KEY> <VALUE>",
	Short: "Encrypt and store a secret",
	Args:  cobra.ExactArgs(2),
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("secrets:set " + args[0] + " " + args[1]) },
}

var secretsGetCmd = &cobra.Command{
	Use:   "secrets:get <KEY>",
	Short: "Decrypt and print a secret",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return runAppCommand("secrets:get " + args[0]) },
}

// ─────────────────────────── make:* ───────────────────────────────

var makeControllerCmd = &cobra.Command{
	Use:   "make:controller <Name>",
	Short: "Generate a controller",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("controller", args[0]) },
}

var makeModelCmd = &cobra.Command{
	Use:   "make:model <Name>",
	Short: "Generate a model",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		m, _ := cmd.Flags().GetBool("migration")
		if err := makeStub("model", args[0]); err != nil {
			return err
		}
		if m {
			return makeStub("migration", "create_"+toSnakeCase(args[0])+"s_table")
		}
		return nil
	},
}

func init() { makeModelCmd.Flags().BoolP("migration", "m", false, "also create a migration") }

var makeMigrationCmd = &cobra.Command{
	Use:  "make:migration <name>",
	Short: "Generate a blank migration",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error { return makeStub("migration", args[0]) },
}

var makeMiddlewareCmd = &cobra.Command{
	Use:   "make:middleware <Name>",
	Short: "Generate a middleware",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("middleware", args[0]) },
}

var makeJobCmd = &cobra.Command{
	Use:   "make:job <Name>",
	Short: "Generate a queue job",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("job", args[0]) },
}

var makeMailCmd = &cobra.Command{
	Use:   "make:mail <Name>",
	Short: "Generate a mailable",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("mail", args[0]) },
}

var makeSeederCmd = &cobra.Command{
	Use:   "make:seeder <Name>",
	Short: "Generate a seeder",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("seeder", args[0]) },
}

var makePolicyCmd = &cobra.Command{
	Use:   "make:policy <Name>",
	Short: "Generate an RBAC policy",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("policy", args[0]) },
}

var makeTestCmd = &cobra.Command{
	Use:   "make:test <Name>",
	Short: "Generate a test file",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("test", args[0]) },
}

var makeChannelCmd = &cobra.Command{
	Use:   "make:channel <Name>",
	Short: "Generate a realtime channel handler",
	Args:  cobra.ExactArgs(1),
	RunE:  func(cmd *cobra.Command, args []string) error { return makeStub("channel", args[0]) },
}

var makeResourceCmd = &cobra.Command{
	Use:   "make:resource <Name>",
	Short: "Generate a controller, model, and migration together",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		for _, kind := range []string{"controller", "model"} {
			if err := makeStub(kind, name); err != nil {
				return err
			}
		}
		return makeStub("migration", "create_"+toSnakeCase(name)+"s_table")
	},
}

// ─────────────────────────── db:create / db:drop ──────────────────

var dbCreateCmd = &cobra.Command{
	Use:   "db:create",
	Short: "Create the application database",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := config.LoadEnv(".env"); err != nil {
			return err
		}
		driver := getEnv("DB_DRIVER", "postgres")
		name := getEnv("DB_NAME", "")
		if name == "" {
			return fmt.Errorf("DB_NAME not set in .env")
		}
		host := getEnv("DB_HOST", "127.0.0.1")
		port := getEnv("DB_PORT", "5432")
		user := getEnv("DB_USER", "postgres")
		pass := getEnv("DB_PASSWORD", "")

		switch driver {
		case "postgres":
			dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=postgres sslmode=disable", host, port, user, pass)
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				return err
			}
			defer db.Close()
			if _, err := db.Exec(fmt.Sprintf(`CREATE DATABASE "%s"`, name)); err != nil {
				if strings.Contains(err.Error(), "already exists") {
					fmt.Printf("Database %q already exists.\n", name)
					return nil
				}
				return err
			}
			fmt.Printf("Database %q created.\n", name)
		case "mysql":
			dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/", user, pass, host, port)
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				return err
			}
			defer db.Close()
			q := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci", name)
			if _, err := db.Exec(q); err != nil {
				return err
			}
			fmt.Printf("Database %q created.\n", name)
		default:
			return fmt.Errorf("unsupported DB driver: %s", driver)
		}
		return nil
	},
}

var dbDropCmd = &cobra.Command{
	Use:   "db:drop",
	Short: "Drop the application database",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := config.LoadEnv(".env"); err != nil {
			return err
		}
		driver := getEnv("DB_DRIVER", "postgres")
		name := getEnv("DB_NAME", "")
		if name == "" {
			return fmt.Errorf("DB_NAME not set in .env")
		}
		host := getEnv("DB_HOST", "127.0.0.1")
		port := getEnv("DB_PORT", "5432")
		user := getEnv("DB_USER", "postgres")
		pass := getEnv("DB_PASSWORD", "")

		fmt.Printf("WARNING: This will drop database %q. Type 'yes' to continue: ", name)
		var answer string
		fmt.Scan(&answer)
		if strings.TrimSpace(answer) != "yes" {
			fmt.Println("Aborted.")
			return nil
		}

		switch driver {
		case "postgres":
			dsn := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=postgres sslmode=disable", host, port, user, pass)
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				return err
			}
			defer db.Close()
			// Terminate active connections before drop
			_, _ = db.Exec(fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%s'`, name))
			if _, err := db.Exec(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s"`, name)); err != nil {
				return err
			}
			fmt.Printf("Database %q dropped.\n", name)
		case "mysql":
			dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/", user, pass, host, port)
			db, err := sql.Open("mysql", dsn)
			if err != nil {
				return err
			}
			defer db.Close()
			if _, err := db.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", name)); err != nil {
				return err
			}
			fmt.Printf("Database %q dropped.\n", name)
		default:
			return fmt.Errorf("unsupported DB driver: %s", driver)
		}
		return nil
	},
}

// ─────────────────────────── helpers ──────────────────────────────

func runAppCommand(cmd string) error {
	// Progress banner goes to stderr so machine-readable output (e.g.
	// `oni route:list --json`) can be piped cleanly from stdout.
	fmt.Fprintf(os.Stderr, "[oni] → %s\n", cmd)
	if _, err := os.Stat("main.go"); err == nil {
		c := exec.Command("go", "run", ".", "--oni-cmd="+cmd)
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		return c.Run()
	}
	return fmt.Errorf("main.go not found — are you inside an OniWorks project?")
}

var stubNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

func makeStub(kind, name string) error {
	return makeStubAt(kind, name, time.Now())
}

// makeStubAt renders a stub using a single, caller-supplied timestamp so the
// generated filename and any timestamp baked into the file's contents/type name
// always agree (they would otherwise drift if the wall clock ticked between the
// two separate time.Now() calls).
func makeStubAt(kind, name string, now time.Time) error {
	// The name becomes a file path and a Go identifier: no separators or dots.
	if !stubNameRe.MatchString(name) {
		return fmt.Errorf("invalid name %q: use letters, digits and underscores, starting with a letter", name)
	}
	content, err := stubs.Read(kind)
	if err != nil {
		return err
	}
	tmpl, err := template.New(kind).Parse(string(content))
	if err != nil {
		return err
	}
	nameSnake := toSnakeCase(name)
	data := map[string]any{
		"Name":      toPascalCase(name),
		"NameSnake": nameSnake,
		// Table is the SQL table name a migration should operate on. For an
		// artisan-style migration name like "create_posts_table" it resolves to
		// "posts"; otherwise it falls back to the snake name so blank migrations
		// still render.
		"Table":     migrationTableName(nameSnake),
		"Timestamp": now.Format("20060102150405"),
		"Date":      now.Format("2006-01-02"),
	}
	dir, filename := stubOutputPathAt(kind, name, now)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	outPath := filepath.Join(dir, filename)
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists", outPath)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := tmpl.Execute(f, data); err != nil {
		return err
	}
	fmt.Printf("Created: %s\n", outPath)
	return nil
}

func stubOutputPathAt(kind, name string, now time.Time) (dir, filename string) {
	snake := toSnakeCase(name)
	ts := now.Format("20060102150405")
	// "UserSeeder" + "_seeder" must not become user_seeder_seeder.go.
	file := func(suffix string) string { return strings.TrimSuffix(snake, suffix) + suffix + ".go" }
	switch kind {
	case "controller":
		return filepath.Join("app", "http", "controllers"), file("_controller")
	case "model":
		return filepath.Join("app", "models"), snake + ".go"
	case "migration":
		return filepath.Join("database", "migrations"), ts + "_" + snake + ".go"
	case "middleware":
		return filepath.Join("app", "http", "middleware"), snake + ".go"
	case "job":
		return filepath.Join("app", "jobs"), file("_job")
	case "mail":
		return filepath.Join("app", "mail"), file("_mail")
	case "seeder":
		return filepath.Join("database", "seeders"), file("_seeder")
	case "policy":
		return filepath.Join("app", "policies"), file("_policy")
	case "test":
		return "tests", file("_test")
	case "channel":
		return filepath.Join("app", "channels"), file("_channel")
	default:
		return ".", snake + ".go"
	}
}

func scaffoldNew(name string, frontend, force bool) error {
	if _, err := os.Stat(name); err == nil && !force {
		return fmt.Errorf("directory %q already exists (use --force to overwrite)", name)
	}
	dirs := []string{
		"app/http/controllers", "app/http/middleware",
		"app/models", "app/jobs", "app/mail", "app/policies",
		"config", "database/migrations", "database/seeders",
		"storage/app", "storage/logs", "tests", "public",
	}
	if frontend {
		dirs = append(dirs, "resources/ts", "resources/css", "resources/views")
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(name, d), 0755); err != nil {
			return err
		}
	}
	key, _ := secrets.GenerateKey()
	writeProjectFile(name, "main.go", mainGoStub, map[string]any{"Name": name})
	writeProjectFile(name, ".env", envStub, map[string]any{"AppKey": key, "Name": name})
	writeProjectFile(name, "config/app.yaml", appYamlStub, map[string]any{"Name": name})
	writeProjectFile(name, ".gitignore", gitignoreStub, nil)
	// Hot-reload config: `oni serve` prefers Air when it is installed and runs
	// it from the project root, where it picks up this file.
	writeProjectFile(name, ".air.toml", airTomlStub, nil)

	// Write migration placeholder so the side-effect import compiles immediately
	writeProjectFile(name, "database/migrations/migrations.go", migrationsPkgStub, nil)

	if frontend {
		writeProjectFile(name, "vite.config.ts", viteConfigStub, nil)
		writeProjectFile(name, "tailwind.config.ts", tailwindConfigStub, nil)
		writeProjectFile(name, "resources/css/app.css", tailwindCSSStub, nil)
		writeProjectFile(name, "resources/ts/app.ts", appTSStub, nil)
		writeProjectFile(name, "package.json", packageJSONStub, map[string]any{"Name": name})
		writeProjectFile(name, "tsconfig.json", tsconfigStub, nil)
	}

	fmt.Printf("\nOniWorks app %q created!\n\n", name)
	fmt.Printf("  cd %s\n", name)
	fmt.Println("  go mod init " + name)
	fmt.Println("  go get github.com/onipixel/oniworks")
	fmt.Println("  oni serve")
	return nil
}

func writeProjectFile(root, path, tmplStr string, data map[string]any) {
	full := filepath.Join(root, path)
	_ = os.MkdirAll(filepath.Dir(full), 0755)
	tmpl, err := template.New("").Parse(tmplStr)
	if err != nil {
		return
	}
	f, err := os.Create(full)
	if err != nil {
		return
	}
	defer f.Close()
	_ = tmpl.Execute(f, data)
}

// getEnv returns os.Getenv(key) (populated from .env by config.LoadEnv), or def.
func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// updateEnvKey sets key=value in envFile. It refuses to replace a non-empty
// existing value unless force is set: for APP_KEY that would make everything
// encrypted with the old key unreadable.
func updateEnvKey(envFile, key, value string, force bool) error {
	data, err := os.ReadFile(envFile)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	found := false
	for i, line := range lines {
		if strings.HasPrefix(line, key+"=") {
			if old := strings.Trim(strings.TrimSpace(line[len(key)+1:]), `"'`); old != "" && !force {
				return fmt.Errorf("%s already has a %s; replacing it makes data encrypted with the old key unreadable (use --force to replace it)", envFile, key)
			}
			lines[i] = key + "=" + value
			found = true
			break
		}
	}
	if !found {
		lines = append(lines, key+"="+value)
	}
	return os.WriteFile(envFile, []byte(strings.Join(lines, "\n")), 0644)
}

// migrationTableName derives the SQL table name from a migration's snake-case
// name. It understands the artisan-style "create_<table>_table" convention
// (returning "<table>"), so `make:model Post -m` — which generates a migration
// named "create_posts_table" — produces the correct table "posts" instead of
// the doubled-up "create_posts_tables". Any other name is returned unchanged so
// blank migrations still render sensibly.
func migrationTableName(snake string) string {
	if inner := strings.TrimPrefix(snake, "create_"); inner != snake {
		if table := strings.TrimSuffix(inner, "_table"); table != inner && table != "" {
			return table
		}
	}
	return snake
}

func toPascalCase(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == '-' || r == ' ' })
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "")
}

func toSnakeCase(s string) string {
	var out strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				out.WriteByte('_')
			}
			out.WriteRune(r + 32)
		} else {
			out.WriteRune(r)
		}
	}
	return strings.ReplaceAll(out.String(), "-", "_")
}

// ─────────────────────── scaffold templates ───────────────────────

const mainGoStub = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	_ "{{.Name}}/database/migrations"

	"github.com/onipixel/oniworks/framework/app"
	"github.com/onipixel/oniworks/framework/config"
	"github.com/onipixel/oniworks/framework/database"
	onihttp "github.com/onipixel/oniworks/framework/http"
	"github.com/onipixel/oniworks/framework/middleware"
	"github.com/onipixel/oniworks/framework/migrations"
	"github.com/onipixel/oniworks/framework/routing"
)

func main() {
	// Handle oni CLI sub-commands forwarded by the oni binary (e.g. oni migrate).
	if cmd, ok := oniCommand(os.Args); ok {
		if err := runOniCmd(cmd); err != nil {
			fmt.Fprintln(os.Stderr, "oni error:", err)
			os.Exit(1)
		}
		return
	}

	if err := buildApp().Serve(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// buildApp constructs and configures the application (middleware + routes)
// WITHOUT serving, so the same wiring is reused by the server and by CLI
// commands such as ` + "`route:list`" + `.
func buildApp() *app.Application {
	oni := app.New()
	oni.Load(".env", "config/app.yaml")

	oni.Use(
		middleware.Logger(),
		middleware.Recovery(),
		middleware.CORS(),
	)

	oni.Route(registerRoutes)
	return oni
}

func registerRoutes(r *routing.Router) {
	r.Get("/", func(c *onihttp.Context) error {
		return c.JSON(200, map[string]any{
			"message": "Welcome to {{.Name}}!",
			"powered": "OniWorks",
		})
	})

	r.Group("/api/v1", func(g *routing.Group) {
		// Register routes here, e.g.:
		// g.Get("/users", userCtrl.Index)
	})
}

func oniCommand(args []string) (string, bool) {
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "--oni-cmd=") {
			return strings.TrimPrefix(arg, "--oni-cmd="), true
		}
	}
	return "", false
}

// runOniCmd dispatches framework commands forwarded from the oni CLI binary via
// the --oni-cmd flag.
func runOniCmd(cmd string) error {
	// route:list only needs the configured router — no database required.
	// "route:list json" (from ` + "`oni route:list --json`" + `) selects JSON output.
	if cmd == "route:list" || strings.HasPrefix(cmd, "route:list ") {
		return listRoutes(buildApp(), strings.Contains(cmd, " json"))
	}

	_ = config.LoadEnv(".env")
	db, err := openDB()
	if err != nil {
		return fmt.Errorf("database connect: %w", err)
	}
	defer db.Close()

	ctx := context.Background()
	m := migrations.New(db.SQLDB(), string(db.Driver()))
	m.LoadRegistry()

	switch cmd {
	case "migrate":
		return m.Migrate(ctx)
	case "migrate:rollback":
		return m.Rollback(ctx)
	case "migrate:fresh":
		return m.Fresh(ctx)
	case "migrate:status":
		statuses, err := m.Status(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("%-60s %s\n", "Migration", "Status")
		fmt.Println(strings.Repeat("-", 72))
		for _, s := range statuses {
			status := "pending"
			if s.Ran {
				status = fmt.Sprintf("ran (batch %d)", s.Batch)
			}
			fmt.Printf("%-60s %s\n", s.Name, status)
		}
		return nil
	case "health":
		if err := db.SQLDB().PingContext(ctx); err != nil {
			return fmt.Errorf("health: database unreachable: %w", err)
		}
		fmt.Println("health: ok (database reachable)")
		return nil
	default:
		// Honest message instead of pretending the command succeeded. These
		// commands need app-specific registrations (seeders, jobs, scheduled
		// tasks) — wire them here as your project grows.
		return fmt.Errorf("oni: %q is not wired in this generated app yet — implement it in runOniCmd (main.go)", cmd)
	}
}

func listRoutes(oni *app.Application, asJSON bool) error {
	routes := oni.Router.Routes()
	if asJSON {
		type routeInfo struct {
			Method string ` + "`json:\"method\"`" + `
			Path   string ` + "`json:\"path\"`" + `
		}
		out := make([]routeInfo, 0, len(routes))
		for _, rt := range routes {
			out = append(out, routeInfo{Method: rt.GetMethod(), Path: rt.GetPath()})
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	fmt.Printf("%-8s %s\n", "METHOD", "PATH")
	fmt.Println(strings.Repeat("-", 50))
	for _, rt := range routes {
		fmt.Printf("%-8s %s\n", rt.GetMethod(), rt.GetPath())
	}
	fmt.Printf("\n%d route(s)\n", len(routes))
	return nil
}

func openDB() (*database.DB, error) {
	port, _ := strconv.Atoi(oniEnv("DB_PORT", "5432"))
	return database.Open(database.Config{
		Driver:   database.Driver(oniEnv("DB_DRIVER", "postgres")),
		Host:     oniEnv("DB_HOST", "127.0.0.1"),
		Port:     port,
		Name:     oniEnv("DB_NAME", "{{.Name}}"),
		User:     oniEnv("DB_USER", "postgres"),
		Password: oniEnv("DB_PASSWORD", ""),
		SSLMode:  "disable",
		MaxOpen:  5,
		MaxIdle:  2,
	})
}

func oniEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
`

const envStub = `APP_NAME={{.Name}}
APP_ENV=local
APP_DEBUG=true
APP_KEY={{.AppKey}}
APP_URL=http://localhost:8080

DB_DRIVER=postgres
DB_HOST=127.0.0.1
DB_PORT=5432
DB_NAME={{.Name}}
DB_USER=postgres
DB_PASSWORD=

QUEUE_DRIVER=memory
MAIL_DRIVER=smtp
MAIL_HOST=localhost
MAIL_PORT=1025
`

const appYamlStub = `app:
  name: "{{.Name}}"
  env: local
  debug: true
  url: "http://localhost:8080"

server:
  host: ""
  port: 8080

database:
  driver: postgres
  host: "127.0.0.1"
  port: 5432
  name: "{{.Name}}"
  user: postgres
  password: ""
  pool:
    max_open: 25
    max_idle: 5

queue:
  driver: memory

mail:
  driver: smtp
  host: localhost
  port: 1025
`

const gitignoreStub = `.env.production
*.exe
storage/logs/*.log
storage/memory.snap
public/build/
node_modules/
tmp/
`

// airTomlStub configures Air (https://github.com/air-verse/air) hot reload for
// `oni serve`: build the app from the module root into ./tmp, watch .go files,
// and skip generated/runtime directories (tmp, storage, frontend assets).
const airTomlStub = `# Air configuration for OniWorks hot reload (used by ` + "`oni serve`" + `).
root = "."
tmp_dir = "tmp"

[build]
  cmd = "go build -o ./tmp/main ."
  bin = "tmp/main"
  delay = 1000
  include_ext = ["go"]
  exclude_dir = ["tmp", "storage", "public", "node_modules", "resources"]
  exclude_regex = ["_test\\.go"]
  stop_on_error = true

[log]
  time = false

[misc]
  clean_on_exit = true
`

const viteConfigStub = `import { defineConfig } from 'vite'

export default defineConfig({
  root: 'resources',
  build: {
    outDir: '../public/build',
    emptyOutDir: true,
  },
  server: {
    proxy: {
      '/api': 'http://localhost:8080',
      '/ws':  { target: 'ws://localhost:8080', ws: true },
    },
  },
})
`

const tailwindConfigStub = `import type { Config } from 'tailwindcss'
export default {
  content: ['./resources/**/*.{ts,tsx,html}'],
  theme: { extend: {} },
  plugins: [],
} satisfies Config
`

const tailwindCSSStub = `@tailwind base;
@tailwind components;
@tailwind utilities;
`

const appTSStub = `import '../css/app.css'
console.log('OniWorks ready')
`

const packageJSONStub = `{
  "name": "{{.Name}}",
  "private": true,
  "scripts": {
    "dev": "vite",
    "build": "vite build"
  },
  "devDependencies": {
    "vite": "^6.0.0",
    "typescript": "^5.0.0",
    "tailwindcss": "^4.0.0"
  }
}
`

const migrationsPkgStub = `// Package migrations registers all application database migrations.
// Run "oni make:migration <name>" to generate a new migration file.
// Each generated file auto-registers itself via its init() function.
package migrations
`

const tsconfigStub = `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "bundler",
    "strict": true,
    "skipLibCheck": true
  },
  "include": ["resources/ts/**/*"]
}
`
